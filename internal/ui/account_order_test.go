package ui

import (
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"mailo/internal/netx"
	"mailo/internal/sample"
	"mailo/internal/store"
)

func groupedTestApp(t *testing.T) *PrototypeApp {
	t.Helper()
	app := NewPrototypeApp(store.NewPrefsStore(t.TempDir()))
	app.state.Groups = []*AccountGroup{{ID: "work", Name: "工作"}, {ID: "home", Name: "个人"}}
	for i, acc := range app.state.Accounts {
		acc.GroupID = "work"
		acc.DisplayName = []string{"甲邮箱", "乙邮箱"}[i]
		acc.Expanded = false
	}
	return app
}

func TestGroupUnreadAndCollapsedSelection(t *testing.T) {
	app := groupedTestApp(t)
	s := app.state
	a, b := s.Accounts[0], s.Accounts[1]
	a.Inbox().UnreadKnown, a.Inbox().UnreadCount = true, 3
	b.Inbox().UnreadKnown, b.Inbox().UnreadCount = true, 5
	b.NotifyBadge = false
	b.ConnError = "暂时离线"
	s.SetGroupCollapsed("work", store.GroupCollapseSidebar, true)
	g := app.snapshotSidebarLocked().Groups[0]
	if !g.HasActiveAccount || g.UnreadCount != 8 || s.MenuBarUnreadTotal() != 3 {
		t.Fatalf("收起后选中标记为 %v，分组未读 %d，菜单栏未读 %d", g.HasActiveAccount, g.UnreadCount, s.MenuBarUnreadTotal())
	}
	b.Enabled = false
	if got := s.GroupSidebarUnread("work"); got != 3 {
		t.Fatalf("暂停乙邮箱后应剩 3 封，实际 %d", got)
	}
	a.Inbox().UnreadKnown = false
	if got := s.GroupSidebarUnread("work"); got != 0 {
		t.Fatalf("未取得统计时不应计入本地邮件数，实际 %d", got)
	}
}

func TestTrayGroupUnread(t *testing.T) {
	app := groupedTestApp(t)
	a, b := app.state.Accounts[0], app.state.Accounts[1]
	a.Inbox().UnreadKnown, a.Inbox().UnreadCount = true, 3
	b.Inbox().UnreadKnown, b.Inbox().UnreadCount = true, 5
	b.NotifyBadge = false
	check := func(group, first, second string) {
		t.Helper()
		items := app.buildTrayMenuItems(app.snapshotTrayAccountsLocked())
		if len(items) < 4 || items[2].Label != group || len(items[2].Submenu) != 2 || items[2].Disabled {
			t.Fatalf("应显示可展开的分组 %q，包含两个邮箱", group)
		}
		for i, want := range []string{first, second} {
			item := items[2].Submenu[i]
			if item.Label != want || item.Click == nil {
				t.Fatalf("第 %d 项应为可点击的 %q，实际为 %q", i+1, want, item.Label)
			}
		}
	}
	check("工作  (8)", "甲邮箱  (3)", "乙邮箱  (5)")
	b.Enabled = false
	check("工作  (3)", "甲邮箱  (3)", "乙邮箱（已暂停）")
	a.Inbox().UnreadKnown = false
	check("工作", "甲邮箱", "乙邮箱（已暂停）")
}

