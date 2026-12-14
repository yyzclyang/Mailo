package ui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo"
	"mailo/internal/mail"
	"mailo/internal/render"
	"mailo/internal/sample"
	"mailo/internal/store"
	msync "mailo/internal/sync"
	"mailo/internal/webview"
)

// attachSyncEngine binds the sync engine, OAuth manager, background scheduler, and remote image fetcher.
func (a *PrototypeApp) initSyncComponents() {
	if a.oauthMgr == nil {
		a.oauthMgr = mail.NewOAuthTokenManager(a.dialer, a.secrets, mail.MicrosoftOAuthConfig{})
	}
	if a.db != nil && a.syncEngine == nil {
		a.syncEngine = msync.NewEngine(a.db, a.secrets, a.dialer)
		a.syncEngine.OAuthTokenFunc = func(ctx context.Context, acc store.AccountRecord) (string, error) {
			pol, err := a.db.EffectivePolicy(acc, a.secrets)
			if err != nil {
				return "", err
			}
			return a.oauthMgr.AccessTokenForClient(ctx, acc.ID, pol, acc.OAuthClientID)
		}
		a.scheduler = msync.NewScheduler(a.syncEngine, a.db, a.handleBackgroundSyncEvent)
	}
	if a.imgFetcher == nil {
		a.imgFetcher = render.NewRemoteImageFetcher(a.dialer)
	}
}

func (a *PrototypeApp) accountContext(accountID string) context.Context {
	if a.syncEngine != nil {
		return a.syncEngine.AccountContext(accountID)
	}
	return context.Background()
}

func (a *PrototypeApp) startBackgroundScheduler() {
	if a.scheduler == nil || a.useSampleFallback {
		return
	}
	if err := a.scheduler.Reconcile(); err != nil {
		a.setToast("启动后台同步失败：" + err.Error())
	}
}

func (a *PrototypeApp) handleBackgroundSyncEvent(ev msync.SyncEvent) {
	if ev.Offline {
		msg := "同步延迟"
		if ev.Err != nil {
			msg = "同步延迟：" + ev.Err.Error()
		}
		a.setAccountConnError(ev.AccountID, msg)
		a.refreshTray()
		return
	}
	a.setAccountConnError(ev.AccountID, "")

	if ev.UIDValidityRebuilt && ev.DroppedPendingOps > 0 {
		a.setToast(fmt.Sprintf("文件夹标识变更，已重建索引（%d 条旧已读操作未回放）", ev.DroppedPendingOps))
	}

	// Preserve anti-jump behavior when the user is browsing history in the updated folder.
	a.mu.Lock()
	isCurrent := a.state.SelectedAccountID == ev.AccountID && a.state.SelectedFolder == ev.FolderName
	atTop := a.listScroll.Y <= 4
	a.mu.Unlock()

	if isCurrent && !atTop && (len(ev.NewUIDs) > 0 || len(ev.RemovedUIDs) > 0) {
		a.applyHistorySafeFolderUpdate(ev)
		return
	}
	a.loadCachedAccountView(ev.AccountID)
}

func (a *PrototypeApp) applyHistorySafeFolderUpdate(ev msync.SyncEvent) {
	if a.db == nil {
		return
	}
	newSet := make(map[uint32]bool, len(ev.NewUIDs))
	for _, u := range ev.NewUIDs {
		newSet[u] = true
	}
	remSet := make(map[uint32]bool, len(ev.RemovedUIDs))
	for _, u := range ev.RemovedUIDs {
		remSet[u] = true
	}

	msgs, err := a.db.ListMessages(ev.AccountID, ev.FolderName, 0)
	if err != nil {
		return
	}
	var incoming []*sample.Email
	for _, m := range msgs {
		if newSet[m.Identity.UID] {
			incoming = append(incoming, storeMessageToUI(m))
		}
	}

	a.mu.Lock()
	if len(ev.RemovedUIDs) > 0 {
		var keys []sample.MessageKey
		if f := a.state.CurrentFolder(); f != nil {
			for _, m := range a.state.PendingNew {
				if remSet[m.Key.UID] {
					keys = append(keys, m.Key)
				}
			}
			for _, m := range f.Emails {
				if remSet[m.Key.UID] {
					keys = append(keys, m.Key)
				}
			}
		}
		if len(keys) > 0 {
			a.state.RemoveEmailsByKey(ev.AccountID, ev.FolderName, keys)
		}
	}
	if len(incoming) > 0 {
		a.state.ReceiveNewEmails(ev.AccountID, ev.FolderName, incoming, false)
	}
	if f := a.state.CurrentFolder(); f != nil && ev.UnreadKnown {
		f.UnreadCount = ev.UnreadCount
		f.UnreadKnown = true
	}
	a.listDataGen++
	a.mu.Unlock()

	a.refreshTray()
	a.invalidate()
}

