package ui

import (
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"mailo/internal/netx"
	"mailo/internal/platform/macos"
	"mailo/internal/sample"
	"mailo/internal/store"
	msync "mailo/internal/sync"
)

func uiFolderNames(folders []*sample.Folder) []string {
	out := make([]string, 0, len(folders))
	for _, f := range folders {
		out = append(out, f.Name)
	}
	return out
}

func TestFolderDragValidationSubtreeIconAndInboxSafety(t *testing.T) {
	acc := &sample.Account{
		ID:       "acc-1",
		Provider: "gmail",
		Email:    "u@gmail.com",
		Enabled:  true,
		Folders: []*sample.Folder{
			{Name: "INBOX", DisplayName: "收件箱", DisplayParent: "", DisplayDepth: 0, UnreadCount: 3, UnreadKnown: true},
			{Name: "[Gmail]/已发邮件", DisplayName: "已发送", SpecialUse: "sent", DisplayParent: "", DisplayDepth: 0},
			{Name: "工作", DisplayName: "工作", NoSelect: true, DisplayParent: "", DisplayDepth: 0},
			{Name: "工作/项目A", DisplayName: "项目A", DisplayParent: "工作", DisplayDepth: 1},
			{Name: "工作/已发送", DisplayName: "已发送", DisplayParent: "工作", DisplayDepth: 1},
			{Name: "[Gmail]/垃圾邮件", DisplayName: "垃圾邮件", SpecialUse: "junk", DisplayParent: "", DisplayDepth: 0},
		},
	}
	st := &State{
		Accounts:          []*sample.Account{acc},
		SelectedAccountID: acc.ID,
		SelectedFolder:    "INBOX",
		SelectedEmailKey:  "acc-1/INBOX/1/100",
		BodyLoadGen:       7,
	}

	// 1. 图标严格按 SpecialUse 匹配：工作/已发送 不误配已发送图标。
	if folderIcon("工作/已发送", "", false) != svgFolder {
		t.Fatalf("expected custom nested 工作/已发送 to use generic folder icon")
	}
	if folderIcon("Deleted Messages", "trash", false) != svgTrash {
		t.Fatalf("expected normalized trash role to use trash icon")
	}
	if folderIcon("[Gmail]/重要", "important", false) != svgImportant {
		t.Fatalf("expected important role to use important icon")
	}

	// 2. 收件箱固定首位：不可拖动，也不可将其他目录插到收件箱前。
	if CanDragFolder(acc.Folders[0]) {
		t.Fatalf("expected INBOX to be non-draggable")
	}
	if _, ok := ValidateFolderDrop(acc, "[Gmail]/垃圾邮件", "INBOX", false); ok {
		t.Fatalf("expected inserting before INBOX to be rejected")
	}
	if _, ok := ValidateFolderDrop(acc, "[Gmail]/已发邮件", "INBOX", true); ok {
		t.Fatalf("expected no-op drop right after INBOX to be rejected")
	}

	// 3. 跨父级拖放被拒绝。
	if _, ok := ValidateFolderDrop(acc, "工作/项目A", "[Gmail]/垃圾邮件", true); ok {
		t.Fatalf("expected cross-parent drop to be rejected")
	}

	// 4. 目标含子树时，insertAfter 的插入线必须落在子树最后一行（工作/已发送）下方。
	spec, ok := ValidateFolderDrop(acc, "[Gmail]/已发邮件", "工作", true)
	if !ok || spec.LineRowName != "工作/已发送" || !spec.LineAfter {
		t.Fatalf("expected insertAfter line outside subtree at 工作/已发送, got %+v ok=%v", spec, ok)
	}

	// 5. 普通 NoSelect 父节点支持整树拖动，且不改变选中邮件与 BodyLoadGen。
	parentKey, siblings, moved := st.ReorderFolder(acc.ID, "工作", "INBOX", true)
	if !moved || parentKey != "" {
		t.Fatalf("expected NoSelect parent subtree move to succeed, moved=%v parent=%q", moved, parentKey)
	}
	wantFull := []string{"INBOX", "工作", "工作/项目A", "工作/已发送", "[Gmail]/已发邮件", "[Gmail]/垃圾邮件"}
	if !slices.Equal(uiFolderNames(acc.Folders), wantFull) {
		t.Fatalf("subtree order mismatch: got %v, want %v", uiFolderNames(acc.Folders), wantFull)
	}
	wantSibs := []string{"INBOX", "工作", "[Gmail]/已发邮件", "[Gmail]/垃圾邮件"}
	if !slices.Equal(siblings, wantSibs) {
		t.Fatalf("direct sibling order mismatch: got %v, want %v", siblings, wantSibs)
	}
	if st.SelectedFolder != "INBOX" || st.SelectedEmailKey != "acc-1/INBOX/1/100" || st.BodyLoadGen != 7 {
		t.Fatalf("reorder must not alter selected folder/email/bodyGen: %+v", st)
	}

	// 6. 子级同父级内互拖。
	subParent, subSibs, subMoved := st.ReorderFolder(acc.ID, "工作/已发送", "工作/项目A", false)
	if !subMoved || subParent != "工作" || !slices.Equal(subSibs, []string{"工作/已发送", "工作/项目A"}) {
		t.Fatalf("child reorder mismatch: moved=%v parent=%q sibs=%v", subMoved, subParent, subSibs)
	}

	// 7. 缺失 INBOX 时 Account.Inbox() 返回 nil，不误取 Folders[0] 污染菜单栏未读总数。
	noInboxAcc := &sample.Account{
		ID:          "acc-no-inbox",
		Enabled:     true,
		NotifyBadge: true,
		Folders: []*sample.Folder{
			{Name: "Sent", DisplayName: "已发送", SpecialUse: "sent", UnreadCount: 99, UnreadKnown: true},
		},
	}
	if noInboxAcc.Inbox() != nil {
		t.Fatalf("expected Inbox() nil when INBOX absent, got %+v", noInboxAcc.Inbox())
	}
	st2 := &State{Accounts: []*sample.Account{noInboxAcc}}
	if total := st2.MenuBarUnreadTotal(); total != 0 {
		t.Fatalf("expected MenuBarUnreadTotal=0 when INBOX absent, got %d", total)
	}
}