func TestTrayAccountLayout(t *testing.T) {
	app := groupedTestApp(t)
	a, b := app.state.Accounts[0], app.state.Accounts[1]
	a.Inbox().UnreadKnown, b.Inbox().UnreadKnown = false, false
	check := func(want ...string) {
		t.Helper()
		var got []string
		for _, item := range app.buildTrayMenuItems(app.snapshotTrayAccountsLocked()) {
			if item.Label == "同步所有已启用账户" {
				break
			}
			switch {
			case item.Type == mygo.MenuItemSeparator:
				got = append(got, "|")
			case item.Submenu != nil:
				got = append(got, item.Label+"▶")
			default:
				got = append(got, item.Label)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("菜单排列为 %v，预期 %v", got, want)
		}
	}
	b.GroupID = "home"
	check("打开 Mailo", "|", "工作▶", "个人▶", "|")
	b.GroupID = ""
	check("打开 Mailo", "|", "工作▶", "|", "乙邮箱", "|")
	a.GroupID = ""
	check("打开 Mailo", "|", "甲邮箱", "乙邮箱", "|")
	app.state.Groups = nil
	check("打开 Mailo", "|", "甲邮箱", "乙邮箱", "|")
	app.state.Accounts = nil
	check("打开 Mailo", "|")
}

func TestGroupSidebarCreateAndAddAccount(t *testing.T) {
	app := NewPrototypeApp(store.NewPrefsStore(t.TempDir()))
	app.state.Accounts = nil
	app.state.SelectedAccountID = ""
	view := ui.NewTester(func(c *ui.Context) { app.sidebarView(c, LightPalette) }, 256, 600)
	if err := view.RightClick("邮箱"); err != nil {
		t.Fatal(err)
	}
	if err := view.ChooseMenuItem("新建分组"); err != nil {
		t.Fatal(err)
	}
	view.Type("工作")
	view.Key(0, ui.KeyEnter)
	if len(app.state.Groups) != 1 || !view.HasText("工作") {
		t.Fatalf("未能从空侧栏建立首组，当前显示 %v", view.Texts())
	}
	if err := view.RightClick("工作"); err != nil {
		t.Fatal(err)
	}
	if err := view.ChooseMenuItem("添加邮箱"); err != nil {
		t.Fatal(err)
	}
	if !app.settings.AddOpen || app.settings.AddGroupID != app.state.Groups[0].ID {
		t.Fatal("从组名添加邮箱时没有预选该组")
	}
	app.settings.AddStep, app.settings.AddProvider = "credentials", "qq"
	app.settings.AddEmail = "demo@qq.com"
	form := ui.NewTester(app.view, 1000, 720)
	if !form.HasText("所属分组") {
		t.Fatal("添加邮箱第二步缺少分组选择")
	}
	if err := form.Click("返回"); err != nil {
		t.Fatal(err)
	}
	if app.settings.AddStep != "email" || app.settings.AddGroupID != app.state.Groups[0].ID {
		t.Fatal("返回上一步时丢失了分组选择")
	}
	app.settings.AddStep = "credentials"
	app.settings.ReauthID = "existing"
	form.Frame()
	if form.HasText("所属分组") {
		t.Fatal("重新授权时不应出现分组选择")
	}
	app.openAddAccount()
	if app.settings.AddGroupID != "" {
		t.Fatal("普通添加入口沿用了之前的分组")
	}
}

func TestGroupSidebarDragAndMenu(t *testing.T) {
	app := groupedTestApp(t)
	s := app.state
	a, b := s.Accounts[0], s.Accounts[1]
	msg := a.Inbox().Emails[0]
	gen := s.BeginSelectEmail(msg)
	s.SearchQuery = "保留搜索"
	menu := app.buildAppMenuItems()[3].Submenu
	view := ui.NewTester(func(c *ui.Context) { app.sidebarView(c, LightPalette) }, 256, 600)
	drag := func(from, to string, cancel bool) {
		t.Helper()
		src, ok := view.Find(from)
		if !ok {
			t.Fatalf("找不到拖动来源 %s", from)
		}
		view.Press(src.X+5, src.Y+src.H/2)
		view.Move(src.X+16, src.Y+src.H/2)
		dst, ok := view.Find(to)
		if !ok {
			t.Fatalf("找不到拖动目标 %s", to)
		}
		x, y := dst.X+5, dst.Y+dst.H/2
		view.Move(x, y)
		if cancel {
			view.Key(0, ui.KeyEscape)
		}
		view.Release(x, y)
	}
	if err := view.Click("个人"); err != nil {
		t.Fatal(err)
	}
	drag("甲邮箱", "个人", true)
	if a.GroupID != "work" {
		t.Fatal("取消拖动后邮箱仍然换组")
	}
	drag("甲邮箱", "个人", false)
	if a.GroupID != "home" || !s.Groups[1].SidebarCollapsed || !slices.Equal(s.Accounts, []*sample.Account{b, a}) {
		t.Fatal("拖入收起的空组后归属、折叠状态或邮箱顺序错误")
	}
	if !s.CanCommitBody(gen, msg.Key) || s.SearchQuery != "保留搜索" {
		t.Fatal("换组打断了当前阅读或清空了搜索")
	}
	if !s.SelectAccountByIndex(0) || s.CurrentAccount() != b {
		t.Fatal("快捷键未按新顺序打开乙邮箱")
	}
	menu[4].Click(menu[4], nil)
	if s.CurrentAccount() != a || !s.Groups[1].SidebarCollapsed {
		t.Fatal("旧菜单项应按编号打开甲邮箱并保留折叠状态")
	}
	drag("工作", "个人", false)
	if s.Groups[0].ID != "home" || s.Accounts[0] != a {
		t.Fatal("整组换位后邮箱总顺序没有同步")
	}
	drag("乙邮箱", "拖到此处移出分组", false)
	if b.GroupID != "" || len(s.Groups) != 2 {
		t.Fatal("拖出组内最后一个邮箱后应保留空组")
	}
	if err := view.RightClick("乙邮箱"); err != nil {
		t.Fatal(err)
	}
	if err := view.ChooseMenuItem("移动到分组", "个人"); err != nil {
		t.Fatal(err)
	}
	if b.GroupID != "home" || s.CurrentAccount() != a {
		t.Fatal("右键移动邮箱失败或切换了当前邮箱")
	}
}

func TestGroupSettingsCollapseClearsEdits(t *testing.T) {
	app := groupedTestApp(t)
	view := ui.NewTester(app.settingsWindowView, 760, 520)
	for _, label := range []string{"甲邮箱", "重命名", "工作"} {
		if err := view.Click(label); err != nil {
			t.Fatal(err)
		}
	}
	g := app.state.Groups[0]
	if !g.SettingsCollapsed || g.SidebarCollapsed || view.HasText("甲邮箱") {
		t.Fatal("设置里的折叠操作应只隐藏设置中的邮箱")
	}
	if app.settings.ExpandedAccountID != "" || app.settings.RenameAccountID != "" || app.settings.RenameDraft != "" {
		t.Fatal("收起分组后仍保留了未保存的改名")
	}
}

func groupDatabaseApp(t *testing.T) *PrototypeApp {
	t.Helper()
	dir := t.TempDir()
	db, err := store.OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.CreateAccountGroupWithID("work", "工作"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		if _, _, err := db.AddAccount(store.AccountRecord{
			ID: id, Provider: "qq", Email: id + "@qq.com", NetworkMode: netx.ModeDirect, Enabled: true,
		}, "", nil); err != nil {
			t.Fatal(err)
		}
	}
	app := NewApp(store.NewPrefsStore(dir), db, nil, nil)
	// 后注册先执行（LIFO）：确保任意测试提前退出时先等待分组保存队列排空再关库。
	t.Cleanup(func() { waitGroupWrites(t, app) })
	return app
}

func waitGroupWrites(t *testing.T, app *PrototypeApp) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		app.waitAccountGroupSaves()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("退出时等待分组保存超时")
	}
}