func (a *PrototypeApp) cancelRemoteImageFetchLocked() {
	if a.remoteImgCancel != nil {
		a.remoteImgCancel()
		a.remoteImgCancel = nil
	}
	a.remoteImgGen++
	a.remoteImgLoading = false
}

// loadCachedAccountView populates an account's sidebar folders and visible folder messages from SQLite.
// All SQLite queries execute BEFORE acquiring a.mu so UI rendering frames never block on disk I/O.
func (a *PrototypeApp) loadCachedAccountView(accountID string) {
	if a.db == nil || a.useSampleFallback {
		return
	}
	folders, err := a.db.ListFolders(accountID)
	if err != nil {
		return
	}

	type loadedFolder struct {
		rec  store.FolderRecord
		msgs []store.MessageRecord
	}
	loaded := make([]loadedFolder, 0, len(folders))
	for _, f := range folders {
		msgs, mErr := a.db.ListMessages(accountID, f.Name, 0)
		if mErr != nil {
			continue
		}
		loaded = append(loaded, loadedFolder{rec: f, msgs: msgs})
	}

	a.mu.Lock()
	var acc *sample.Account
	for _, item := range a.state.Accounts {
		if item.ID == accountID {
			acc = item
			break
		}
	}
	if acc == nil {
		a.mu.Unlock()
		return
	}

	prevEmails := make(map[string]*sample.Email)
	for _, oldFolder := range acc.Folders {
		for _, oldEmail := range oldFolder.Emails {
			if oldEmail.BodyCached {
				prevEmails[oldEmail.Key.String()] = oldEmail
			}
		}
	}

	uiFolders := make([]*sample.Folder, 0, len(loaded))
	for _, lf := range loaded {
		f := lf.rec
		uiEmails := make([]*sample.Email, 0, len(lf.msgs))
		for _, m := range lf.msgs {
			em := storeMessageToUI(m)
			// Preserve already-loaded in-memory body/HTML/inline resources across header refreshes
			// so switching Dark/Light theme never re-renders blank HTML.
			if em.BodyCached {
				if prev, ok := prevEmails[em.Key.String()]; ok {
					if em.PlainText == "" {
						em.PlainText = prev.PlainText
					}
					if em.HTML == "" {
						em.HTML = prev.HTML
					}
					if len(em.InlineResources) == 0 && len(prev.InlineResources) > 0 {
						em.InlineResources = prev.InlineResources
					}
				}
			}
			uiEmails = append(uiEmails, em)
		}
		uiFolders = append(uiFolders, &sample.Folder{
			Name:        f.Name,
			DisplayName: f.DisplayName,
			NoSelect:    f.NoSelect,
			UnreadCount: f.UnreadCount,
			UnreadKnown: f.UnreadKnown,
			HasMore:     f.HasMore,
			Emails:      uiEmails,
		})
	}
	if len(uiFolders) > 0 {
		acc.Folders = uiFolders
	}
	a.listDataGen++
	a.mu.Unlock()

	a.refreshTray()
	a.invalidate()
}

