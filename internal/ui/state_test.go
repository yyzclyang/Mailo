package ui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	mygoui "github.com/egoist/mygo/ui"
	"mailo/internal/mail"
	"mailo/internal/netx"
	"mailo/internal/platform/macos"
	"mailo/internal/sample"
	"mailo/internal/store"
	msync "mailo/internal/sync"
)

func TestPendingNewEmailsAddFiveRemoveTwoAndFlush(t *testing.T) {
	st := NewPrototypeState(store.DefaultLayoutPrefs())
	inbox := st.CurrentFolder()
	initialCount := len(inbox.Emails)
	initialUnread := inbox.UnreadCount

	// Simulate browsing history (atTop == false): receive 5 new emails.
	added := st.SimulateIncomingFive(false)
	if len(added) != 5 {
		t.Fatalf("expected 5 added emails, got %d", len(added))
	}
	if len(st.PendingNew) != 5 {
		t.Fatalf("expected 5 pending emails, got %d", len(st.PendingNew))
	}
	// Visible list must NOT shift while browsing history.
	if len(inbox.Emails) != initialCount {
		t.Fatalf("visible list changed while browsing history: got %d, want %d", len(inbox.Emails), initialCount)
	}
	// Sidebar/menu bar unread count must update immediately.
	if inbox.UnreadCount != initialUnread+5 {
		t.Fatalf("unread count did not update immediately: got %d, want %d", inbox.UnreadCount, initialUnread+5)
	}

	// Remove 2 of the 5 pending emails -> banner must drop to 3, unread count drops by 2.
	removed := st.SimulateRemoveTwoPending()
	if removed != 2 {
		t.Fatalf("expected 2 removed, got %d", removed)
	}
	if len(st.PendingNew) != 3 {
		t.Fatalf("expected 3 pending emails after removing 2, got %d", len(st.PendingNew))
	}
	if inbox.UnreadCount != initialUnread+3 {
		t.Fatalf("unread count mismatch after removal: got %d, want %d", inbox.UnreadCount, initialUnread+3)
	}

	// Click banner / scroll to top -> inserts 3 emails and clears pending banner.
	flushed := st.FlushPendingNew()
	if flushed != 3 || len(st.PendingNew) != 0 {
		t.Fatalf("flush failed: flushed=%d pending=%d", flushed, len(st.PendingNew))
	}
	if len(inbox.Emails) != initialCount+3 {
		t.Fatalf("expected %d emails after flush, got %d", initialCount+3, len(inbox.Emails))
	}
}

func TestStaleAsyncBodyRejectedAfterRapidAccountSwitch(t *testing.T) {
	st := NewPrototypeState(store.DefaultLayoutPrefs())
	firstEmail := st.VisibleEmails()[3] // simulated 900ms delayed email
	gen1 := st.BeginSelectEmail(firstEmail)

	if !st.CanCommitBody(gen1, firstEmail.Key) {
		t.Fatalf("expected gen1 to be valid before switch")
	}

	// User rapidly switches to account 2 (⌘2).
	if !st.SelectAccountByIndex(1) {
		t.Fatalf("expected switch to second account")
	}
	if st.SelectedEmailKey != "" {
		t.Fatalf("expected selection cleared after account switch")
	}
	// Late body from account 1 must be rejected.
	if st.CanCommitBody(gen1, firstEmail.Key) {
		t.Fatalf("stale body from previous account should be rejected")
	}
}

func TestPauseDisablesReadToggleAndExcludesFromMenuBar(t *testing.T) {
	st := NewPrototypeState(store.DefaultLayoutPrefs())
	acc0 := st.Accounts[0]
	acc1 := st.Accounts[1]

	// Pause account 0, mute menu bar notification for account 1.
	acc0.Enabled = false
	acc1.NotifyBadge = false

	if total := st.MenuBarUnreadTotal(); total != 0 {
		t.Fatalf("expected menu bar total 0 when one paused and one muted, got %d", total)
	}

	// Selecting an email in paused account 0 and attempting ⌘⇧U must be ignored.
	m := st.VisibleEmails()[0]
	wasUnread := m.Unread
	st.BeginSelectEmail(m)
	if st.ToggleSelectedRead() {
		t.Fatalf("ToggleSelectedRead should be disabled on paused account")
	}
	if m.Unread != wasUnread {
		t.Fatalf("unread state should not change while paused")
	}

	// Account 1 (enabled, muted) can still receive new emails.
	st.SelectAccount(acc1.ID)
	before := acc1.Inbox().UnreadCount
	st.SimulateIncomingFive(true)
	if acc1.Inbox().UnreadCount != before+5 {
		t.Fatalf("muted enabled account should continue receiving emails")
	}
	if st.MenuBarUnreadTotal() != 0 {
		t.Fatalf("muted account should stay excluded from menu bar total")
	}
}

func TestReorderAccounts(t *testing.T) {
	st := NewPrototypeState(store.DefaultLayoutPrefs())
	id0, id1 := st.Accounts[0].ID, st.Accounts[1].ID
	if !st.ReorderAccount(0, 2) {
		t.Fatalf("expected ReorderAccount(0, 2) to succeed")
	}
	if st.Accounts[0].ID != id1 || st.Accounts[1].ID != id0 {
		t.Fatalf("unexpected account order: %s, %s", st.Accounts[0].ID, st.Accounts[1].ID)
	}
}

