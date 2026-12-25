package ui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mygoui "github.com/egoist/mygo/ui"
	"mailo/internal/mail"
	"mailo/internal/netx"
	"mailo/internal/platform/macos"
	"mailo/internal/render"
	"mailo/internal/sample"
	"mailo/internal/store"
)

func newWiredTestApp(t *testing.T) (*PrototypeApp, *store.DB, *macos.MemorySecretStore) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	secrets := macos.NewMemorySecretStore()
	prefs := store.NewPrefsStore(dir)
	app := NewApp(prefs, db, secrets, netx.NewDialer())
	app.scheduler.BaseBackoff = 5 * time.Second
	// 强制把所有 IMAP 拨号定向到本地关闭端口，确保单测绝不会向真实外网服务器发起连接。
	app.syncEngine.ConnectOptionsFunc = func(store.AccountRecord) *mail.ConnectOptions {
		return &mail.ConnectOptions{HostOverride: "127.0.0.1", PortOverride: 1}
	}
	// 后注册先执行（LIFO）：确保在 db.Close() 之前彻底屏蔽、停掉调度器、定时器及所有后台任务。
	t.Cleanup(func() {
		app.mu.Lock()
		app.quitting = true
		app.cancelDwellLocked()
		app.cancelRemoteImageFetchLocked()
		app.cancelSearchLocked()
		accIDs := make([]string, 0, len(app.state.Accounts))
		for _, a := range app.state.Accounts {
			if a != nil {
				accIDs = append(accIDs, a.ID)
			}
		}
		app.mu.Unlock()

		for _, id := range accIDs {
			app.syncEngine.MarkAccountBlocked(id)
		}
		app.scheduler.Stop()
		app.syncEngine.CancelAllAccounts()
		app.waitAccountDeletes()
		app.waitSeenSaves()
		app.waitAccountGroupSaves()
		app.stopFolderOrderSaves()
		app.waitFolderOrderReloads()
		app.searchWG.Wait()
		for _, id := range accIDs {
			app.syncEngine.WaitAccount(id)
		}
		for {
			app.mu.Lock()
			var ch chan struct{}
			for _, done := range app.accountLoadDone {
				ch = done
				break
			}
			app.mu.Unlock()
			if ch == nil {
				break
			}
			<-ch
		}
	})
	return app, db, secrets
}