// syncAccountManual runs SyncFolders + SyncFolder on the currently selected (or INBOX) folder.
func (a *PrototypeApp) syncAccountManual(accountID, folderName string) {
	if a.db == nil || a.useSampleFallback || a.syncEngine == nil {
		return
	}
	recs, err := a.db.ListAccounts()
	if err != nil {
		return
	}
	var accRec *store.AccountRecord
	for i := range recs {
		if recs[i].ID == accountID {
			accRec = &recs[i]
			break
		}
	}
	if accRec == nil || !accRec.Enabled {
		return
	}
	if folderName == "" {
		folderName = "INBOX"
	}

	go func(rec store.AccountRecord, folder string) {
		ctx, cancel := context.WithTimeout(a.accountContext(rec.ID), 30*time.Second)
		defer cancel()

		if _, err := a.syncEngine.SyncFolders(ctx, rec); err != nil {
			a.setAccountConnError(rec.ID, err.Error())
			a.setToast("同步文件夹失败：" + err.Error())
			return
		}
		res, err := a.syncEngine.SyncFolder(ctx, rec, folder, msync.DefaultPageSize)
		if err != nil {
			a.setAccountConnError(rec.ID, err.Error())
			a.setToast("同步邮件失败：" + err.Error())
			return
		}
		a.setAccountConnError(rec.ID, "")
		a.loadCachedAccountView(rec.ID)
		if res.UIDValidityRebuilt && len(res.DroppedPendingOps) > 0 {
			a.setToast(fmt.Sprintf("文件夹标识变更，已重建索引（%d 条旧已读操作未回放）", len(res.DroppedPendingOps)))
		}
	}(*accRec, folderName)
}

func folderPaginationKey(accountID, folderName string) string {
	return accountID + "\x00" + folderName
}

// loadOlderPageCurrent fetches the next page of older emails in the current folder.
// Returns true if a new fetch was started; guarantees at most one in-flight request at a time
// and keeps the loading lock held until the updated folder list is loaded into memory.
func (a *PrototypeApp) loadOlderPageCurrent() bool {
	if a.db == nil || a.useSampleFallback || a.syncEngine == nil {
		return false
	}
	a.mu.Lock()
	acc := a.state.CurrentAccount()
	folder := a.state.CurrentFolder()
	if acc == nil || folder == nil || !acc.Enabled || !folder.HasMore {
		a.mu.Unlock()
		return false
	}
	accountID, folderName := acc.ID, folder.Name
	key := folderPaginationKey(accountID, folderName)
	if a.olderLoadingKey != "" {
		a.mu.Unlock()
		return false
	}
	a.olderLoadingKey = key
	if a.olderErrorKey == key {
		a.olderErrorKey = ""
		a.olderErrorMsg = ""
	}
	a.mu.Unlock()
	a.invalidate()

	go func(accID, fName, fKey string) {
		finishErr := func(msg string) {
			a.mu.Lock()
			if a.olderLoadingKey == fKey {
				a.olderLoadingKey = ""
			}
			a.olderErrorKey = fKey
			a.olderErrorMsg = msg
			a.mu.Unlock()
			a.setToast("加载历史邮件失败：" + msg)
		}

		recs, err := a.db.ListAccounts()
		if err != nil {
			finishErr(err.Error())
			return
		}
		var target *store.AccountRecord
		for i := range recs {
			if recs[i].ID == accID {
				target = &recs[i]
				break
			}
		}
		if target == nil {
			a.mu.Lock()
			if a.olderLoadingKey == fKey {
				a.olderLoadingKey = ""
			}
			a.mu.Unlock()
			a.invalidate()
			return
		}

		ctx, cancel := context.WithTimeout(a.accountContext(target.ID), 30*time.Second)
		defer cancel()
		_, hasMore, err := a.syncEngine.LoadOlderPage(ctx, *target, fName, msync.DefaultPageSize)
		if err != nil {
			finishErr(err.Error())
			return
		}

		// Reload cached emails BEFORE releasing olderLoadingKey, and latch current MaxY
		// so the immediately following frame (before layout expands MaxY) cannot re-trigger.
		a.loadCachedAccountView(target.ID)

		a.mu.Lock()
		if f := a.state.CurrentFolder(); f != nil && a.state.SelectedAccountID == target.ID && f.Name == fName {
			f.HasMore = hasMore
		}
		a.olderSettledMaxY = a.listScroll.MaxY
		a.olderWaitScrollGrow = true
		if a.olderLoadingKey == fKey {
			a.olderLoadingKey = ""
		}
		a.mu.Unlock()
		a.invalidate()
	}(accountID, folderName, key)

	return true
}