func TestPrototypeViewRendersCleanly(t *testing.T) {
	ps := store.NewPrefsStore(t.TempDir())
	app := NewPrototypeApp(ps)

	// Render default 3-pane desktop layout (1280x800).
	img := mygoui.Render(app.view, 1280, 800, 1)
	if img == nil || img.Bounds().Dx() != 1280 || img.Bounds().Dy() != 800 {
		t.Fatalf("unexpected rendered image bounds: %v", img)
	}

	// Render with an email selected (plain text) and pending banner active.
	app.state.SimulateIncomingFive(false)
	app.selectEmail(app.state.VisibleEmails()[2])
	img2 := mygoui.Render(app.view, 1280, 800, 1)
	if img2 == nil {
		t.Fatalf("expected non-nil render with selected email and pending banner")
	}

	// Render with sidebar collapsed + native Settings window (all 4 tabs).
	app.state.Prefs.SidebarCollapsed = true
	if img := mygoui.Render(app.view, 900, 680, 1); img == nil {
		t.Fatalf("expected non-nil render with collapsed sidebar")
	}
	for _, tab := range []string{"accounts", "appearance", "network", "cache"} {
		app.settings.Tab = tab
		if img := mygoui.Render(app.settingsWindowView, 760, 520, 1); img == nil {
			t.Fatalf("expected non-nil render for native settings window tab %q", tab)
		}
	}

	// Verify Light / Dark / System mode persistence and cycling.
	app.SetThemeMode(store.ThemeDark)
	if loaded, err := ps.Load(); err != nil || loaded.ThemeMode != store.ThemeDark {
		t.Fatalf("expected persisted dark theme mode, got %+v err=%v", loaded, err)
	}
	if next := nextThemeMode(store.ThemeSystem); next != store.ThemeLight {
		t.Fatalf("expected system->light, got %q", next)
	}
	if next := nextThemeMode(store.ThemeLight); next != store.ThemeDark {
		t.Fatalf("expected light->dark, got %q", next)
	}
	if next := nextThemeMode(store.ThemeDark); next != store.ThemeSystem {
		t.Fatalf("expected dark->system, got %q", next)
	}
	app.SetThemeMode(store.ThemeSystem)

	// Render Dark theme with UnreadOnly filter active and pagination status states.
	app.state.SettingsOpen = false
	app.state.Prefs.SidebarCollapsed = false
	app.state.UnreadOnly = true
	imgDark := mygoui.Render(func(c *mygoui.Context) {
		c.SetTheme(mygoui.DarkTheme())
		app.view(c)
	}, 1280, 800, 1)
	if imgDark == nil {
		t.Fatalf("expected non-nil dark theme render")
	}

	// Verify pagination loading spinner and error retry footer render cleanly.
	app.state.UnreadOnly = false
	fKey := folderPaginationKey(app.state.SelectedAccountID, app.state.SelectedFolder)
	app.olderLoadingKey = fKey
	if app.loadOlderPageCurrent() {
		t.Fatalf("expected loadOlderPageCurrent to reject concurrent call while already loading")
	}
	if img := mygoui.Render(app.view, 1280, 800, 1); img == nil {
		t.Fatalf("expected non-nil render with older-page loading indicator")
	}
	app.olderLoadingKey = ""

	// Verify post-load scroll-grow latch stays armed while MaxY has not yet grown.
	settledMaxY := app.listScroll.MaxY
	app.olderSettledMaxY = settledMaxY
	app.olderWaitScrollGrow = true
	app.listScroll.Y = settledMaxY
	if img := mygoui.Render(app.view, 1280, 800, 1); img == nil {
		t.Fatalf("expected non-nil render while waiting for scroll growth")
	}
	if !app.olderWaitScrollGrow {
		t.Fatalf("expected olderWaitScrollGrow latch to remain set until MaxY grows (settled=%v cur=%v)", settledMaxY, app.listScroll.MaxY)
	}
	app.olderWaitScrollGrow = false

	app.olderErrorKey = fKey
	app.olderErrorMsg = "网络超时"
	if img := mygoui.Render(app.view, 1280, 800, 1); img == nil {
		t.Fatalf("expected non-nil render with older-page error retry bar")
	}
	app.olderErrorKey = ""
	app.olderErrorMsg = ""
}

func TestUnreadOnlyFilterAndResetOnSwitch(t *testing.T) {
	st := NewPrototypeState(store.DefaultLayoutPrefs())
	all := st.VisibleEmails()
	if len(all) == 0 {
		t.Fatalf("expected non-empty prototype emails")
	}

	st.UnreadOnly = true
	unread := st.VisibleEmails()
	if len(unread) == 0 || len(unread) >= len(all) {
		t.Fatalf("expected unread filter to narrow list: unread=%d all=%d", len(unread), len(all))
	}
	for _, m := range unread {
		if !m.Unread {
			t.Fatalf("expected only unread emails, got read email %q", m.Subject)
		}
	}

	// Switching account resets per-folder UnreadOnly filter.
	if !st.SelectAccountByIndex(1) {
		t.Fatalf("expected account switch to succeed")
	}
	if st.UnreadOnly {
		t.Fatalf("expected UnreadOnly to reset after switching account")
	}
}

func TestSenderAvatarAndTimeFormatting(t *testing.T) {
	init1, col1 := SenderAvatar("张三", "zhangsan@example.com")
	init2, col2 := SenderAvatar("张三", "zhangsan@example.com")
	if init1 != "张" || init1 != init2 || col1 != col2 {
		t.Fatalf("expected deterministic Chinese avatar, got (%q,%v) vs (%q,%v)", init1, col1, init2, col2)
	}

	latin, _ := SenderAvatar("alice", "alice@example.com")
	if latin != "A" {
		t.Fatalf("expected uppercase Latin initial 'A', got %q", latin)
	}

	fallback, _ := SenderAvatar("", "bob@example.com")
	if fallback != "B" {
		t.Fatalf("expected address fallback initial 'B', got %q", fallback)
	}

	tm := time.Date(2026, 12, 14, 16, 34, 0, 0, time.FixedZone("CST", 8*3600))
	if got := formatFullChineseTime(tm); got != "2026年12月14日 周一 16:34" {
		t.Fatalf("unexpected formatted Chinese time: %q", got)
	}
	if got := formatSize(1024 * 1024 * 1024); got != "1.0 GB" {
		t.Fatalf("unexpected formatted GB size: %q", got)
	}
}

