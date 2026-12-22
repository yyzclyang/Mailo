package ui

import (
	"slices"
	"testing"
	"time"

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
	return NewApp(store.NewPrefsStore(dir), db, nil, nil)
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