// loadRealBodyAsync loads an email body from SQLite cache or IMAP BODY.PEEK[] and updates the reader.
func (a *PrototypeApp) loadRealBodyAsync(m *sample.Email, gen uint64) {
	if a.db == nil || a.syncEngine == nil {
		return
	}
	recs, err := a.db.ListAccounts()
	if err != nil {
		return
	}
	var accRec *store.AccountRecord
	for i := range recs {
		if recs[i].ID == m.Key.AccountID {
			accRec = &recs[i]
			break
		}
	}
	if accRec == nil {
		return
	}

	id := store.MessageIdentity{
		AccountID:   m.Key.AccountID,
		FolderName:  m.Key.FolderName,
		UIDValidity: m.Key.UIDValidity,
		UID:         m.Key.UID,
	}

	go func(rec store.AccountRecord) {
		ctx, cancel := context.WithTimeout(a.accountContext(rec.ID), 30*time.Second)
		defer cancel()

		bodyRec, inlines, err := a.syncEngine.FetchBody(ctx, rec, id)
		a.mu.Lock()
		if !a.state.CanCommitBody(gen, m.Key) {
			a.mu.Unlock()
			return
		}
		if err != nil {
			a.state.BodyLoading = false
			a.state.BodyHTMLMode = false
			a.state.BodyPlainText = err.Error()
			a.mu.Unlock()
			a.invalidate()
			return
		}

		m.BodyCached = true
		m.PlainText = bodyRec.BodyPlain
		m.HTML = bodyRec.BodyHTML
		if bodyRec.Snippet != "" {
			m.Snippet = bodyRec.Snippet
		}
		m.InlineResources = make(map[string]webview.Resource, len(inlines))
		for _, r := range inlines {
			m.InlineResources[r.CID] = webview.Resource{ContentType: r.ContentType, Data: r.Data}
		}
		m.Attachments = make([]sample.Attachment, 0, len(bodyRec.Attachments))
		for _, att := range bodyRec.Attachments {
			m.Attachments = append(m.Attachments, sample.Attachment{
				ID:          att.ID,
				Filename:    att.Filename,
				ContentType: att.ContentType,
				Size:        att.Size,
			})
		}
		m.HasAttachments = len(m.Attachments) > 0

		useHTML := strings.TrimSpace(m.HTML) != ""
		a.state.BodyLoading = false
		a.state.BodyHTMLMode = useHTML
		if useHTML {
			a.state.BodyHTML = m.HTML
			a.state.BodyInlines = m.InlineResources
		} else {
			a.state.BodyPlainText = m.PlainText
		}
		rawHTML := m.HTML
		inlinesCopy := m.InlineResources
		dark := a.darkMode
		lightPaper := a.state.LightPaperBg
		active := a.windowActive
		enabled := rec.Enabled
		isUnread := m.Unread
		a.mu.Unlock()

		if useHTML {
			if res, shown := a.showHTMLIfCurrent(gen, m.Key, webview.RenderInput{
				RawHTML:         rawHTML,
				InlineResources: inlinesCopy,
				DarkMode:        dark,
				LightBackground: lightPaper,
			}); shown {
				a.mu.Lock()
				if a.state.CanCommitBody(gen, m.Key) {
					a.state.BodyBlockedRemote = res.BlockedRemoteCount
					a.state.BodyRemoteURLs = res.RemoteImageURLs
				}
				a.mu.Unlock()
			}
		}

		if enabled && active && isUnread {
			a.startDwellMarkRead(rec, m, gen)
		}
		a.invalidate()
	}(*accRec)
}