func TestProductionEmptyStateAndFourProviderFormsRender(t *testing.T) {
	dir := t.TempDir()
	db, err := store.OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	app := NewApp(store.NewPrefsStore(dir), db, nil, nil)
	if len(app.state.Accounts) != 0 {
		t.Fatalf("expected clean empty state on blank production DB, got %d accounts", len(app.state.Accounts))
	}
	if img := mygoui.Render(app.view, 1280, 800, 1); img == nil {
		t.Fatalf("expected empty-state render to succeed")
	}

	// Standalone Add Account sheet separated from Settings:
	app.openAddAccount()
	if app.state.SettingsOpen || !app.settings.AddOpen || app.settings.AddStep != "email" {
		t.Fatalf("expected Add Account sheet open at email step independently of Settings")
	}
	// Step 1: empty email -> renders cleanly without credential inputs.
	app.settings.AddEmail = ""
	if img := mygoui.Render(app.view, 1000, 720, 1); img == nil {
		t.Fatalf("expected empty add-account sheet render to succeed")
	}
	// Help card toggled on Step 1.
	app.settings.AddHelpOpen = true
	if img := mygoui.Render(app.view, 1000, 720, 1); img == nil {
		t.Fatalf("expected add-account help card render to succeed")
	}

	// In-place provider picker expanded ("从列表中选取。" -> "或 / 选择提供商").
	app.settings.AddHelpOpen = false
	app.settings.AddShowProviders = true
	if img := mygoui.Render(app.view, 1000, 720, 1); img == nil {
		t.Fatalf("expected expanded provider picker render to succeed")
	}

	// Step 2: credentials view for all four supported providers.
	app.settings.AddStep = "credentials"
	for _, tc := range []struct {
		email string
		prov  string
		mode  string
	}{
		{"demo@qq.com", "qq", "direct"},
		{"demo@163.com", "163", "direct"},
		{"demo@gmail.com", "gmail", "global"},
		{"demo@outlook.com", "outlook", "global"},
	} {
		app.settings.AddEmail = tc.email
		app.settings.AddProvider = tc.prov
		app.settings.AddMode = tc.mode
		if img := mygoui.Render(app.view, 1000, 720, 1); img == nil {
			t.Fatalf("expected credentials step render for %q to succeed", tc.prov)
		}
	}

	// Verify dynamic Chinese menu bar & per-account Cmd+N items.
	appEmpty := NewApp(store.NewPrefsStore(dir), db, nil, nil)
	emptyMenu := appEmpty.buildAppMenuItems()
	if emptyMenu[2].Label != "编辑" || emptyMenu[4].Label != "窗口" {
		t.Fatalf("expected Chinese 编辑 and 窗口 menu labels, got %q and %q", emptyMenu[2].Label, emptyMenu[4].Label)
	}
	if len(emptyMenu[3].Submenu) != 3 {
		t.Fatalf("expected 3 mail menu items when no accounts exist, got %d", len(emptyMenu[3].Submenu))
	}

	protoApp := NewPrototypeApp(store.NewPrefsStore(t.TempDir()))
	protoMenu := protoApp.buildAppMenuItems()
	mailItems := protoMenu[3].Submenu
	if len(mailItems) != 6 { // 3 base items + separator + 2 prototype accounts
		t.Fatalf("expected 6 mail menu items for 2 accounts, got %d", len(mailItems))
	}
	if mailItems[4].Label != "切换到 a@gmail.com" || mailItems[4].Accelerator != "CmdOrCtrl+1" {
		t.Fatalf("unexpected first account menu item: %q (%q)", mailItems[4].Label, mailItems[4].Accelerator)
	}
	if mailItems[5].Label != "切换到 c@qq.com" || mailItems[5].Accelerator != "CmdOrCtrl+2" {
		t.Fatalf("unexpected second account menu item: %q (%q)", mailItems[5].Label, mailItems[5].Accelerator)
	}
}

func TestServerUnreadTotalPreservedAcrossLocalReadAndRefresh(t *testing.T) {
	st := NewPrototypeState(store.DefaultLayoutPrefs())
	inbox := st.CurrentFolder()
	if inbox == nil || len(inbox.Emails) < 2 {
		t.Fatalf("expected non-empty prototype inbox")
	}

	// Simulate authoritative server total (120 unread) when only a partial page is loaded locally.
	inbox.UnreadKnown = true
	inbox.UnreadCount = 120
	var firstUnread *sample.Email
	for _, m := range inbox.Emails {
		if m.Unread {
			firstUnread = m
			break
		}
	}
	if firstUnread == nil {
		t.Fatalf("expected an unread email in sample inbox")
	}

	if !st.MarkReadIfEnabled(firstUnread) {
		t.Fatalf("expected MarkReadIfEnabled to succeed")
	}
	if inbox.UnreadCount != 119 {
		t.Fatalf("expected authoritative server unread 120 -> 119 (not local page count), got %d", inbox.UnreadCount)
	}

	st.BeginSelectEmail(firstUnread)
	if !st.ToggleSelectedRead() {
		t.Fatalf("expected ToggleSelectedRead to succeed")
	}
	if inbox.UnreadCount != 120 {
		t.Fatalf("expected unread 119 -> 120 after toggling back unread, got %d", inbox.UnreadCount)
	}

	// Incoming 5 unread emails while browsing history bumps 120 -> 125; removing 2 drops 125 -> 123;
	// flushing pending banner into visible list keeps 123 unchanged.
	st.SimulateIncomingFive(false)
	if inbox.UnreadCount != 125 {
		t.Fatalf("expected unread 125 after 5 incoming, got %d", inbox.UnreadCount)
	}
	st.SimulateRemoveTwoPending()
	if inbox.UnreadCount != 123 {
		t.Fatalf("expected unread 123 after removing 2 pending, got %d", inbox.UnreadCount)
	}
	st.FlushPendingNew()
	if inbox.UnreadCount != 123 {
		t.Fatalf("expected unread 123 preserved after FlushPendingNew, got %d", inbox.UnreadCount)
	}
}

func TestAddAccountModalCancelsDwellAndClearMemoryCache(t *testing.T) {
	prefs := store.NewPrefsStore(t.TempDir())
	app := NewPrototypeApp(prefs)
	app.dwellDuration = 20 * time.Millisecond

	app.mu.Lock()
	inbox := app.state.CurrentFolder()
	var unread *sample.Email
	for _, m := range inbox.Emails {
		if m.Unread {
			unread = m
			break
		}
	}
	if unread == nil {
		app.mu.Unlock()
		t.Fatalf("expected unread sample email")
	}
	gen := app.state.BeginSelectEmail(unread)
	app.startDwellMarkReadLocked(nil, unread, gen)
	app.mu.Unlock()

	// 打开添加账户弹窗遮挡正文后，必须立即取消自动标已读计时。
	app.openAddAccount()
	time.Sleep(50 * time.Millisecond)

	app.mu.Lock()
	stillUnread := unread.Unread
	app.mu.Unlock()
	if !stillUnread {
		t.Fatalf("expected email to remain unread while add-account modal covers the reader")
	}

	// 验证清理缓存后，已暂停账户内存中残留的 BodyCached/HTML/PlainText 被清零。
	app.mu.Lock()
	acc := app.state.CurrentAccount()
	acc.Enabled = false
	unread.BodyCached = true
	unread.PlainText = "cached offline body"
	unread.HTML = "<p>cached</p>"
	app.mu.Unlock()

	app.clearCachedBodiesInMemory(acc.ID)

	app.mu.Lock()
	if unread.BodyCached || unread.PlainText != "" || unread.HTML != "" {
		app.mu.Unlock()
		t.Fatalf("expected in-memory body cache cleared for paused account")
	}
	app.mu.Unlock()
}