func TestDeleteAccountFailureRecoveryRespectsEnabledAndDrafts(t *testing.T) {
	app, db, secrets := newWiredTestApp(t)

	// accEnabled 为启用状态（走全局代理，无代理时直接报配置错不连外网），accPaused 为暂停状态
	accEnabled, _, err := db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "en@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeGlobal,
	}, "pw1", secrets)
	if err != nil {
		t.Fatal(err)
	}
	accPaused, _, err := db.AddAccount(store.AccountRecord{
		Provider: "163", Email: "pa@163.com", Enabled: false, NotifyBadge: true, NetworkMode: netx.ModeGlobal,
	}, "pw2", secrets)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.UpsertFolders(accEnabled.ID, []store.FolderRecord{{AccountID: accEnabled.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 1}})
	_ = db.UpsertMessageHeaders([]store.MessageRecord{{
		Identity: store.MessageIdentity{AccountID: accEnabled.ID, FolderName: "INBOX", UIDValidity: 1, UID: 10},
		Subject:  "未缓存正文邮件",
		Unread:   true,
	}})
	app.ReloadAccountsFromDB()
	app.loadCachedAccountView(accEnabled.ID)

	// 模拟删除账户表失败
	if _, err := db.SQL().Exec(`CREATE TEMP TRIGGER fail_del_acc BEFORE DELETE ON accounts
		BEGIN SELECT RAISE(ABORT, '磁盘只读'); END`); err != nil {
		t.Fatal(err)
	}

	// 场景 1：原启用账户正在加载未缓存正文且另一账户带草稿，移除失败后应：
	// 1) 解除屏蔽、保留其他账户草稿、记录错误；
	// 2) 恢复调度器 worker；
	// 3) 触发 recordDeleteInterruptedBodyLocked 登记并在失败后通过 selectEmail 重新发起正文加载（BodyLoadGen >= genBefore+2）。
	app.mu.Lock()
	app.state.SelectAccount(accEnabled.ID)
	app.settings.RenameAccountID = accPaused.ID
	app.settings.RenameDraft = "保留中的草稿"
	msg := app.state.CurrentFolder().Emails[0]
	msg.BodyCached = false
	genBefore := app.state.BeginSelectEmail(msg)
	app.state.BodyLoading = true
	app.mu.Unlock()

	app.deleteAccount(accEnabled.ID)
	app.waitAccountDeletes()

	// 等待异步恢复 Reconcile 完成
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if app.scheduler.ActiveWorkerCount() == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	app.mu.Lock()
	stillDeleting := app.deletingAccounts[accEnabled.ID]
	errMsg := app.settings.DeleteErrors[accEnabled.ID]
	preservedDraft := app.settings.RenameDraft
	genAfter := app.state.BodyLoadGen
	_, stillInterrupted := app.deleteInterruptedBody[accEnabled.ID]
	app.mu.Unlock()

	if stillDeleting || app.syncEngine.IsAccountBlocked(accEnabled.ID) {
		t.Fatalf("expected deleting flag & engine block cleared on failure, deleting=%v blocked=%v", stillDeleting, app.syncEngine.IsAccountBlocked(accEnabled.ID))
	}
	if !strings.Contains(errMsg, "磁盘只读") {
		t.Fatalf("expected delete error recorded, got %q", errMsg)
	}
	if preservedDraft != "保留中的草稿" {
		t.Fatalf("other account draft should be preserved, got %q", preservedDraft)
	}
	if app.scheduler.ActiveWorkerCount() != 1 {
		t.Fatalf("expected enabled account worker restored after delete failure, got %d", app.scheduler.ActiveWorkerCount())
	}
	if stillInterrupted || genAfter < genBefore+2 {
		t.Fatalf("expected interrupted body load to be recovered via selectEmail: genBefore=%d genAfter=%d stillInterrupted=%v", genBefore, genAfter, stillInterrupted)
	}
	// 等待恢复触发的 loadRealBodyAsync 协程完成（accEnabled 未配置全局代理会快速结束），避免与后续 db.Close() 竞态
	bodyDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(bodyDeadline) {
		app.mu.Lock()
		loading := app.state.BodyLoading
		app.mu.Unlock()
		if !loading {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	app.mu.Lock()
	bodyStillLoading := app.state.BodyLoading
	app.mu.Unlock()
	if bodyStillLoading {
		t.Fatal("timed out waiting for recovered loadRealBodyAsync to finish")
	}

	// 场景 2：原暂停账户移除失败后，解除屏蔽但绝不启动同步 worker
	app.deleteAccount(accPaused.ID)
	app.waitAccountDeletes()
	if app.syncEngine.IsAccountBlocked(accPaused.ID) {
		t.Fatal("expected paused account unblocked after delete failure")
	}
	if app.scheduler.ActiveWorkerCount() != 1 {
		t.Fatalf("paused account must NOT gain a worker after delete failure, active=%d", app.scheduler.ActiveWorkerCount())
	}
	gotPaused, _ := db.GetAccount(accPaused.ID)
	if gotPaused == nil || gotPaused.Enabled {
		t.Fatalf("paused account must remain paused in DB, got %+v", gotPaused)
	}
}

func TestSettingsAccountActionsRenameEnableNotifyAndNetworkEdit(t *testing.T) {
	app, db, secrets := newWiredTestApp(t)

	acc, _, err := db.AddAccount(store.AccountRecord{
		Provider: "gmail", Email: "act@gmail.com", Enabled: true, UsesOAuth: true, NotifyBadge: true, NetworkMode: netx.ModeGlobal,
	}, "refresh-tok", secrets)
	if err != nil {
		t.Fatal(err)
	}
	app.ReloadAccountsFromDB()
	if err := app.scheduler.Reconcile(); err != nil {
		t.Fatal(err)
	}

	// 1. renameAccount 持久化并更新内存，移除中拒绝
	if err := app.renameAccount(acc.ID, "主力工作箱"); err != nil {
		t.Fatalf("renameAccount failed: %v", err)
	}
	got, _ := db.GetAccount(acc.ID)
	if got.DisplayName != "主力工作箱" {
		t.Fatalf("renameAccount not persisted: %+v", got)
	}
	app.mu.Lock()
	app.deletingAccounts = map[string]bool{acc.ID: true}
	app.mu.Unlock()
	if err := app.renameAccount(acc.ID, "禁止修改"); err == nil {
		t.Fatal("renameAccount should reject account being deleted")
	}
	app.mu.Lock()
	delete(app.deletingAccounts, acc.ID)
	app.mu.Unlock()

	// 2. setAccountNotify 持久化并更新内存
	app.setAccountNotify(acc.ID, false)
	got, _ = db.GetAccount(acc.ID)
	if got.NotifyBadge {
		t.Fatal("setAccountNotify(false) not persisted")
	}

	// 3. setAccountEnabled(false) 停掉 worker、清 OAuth 缓存并取消当前远图拉取
	app.oauthMgr.CacheAccessToken(acc.ID, mail.OAuthTokenSet{AccessToken: "cached-at", ExpiresAt: time.Now().Add(time.Hour)})
	// 先确认暂停前确实命中内存缓存（不配置全局代理若不命中缓存会直接报 StageConfig）
	if tok, err := app.oauthMgr.GmailAccessToken(context.Background(), acc.ID, netx.Policy{Mode: netx.ModeGlobal}); err != nil || tok != "cached-at" {
		t.Fatalf("expected cached OAuth token before pause, got tok=%q err=%v", tok, err)
	}
	remoteCtx, remoteCancel := context.WithCancel(context.Background())
	app.mu.Lock()
	app.state.SelectAccount(acc.ID)
	app.remoteImgCancel = remoteCancel
	app.mu.Unlock()

	app.setAccountEnabled(acc.ID, false)
	if app.scheduler.ActiveWorkerCount() != 0 {
		t.Fatalf("expected 0 workers after setAccountEnabled(false), got %d", app.scheduler.ActiveWorkerCount())
	}
	if remoteCtx.Err() == nil {
		t.Fatal("expected remote image fetch canceled when pausing selected account")
	}
	// 暂停后内存 OAuth 缓存已被清空，再次获取将回退走刷新并因未配全局代理失败（不能返回旧 cached-at）
	if tok, err := app.oauthMgr.GmailAccessToken(context.Background(), acc.ID, netx.Policy{Mode: netx.ModeGlobal}); err == nil || tok == "cached-at" {
		t.Fatalf("expected OAuth memory token cleared after pause, got tok=%q err=%v", tok, err)
	}

	// 恢复启用应重新拉起 worker
	app.setAccountEnabled(acc.ID, true)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && app.scheduler.ActiveWorkerCount() == 0 {
		time.Sleep(15 * time.Millisecond)
	}
	if app.scheduler.ActiveWorkerCount() != 1 {
		t.Fatalf("expected 1 worker after setAccountEnabled(true), got %d", app.scheduler.ActiveWorkerCount())
	}

	// 4. openAccountNetworkEditor & saveAccountNetworkEdit：切自定义代理 -> 改 URL 重置许可与密码 -> 切回直连
	app.openAccountNetworkEditor(acc.ID)
	app.mu.Lock()
	editAccID, editMode := app.settings.NetEditAccountID, app.settings.NetEditMode
	app.settings.NetEditMode = string(netx.ModeCustom)
	app.settings.NetEditCustomName = "独立代理"
	app.settings.NetEditCustomURL = "socks5://127.0.0.1:1080"
	app.settings.NetEditCustomUser = "u"
	app.settings.NetEditCustomPass = "custom-pw"
	app.settings.NetEditCustomPassTouched = true
	app.settings.NetEditAllowImg = true
	app.mu.Unlock()
	if editAccID != acc.ID || editMode != string(netx.ModeGlobal) {
		t.Fatalf("unexpected NetEdit state: id=%q mode=%q", editAccID, editMode)
	}

	app.saveAccountNetworkEdit(acc.ID)
	got, _ = db.GetAccount(acc.ID)
	if got.NetworkMode != netx.ModeCustom || got.CustomProxyID == "" {
		t.Fatalf("expected ModeCustom saved, got %+v", got)
	}
	oldProxyID := got.CustomProxyID

	// 修改自定义代理 URL 且未输入新密码：必须重置 AllowRemoteImages=false 并清空旧密码
	app.openAccountNetworkEditor(acc.ID)
	app.mu.Lock()
	app.settings.NetEditCustomURL = "http://127.0.0.1:7890"
	app.settings.NetEditCustomPass = ""
	app.settings.NetEditCustomPassTouched = false
	app.settings.NetEditAllowImg = true
	app.mu.Unlock()
	app.saveAccountNetworkEdit(acc.ID)

	proxyCfg, err := db.LoadProxyConfig(oldProxyID, secrets)
	if err != nil || proxyCfg == nil || proxyCfg.AllowRemoteImages || proxyCfg.Password != "" {
		t.Fatalf("expected custom proxy URL change to reset AllowRemoteImages and clear password, got %+v err=%v", proxyCfg, err)
	}

	// 改回直连，旧自定义代理记录必须清理（ConnectOptionsFunc 已拦截外网直连）
	app.openAccountNetworkEditor(acc.ID)
	app.mu.Lock()
	app.settings.NetEditMode = string(netx.ModeDirect)
	app.mu.Unlock()
	app.saveAccountNetworkEdit(acc.ID)
	got, _ = db.GetAccount(acc.ID)
	if got.NetworkMode != netx.ModeDirect || got.CustomProxyID != "" {
		t.Fatalf("expected ModeDirect after switch, got %+v", got)
	}
	if p, _ := db.GetProxy(oldProxyID); p != nil {
		t.Fatalf("expected old custom proxy cleaned up, got %+v", p)
	}
}

func TestAddAccountBuildPolicyAndSaveVerifiedAccount(t *testing.T) {
	app, db, secrets := newWiredTestApp(t)
	ctx := context.Background()

	// 1. buildPendingPolicy：Direct / Global(缺失与已配置) / Custom(非法与合法)
	pol, err := app.buildPendingPolicy(ctx, netx.ModeDirect, "", "", "", "")
	if err != nil || pol.Mode != netx.ModeDirect {
		t.Fatalf("direct buildPendingPolicy failed: %+v err=%v", pol, err)
	}
	if _, err := app.buildPendingPolicy(ctx, netx.ModeGlobal, "", "", "", ""); err == nil {
		t.Fatal("expected error when global proxy is missing")
	}
	if _, _, err := db.SaveProxy(store.ProxyRecord{
		ID: store.GlobalProxyID, Scope: "global", Name: "全局", URL: "http://127.0.0.1:7890",
	}, "gp", true, secrets); err != nil {
		t.Fatal(err)
	}
	pol, err = app.buildPendingPolicy(ctx, netx.ModeGlobal, "", "", "", "")
	if err != nil || pol.Proxy == nil || pol.Proxy.Password != "gp" {
		t.Fatalf("global buildPendingPolicy failed: %+v err=%v", pol, err)
	}
	if _, err := app.buildPendingPolicy(ctx, netx.ModeCustom, "", "invalid-url", "", ""); err == nil {
		t.Fatal("expected error for invalid custom proxy URL")
	}
	pol, err = app.buildPendingPolicy(ctx, netx.ModeCustom, "", "socks5://127.0.0.1:1080", "u", "p")
	if err != nil || pol.Proxy == nil || pol.Proxy.Name != "自定义代理" || pol.Proxy.Port != 1080 {
		t.Fatalf("custom buildPendingPolicy failed: %+v err=%v", pol, err)
	}

	// 2. saveVerifiedAccount：新建密码+自定义代理账户、新建 OAuth 账户并缓存令牌、重复拦截、已有账户切换登录方式
	saved, dupID, err := app.saveVerifiedAccount(ctx, store.AccountRecord{
		Provider: "qq", Email: "new@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeCustom,
	}, pol, "auth-pw", nil)
	if err != nil || dupID != "" || saved.CustomProxyID == "" {
		t.Fatalf("saveVerifiedAccount password+custom failed: acc=%+v dup=%q err=%v", saved, dupID, err)
	}
	// 重复添加返回 dupID
	_, dupID, err = app.saveVerifiedAccount(ctx, store.AccountRecord{
		Provider: "qq", Email: "NEW@QQ.COM", Enabled: true, NetworkMode: netx.ModeDirect,
	}, netx.Policy{Mode: netx.ModeDirect}, "auth-pw2", nil)
	if !errors.Is(err, store.ErrDuplicateAccount) || dupID != saved.ID {
		t.Fatalf("expected ErrDuplicateAccount with %s, got dup=%q err=%v", saved.ID, dupID, err)
	}

	// 新增 OAuth 账户：必须缓存 access token 并持久化 refresh token
	tok := &mail.OAuthTokenSet{AccessToken: "at-1", RefreshToken: "rt-1", ExpiresAt: time.Now().Add(time.Hour)}
	oauthAcc, _, err := app.saveVerifiedAccount(ctx, store.AccountRecord{
		Provider: "gmail", Email: "oa@gmail.com", Enabled: true, UsesOAuth: true, NetworkMode: netx.ModeDirect,
	}, netx.Policy{Mode: netx.ModeDirect}, "", tok)
	if err != nil || !oauthAcc.UsesOAuth {
		t.Fatalf("saveVerifiedAccount OAuth failed: acc=%+v err=%v", oauthAcc, err)
	}
	if gotAT, err := app.oauthMgr.GmailAccessToken(ctx, oauthAcc.ID, netx.Policy{Mode: netx.ModeGlobal}); err != nil || gotAT != "at-1" {
		t.Fatalf("expected cached OAuth access token at-1, got %q err=%v", gotAT, err)
	}
	if gotRT, err := secrets.Get(macos.AccountRefreshTokenKey(oauthAcc.ID)); err != nil || gotRT != "rt-1" {
		t.Fatalf("expected persisted refresh token rt-1, got %q err=%v", gotRT, err)
	}

	// 切回密码登录：必须写入新密码并清除旧 refresh token
	switched, _, err := app.saveVerifiedAccount(ctx, oauthAcc, netx.Policy{Mode: netx.ModeDirect}, "app-pw", nil)
	if err != nil || switched.UsesOAuth {
		t.Fatalf("saveVerifiedAccount switch to password failed: acc=%+v err=%v", switched, err)
	}
	if gotPW, err := secrets.Get(macos.AccountPasswordKey(oauthAcc.ID)); err != nil || gotPW != "app-pw" {
		t.Fatalf("expected password app-pw after switch, got %q err=%v", gotPW, err)
	}
	if _, err := secrets.Get(macos.AccountRefreshTokenKey(oauthAcc.ID)); !errors.Is(err, macos.ErrSecretNotFound) {
		t.Fatalf("expected old refresh token deleted after switching to password, got %v", err)
	}
}

func TestSyncBridgePaginationRemoteImageLimitsAndAsyncSearch(t *testing.T) {
	// 1. resolveSelectableTargetFolder 各种优先与兜底分支
	folders := []store.FolderRecord{
		{Name: "Ghost", Missing: true},
		{Name: "Parent", NoSelect: true},
		{Name: "Archive"},
		{Name: "INBOX"},
	}
	if got := resolveSelectableTargetFolder(folders, "Archive"); got != "Archive" {
		t.Fatalf("expected preferred Archive, got %q", got)
	}
	if got := resolveSelectableTargetFolder(folders, "Parent"); got != "INBOX" {
		t.Fatalf("expected fallback to INBOX for NoSelect preferred, got %q", got)
	}
	if got := resolveSelectableTargetFolder(folders[:3], "Missing"); got != "Archive" {
		t.Fatalf("expected fallback to first selectable Archive, got %q", got)
	}
	if got := resolveSelectableTargetFolder(folders[:2], ""); got != "" {
		t.Fatalf("expected empty when no selectable folders exist, got %q", got)
	}

	// 2. loadOlderPageCurrent：防重入与状态守卫
	app, db, secrets := newWiredTestApp(t)
	acc, _, err := db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "page@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeGlobal,
	}, "pw", secrets)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.UpsertFolders(acc.ID, []store.FolderRecord{{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 1}})
	msgID := store.MessageIdentity{AccountID: acc.ID, FolderName: "INBOX", UIDValidity: 1, UID: 1}
	_ = db.UpsertMessageHeaders([]store.MessageRecord{{Identity: msgID, FromName: "张三", Subject: "历史分页测试", Unread: true, ReceivedAt: time.Now()}})
	_ = db.SaveMessageBody(msgID, "正文包含唯一全文词条星际迷航", "<p>hi</p>", "摘要", nil, nil)
	app.ReloadAccountsFromDB()
	app.loadCachedAccountView(acc.ID)

	if app.loadOlderPageCurrent() {
		t.Fatal("expected loadOlderPageCurrent=false when HasMore is false")
	}
	app.mu.Lock()
	app.state.CurrentFolder().HasMore = true
	app.state.CurrentAccount().Enabled = false
	app.mu.Unlock()
	if app.loadOlderPageCurrent() {
		t.Fatal("expected loadOlderPageCurrent=false when account is paused")
	}
	app.mu.Lock()
	app.state.CurrentAccount().Enabled = true
	app.olderLoadingKey = "already-loading"
	app.mu.Unlock()
	if app.loadOlderPageCurrent() {
		t.Fatal("expected loadOlderPageCurrent=false when another page load is in flight")
	}
	app.mu.Lock()
	app.olderLoadingKey = ""
	app.mu.Unlock()

	// 3. 异步 FTS 防抖搜索：先输入旧词再立刻改新词，验证防抖替换 searchGen 并命中新词，清空后 cancelSearchLocked 生效
	app.mu.Lock()
	app.state.SearchQuery = "不会被查到的旧词"
	app.mu.Unlock()
	_ = mygoui.NewTester(func(c *mygoui.Context) { app.listPaneView(c, LightPalette) }, 340, 600)
	app.mu.Lock()
	genFirst := app.searchGen
	app.state.SearchQuery = "星际迷航"
	app.mu.Unlock()
	_ = mygoui.NewTester(func(c *mygoui.Context) { app.listPaneView(c, LightPalette) }, 340, 600)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		app.mu.Lock()
		cached := len(app.searchCacheData)
		app.mu.Unlock()
		if cached == 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	app.mu.Lock()
	genSecond := app.searchGen
	cachedCopy := append([]*sample.Email(nil), app.searchCacheData...)
	app.state.SearchQuery = ""
	app.mu.Unlock()
	if genSecond <= genFirst || len(cachedCopy) != 1 || cachedCopy[0].Key.UID != 1 {
		t.Fatalf("expected debounced async FTS search with UID 1: gen1=%d gen2=%d cached=%+v", genFirst, genSecond, cachedCopy)
	}

	// 清空搜索词后再次渲染应通过 cancelSearchLocked 清理在途搜索态
	_ = mygoui.NewTester(func(c *mygoui.Context) { app.listPaneView(c, LightPalette) }, 340, 600)
	app.mu.Lock()
	hasTimer := app.searchDebounceTimer != nil
	inFlight := app.searchInFlightKey
	app.mu.Unlock()
	if hasTimer || inFlight != "" {
		t.Fatalf("expected cancelSearchLocked to clear search timer/inflight, hasTimer=%v inFlight=%q", hasTimer, inFlight)
	}

	// 4. loadRemoteImagesForCurrent：校验 50 张单封上限与加载结果写回（沙箱禁回环时显式 t.Skip，杜绝静默假阳性）
	var imgBuf bytes.Buffer
	img := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.NRGBA{R: 1, G: 2, B: 3, A: 255})
	_ = png.Encode(&imgBuf, img)
	pngBytes := imgBuf.Bytes()

	var fetchHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetchHits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBytes)
	}))
	defer srv.Close()
	// LIFO：确保提前失败退出时先取消远图请求，再关闭本地 httptest.Server 防止阻塞。
	defer func() {
		app.mu.Lock()
		app.cancelRemoteImageFetchLocked()
		app.mu.Unlock()
	}()

	_, _, err = db.UpdateAccountNetwork(acc.ID, netx.ModeDirect, nil, "", false, secrets)
	if err != nil {
		t.Fatal(err)
	}
	fetcher := render.NewRemoteImageFetcher(netx.NewDialer())
	fetcher.AllowTestLoopbackPorts = true
	fetcher.TestAllowedPublicHosts = map[string]bool{"127.0.0.1": true}
	app.imgFetcher = fetcher

	urls := make([]string, render.DefaultMaxRemoteImagesPerEmail+5)
	for i := range urls {
		urls[i] = fmt.Sprintf("%s/%d.png", srv.URL, i)
	}
	app.mu.Lock()
	m := app.state.CurrentFolder().Emails[0]
	app.state.BeginSelectEmail(m)
	app.state.BodyLoading = false
	app.state.BodyHTML = "<p>img</p>"
	app.state.BodyRemoteURLs = urls
	app.pendingToast = ""
	app.mu.Unlock()

	app.loadRemoteImagesForCurrent()
	deadline = time.Now().Add(4 * time.Second)
	finished := false
	for time.Now().Before(deadline) {
		app.mu.Lock()
		loading := app.remoteImgLoading
		app.mu.Unlock()
		if !loading {
			finished = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !finished {
		t.Fatal("timed out waiting for loadRemoteImagesForCurrent to complete")
	}

	app.mu.Lock()
	toast := app.pendingToast
	gotCount := len(app.state.BodyRemoteResources)
	app.mu.Unlock()

	if fetchHits.Load() == 0 {
		if strings.Contains(toast, "operation not permitted") {
			t.Skip("sandbox blocks local TCP connect; run outside sandbox for remote image cap test")
		}
		t.Fatalf("remote image fetch did not hit local server, toast=%q", toast)
	}
	if fetchHits.Load() != render.DefaultMaxRemoteImagesPerEmail {
		t.Fatalf("expected remote image fetch capped at %d, got %d", render.DefaultMaxRemoteImagesPerEmail, fetchHits.Load())
	}
	if gotCount != render.DefaultMaxRemoteImagesPerEmail {
		t.Fatalf("expected %d remote resources committed, got %d", render.DefaultMaxRemoteImagesPerEmail, gotCount)
	}
}