func (a *PrototypeApp) startDwellMarkRead(rec store.AccountRecord, m *sample.Email, gen uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.state.CanCommitBody(gen, m.Key) {
		return
	}
	dwellGen := a.dwellGen
	a.dwellTimer = time.AfterFunc(500*time.Millisecond, func() {
		a.mu.Lock()
		ok := a.dwellGen == dwellGen && a.windowActive && a.state.CanCommitBody(gen, m.Key)
		if !ok {
			a.mu.Unlock()
			return
		}
		marked := a.state.MarkReadIfEnabled(m)
		a.mu.Unlock()
		if !marked {
			return
		}
		a.refreshTray()
		a.invalidate()

		if a.syncEngine != nil && !a.useSampleFallback {
			go func() {
				ctx, cancel := context.WithTimeout(a.accountContext(rec.ID), 15*time.Second)
				defer cancel()
				if err := a.syncEngine.SetSeen(ctx, rec, store.MessageIdentity{
					AccountID:   m.Key.AccountID,
					FolderName:  m.Key.FolderName,
					UIDValidity: m.Key.UIDValidity,
					UID:         m.Key.UID,
				}, true); err != nil && ctx.Err() == nil {
					a.setToast("已读状态将在联网后重试同步：" + err.Error())
				}
				a.loadCachedAccountView(rec.ID)
			}()
		}
	})
}

// loadRemoteImagesForCurrent fetches authorized remote images for the currently displayed email
// strictly following the account's network policy.
func (a *PrototypeApp) loadRemoteImagesForCurrent() {
	if a.db == nil || a.imgFetcher == nil {
		a.setToast("样例模式下不发起外部图片请求")
		return
	}

	a.mu.Lock()
	a.cancelRemoteImageFetchLocked()
	acc := a.state.CurrentAccount()
	m := a.state.SelectedEmail()
	urls := append([]string(nil), a.state.BodyRemoteURLs...)
	bodyGen := a.state.BodyLoadGen
	if acc == nil || !acc.Enabled || m == nil || len(urls) == 0 {
		a.mu.Unlock()
		return
	}
	rawHTML := a.state.BodyHTML
	inlines := a.state.BodyInlines
	if rawHTML == "" && m != nil {
		rawHTML = m.HTML
	}
	if len(inlines) == 0 && m != nil {
		inlines = m.InlineResources
	}
	ctx, cancel := context.WithTimeout(a.accountContext(acc.ID), 25*time.Second)
	a.remoteImgCancel = cancel
	a.remoteImgLoading = true
	imgGen := a.remoteImgGen
	a.mu.Unlock()

	resetLoading := func() {
		a.mu.Lock()
		if a.remoteImgGen == imgGen {
			a.remoteImgLoading = false
			a.remoteImgCancel = nil
		}
		a.mu.Unlock()
		a.invalidate()
	}

	recs, err := a.db.ListAccounts()
	if err != nil {
		cancel()
		resetLoading()
		return
	}
	var accRec *store.AccountRecord
	for i := range recs {
		if recs[i].ID == acc.ID {
			accRec = &recs[i]
			break
		}
	}
	if accRec == nil {
		cancel()
		resetLoading()
		return
	}
	policy, err := a.db.EffectivePolicy(*accRec, a.secrets)
	if err != nil {
		cancel()
		resetLoading()
		a.setToast("读取网络策略失败：" + err.Error())
		return
	}

	go func(pol store.AccountRecord, targetKey sample.MessageKey) {
		defer cancel()
		defer resetLoading()

		fetched := make(map[string]webview.Resource, len(urls))
		var firstErr error
		for _, u := range urls {
			if ctx.Err() != nil {
				return
			}
			img, err := a.imgFetcher.Fetch(ctx, policy, u)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			fetched[u] = webview.Resource{
				ContentType: img.ContentType,
				Data:        img.Data,
			}
		}

		a.mu.Lock()
		if a.remoteImgGen != imgGen || !a.state.CanCommitBody(bodyGen, targetKey) {
			a.mu.Unlock()
			return
		}
		if len(fetched) > 0 {
			a.state.BodyRemoteResources = fetched
		}
		darkNow := a.darkMode
		lightPaperNow := a.state.LightPaperBg
		a.mu.Unlock()

		if len(fetched) > 0 {
			if res, shown := a.showHTMLIfCurrent(bodyGen, targetKey, webview.RenderInput{
				RawHTML:         rawHTML,
				InlineResources: inlines,
				RemoteResources: fetched,
				DarkMode:        darkNow,
				LightBackground: lightPaperNow,
			}); shown {
				a.mu.Lock()
				if a.state.CanCommitBody(bodyGen, targetKey) {
					a.state.BodyBlockedRemote = res.BlockedRemoteCount
				}
				a.mu.Unlock()
			}
		}
		if firstErr != nil {
			a.setToast("部分或全部远程图片未加载：" + firstErr.Error())
		}
	}(*accRec, m.Key)
}