func TestFolderOrderSerializedPersistenceStaleSnapshotAndFailureReload(t *testing.T) {
	dir := t.TempDir()
	secrets := macos.NewMemorySecretStore()
	db, err := store.OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	acc, _, err := db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "u@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw", secrets)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []store.FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Sent Messages", DisplayName: "已发送", SpecialUse: "sent", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Drafts", DisplayName: "草稿箱", SpecialUse: "drafts", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Junk", DisplayName: "垃圾邮件", SpecialUse: "junk", Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}

	prefs := store.NewPrefsStore(filepath.Join(dir, "prefs"))
	app := NewApp(prefs, db, secrets, netx.NewDialer())

	// 1. 连续两次快速拖动：验证串行落库按顺序生效，且最终与 DB 一致。
	var mu sync.Mutex
	var savedOrders [][]string
	gate := make(chan struct{})
	firstEntered := make(chan struct{})
	callIdx := 0
	app.saveFolderOrderFn = func(accountID, parentKey string, orderedNames []string) error {
		mu.Lock()
		callIdx++
		idx := callIdx
		savedOrders = append(savedOrders, append([]string(nil), orderedNames...))
		mu.Unlock()
		if idx == 1 {
			close(firstEntered)
			<-gate
		}
		return db.SaveFolderOrder(accountID, parentKey, orderedNames)
	}

	if !app.reorderFolder(acc.ID, "Junk", "INBOX", true) {
		t.Fatalf("first drag failed")
	}
	<-firstEntered
	if !app.reorderFolder(acc.ID, "Drafts", "INBOX", true) {
		t.Fatalf("second drag failed")
	}
	// 在落库未完成前模拟后台新增目录并真正调用 loadCachedAccountView：
	// 旧库顺序不能覆盖内存中的新拖拽顺序，且最后一笔落库完成后会自动补刷把 CustomZ 合并进来。
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []store.FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Sent Messages", DisplayName: "已发送", SpecialUse: "sent", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Drafts", DisplayName: "草稿箱", SpecialUse: "drafts", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Junk", DisplayName: "垃圾邮件", SpecialUse: "junk", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "CustomZ", DisplayName: "CustomZ", Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	app.loadCachedAccountView(acc.ID)
	app.mu.Lock()
	midMemNames := uiFolderNames(app.state.Accounts[0].Folders)
	app.mu.Unlock()
	if !slices.Equal(midMemNames, []string{"INBOX", "Drafts", "Junk", "Sent Messages"}) {
		t.Fatalf("in-flight loadCachedAccountView must NOT overwrite memory drag order, got %v", midMemNames)
	}

	close(gate)
	app.waitFolderOrderSaves()
	app.waitFolderOrderReloads()

	mu.Lock()
	if len(savedOrders) != 2 {
		mu.Unlock()
		t.Fatalf("expected 2 serialized saves, got %d", len(savedOrders))
	}
	mu.Unlock()

	wantPersisted := []string{"INBOX", "Drafts", "Junk", "Sent Messages", "CustomZ"}
	app.mu.Lock()
	afterReloadMem := uiFolderNames(app.state.Accounts[0].Folders)
	app.mu.Unlock()
	if !slices.Equal(afterReloadMem, wantPersisted) {
		t.Fatalf("expected pending reload after last save to merge CustomZ + new order: got %v, want %v", afterReloadMem, wantPersisted)
	}

	persisted, err := db.ListFolders(acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	gotPersisted := make([]string, 0, len(persisted))
	for _, f := range persisted {
		gotPersisted = append(gotPersisted, f.Name)
	}
	if !slices.Equal(gotPersisted, wantPersisted) {
		t.Fatalf("persisted order after serialized drags + new folder: got %v, want %v", gotPersisted, wantPersisted)
	}

	// 2. 不同父组连拖：第一组写失败、第二组写成功，最后一笔结算后仍必须回读恢复第一组权威状态（不能被第二组代次掩盖）。
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []store.FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Sent Messages", DisplayName: "已发送", SpecialUse: "sent", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Drafts", DisplayName: "草稿箱", SpecialUse: "drafts", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Junk", DisplayName: "垃圾邮件", SpecialUse: "junk", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "CustomZ", DisplayName: "CustomZ", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "CustomZ/A", DisplayName: "A", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "CustomZ/B", DisplayName: "B", Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	app.loadCachedAccountView(acc.ID)

	failFirst := 0
	app.saveFolderOrderFn = func(accountID, parentKey string, orderedNames []string) error {
		failFirst++
		if failFirst == 1 {
			return errors.New("top-level save failed")
		}
		return db.SaveFolderOrder(accountID, parentKey, orderedNames)
	}
	if !app.reorderFolder(acc.ID, "Sent Messages", "INBOX", true) {
		t.Fatalf("top-level drag expected to move in memory")
	}
	if !app.reorderFolder(acc.ID, "CustomZ/B", "CustomZ/A", false) {
		t.Fatalf("nested sibling drag expected to move in memory")
	}
	app.waitFolderOrderSaves()
	app.waitFolderOrderReloads()

	app.mu.Lock()
	curNames := uiFolderNames(app.state.Accounts[0].Folders)
	toast := app.pendingToast
	app.mu.Unlock()
	wantMixed := []string{"INBOX", "Drafts", "Junk", "Sent Messages", "CustomZ", "CustomZ/B", "CustomZ/A"}
	if !slices.Equal(curNames, wantMixed) {
		t.Fatalf("expected failed first group rolled back while second group persisted: got %v, want %v", curNames, wantMixed)
	}
	if toast == "" {
		t.Fatalf("expected error toast on folder order save failure")
	}

	// 3. 当前选中目录消失 & 列表为空时：不保留旧视图，清空选中状态，且仅设置 pendingListScrollReset（不锁外改控件）。
	app.mu.Lock()
	app.state.SelectFolder(acc.ID, "Drafts")
	app.state.SelectedEmailKey = "stale-key"
	app.pendingListScrollReset = false
	app.mu.Unlock()
	if err := db.ReconcileFolders(acc.ID, acc.Provider, nil, true); err != nil {
		t.Fatal(err)
	}
	app.loadCachedAccountView(acc.ID)
	app.mu.Lock()
	defer app.mu.Unlock()
	if len(app.state.Accounts[0].Folders) != 0 || app.state.SelectedFolder != "" || app.state.SelectedEmailKey != "" || !app.pendingListScrollReset {
		t.Fatalf("expected empty folder list to clear stale view and flag UI scroll reset: folders=%d selFolder=%q selEmail=%q reset=%v",
			len(app.state.Accounts[0].Folders), app.state.SelectedFolder, app.state.SelectedEmailKey, app.pendingListScrollReset)
	}
	_ = time.Second
}