func TestGroupQueuedWritesBeforeQuit(t *testing.T) {
	app := groupDatabaseApp(t)
	// 占住唯一连接，让连续操作和重载稳定地发生在第一笔写入完成前。
	tx, err := app.db.SQL().Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if !app.moveAccountToGroup("a", "work") || !app.moveAccountToGroup("b", "work") ||
		!app.moveAccountRelative("b", "work", "a", false) || !app.toggleGroupCollapse("work", store.GroupCollapseSidebar) {
		t.Fatal("连续换组、排序或折叠未生效")
	}
	app.ReloadAccountsFromDB()
	app.mu.Lock()
	pending := app.accountGroupReloadNeeded
	app.quitting = true
	app.mu.Unlock()
	if !pending || app.moveAccountToGroup("a", "") {
		t.Fatal("写入期间应延后刷新，退出后应拒绝新操作")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	waitGroupWrites(t, app)
	groups, accounts, err := app.db.ListGroupsAndAccounts()
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || !groups[0].SidebarCollapsed || groups[0].SettingsCollapsed ||
		len(accounts) != 2 || accounts[0].ID != "b" || accounts[1].ID != "a" ||
		accounts[0].GroupID != "work" || accounts[1].GroupID != "work" {
		t.Fatalf("退出后分组和顺序未完整保存，分组 %v，邮箱 %v", groups, accounts)
	}
}

func TestGroupFailedMoveRestoresOrder(t *testing.T) {
	app := groupDatabaseApp(t)
	if _, err := app.db.SQL().Exec(`CREATE TRIGGER reject_move BEFORE UPDATE OF group_id ON accounts
		WHEN NEW.id = 'b' BEGIN SELECT RAISE(ABORT, '模拟写入失败'); END`); err != nil {
		t.Fatal(err)
	}
	if !app.moveAccountToGroup("b", "work") {
		t.Fatal("换组操作未入队")
	}
	waitGroupWrites(t, app)
	if app.pendingToast == "" || app.state.Accounts[0].ID != "a" || app.state.Accounts[1].GroupID != "" {
		t.Fatal("写入失败后未提示或未恢复原顺序及归属")
	}
}

func TestGroupPendingReloadAfterMove(t *testing.T) {
	app := groupDatabaseApp(t)
	// 模拟新增账户刚写入数据库，界面还在等待先前的换组操作完成。
	tx, err := app.db.SQL().Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO accounts
		(id, provider, email, normalized_email, network_mode, sort_order, created_at, updated_at)
		VALUES ('c', 'qq', 'c@qq.com', 'c@qq.com', 'direct', 2, 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if !app.moveAccountToGroup("b", "work") {
		t.Fatal("换组操作未入队")
	}
	app.pendingSelectAccountID = "c"
	app.ReloadAccountsFromDB()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	waitGroupWrites(t, app)
	if len(app.state.Accounts) != 3 || app.state.Accounts[0].ID != "b" || app.state.SelectedAccountID != "c" {
		t.Fatal("延后的刷新应同时保留换组结果和新添加的账户")
	}
	if app.accountGroupReloadNeeded || app.accountGroupReloadScheduled || app.pendingSelectAccountID != "" {
		t.Fatal("刷新完成后仍有未处理的重载或选择请求")
	}
}

func TestGroupDeletedDuringAdd(t *testing.T) {
	app := groupDatabaseApp(t)
	app.openAddAccountWithGroup("work")
	app.settings.AddStep = "credentials"
	app.settings.AddEmail = "demo@qq.com"
	app.settings.AddProvider = "qq"
	if err := app.db.DeleteAccountGroup("work"); err != nil {
		t.Fatal(err)
	}
	app.finishAddAccount(store.AccountRecord{}, "", store.ErrGroupNotFound)
	view := ui.NewTester(app.view, 1000, 720)
	if !app.settings.AddOpen || app.settings.AddGroupID != "" || view.HasText("所属分组") || !view.HasText("未分组") {
		t.Fatal("最后一个组消失时应清除失效选择，提示再次确认并保留添加表单")
	}
}

func TestValidateAccountDropRelativeAndGroupRenameDeletePersistence(t *testing.T) {
	waitIdle := func(app *PrototypeApp) {
		t.Helper()
		app.accountGroupMu.Lock()
		ch := app.accountGroupIdle
		app.accountGroupMu.Unlock()
		if ch != nil {
			select {
			case <-ch:
			case <-time.After(5 * time.Second):
				t.Fatal("等待分组队列空闲超时")
			}
		}
	}

	app := groupDatabaseApp(t)
	if !app.moveAccountToGroup("a", "work") {
		t.Fatal("initial move a to work failed")
	}
	waitIdle(app)

	// 1. ValidateAccountDropRelative：合法跨组插入 / 同位无变化拒绝 / 拖到自身拒绝 / 目标组不存在拒绝
	app.mu.Lock()
	groups := append([]*AccountGroup(nil), app.state.Groups...)
	accounts := append([]*sample.Account(nil), app.state.Accounts...)
	app.mu.Unlock()
	if _, ok := ValidateAccountDropRelative(groups, accounts, "a", "work", "a", true); ok {
		t.Fatal("dropping account onto itself must be rejected")
	}
	if _, ok := ValidateAccountDropRelative(groups, accounts, "b", "missing", "a", false); ok {
		t.Fatal("dropping into missing group must be rejected")
	}
	// b 从未分组拖到 work 组内 a 之前 -> 合法
	spec, ok := ValidateAccountDropRelative(groups, accounts, "b", "work", "a", false)
	if !ok || spec.SourceAccountID != "b" || spec.TargetGroupID != "work" || spec.AnchorAccountID != "a" || spec.InsertAfter {
		t.Fatalf("expected valid cross-group drop before a, got spec=%+v ok=%v", spec, ok)
	}
	if !app.moveAccountRelative(spec.SourceAccountID, spec.TargetGroupID, spec.AnchorAccountID, spec.InsertAfter) {
		t.Fatal("moveAccountRelative before failed")
	}
	waitIdle(app)
	// 现在 work 组内顺序为 [b, a]，把 b 拖到 a 之前应因无变化被拒绝
	app.mu.Lock()
	groups = append([]*AccountGroup(nil), app.state.Groups...)
	accounts = append([]*sample.Account(nil), app.state.Accounts...)
	app.mu.Unlock()
	if _, ok := ValidateAccountDropRelative(groups, accounts, "b", "work", "a", false); ok {
		t.Fatal("no-op relative drop should be rejected")
	}
	// 把 b 拖到 a 之后 -> 组内换序为 [a, b]
	specAfter, ok := ValidateAccountDropRelative(groups, accounts, "b", "work", "a", true)
	if !ok || !specAfter.InsertAfter {
		t.Fatalf("expected valid intra-group drop after a, got %+v ok=%v", specAfter, ok)
	}
	if !app.moveAccountRelative(specAfter.SourceAccountID, specAfter.TargetGroupID, specAfter.AnchorAccountID, specAfter.InsertAfter) {
		t.Fatal("moveAccountRelative after failed")
	}
	waitIdle(app)
	app.mu.Lock()
	id0, id1 := app.state.Accounts[0].ID, app.state.Accounts[1].ID
	app.mu.Unlock()
	if id0 != "a" || id1 != "b" {
		t.Fatalf("unexpected order after intra-group drop: %v %v", id0, id1)
	}

	// 2. renameAccountGroup 与 deleteAccountGroup 持久化到数据库
	if err := app.renameAccountGroup("work", "产品组"); err != nil {
		t.Fatalf("renameAccountGroup failed: %v", err)
	}
	waitIdle(app)
	dbGroups, _, err := app.db.ListGroupsAndAccounts()
	if err != nil || len(dbGroups) != 1 || dbGroups[0].Name != "产品组" {
		t.Fatalf("renamed group not persisted: %+v err=%v", dbGroups, err)
	}

	if !app.deleteAccountGroup("work") {
		t.Fatal("deleteAccountGroup failed")
	}
	waitGroupWrites(t, app)
	dbGroups, dbAccounts, err := app.db.ListGroupsAndAccounts()
	if err != nil || len(dbGroups) != 0 || len(dbAccounts) != 2 {
		t.Fatalf("deleted group state mismatch: groups=%+v accounts=%+v err=%v", dbGroups, dbAccounts, err)
	}
	if dbAccounts[0].ID != "a" || dbAccounts[1].ID != "b" || dbAccounts[0].GroupID != "" || dbAccounts[1].GroupID != "" {
		t.Fatalf("expected accounts preserved in original order as ungrouped: %+v", dbAccounts)
	}

	// 3. EnsureValidSelectedFolder 与 stopFolderOrderSaves（停止后拒绝新排序任务入队）
	app.mu.Lock()
	app.state.SelectedFolder = "NonExistent"
	reset := app.state.EnsureValidSelectedFolder(app.state.SelectedAccountID)
	app.mu.Unlock()
	if !reset {
		t.Fatal("expected EnsureValidSelectedFolder to reset invalid selected folder")
	}
	app.stopFolderOrderSaves()
	app.enqueueFolderOrderSave(folderOrderSaveJob{accountID: "a", parentKey: "", orderedNames: []string{"INBOX"}})
	app.folderOrderMu.Lock()
	qLen := len(app.folderOrderQueue)
	saving := app.folderOrderSaving
	app.folderOrderMu.Unlock()
	if qLen != 0 || saving {
		t.Fatalf("stopFolderOrderSaves should reject subsequent saves, got qLen=%d saving=%v", qLen, saving)
	}
}

func TestSidebarInlineEditCommitAndValidation(t *testing.T) {
	waitIdle := func(app *PrototypeApp) {
		t.Helper()
		app.accountGroupMu.Lock()
		ch := app.accountGroupIdle
		app.accountGroupMu.Unlock()
		if ch != nil {
			select {
			case <-ch:
			case <-time.After(5 * time.Second):
				t.Fatal("等待分组写入超时")
			}
		}
	}

	app := groupDatabaseApp(t)

	// 1. 侧栏重命名分组：非法空白名保留编辑态并显示错误；合法名提交并落盘
	app.beginRenameGroup("work", "工作")
	app.mu.Lock()
	app.sidebarEdit.draft = "   "
	app.mu.Unlock()
	app.commitSidebarEdit()
	app.mu.Lock()
	edSnap := app.sidebarEdit
	app.sidebarEdit.draft = "核心团队"
	app.mu.Unlock()
	if edSnap.kind != sidebarEditRenameGroup || edSnap.errMsg == "" {
		t.Fatalf("expected validation error on blank group name, got %+v", edSnap)
	}
	app.commitSidebarEdit()
	waitIdle(app)
	app.mu.Lock()
	edAfter := app.sidebarEdit
	app.mu.Unlock()
	if edAfter.kind != sidebarEditNone {
		t.Fatalf("expected sidebarEdit cleared after valid group rename, got %+v", edAfter)
	}
	groups, _, err := app.db.ListGroupsAndAccounts()
	if err != nil || len(groups) != 1 || groups[0].Name != "核心团队" {
		t.Fatalf("group rename via sidebarEdit not persisted: %+v err=%v", groups, err)
	}

	// 2. 侧栏重命名账户：提交并落盘；账户移除中禁止开启行内编辑
	app.beginRenameSidebarAccount("a", "")
	app.mu.Lock()
	app.sidebarEdit.draft = "甲账号"
	app.mu.Unlock()
	app.commitSidebarEdit()
	recA, err := app.db.GetAccount("a")
	if err != nil || recA == nil || recA.DisplayName != "甲账号" {
		t.Fatalf("account rename via sidebarEdit not persisted: %+v err=%v", recA, err)
	}

	app.mu.Lock()
	app.deletingAccounts = map[string]bool{"b": true}
	app.mu.Unlock()
	app.beginRenameSidebarAccount("b", "")
	app.mu.Lock()
	blockedKind := app.sidebarEdit.kind
	delete(app.deletingAccounts, "b")
	app.mu.Unlock()
	if blockedKind != sidebarEditNone {
		t.Fatalf("should not start sidebar rename for account being deleted, got kind=%v", blockedKind)
	}
	waitGroupWrites(t, app)
}