func (a *PrototypeApp) saveRealAttachment(m *sample.Email, att sample.Attachment) {
	if a.useSampleFallback || a.syncEngine == nil || a.db == nil {
		a.saveAttachment(att)
		return
	}
	recs, err := a.db.ListAccounts()
	if err != nil {
		return
	}
	var accRec *store.AccountRecord
	for i := range recs {
		if recs[i].ID == m.Key.AccountID {
			accRec = &recs[i]
			break
		}
	}
	if accRec == nil || !accRec.Enabled {
		a.setToast("账户已暂停，无法下载附件")
		return
	}

	safeName := render.SanitizeFilename(att.Filename)
	home, _ := os.UserHomeDir()
	defaultPath := safeName
	if home != "" {
		defaultPath = filepath.Join(home, "Downloads", safeName)
	}
	go func(rec store.AccountRecord) {
		dst, err := mygo.Dialog.Save(mygo.SaveDialogOptions{
			Parent:      a.win,
			Title:       "保存附件",
			DefaultPath: defaultPath,
			ButtonLabel: "保存",
		})
		if err != nil || dst == "" {
			return
		}
		ctx, cancel := context.WithTimeout(a.accountContext(rec.ID), 60*time.Second)
		defer cancel()
		_, data, err := a.syncEngine.FetchAttachment(ctx, rec, store.MessageIdentity{
			AccountID:   m.Key.AccountID,
			FolderName:  m.Key.FolderName,
			UIDValidity: m.Key.UIDValidity,
			UID:         m.Key.UID,
		}, att.ID)
		if err != nil {
			a.setToast("下载附件失败：" + err.Error())
			return
		}
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			a.setToast("写入附件失败：" + err.Error())
			return
		}
		a.setToast("已保存附件：" + filepath.Base(dst))
	}(*accRec)
}

func (a *PrototypeApp) setAccountConnError(accountID, msg string) {
	a.mu.Lock()
	for _, acc := range a.state.Accounts {
		if acc.ID == accountID {
			acc.ConnError = msg
			break
		}
	}
	a.mu.Unlock()
	a.invalidate()
}

func storeMessageToUI(m store.MessageRecord) *sample.Email {
	atts := make([]sample.Attachment, 0, len(m.Attachments))
	for _, a := range m.Attachments {
		atts = append(atts, sample.Attachment{
			ID:          a.ID,
			Filename:    a.Filename,
			ContentType: a.ContentType,
			Size:        a.Size,
		})
	}
	return &sample.Email{
		Key: sample.MessageKey{
			AccountID:   m.Identity.AccountID,
			FolderName:  m.Identity.FolderName,
			UIDValidity: m.Identity.UIDValidity,
			UID:         m.Identity.UID,
		},
		FromName:       m.FromName,
		FromAddr:       m.FromAddr,
		To:             m.ToAddr,
		Subject:        m.Subject,
		Snippet:        m.Snippet,
		ReceivedAt:     m.ReceivedAt,
		Unread:         m.Unread,
		HasAttachments: m.HasAttachments,
		Attachments:    atts,
		BodyCached:     m.BodyCached,
		PlainText:      m.BodyPlain,
		HTML:           m.BodyHTML,
	}
}