func TestNestedFolderCollapseAndDragIntegration(t *testing.T) {
	acc := &sample.Account{
		ID:       "acc-collapse",
		Provider: "qq",
		Email:    "u@foxmail.com",
		Enabled:  true,
		Folders: []*sample.Folder{
			{Name: "INBOX", DisplayName: "收件箱", DisplayParent: "", DisplayDepth: 0},
			{Name: "Sent Messages", DisplayName: "已发送", SpecialUse: "sent", DisplayParent: "", DisplayDepth: 0},
			{Name: "其他文件夹", DisplayName: "其他文件夹", NoSelect: true, DisplayParent: "", DisplayDepth: 0},
			{Name: "其他文件夹/订阅", DisplayName: "订阅", DisplayParent: "其他文件夹", DisplayDepth: 1},
			{Name: "其他文件夹/工作", DisplayName: "工作", DisplayParent: "其他文件夹", DisplayDepth: 1},
			{Name: "其他文件夹/工作/项目A", DisplayName: "项目A", DisplayParent: "其他文件夹/工作", DisplayDepth: 2},
		},
	}
	st := &State{Accounts: []*sample.Account{acc}}

	// 默认折叠：「其他文件夹」初始折叠，隐藏所有后代，且 SubtreeEndName 保留完整子树末行供折叠态插入线定位；
	// 当当前选中项落在隐藏子树内时，父节点标出 HasSelectedDescendant=true。
	collapsed := VisibleSidebarFolders(acc.Folders, "其他文件夹/工作/项目A", func(name string) bool {
		return st.IsFolderCollapsed(acc.ID, name)
	})
	if len(collapsed) != 3 {
		t.Fatalf("expected 3 visible entries by default when 其他文件夹 collapsed, got %d", len(collapsed))
	}
	if !collapsed[2].HasChildren || !collapsed[2].Collapsed || !collapsed[2].HasSelectedDescendant || collapsed[2].SubtreeEndName != "其他文件夹/工作/项目A" {
		t.Fatalf("expected default collapsed entry with selected descendant & subtree tail, got %+v", collapsed[2])
	}

	// 折叠状态下把「已发送」拖到「其他文件夹」后面：ValidateFolderDrop 返回子树末行，与折叠条目 SubtreeEndName 精确匹配。
	spec, ok := ValidateFolderDrop(acc, "Sent Messages", "其他文件夹", true)
	if !ok || spec.LineRowName != collapsed[2].SubtreeEndName {
		t.Fatalf("expected drop preview line to match collapsed subtree tail, spec=%+v tail=%q", spec, collapsed[2].SubtreeEndName)
	}
	// 折叠状态下拖动「其他文件夹」到「收件箱」后：整棵子树一起移动且折叠状态保留。
	if _, _, moved := st.ReorderFolder(acc.ID, "其他文件夹", "INBOX", true); !moved {
		t.Fatalf("expected collapsed parent move to succeed")
	}
	wantFull := []string{"INBOX", "其他文件夹", "其他文件夹/订阅", "其他文件夹/工作", "其他文件夹/工作/项目A", "Sent Messages"}
	if !slices.Equal(uiFolderNames(acc.Folders), wantFull) {
		t.Fatalf("expected entire collapsed subtree moved together, got %v", uiFolderNames(acc.Folders))
	}
	if !st.IsFolderCollapsed(acc.ID, "其他文件夹") {
		t.Fatalf("expected collapse state preserved across drag reorder")
	}

	// 展开「其他文件夹」：直接子项可见，嵌套孙级父节点「工作」仍默认折叠并标出 HasSelectedDescendant=true。
	if st.ToggleFolderCollapsed(acc.ID, "其他文件夹") {
		t.Fatalf("expected first toggle to expand 其他文件夹")
	}
	expandedOne := VisibleSidebarFolders(acc.Folders, "其他文件夹/工作/项目A", func(name string) bool {
		return st.IsFolderCollapsed(acc.ID, name)
	})
	if len(expandedOne) != 5 || !expandedOne[3].HasChildren || !expandedOne[3].Collapsed || !expandedOne[3].HasSelectedDescendant {
		t.Fatalf("expected 5 entries with nested 工作 still collapsed and indicating selected descendant, got %+v", expandedOne)
	}

	// 再展开「工作」：全部 6 项可见。
	if st.ToggleFolderCollapsed(acc.ID, "其他文件夹/工作") {
		t.Fatalf("expected toggle to expand 其他文件夹/工作")
	}
	expandedAll := VisibleSidebarFolders(acc.Folders, "其他文件夹/工作/项目A", func(name string) bool {
		return st.IsFolderCollapsed(acc.ID, name)
	})
	if len(expandedAll) != 6 {
		t.Fatalf("expected all 6 entries visible after expanding both levels, got %d", len(expandedAll))
	}

	// 再次切换「其他文件夹」回到折叠。
	if !st.ToggleFolderCollapsed(acc.ID, "其他文件夹") {
		t.Fatalf("expected toggle to collapse 其他文件夹 again")
	}
}

func TestProviderIconsDecodeAndRender(t *testing.T) {
	for _, id := range []string{"gmail", "outlook", "qq", "163"} {
		src := ProviderIcon(id)
		if src == nil {
			t.Fatalf("expected non-nil ProviderIcon for %q", id)
		}
		w, h := ui.ImageSize(src)
		if w <= 0 || h <= 0 {
			t.Fatalf("expected positive dimensions for %q, got %vx%v", id, w, h)
		}
	}
	if ProviderIcon("unknown") != nil {
		t.Fatalf("expected nil ProviderIcon for unknown provider")
	}
	img := ui.Render(func(c *ui.Context) {
		ui.Row(c).Gap(8).Padding(8).Children(func() {
			renderProviderIcon(c, "gmail", 32)
			renderProviderIcon(c, "outlook", 32)
			renderProviderIcon(c, "qq", 32)
			renderProviderIcon(c, "163", 32)
		})
	}, 200, 48, 2)
	if img == nil || img.Bounds().Dx() == 0 {
		t.Fatalf("expected rendered provider icon strip")
	}
}