func TestReceiveNewEmailsDeduplicatesPendingNewAndSelectedEmailFallback(t *testing.T) {
	st := NewPrototypeState(store.DefaultLayoutPrefs())
	acc := st.CurrentAccount()
	inbox := st.CurrentFolder()
	inbox.UnreadKnown = true
	inbox.UnreadCount = 10

	msg := &sample.Email{
		Key:     sample.MessageKey{AccountID: acc.ID, FolderName: inbox.Name, UIDValidity: 1, UID: 9999},
		Subject: "去重测试",
		Unread:  true,
	}
	st.ReceiveNewEmails(acc.ID, inbox.Name, []*sample.Email{msg}, false)
	st.ReceiveNewEmails(acc.ID, inbox.Name, []*sample.Email{msg}, false)

	if len(st.PendingNew) != 1 || inbox.UnreadCount != 11 {
		t.Fatalf("expected deduplicated PendingNew=1 and UnreadCount=11, got pending=%d unread=%d", len(st.PendingNew), inbox.UnreadCount)
	}
	st.SelectedEmailKey = msg.Key.String()
	if got := st.SelectedEmail(); got == nil || got.Key != msg.Key {
		t.Fatalf("expected SelectedEmail to resolve buffered PendingNew email, got %+v", got)
	}
}

func TestManualMarkUnreadDoesNotAutoMarkReadOnRefocus(t *testing.T) {
	prefs := store.NewPrefsStore(t.TempDir())
	app := NewPrototypeApp(prefs)
	app.dwellDuration = 20 * time.Millisecond

	app.mu.Lock()
	inbox := app.state.CurrentFolder()
	msg := inbox.Emails[0]
	msg.Unread = false
	gen := app.state.BeginSelectEmail(msg)
	app.state.BodyLoading = false
	app.state.BodyReadyGen = gen
	app.mu.Unlock()

	// 用户手动标为未读后，即使窗口失焦再聚焦，也不得自动标回已读。
	app.triggerToggleRead()
	app.mu.Lock()
	app.windowActive = false
	app.cancelDwellLocked()
	app.windowActive = true
	app.maybeRestartDwellOnFocusLocked()
	app.mu.Unlock()

	time.Sleep(50 * time.Millisecond)
	app.mu.Lock()
	stillUnread := msg.Unread
	app.mu.Unlock()
	if !stillUnread {
		t.Fatalf("manually marked unread email must not be auto-marked read on window refocus")
	}
}

func TestStateGroupRenameDeleteAndVisibleEmailsIsolation(t *testing.T) {
	st := NewPrototypeState(store.DefaultLayoutPrefs())
	if len(st.Accounts) < 2 {
		t.Fatalf("expected at least 2 sample accounts, got %d", len(st.Accounts))
	}
	a2 := &sample.Account{ID: "extra-ungrouped", Provider: "qq", Email: "extra@qq.com", Enabled: true}
	st.Accounts = append(st.Accounts, a2)
	a0, a1 := st.Accounts[0], st.Accounts[1]
	g1, err := st.CreateGroup("g1", "工作")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateGroup("g2", "个人"); err != nil {
		t.Fatal(err)
	}
	st.SetGroupCollapsed("g1", store.GroupCollapseSidebar, true)
	a0.GroupID = "g1"
	a1.GroupID = "g1"
	a2.GroupID = ""
	st.CanonicalizeAccounts()

	// RenameGroup：名称未变、重名、不存在、正常重命名均符合预期，且保留折叠状态
	if changed, err := st.RenameGroup("g1", " 工作 "); err != nil || changed {
		t.Fatalf("same-name RenameGroup got changed=%v err=%v", changed, err)
	}
	if _, err := st.RenameGroup("g1", "个人"); !errors.Is(err, store.ErrDuplicateGroupName) {
		t.Fatalf("expected ErrDuplicateGroupName, got %v", err)
	}
	if _, err := st.RenameGroup("missing", "新组"); !errors.Is(err, store.ErrGroupNotFound) {
		t.Fatalf("expected ErrGroupNotFound, got %v", err)
	}
	if changed, err := st.RenameGroup("g1", "研发团队"); err != nil || !changed || g1.Name != "研发团队" || !g1.SidebarCollapsed {
		t.Fatalf("RenameGroup failed: changed=%v err=%v group=%+v", changed, err, g1)
	}

	// DeleteGroup：保留所有邮箱，原 g1 内邮箱 (a0, a1) 按原顺序追加到已有未分组邮箱 (a2) 末尾
	if !st.DeleteGroup("g1") {
		t.Fatal("DeleteGroup(g1) returned false")
	}
	if st.DeleteGroup("g1") {
		t.Fatal("deleting missing group should return false")
	}
	if a0.GroupID != "" || a1.GroupID != "" {
		t.Fatalf("deleted group accounts must become ungrouped: a0=%q a1=%q", a0.GroupID, a1.GroupID)
	}
	var ids []string
	for _, a := range st.Accounts {
		ids = append(ids, a.ID)
	}
	idxA2, idxA0, idxA1 := -1, -1, -1
	for i, id := range ids {
		switch id {
		case a2.ID:
			idxA2 = i
		case a0.ID:
			idxA0 = i
		case a1.ID:
			idxA1 = i
		}
	}
	if !(idxA2 >= 0 && idxA2 < idxA0 && idxA0 < idxA1) {
		t.Fatalf("expected deleted group accounts appended after existing ungrouped in order: ids=%v", ids)
	}

	// VisibleEmails 返回副本不污染原切片，并支持本地关键词匹配
	st.SelectAccount(a0.ID)
	folder := st.CurrentFolder()
	origFirst := folder.Emails[0]
	vis := st.VisibleEmails()
	vis[0] = nil
	if folder.Emails[0] != origFirst {
		t.Fatal("mutating VisibleEmails slice mutated underlying folder.Emails")
	}
	st.SearchQuery = origFirst.Subject
	matched := st.VisibleEmails()
	if len(matched) == 0 || matched[0].Key != origFirst.Key {
		t.Fatalf("VisibleEmails keyword match failed for %q: got %d", origFirst.Subject, len(matched))
	}
	st.SearchQuery = ""

	// RemoveEmailsByKey 分配新切片，避免原地污染旧切片快照
	snapshot := folder.Emails
	firstKey := origFirst.Key
	st.RemoveEmailsByKey(a0.ID, folder.Name, []sample.MessageKey{firstKey})
	if snapshot[0] != origFirst {
		t.Fatal("RemoveEmailsByKey mutated previous slice backing array")
	}
}

