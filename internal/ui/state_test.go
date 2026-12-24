package ui

import (
	"testing"
	"time"

	mygoui "github.com/egoist/mygo/ui"
	"mailo/internal/sample"
	"mailo/internal/store"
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