func TestReadBeforeWriteHistoryDedupAccountSwitchAndRecheckIsolation(t *testing.T) {
	dir := t.TempDir()
	secrets := macos.NewMemorySecretStore()
	db, err := store.OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	accA, _, err := db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "a@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pwA", secrets)
	if err != nil {
		t.Fatal(err)
	}
	accB, _, err := db.AddAccount(store.AccountRecord{
		Provider: "163", Email: "b@163.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pwB", secrets)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ReconcileFolders(accA.ID, accA.Provider, []store.FolderRecord{
		{AccountID: accA.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 10, UnreadCount: 1, UnreadKnown: true, Delimiter: "/", DelimiterKnown: true},
		{AccountID: accA.ID, Name: "Drafts", DisplayName: "草稿箱", SpecialUse: "drafts", UIDValidity: 20, Delimiter: "/", DelimiterKnown: true},
		{AccountID: accA.ID, Name: "Junk", DisplayName: "垃圾邮件", SpecialUse: "junk", UIDValidity: 30, Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := db.ReconcileFolders(accB.ID, accB.Provider, []store.FolderRecord{
		{AccountID: accB.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 40, UnreadCount: 2, UnreadKnown: true, Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	msgA1 := store.MessageIdentity{AccountID: accA.ID, FolderName: "INBOX", UIDValidity: 10, UID: 1}
	msgA2 := store.MessageIdentity{AccountID: accA.ID, FolderName: "INBOX", UIDValidity: 10, UID: 2}
	msgDraft := store.MessageIdentity{AccountID: accA.ID, FolderName: "Drafts", UIDValidity: 20, UID: 1}
	if err := db.UpsertMessageHeaders([]store.MessageRecord{
		{Identity: msgA1, FromName: "A1", Subject: "First", ReceivedAt: time.Now().Add(-time.Minute), Unread: true},
		{Identity: msgDraft, FromName: "DraftOld", Subject: "Old Draft", ReceivedAt: time.Now(), Unread: false},
	}); err != nil {
		t.Fatal(err)
	}

	prefs := store.NewPrefsStore(filepath.Join(dir, "prefs"))
	app := NewApp(prefs, db, secrets, netx.NewDialer())

	// 1. 读先写后：loadCachedAccountView 读库后、提交前发生一次拖动并迅速写盘结束（队列排空），
	// 旧读检测到过期且 inFlight==0 后必须立刻合并重读，拿到最新目录 NewAfterDrag 与新顺序。
	injected := false
	app.onAfterLoadFoldersDB = func(accountID string) {
		if injected || accountID != accA.ID {
			return
		}
		injected = true
		if !app.reorderFolder(accA.ID, "Junk", "INBOX", true) {
			t.Errorf("reorder during read failed")
		}
		app.waitFolderOrderSaves()
		_ = db.ReconcileFolders(accA.ID, accA.Provider, []store.FolderRecord{
			{AccountID: accA.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 10, UnreadCount: 1, UnreadKnown: true, Delimiter: "/", DelimiterKnown: true},
			{AccountID: accA.ID, Name: "Drafts", DisplayName: "草稿箱", SpecialUse: "drafts", UIDValidity: 20, Delimiter: "/", DelimiterKnown: true},
			{AccountID: accA.ID, Name: "Junk", DisplayName: "垃圾邮件", SpecialUse: "junk", UIDValidity: 30, Delimiter: "/", DelimiterKnown: true},
			{AccountID: accA.ID, Name: "NewAfterDrag", DisplayName: "NewAfterDrag", Delimiter: "/", DelimiterKnown: true},
		}, true)
	}
	app.loadCachedAccountView(accA.ID)
	app.onAfterLoadFoldersDB = nil

	app.mu.Lock()
	gotAfterRBW := uiFolderNames(app.state.Accounts[0].Folders)
	app.mu.Unlock()
	wantAfterRBW := []string{"INBOX", "Junk", "Drafts", "NewAfterDrag"}
	if !slices.Equal(gotAfterRBW, wantAfterRBW) {
		t.Fatalf("read-before-write failed to merge reload: got %v, want %v", gotAfterRBW, wantAfterRBW)
	}

	// 2. 历史浏览叠加完整补刷：
	//   - PendingNew 中仍存在于 DB 的新邮件在历史浏览期继续留在 PendingNew 且不混入可见 Emails（防列表跳动）；
	//   - 服务器已删除的 PendingNew 邮件与旧 UIDVALIDITY 条目必须被剔除（防 FlushPendingNew 复活已删邮件）；
	//   - 用户回顶触发 FlushPendingNew 时只插入有效存活项且无重复。
	msgA3 := store.MessageIdentity{AccountID: accA.ID, FolderName: "INBOX", UIDValidity: 10, UID: 3}
	if err := db.UpsertMessageHeaders([]store.MessageRecord{
		{Identity: msgA2, FromName: "A2", Subject: "Second", ReceivedAt: time.Now().Add(-10 * time.Second), Unread: true},
		{Identity: msgA3, FromName: "A3", Subject: "ThirdWillBeDeleted", ReceivedAt: time.Now(), Unread: true},
	}); err != nil {
		t.Fatal(err)
	}
	app.mu.Lock()
	app.state.SelectAccount(accA.ID)
	app.listScrollSnapshotY = 200
	app.mu.Unlock()
	app.handleBackgroundSyncEvent(msync.SyncEvent{
		AccountID:     accA.ID,
		FolderName:    "INBOX",
		NewUIDs:       []uint32{2, 3},
		UnreadCount:   3,
		UnreadKnown:   true,
		FoldersSynced: true,
	})
	app.mu.Lock()
	if len(app.state.PendingNew) != 2 {
		app.mu.Unlock()
		t.Fatalf("expected 2 emails buffered in PendingNew during history browse, got %d", len(app.state.PendingNew))
	}
	// 注入一条旧 UIDVALIDITY=9 的残留待刷项，模拟代次切换或跨代残留。
	app.state.PendingNew = append(app.state.PendingNew, &sample.Email{
		Key: sample.MessageKey{AccountID: accA.ID, FolderName: "INBOX", UIDValidity: 9, UID: 99},
	})
	app.mu.Unlock()

	// 模拟 msgA3 已在服务器被删除，仅剩 msgA1 与 msgA2。
	if _, err := db.RemoveMissingUIDsInRange(accA.ID, "INBOX", 10, 1, 3, map[uint32]bool{1: true, 2: true}); err != nil {
		t.Fatal(err)
	}

	app.loadCachedAccountView(accA.ID)
	app.mu.Lock()
	pendingAfterReload := len(app.state.PendingNew)
	visibleDuringHistory := len(app.state.Accounts[0].Inbox().Emails)
	var survivingUID uint32
	if pendingAfterReload == 1 {
		survivingUID = app.state.PendingNew[0].Key.UID
	}
	app.mu.Unlock()
	if pendingAfterReload != 1 || survivingUID != 2 || visibleDuringHistory != 1 {
		t.Fatalf("expected history reload to keep msgA2 in PendingNew (drop deleted msgA3 & stale UIDValidity) without shifting visible list: pending=%d uid=%d visible=%d",
			pendingAfterReload, survivingUID, visibleDuringHistory)
	}

	// 用户回顶触发 FlushPendingNew：仅把存活的 msgA2 插入顶部，不复活 msgA3，也不重复插入。
	app.mu.Lock()
	flushed := app.state.FlushPendingNew()
	inboxEmails := len(app.state.Accounts[0].Inbox().Emails)
	app.mu.Unlock()
	if flushed != 1 || inboxEmails != 2 {
		t.Fatalf("expected FlushPendingNew to insert only surviving msgA2 once: flushed=%d emails=%d", flushed, inboxEmails)
	}

	// 3. 真正查库期间切账户：applyHistorySafeFolderUpdate 开始查库时仍选中 A，查库中切换到 B，
	// 解除阻塞后不得把 A 的未读数 99 写到 B 的当前目录。
	app.mu.Lock()
	app.state.SelectAccount(accA.ID)
	app.listScrollSnapshotY = 200
	app.mu.Unlock()

	histEntered := make(chan struct{})
	histRelease := make(chan struct{})
	app.onAfterHistoryDB = func(accountID string) {
		close(histEntered)
		<-histRelease
	}
	histDone := make(chan struct{})
	go func() {
		defer close(histDone)
		app.applyHistorySafeFolderUpdate(msync.SyncEvent{
			AccountID:   accA.ID,
			FolderName:  "INBOX",
			NewUIDs:     []uint32{2},
			UnreadCount: 99,
			UnreadKnown: true,
		})
	}()
	<-histEntered
	app.mu.Lock()
	app.state.SelectAccount(accB.ID)
	app.mu.Unlock()
	close(histRelease)
	<-histDone
	app.onAfterHistoryDB = nil

	app.mu.Lock()
	bUnread := app.state.Accounts[1].Inbox().UnreadCount
	app.mu.Unlock()
	if bUnread != 2 {
		t.Fatalf("expected account B unread unchanged at 2 after mid-query switch, got %d", bUnread)
	}

	// 4. 历史分支查库期间发生拖拽且写队列已排空：必须安排异步补刷（不能滞留在无人消费的 folderReloadPending）。
	app.mu.Lock()
	app.state.SelectAccount(accA.ID)
	app.listScrollSnapshotY = 200
	app.mu.Unlock()
	histDragDone := false
	app.onAfterHistoryDB = func(accountID string) {
		if histDragDone {
			return
		}
		histDragDone = true
		if !app.reorderFolder(accA.ID, "Drafts", "INBOX", true) {
			t.Errorf("reorder during history read failed")
		}
		app.waitFolderOrderSaves()
		_ = db.ReconcileFolders(accA.ID, accA.Provider, []store.FolderRecord{
			{AccountID: accA.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 10, UnreadCount: 1, UnreadKnown: true, Delimiter: "/", DelimiterKnown: true},
			{AccountID: accA.ID, Name: "Drafts", DisplayName: "草稿箱", SpecialUse: "drafts", UIDValidity: 20, Delimiter: "/", DelimiterKnown: true},
			{AccountID: accA.ID, Name: "Junk", DisplayName: "垃圾邮件", SpecialUse: "junk", UIDValidity: 30, Delimiter: "/", DelimiterKnown: true},
			{AccountID: accA.ID, Name: "NewAfterDrag", DisplayName: "NewAfterDrag", Delimiter: "/", DelimiterKnown: true},
			{AccountID: accA.ID, Name: "HistAdded", DisplayName: "HistAdded", Delimiter: "/", DelimiterKnown: true},
		}, true)
	}
	app.applyHistorySafeFolderUpdate(msync.SyncEvent{
		AccountID:     accA.ID,
		FolderName:    "INBOX",
		NewUIDs:       []uint32{2},
		UnreadCount:   2,
		UnreadKnown:   true,
		FoldersSynced: true,
	})
	app.onAfterHistoryDB = nil
	app.waitFolderOrderReloads()
	app.mu.Lock()
	gotAfterHistDrag := uiFolderNames(app.state.Accounts[0].Folders)
	app.mu.Unlock()
	if !slices.Contains(gotAfterHistDrag, "HistAdded") || gotAfterHistDrag[1] != "Drafts" {
		t.Fatalf("expected history branch drained-drag reload to apply Drafts order & HistAdded, got %v", gotAfterHistDrag)
	}

	// 5. 并发双读防旧快照覆盖：读 A 先读到旧目录 NewAfterDrag 后停在提交前，期间 DB 移除 NewAfterDrag 且并发读 B 到来，
	// 释放读 A 后最终内存不得把已删除目录 NewAfterDrag 写回。
	readAEntered := make(chan struct{})
	readARelease := make(chan struct{})
	var readAHookCount atomic.Int32
	app.onAfterLoadFoldersDB = func(accountID string) {
		if accountID == accA.ID && readAHookCount.Add(1) == 1 {
			close(readAEntered)
			<-readARelease
		}
	}
	var concWG sync.WaitGroup
	concWG.Add(1)
	go func() {
		defer concWG.Done()
		app.loadCachedAccountView(accA.ID)
	}()
	<-readAEntered
	if err := db.ReconcileFolders(accA.ID, accA.Provider, []store.FolderRecord{
		{AccountID: accA.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 10, UnreadCount: 1, UnreadKnown: true, Delimiter: "/", DelimiterKnown: true},
		{AccountID: accA.ID, Name: "Drafts", DisplayName: "草稿箱", SpecialUse: "drafts", UIDValidity: 20, Delimiter: "/", DelimiterKnown: true},
		{AccountID: accA.ID, Name: "Junk", DisplayName: "垃圾邮件", SpecialUse: "junk", UIDValidity: 30, Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	concWG.Add(1)
	go func() {
		defer concWG.Done()
		app.loadCachedAccountView(accA.ID)
	}()
	// 等待并发读 B 登记为 dirty 并进入等待后再放行读 A。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		app.mu.Lock()
		dirty := app.accountLoadDirty[accA.ID]
		app.mu.Unlock()
		if dirty {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(readARelease)
	concWG.Wait()
	app.onAfterLoadFoldersDB = nil

	app.mu.Lock()
	gotAfterConc := uiFolderNames(app.state.Accounts[0].Folders)
	app.mu.Unlock()
	if slices.Contains(gotAfterConc, "NewAfterDrag") || slices.Contains(gotAfterConc, "HistAdded") {
		t.Fatalf("stale concurrent read A must NOT resurrect deleted folders, got %v", gotAfterConc)
	}

	// 6. 待核验目录（NoSelect->可选恢复）隔离旧邮件缓存，且后台目录消失只入队主线程 WebView 清屏、受 BodyLoadGen 保护。
	if err := db.ReconcileFolders(accA.ID, accA.Provider, []store.FolderRecord{
		{AccountID: accA.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: accA.ID, Name: "Drafts", DisplayName: "草稿箱", NoSelect: true, Delimiter: "/", DelimiterKnown: true},
		{AccountID: accA.ID, Name: "Junk", DisplayName: "垃圾邮件", SpecialUse: "junk", Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := db.ReconcileFolders(accA.ID, accA.Provider, []store.FolderRecord{
		{AccountID: accA.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: accA.ID, Name: "Drafts", DisplayName: "草稿箱", SpecialUse: "drafts", NoSelect: false, Delimiter: "/", DelimiterKnown: true},
		{AccountID: accA.ID, Name: "Junk", DisplayName: "垃圾邮件", SpecialUse: "junk", Delimiter: "/", DelimiterKnown: true},
		{AccountID: accA.ID, Name: "TempVanish", DisplayName: "TempVanish", Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	app.loadCachedAccountView(accA.ID)
	app.mu.Lock()
	var draftsUI *sample.Folder
	for _, f := range app.state.Accounts[0].Folders {
		if f.Name == "Drafts" {
			draftsUI = f
			break
		}
	}
	app.mu.Unlock()
	if draftsUI == nil || !draftsUI.NeedsRecheck || len(draftsUI.Emails) != 0 {
		t.Fatalf("expected NeedsRecheck folder to isolate stale cached emails until verified, got %+v", draftsUI)
	}

	// 选中 TempVanish 后由后台移除，验证清屏动作被延迟到主线程队列且过期 BodyLoadGen 不会误清。
	app.mu.Lock()
	app.state.SelectFolder(accA.ID, "TempVanish")
	app.mu.Unlock()
	if err := db.ReconcileFolders(accA.ID, accA.Provider, []store.FolderRecord{
		{AccountID: accA.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: accA.ID, Name: "Drafts", DisplayName: "草稿箱", SpecialUse: "drafts", NoSelect: false, Delimiter: "/", DelimiterKnown: true},
		{AccountID: accA.ID, Name: "Junk", DisplayName: "垃圾邮件", SpecialUse: "junk", Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	var flushedActions []pendingReaderAction
	app.onFlushReaderAction = func(act pendingReaderAction) {
		flushedActions = append(flushedActions, act)
	}
	app.loadCachedAccountView(accA.ID)
	app.mu.Lock()
	queued := app.pendingReaderAction
	app.mu.Unlock()
	if queued == nil || queued.kind != readerActionClear {
		t.Fatalf("expected background selection reset to queue UI-thread reader clear, got %+v", queued)
	}
	// 模拟主线程在 flush 前抢先选中另一封邮件（递增 BodyLoadGen），旧清屏动作必须被丢弃。
	app.mu.Lock()
	app.state.BeginSelectEmail(&sample.Email{Key: sample.MessageKey{AccountID: accA.ID, FolderName: "INBOX", UIDValidity: 10, UID: 1}})
	app.mu.Unlock()
	app.flushPendingReaderOnUI()
	if len(flushedActions) != 0 {
		t.Fatalf("expected stale queued reader clear to be dropped after BodyLoadGen bump, got %+v", flushedActions)
	}
	app.onFlushReaderAction = nil

	// 7. 退出态叠加真实在途写盘：落库任务完成且存在 folderReloadPending 时，绝不再启动补刷且 waitFolderOrderSaves 正常返回。
	saveEntered := make(chan struct{})
	saveRelease := make(chan struct{})
	app.saveFolderOrderFn = func(accountID, parentKey string, orderedNames []string) error {
		close(saveEntered)
		<-saveRelease
		return nil
	}
	var reloadStarts atomic.Int32
	app.onAccountReloadStart = func(accountID string) {
		reloadStarts.Add(1)
	}
	if !app.reorderFolder(accA.ID, "Drafts", "INBOX", true) {
		t.Fatalf("expected reorderFolder to enqueue real in-flight save job")
	}
	<-saveEntered
	app.mu.Lock()
	app.folderReloadPending[accA.ID] = true
	app.quitting = true
	app.mu.Unlock()
	close(saveRelease)
	app.waitFolderOrderSaves()
	app.waitFolderOrderReloads()
	if reloadStarts.Load() != 0 {
		t.Fatalf("expected 0 reload invocations while quitting, got %d", reloadStarts.Load())
	}
}

func TestHistoryIncrementalStaleSnapshotUIDValidityAndFullSelectionChecks(t *testing.T) {
	dir := t.TempDir()
	db, err := store.OpenDB(filepath.Join(dir, "mailo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	secrets := macos.NewMemorySecretStore()
	accA, _, err := db.AddAccount(store.AccountRecord{
		Provider: "gmail", Email: "hist@gmail.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw", secrets)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ReconcileFolders(accA.ID, accA.Provider, []store.FolderRecord{
		{AccountID: accA.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 10, UnreadCount: 1, UnreadKnown: true, Delimiter: "/", DelimiterKnown: true},
		{AccountID: accA.ID, Name: "OldDir", DisplayName: "OldDir", Delimiter: "/", DelimiterKnown: true},
		{AccountID: accA.ID, Name: "Drafts", DisplayName: "草稿箱", SpecialUse: "drafts", UIDValidity: 30, Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	msg1 := store.MessageIdentity{AccountID: accA.ID, FolderName: "INBOX", UIDValidity: 10, UID: 1}
	msg2 := store.MessageIdentity{AccountID: accA.ID, FolderName: "INBOX", UIDValidity: 10, UID: 2}
	msgDraft := store.MessageIdentity{AccountID: accA.ID, FolderName: "Drafts", UIDValidity: 30, UID: 7}
	if err := db.UpsertMessageHeaders([]store.MessageRecord{
		{Identity: msg1, FromName: "F1", Subject: "Sub1", ReceivedAt: time.Now().Add(-time.Minute), Unread: true},
		{Identity: msg2, FromName: "F2", Subject: "Sub2", ReceivedAt: time.Now(), Unread: true},
		{Identity: msgDraft, FromName: "D", Subject: "Draft1", ReceivedAt: time.Now(), Unread: false},
	}); err != nil {
		t.Fatal(err)
	}

	prefs := store.NewPrefsStore(filepath.Join(dir, "prefs"))
	app := NewApp(prefs, db, secrets, netx.NewDialer())

	// 1. 历史增量事件 A 与完整重载 B 共享账户刷新代次：
	//    A 读到包含 OldDir 的旧快照后停在 onAfterHistoryDB，期间 DB 删除 OldDir 并跑完完整重载 B，
	//    放行 A 后不得把已删除目录 OldDir 写回内存。
	app.mu.Lock()
	app.state.SelectAccount(accA.ID)
	app.listScrollSnapshotY = 200
	app.mu.Unlock()

	histEntered := make(chan struct{})
	histRelease := make(chan struct{})
	app.onAfterHistoryDB = func(accountID string) {
		close(histEntered)
		<-histRelease
	}
	histDone := make(chan struct{})
	go func() {
		defer close(histDone)
		app.applyHistorySafeFolderUpdate(msync.SyncEvent{
			AccountID:     accA.ID,
			FolderName:    "INBOX",
			UIDValidity:   10,
			NewUIDs:       []uint32{2},
			UnreadCount:   2,
			UnreadKnown:   true,
			FoldersSynced: true,
		})
	}()
	<-histEntered

	// DB 移除 OldDir 并完成完整重载 B（完成后 accountLoadActive 为 false，但 accountRefreshGen 已递增）。
	if err := db.ReconcileFolders(accA.ID, accA.Provider, []store.FolderRecord{
		{AccountID: accA.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 10, UnreadCount: 2, UnreadKnown: true, Delimiter: "/", DelimiterKnown: true},
		{AccountID: accA.ID, Name: "Drafts", DisplayName: "草稿箱", SpecialUse: "drafts", UIDValidity: 30, Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	app.loadCachedAccountView(accA.ID)

	close(histRelease)
	<-histDone
	app.onAfterHistoryDB = nil
	app.waitFolderOrderReloads()

	app.mu.Lock()
	gotFolders := uiFolderNames(app.state.Accounts[0].Folders)
	app.mu.Unlock()
	if slices.Contains(gotFolders, "OldDir") {
		t.Fatalf("stale history update must NOT resurrect deleted folder OldDir after full reload, got %v", gotFolders)
	}

	// 2. 完整回读按完整 MessageKey 校验当前选中邮件：
	//    INBOX 经历 UIDVALIDITY 重建（10 -> 20）且新代次仍有同号 UID 1 时，旧选中邮件、旧 BodyLoadGen 与已读计时必须全部失效并入队清屏。
	app.mu.Lock()
	app.listScrollSnapshotY = 0
	app.state.SelectFolder(accA.ID, "INBOX")
	firstEmail := app.state.Accounts[0].Inbox().Emails[0]
	genBefore := app.state.BeginSelectEmail(firstEmail)
	app.dwellDuration = 500 * time.Millisecond
	app.startDwellMarkReadLocked(nil, firstEmail, genBefore)
	app.mu.Unlock()

	if _, _, err := db.HandleUIDValidityChange(accA.ID, "INBOX", 20); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateFolderSyncState(accA.ID, "INBOX", 20, 1, true, 1, false); err != nil {
		t.Fatal(err)
	}
	newGenMsg1 := store.MessageIdentity{AccountID: accA.ID, FolderName: "INBOX", UIDValidity: 20, UID: 1}
	if err := db.UpsertMessageHeaders([]store.MessageRecord{
		{Identity: newGenMsg1, FromName: "NewGen", Subject: "NewGenUID1", ReceivedAt: time.Now(), Unread: true},
	}); err != nil {
		t.Fatal(err)
	}

	app.loadCachedAccountView(accA.ID)
	app.mu.Lock()
	selFolder := app.state.SelectedFolder
	selKey := app.state.SelectedEmailKey
	genAfter := app.state.BodyLoadGen
	dwellAfter := app.dwellTimer
	queuedAct := app.pendingReaderAction
	canCommitOld := app.state.CanCommitBody(genBefore, firstEmail.Key)
	app.mu.Unlock()
	if selFolder != "INBOX" || selKey != "" || genAfter <= genBefore || canCommitOld || dwellAfter != nil {
		t.Fatalf("expected UIDVALIDITY rebuild to clear stale email selection & cancel dwell: folder=%q key=%q gen=%d->%d canCommit=%v dwell=%v",
			selFolder, selKey, genBefore, genAfter, canCommitOld, dwellAfter)
	}
	if queuedAct == nil || queuedAct.kind != readerActionClear {
		t.Fatalf("expected reader clear queued on full-identity selection reset, got %+v", queuedAct)
	}

	// 3. 历史事件携带旧 UIDVALIDITY=10 删除 UID 1 时，绝不能误删新代次 UIDVALIDITY=20 的同号 UID 1。
	app.mu.Lock()
	app.listScrollSnapshotY = 200
	app.mu.Unlock()
	app.applyHistorySafeFolderUpdate(msync.SyncEvent{
		AccountID:   accA.ID,
		FolderName:  "INBOX",
		UIDValidity: 10,
		RemovedUIDs: []uint32{1},
	})
	app.waitFolderOrderReloads()
	app.mu.Lock()
	inboxEmails := app.state.Accounts[0].Inbox().Emails
	app.mu.Unlock()
	if len(inboxEmails) != 1 || inboxEmails[0].Key.UIDValidity != 20 || inboxEmails[0].Key.UID != 1 {
		t.Fatalf("stale UIDVALIDITY=10 removal must NOT touch UIDVALIDITY=20 UID 1, got %+v", inboxEmails)
	}

	// 4. 目录进入 NeedsRecheck 时同样撤销原选中邮件并入队清屏。
	app.mu.Lock()
	app.state.SelectFolder(accA.ID, "Drafts")
	draftEmail := app.state.CurrentFolder().Emails[0]
	draftGen := app.state.BeginSelectEmail(draftEmail)
	app.mu.Unlock()
	if err := db.ReconcileFolders(accA.ID, accA.Provider, []store.FolderRecord{
		{AccountID: accA.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 20, Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := db.ReconcileFolders(accA.ID, accA.Provider, []store.FolderRecord{
		{AccountID: accA.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 20, Delimiter: "/", DelimiterKnown: true},
		{AccountID: accA.ID, Name: "Drafts", DisplayName: "草稿箱", SpecialUse: "drafts", Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	app.loadCachedAccountView(accA.ID)
	app.mu.Lock()
	if app.state.SelectedEmailKey != "" || app.state.BodyLoadGen <= draftGen {
		app.mu.Unlock()
		t.Fatalf("expected NeedsRecheck transition to clear selected email and bump BodyLoadGen")
	}
	app.mu.Unlock()
}

func TestHTMLDwellStartsOnlyAfterUIShowAndNoRestartOnRerender(t *testing.T) {
	dir := t.TempDir()
	db, err := store.OpenDB(filepath.Join(dir, "mailo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	secrets := macos.NewMemorySecretStore()
	acc, _, err := db.AddAccount(store.AccountRecord{
		Provider: "gmail", Email: "dwell@gmail.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw", secrets)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []store.FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 11, UnreadCount: 1, UnreadKnown: true, Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	msgID := store.MessageIdentity{AccountID: acc.ID, FolderName: "INBOX", UIDValidity: 11, UID: 1}
	if err := db.UpsertMessageHeaders([]store.MessageRecord{
		{Identity: msgID, FromName: "Sender", Subject: "HTML Mail", ReceivedAt: time.Now(), Unread: true},
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveMessageBody(msgID, "hello html", "<p>hello html</p>", "hello html", nil, nil); err != nil {
		t.Fatal(err)
	}

	prefs := store.NewPrefsStore(filepath.Join(dir, "prefs"))
	app := NewApp(prefs, db, secrets, netx.NewDialer())
	app.mu.Lock()
	app.dwellDuration = 80 * time.Millisecond
	app.windowActive = true
	app.state.SelectAccount(acc.ID)
	em := app.state.Accounts[0].Inbox().Emails[0]
	gen := app.state.BeginSelectEmail(em)
	app.mu.Unlock()

	// 异步加载缓存 HTML 正文（入队 pendingReaderAction，但不应立即启动已读计时）。
	app.loadRealBodyAsync(em, gen)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		app.mu.Lock()
		queued := app.pendingReaderAction != nil
		app.mu.Unlock()
		if queued {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 刻意延迟主线程消费超过 2 倍 dwellDuration：正文尚未 Show 前必须保持未读且不创建计时器。
	time.Sleep(180 * time.Millisecond)
	app.mu.Lock()
	unreadBeforeShow := em.Unread
	timerBeforeShow := app.dwellTimer
	app.mu.Unlock()
	if !unreadBeforeShow || timerBeforeShow != nil {
		t.Fatalf("HTML dwell timer must NOT start before UI Show: unread=%v timer=%v", unreadBeforeShow, timerBeforeShow)
	}

	// 未创建阅读器时必须降级并保留未读状态。
	app.flushPendingReaderOnUI()
	app.mu.Lock()
	if app.dwellTimer != nil || app.state.BodyShownGen == gen || app.state.BodyHTMLMode || !em.Unread {
		app.mu.Unlock()
		t.Fatal("阅读器不可用时不应记录展示或标记已读")
	}
	// 模拟重新打开后收到当前正文的加载完成事件。
	gen = app.state.BeginSelectEmail(em)
	app.state.BodyLoading = false
	app.state.BodyHTMLMode = true
	app.queueReaderShowLocked(pendingReaderAction{kind: readerActionShow, gen: gen, key: em.Key, startDwell: true})
	app.pendingReaderAction = nil
	app.mu.Unlock()
	app.finishHTMLLoad(gen, em.Key, true)
	marked := false
	deadline = time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		app.mu.Lock()
		if !em.Unread {
			marked = true
			app.mu.Unlock()
			break
		}
		app.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	if !marked {
		t.Fatalf("expected HTML email to be marked read after dwell duration following UI Show")
	}

	// 手动标回未读后模拟远程图片/主题重绘（同一 gen），不得重启已读计时再次自动标已读。
	app.mu.Lock()
	em.Unread = true
	app.mu.Unlock()
	app.finishHTMLLoad(gen, em.Key, true)
	time.Sleep(160 * time.Millisecond)
	app.mu.Lock()
	stillUnread := em.Unread
	app.mu.Unlock()
	if !stillUnread {
		t.Fatalf("remote-image or theme rerender on same BodyLoadGen must NOT restart dwell mark-read")
	}
}