func TestRefocusRestartsDwellWhenUnreadBodyReady(t *testing.T) {
	prefs := store.NewPrefsStore(t.TempDir())
	app := NewPrototypeApp(prefs)
	app.dwellDuration = 20 * time.Millisecond

	app.mu.Lock()
	inbox := app.state.CurrentFolder()
	msg := inbox.Emails[0]
	msg.Unread = true
	gen := app.state.BeginSelectEmail(msg)
	app.state.BodyLoading = false
	app.state.BodyHTMLMode = false
	app.state.BodyReadyGen = gen
	app.windowActive = false
	app.cancelDwellLocked()
	// 重新聚焦窗口时应自动重启半秒计时并标记已读
	app.windowActive = true
	app.maybeRestartDwellOnFocusLocked()
	app.mu.Unlock()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		app.mu.Lock()
		done := !msg.Unread
		app.mu.Unlock()
		if done {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("expected unread email with ready body to auto-mark read after window refocus")
}

func TestSeenSaveQueueGlobalProxyRestartDeleteAccountAndSavePrefs(t *testing.T) {
	dir := t.TempDir()
	db, err := store.OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	secrets := macos.NewMemorySecretStore()

	// 配置两个账户：acc1 走全局代理且启用，acc2 走直连且启用
	if _, _, err := db.SaveProxy(store.ProxyRecord{
		ID: store.GlobalProxyID, Scope: "global", Name: "全局", URL: "http://127.0.0.1:1",
	}, "", false, secrets); err != nil {
		t.Fatal(err)
	}
	acc1, _, err := db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "g1@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeGlobal,
	}, "pw1", secrets)
	if err != nil {
		t.Fatal(err)
	}
	acc2, _, err := db.AddAccount(store.AccountRecord{
		Provider: "163", Email: "d2@163.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw2", secrets)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.UpsertFolders(acc1.ID, []store.FolderRecord{{AccountID: acc1.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 1}})
	msgID := store.MessageIdentity{AccountID: acc1.ID, FolderName: "INBOX", UIDValidity: 1, UID: 1}
	_ = db.UpsertMessageHeaders([]store.MessageRecord{{Identity: msgID, Subject: "S", Unread: true, ReceivedAt: time.Now()}})

	prefs := store.NewPrefsStore(dir)
	app := NewPrototypeApp(prefs)
	app.db = db
	app.secrets = secrets
	app.useSampleFallback = false
	app.syncEngine = msync.NewEngine(db, secrets, netx.NewDialer())
	// 强制拦截直连外网，杜绝测试触碰真实 IMAP 服务器
	app.syncEngine.ConnectOptionsFunc = func(store.AccountRecord) *mail.ConnectOptions {
		return &mail.ConnectOptions{HostOverride: "127.0.0.1", PortOverride: 1}
	}
	app.scheduler = msync.NewScheduler(app.syncEngine, db, nil)
	app.scheduler.BaseBackoff = 5 * time.Second
	// LIFO 保证在 db.Close() 之前彻底屏蔽并排空所有异步协程（含 drainSeenSaveQueue 派生的 SyncPendingOps 与 loadCachedAccountView）
	t.Cleanup(func() {
		app.mu.Lock()
		app.quitting = true
		app.cancelDwellLocked()
		app.cancelRemoteImageFetchLocked()
		app.mu.Unlock()
		app.syncEngine.MarkAccountBlocked(acc1.ID)
		app.syncEngine.MarkAccountBlocked(acc2.ID)
		app.scheduler.Stop()
		app.syncEngine.CancelAllAccounts()
		app.waitAccountDeletes()
		app.waitSeenSaves()
		app.syncEngine.WaitAccount(acc1.ID)
		app.syncEngine.WaitAccount(acc2.ID)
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
	app.ReloadAccountsFromDB()

	// 1. enqueueAcceptedSeenLocked 严格按界面顺序串行落库（true -> false 最终落库为 target_seen=false）
	app.mu.Lock()
	app.enqueueAcceptedSeenLocked(msgID, true)
	app.enqueueAcceptedSeenLocked(msgID, false)
	app.mu.Unlock()
	app.waitSeenSaves()
	app.syncEngine.WaitAccount(acc1.ID)

	ops, err := db.ListPendingFlagOps(acc1.ID)
	if err != nil || len(ops) != 1 || ops[0].TargetSeen {
		t.Fatalf("expected final queued seen op target_seen=false, got %+v err=%v", ops, err)
	}

	// 2. cancelAndRestartGlobalProxyAccounts 按中文标签匹配当前全局代理账户，取消远图并仅取消/重启全局代理账户，不打扰直连账户 acc2
	if err := app.scheduler.Reconcile(); err != nil {
		t.Fatal(err)
	}
	ctxAcc1 := app.syncEngine.AccountContext(acc1.ID)
	ctxAcc2 := app.syncEngine.AccountContext(acc2.ID)
	ctxRemote, cancelRemote := context.WithCancel(context.Background())
	app.mu.Lock()
	app.state.SelectAccount(acc1.ID)
	app.remoteImgCancel = cancelRemote
	app.mu.Unlock()
	app.cancelAndRestartGlobalProxyAccounts()
	if ctxRemote.Err() == nil {
		t.Fatal("expected cancelAndRestartGlobalProxyAccounts to cancel active remote image fetch for ModeGlobal account")
	}
	if ctxAcc1.Err() == nil {
		t.Fatal("expected global-proxy account context to be canceled")
	}
	if ctxAcc2.Err() != nil {
		t.Fatalf("expected direct-mode account acc2 to remain untouched, got %v", ctxAcc2.Err())
	}

	// 3. savePrefs 回写栏宽并保留当前内存中的 ThemeMode 等非几何字段
	app.mu.Lock()
	app.state.Prefs.ThemeMode = "dark"
	app.sidebarWidth = 260
	app.listWidth = 360
	app.mu.Unlock()
	app.savePrefs()
	reloadedPrefs, err := prefs.Load()
	if err != nil {
		t.Fatal(err)
	}
	if reloadedPrefs.ThemeMode != "dark" || reloadedPrefs.SidebarWidth != 260 || reloadedPrefs.ListWidth != 360 {
		t.Fatalf("savePrefs clobbered non-geometry field or dropped widths: %+v", reloadedPrefs)
	}

	// 4. deleteAccount 清理 acc1 而不影响 acc2（在持锁下校验 DeleteErrors 杜绝与后台 toast 竞态）
	app.deleteAccount(acc1.ID)
	app.waitAccountDeletes()
	if rec, _ := db.GetAccount(acc1.ID); rec != nil {
		t.Fatalf("expected acc1 deleted from DB, still found %+v", rec)
	}
	if rec2, _ := db.GetAccount(acc2.ID); rec2 == nil {
		t.Fatal("expected acc2 preserved after deleting acc1")
	}
	app.mu.Lock()
	delErrMsg := app.settings.DeleteErrors[acc1.ID]
	app.mu.Unlock()
	if delErrMsg != "" {
		t.Fatalf("unexpected delete error for acc1: %q", delErrMsg)
	}
}

func TestSidebarToggleAnimation(t *testing.T) {
	app := NewPrototypeApp(store.NewPrefsStore(t.TempDir()))
	var listFocused bool
	view := mygoui.NewTester(func(c *mygoui.Context) {
		app.view(c)
		listFocused = app.listState.FocusWithin(c)
	}, 1280, 800)

	findListAnchor := func() (mygoui.Rect, bool) {
		return view.Find("全部")
	}

	// 1. 初始展开静止：侧栏可见，列表锚点位于侧栏右侧（x >= 256）。
	if !view.HasText("邮箱") {
		t.Fatal("初始展开状态应显示侧栏")
	}
	openRect, ok := findListAnchor()
	if !ok || openRect.X < float32(store.DefaultSidebarWidth) {
		t.Fatalf("展开状态列表锚点位置异常: rect=%+v ok=%v", openRect, ok)
	}

	// 给邮件列表聚焦，验证整个收起/展开动画过程中父节点链稳定、焦点不丢失。
	if ems := app.state.VisibleEmails(); len(ems) > 0 {
		if err := view.Click(ems[0].Subject); err != nil {
			t.Fatalf("点击邮件以聚焦列表失败: %v", err)
		}
	}
	if !listFocused {
		t.Fatal("点击邮件后列表应获得键盘焦点")
	}

	// 2. 启动侧栏行内编辑后触发收起：行内编辑应自动取消，60ms 处于平滑过渡帧，且列表焦点保留。
	app.beginCreateGroup()
	app.mu.Lock()
	app.state.Prefs.SidebarCollapsed = true
	app.mu.Unlock()
	view.Frame()
	if app.sidebarEdit.kind != sidebarEditNone {
		t.Fatalf("收起侧栏时应取消行内编辑，实际 kind=%v", app.sidebarEdit.kind)
	}
	view.Advance(60 * time.Millisecond)

	midRect, ok := findListAnchor()
	if !ok {
		t.Fatal("收起动画中途应仍显示邮件列表")
	}
	if midRect.X >= openRect.X || midRect.X <= sidebarCollapsedCardPad+20 {
		t.Fatalf("收起动画中途列表应位于展开与收起之间: openX=%v midX=%v", openRect.X, midRect.X)
	}
	if midRect.Y != openRect.Y {
		t.Fatalf("收起动画中途垂直位置不应抖动: openY=%v midY=%v", openRect.Y, midRect.Y)
	}
	if !view.FramePending() {
		t.Fatal("收起动画中途应继续调度动画帧")
	}
	if !listFocused {
		t.Fatal("收起动画过渡帧不应丢失邮件列表焦点")
	}

	// 3. 中途快速反向切回展开：不跳变，最终平滑回到初始展开位置且保留焦点。
	app.mu.Lock()
	app.state.Prefs.SidebarCollapsed = false
	app.mu.Unlock()
	view.Frame()
	view.Advance(50 * time.Millisecond)
	reverseMidRect, ok := findListAnchor()
	if !ok || reverseMidRect.X >= openRect.X {
		t.Fatalf("中途反向展开应平滑过渡: openX=%v reverseMidX=%v ok=%v", openRect.X, reverseMidRect.X, ok)
	}
	view.Advance(600 * time.Millisecond)
	if !listFocused {
		t.Fatal("中途反向展开收敛后不应丢失邮件列表焦点")
	}

	// 4. 完整收起收敛：侧栏隐藏，列表焦点仍保留。
	app.mu.Lock()
	app.state.Prefs.SidebarCollapsed = true
	app.mu.Unlock()
	view.Frame()
	view.Advance(600 * time.Millisecond)
	if view.HasText("邮箱") {
		t.Fatal("收起动画结束后应隐藏侧栏")
	}
	closedRect, ok := findListAnchor()
	if !ok || closedRect.X >= midRect.X {
		t.Fatalf("收起静止状态列表位置异常: midX=%v closedX=%v ok=%v", midRect.X, closedRect.X, ok)
	}
	if !listFocused {
		t.Fatal("完全收起后不应丢失邮件列表焦点")
	}

	// 5. 触发展开并推进 60ms，应位于中间过渡宽度；收敛后精确回到初始展开位置。
	app.mu.Lock()
	app.state.Prefs.SidebarCollapsed = false
	app.mu.Unlock()
	view.Frame()
	view.Advance(60 * time.Millisecond)
	expandMidRect, ok := findListAnchor()
	if !ok || expandMidRect.X <= closedRect.X || expandMidRect.X >= openRect.X {
		t.Fatalf("展开动画中途位置异常: closedX=%v midX=%v openX=%v ok=%v", closedRect.X, expandMidRect.X, openRect.X, ok)
	}
	view.Advance(600 * time.Millisecond)
	reopenRect, ok := findListAnchor()
	if !ok || reopenRect.X != openRect.X {
		t.Fatalf("展开动画收敛后位置应与初始一致: openX=%v reopenX=%v ok=%v", openRect.X, reopenRect.X, ok)
	}
	if !listFocused {
		t.Fatal("重新展开收敛后不应丢失邮件列表焦点")
	}

	// 6. 窄窗 autoCompact 自动收起时，点击顶部左侧切换侧栏按钮一次即可展开。
	app.mu.Lock()
	app.autoCompact = true
	app.state.Prefs.SidebarCollapsed = false
	app.mu.Unlock()
	view.Frame()
	view.Advance(600 * time.Millisecond)
	if view.HasText("邮箱") {
		t.Fatal("autoCompact 收起后应隐藏侧栏")
	}
	view.ClickAt(28, 20)
	view.Advance(600 * time.Millisecond)
	if !view.HasText("邮箱") {
		t.Fatal("autoCompact 下点击一次切换侧栏应直接展开")
	}

	// 7. 系统开启 ReduceMotion 后切换应立即到位，不产生过渡帧。
	view.SetPreferences(mygoui.Preferences{ReduceMotion: true})
	app.mu.Lock()
	app.state.Prefs.SidebarCollapsed = true
	app.mu.Unlock()
	view.Frame()
	if view.HasText("邮箱") {
		t.Fatal("ReduceMotion 开启时收起应立即隐藏侧栏")
	}
	if view.FramePending() {
		t.Fatal("ReduceMotion 开启时不应调度额外动画帧")
	}

	// 8. 限幅与配置回退分离校验：拖拽到 <= 0 必须停在 MinSidebarWidth，不能反弹回默认值。
	if got := configuredSidebarWidth(0, 1280); got != float32(store.DefaultSidebarWidth) {
		t.Fatalf("未配置零宽应回退默认宽度: got=%v", got)
	}
	if got := clampSidebarWidth(0, 1280); got != float32(store.MinSidebarWidth) {
		t.Fatalf("拖拽到 0 应钳制到 MinSidebarWidth: got=%v", got)
	}
	if got := clampSidebarWidth(-120, 1280); got != float32(store.MinSidebarWidth) {
		t.Fatalf("拖拽到负值应钳制到 MinSidebarWidth: got=%v", got)
	}
	if got := clampSidebarWidth(900, 1280); got != float32(store.MaxSidebarWidth) {
		t.Fatalf("过宽应钳制到 MaxSidebarWidth: got=%v", got)
	}
	if got := clampSidebarWidth(400, 800); got != 240 {
		t.Fatalf("800px 窗口应为右侧留足 560px，预期 240，实际 %v", got)
	}
	if got := clampSidebarWidth(400, 700); got != float32(store.MinSidebarWidth) {
		t.Fatalf("极窄窗口应不低于 MinSidebarWidth: got=%v", got)
	}

	// 9. 分隔条无障碍角色/范围、首帧窄窗当前宽度计算及键盘左右微调。
	narrowApp := NewPrototypeApp(store.NewPrefsStore(t.TempDir()))
	narrowApp.sidebarWidth = 400
	narrowView := mygoui.NewTester(narrowApp.view, 800, 600)
	sp, ok := narrowView.Access("侧栏分隔条")
	if !ok || sp.Role != mygoui.RoleSplitter {
		t.Fatalf("应暴露侧栏分隔条无障碍节点: ok=%v info=%+v", ok, sp)
	}
	if sp.Min != float64(store.MinSidebarWidth) || sp.Max != 240 || sp.Now != 240 {
		t.Fatalf("800px 首帧分隔条范围应基于当前窗口宽限幅为 [200,240]@240，实际 %+v", sp)
	}
	// 窄窗下双击分隔条应将偏好直接重置为默认宽 256（当前仍按 240 展示），放大窗口后自动恢复为 256。
	cx, cy := sp.Bounds.X+sp.Bounds.W/2, sp.Bounds.Y+sp.Bounds.H/2
	narrowView.ClickAt(cx, cy)
	narrowView.ClickAt(cx, cy)
	if narrowApp.sidebarWidth != float32(store.DefaultSidebarWidth) {
		t.Fatalf("窄窗双击重置应保存默认宽 %d，实际 %v", store.DefaultSidebarWidth, narrowApp.sidebarWidth)
	}
	narrowView.SetSize(1280, 800)
	narrowView.Frame()
	sp, ok = narrowView.Access("侧栏分隔条")
	if !ok || sp.Max != float64(store.MaxSidebarWidth) || sp.Now != float64(store.DefaultSidebarWidth) {
		t.Fatalf("窄窗双击重置后放大至 1280px 应恢复默认宽 256，实际 %+v", sp)
	}
	narrowView.ClickAt(sp.Bounds.X+sp.Bounds.W/2, sp.Bounds.Y+sp.Bounds.H/2)
	narrowView.Key(0, mygoui.KeyLeft)
	if narrowApp.sidebarWidth >= float32(store.DefaultSidebarWidth) {
		t.Fatalf("聚焦分隔条按左方向键应缩窄侧栏，实际 width=%v", narrowApp.sidebarWidth)
	}
	afterLeft := narrowApp.sidebarWidth
	narrowView.Key(0, mygoui.KeyRight)
	if narrowApp.sidebarWidth <= afterLeft {
		t.Fatalf("聚焦分隔条按右方向键应加宽侧栏，实际 width=%v", narrowApp.sidebarWidth)
	}
}

func TestScrollEdgeMaskAndSidebarSettingsButton(t *testing.T) {
	// 1. scrollEdgeMask 行为：不可滚动或容器过矮不启用；离开顶/底边界时分别淡出。
	if _, ok := scrollEdgeMask(0, 0, 400, 20, 30); ok {
		t.Fatal("不可滚动列表不应生成边缘遮罩")
	}
	if _, ok := scrollEdgeMask(10, 100, 30, 20, 30); ok {
		t.Fatal("容器高度不足时不应生成边缘遮罩")
	}
	topOnly, ok := scrollEdgeMask(100, 100, 400, 20, 30)
	if !ok || topOnly.Stops[0].Color.A != 0 || topOnly.Stops[3].Color.A != 255 {
		t.Fatalf("滚到底部应仅淡出顶部，实际 stops=%+v ok=%v", topOnly.Stops, ok)
	}
	botOnly, ok := scrollEdgeMask(0, 100, 400, 20, 30)
	if !ok || botOnly.Stops[0].Color.A != 255 || botOnly.Stops[3].Color.A != 0 {
		t.Fatalf("停在顶部应仅淡出底部，实际 stops=%+v ok=%v", botOnly.Stops, ok)
	}
	both, ok := scrollEdgeMask(50, 100, 400, 20, 30)
	if !ok || both.Stops[0].Color.A != 0 || both.Stops[3].Color.A != 0 {
		t.Fatalf("滚在中间应同时淡出顶底，实际 stops=%+v ok=%v", both.Stops, ok)
	}

	// 2. 侧边栏底部固定「设置」按钮暴露无障碍按钮角色，支持键盘聚焦与激活（有账户和空账户均存在）。
	app := NewPrototypeApp(store.NewPrefsStore(t.TempDir()))
	view := mygoui.NewTester(app.view, 1280, 800)
	btnInfo, ok := view.Access("设置")
	if !ok || btnInfo.Role != mygoui.RoleButton {
		t.Fatalf("侧边栏底部应暴露 RoleButton「设置」节点，实际 ok=%v info=%+v", ok, btnInfo)
	}
	if err := view.Click("设置"); err != nil {
		t.Fatalf("点击侧边栏「设置」失败: %v", err)
	}
	app.mu.Lock()
	opened := app.state.SettingsOpen
	app.state.SettingsOpen = false
	app.mu.Unlock()
	if !opened {
		t.Fatal("点击侧边栏「设置」后应打开设置窗口")
	}
	// 点击后按钮保持焦点，按回车应可再次激活打开设置。
	view.Key(0, mygoui.KeyEnter)
	app.mu.Lock()
	openedByKey := app.state.SettingsOpen
	app.state.SettingsOpen = false
	app.mu.Unlock()
	if !openedByKey {
		t.Fatal("聚焦侧边栏「设置」后按回车应可打开设置窗口")
	}

	// 空账户状态下侧栏底部同样应保留「设置」入口并可激活。
	emptyApp := NewPrototypeApp(store.NewPrefsStore(t.TempDir()))
	emptyApp.mu.Lock()
	emptyApp.state.Accounts = nil
	emptyApp.state.Groups = nil
	emptyApp.state.SelectedAccountID = ""
	emptyApp.state.SelectedFolder = ""
	emptyApp.mu.Unlock()
	emptyView := mygoui.NewTester(emptyApp.view, 1280, 800)
	if info, ok := emptyView.Access("设置"); !ok || info.Role != mygoui.RoleButton {
		t.Fatalf("空账户状态侧栏底部也应显示「设置」按钮，实际 ok=%v info=%+v", ok, info)
	}
	if err := emptyView.Click("设置"); err != nil {
		t.Fatalf("空账户状态点击侧栏「设置」失败: %v", err)
	}
	emptyApp.mu.Lock()
	emptyOpened := emptyApp.state.SettingsOpen
	emptyApp.mu.Unlock()
	if !emptyOpened {
		t.Fatal("空账户状态点击侧栏「设置」后应打开设置窗口")
	}

	// 3. 选中长纯文本邮件并实际滚动到中间位置：正常模式下触发边缘模糊融边；
	//    开启 ReduceTransparency 后跳过实色遮挡，正文顶部与底部内容保持可读。
	var longLines strings.Builder
	for i := range 80 {
		longLines.WriteString("长正文段落测试行内容用于验证滚动边缘模糊与降低透明度行为第")
		longLines.WriteString(string(rune('A' + i%26)))
		longLines.WriteString("行。\n\n")
	}
	ems := app.state.VisibleEmails()
	if len(ems) == 0 {
		t.Fatal("示例邮件列表不应为空")
	}
	targetEmail := ems[0]
	app.mu.Lock()
	targetEmail.HTML = ""
	targetEmail.PlainText = longLines.String()
	targetEmail.BodyCached = true
	app.mu.Unlock()
	app.selectEmail(targetEmail)
	view.Frame()
	if app.plainScroll.MaxY <= 80 {
		t.Fatalf("长纯文本正文应可滚动，实际 MaxY=%v", app.plainScroll.MaxY)
	}
	app.plainScroll.Y = app.plainScroll.MaxY / 2
	view.Frame()
	lightImg := view.Image()
	if lightImg == nil {
		t.Fatal("浅色模式渲染失败")
	}
	if lightImg.RGBAAt(8, 8) == lightImg.RGBAAt(1272, 792) {
		t.Fatalf("浅色外壳背景应呈现柔和多角渐变而非纯色: tl=%v br=%v", lightImg.RGBAAt(8, 8), lightImg.RGBAAt(1272, 792))
	}
	// 内容卡片内部空白区域必须保持纯白，绝不能被外壳背景盖住发灰或变糊。
	if cardPx := lightImg.RGBAAt(1240, 120); cardPx.R != 255 || cardPx.G != 255 || cardPx.B != 255 {
		t.Fatalf("外壳背景不应覆盖在内容卡片上方，浅色卡片底色=%v", cardPx)
	}

	// 开启 ReduceTransparency 时跳过纯文本边缘 Blur/ScrollEdge，验证正文底部 32px 区域仍有非纯白文字像素而非实色遮罩。
	view.SetPreferences(mygoui.Preferences{ReduceTransparency: true})
	view.Frame()
	rtImg := view.Image()
	if rtImg == nil {
		t.Fatal("ReduceTransparency 模式渲染失败")
	}
	plainBottomHasInk := false
	for y := 756; y <= 782 && !plainBottomHasInk; y++ {
		for x := 640; x <= 1160; x++ {
			px := rtImg.RGBAAt(x, y)
			if px.R < 220 || px.G < 220 || px.B < 220 {
				plainBottomHasInk = true
				break
			}
		}
	}
	if !plainBottomHasInk {
		t.Fatal("ReduceTransparency 开启时纯文本正文底部 32px 不应被实色遮罩盖住")
	}

	view.SetPreferences(mygoui.Preferences{})
	view.SetDark(true)
	view.SetVibrancy(true)
	view.Frame()
	darkImg := view.Image()
	if darkImg == nil {
		t.Fatal("深色 Vibrancy 模式渲染失败")
	}
	if darkImg.RGBAAt(8, 8) == darkImg.RGBAAt(1272, 792) {
		t.Fatalf("深色外壳背景应呈现柔和多角渐变而非纯色: tl=%v br=%v", darkImg.RGBAAt(8, 8), darkImg.RGBAAt(1272, 792))
	}
	if cardPx := darkImg.RGBAAt(1240, 120); cardPx.R != DarkPalette.Content.R || cardPx.G != DarkPalette.Content.G || cardPx.B != DarkPalette.Content.B {
		t.Fatalf("外壳背景不应覆盖在内容卡片上方，深色卡片底色=%v 预期=%v", cardPx, DarkPalette.Content)
	}
}
