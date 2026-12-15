package store

import (
	"database/sql"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"mailo/internal/netx"
	"mailo/internal/platform/macos"
)

func folderNames(folders []FolderRecord) []string {
	out := make([]string, 0, len(folders))
	for _, f := range folders {
		out = append(out, f.Name)
	}
	return out
}

func TestFolderHierarchyGmailFlatteningDelimiterAndMissingParent(t *testing.T) {
	dir := t.TempDir()
	secrets := macos.NewMemorySecretStore()
	db, err := OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	gmail, _, err := db.AddAccount(AccountRecord{
		Provider: "gmail", Email: "u@gmail.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw", secrets)
	if err != nil {
		t.Fatal(err)
	}
	qq, _, err := db.AddAccount(AccountRecord{
		Provider: "qq", Email: "u@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw", secrets)
	if err != nil {
		t.Fatal(err)
	}

	// Gmail：隐藏顶层 \Noselect [Gmail]，提升直接子项，孙级深度减一，同级重名标记，缺父挂最近可见祖先，支持 NIL 与 "." 分隔符。
	if err := db.ReconcileFolders(gmail.ID, gmail.Provider, []FolderRecord{
		{AccountID: gmail.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: gmail.ID, Name: "[Gmail]", DisplayName: "[Gmail]", NoSelect: true, Delimiter: "/", DelimiterKnown: true},
		{AccountID: gmail.ID, Name: "[Gmail]/重要", DisplayName: "重要邮件", SpecialUse: "important", Delimiter: "/", DelimiterKnown: true},
		{AccountID: gmail.ID, Name: "[Gmail]/工作", DisplayName: "工作", Delimiter: "/", DelimiterKnown: true},
		{AccountID: gmail.ID, Name: "[Gmail]/工作/项目A", DisplayName: "项目A", Delimiter: "/", DelimiterKnown: true},
		{AccountID: gmail.ID, Name: "工作", DisplayName: "工作", Delimiter: "/", DelimiterKnown: true},
		{AccountID: gmail.ID, Name: "孤儿/子项", DisplayName: "子项", Delimiter: "/", DelimiterKnown: true},
		{AccountID: gmail.ID, Name: "有父", DisplayName: "有父", Delimiter: "/", DelimiterKnown: true},
		{AccountID: gmail.ID, Name: "有父/缺失中层/叶子", DisplayName: "叶子", Delimiter: "/", DelimiterKnown: true},
		{AccountID: gmail.ID, Name: "A/B", DisplayName: "A/B", Delimiter: "", DelimiterKnown: true},
		{AccountID: gmail.ID, Name: "点分", DisplayName: "点分", Delimiter: ".", DelimiterKnown: true},
		{AccountID: gmail.ID, Name: "点分.子项", DisplayName: "子项", Delimiter: ".", DelimiterKnown: true},
		{AccountID: gmail.ID, Name: "旧库未知/子节点", DisplayName: "子节点", DelimiterKnown: false},
	}, true); err != nil {
		t.Fatal(err)
	}

	got, err := db.ListFolders(gmail.ID)
	if err != nil {
		t.Fatal(err)
	}
	byName := make(map[string]FolderRecord, len(got))
	for _, f := range got {
		byName[f.Name] = f
	}
	if _, exists := byName["[Gmail]"]; exists {
		t.Fatalf("expected Gmail virtual container [Gmail] to be hidden")
	}
	if f := byName["[Gmail]/重要"]; f.DisplayParent != "" || f.DisplayDepth != 0 || !f.FlattenedFromVirtualRoot {
		t.Fatalf("expected [Gmail]/重要 flattened to top level, got %+v", f)
	}
	if f := byName["[Gmail]/工作/项目A"]; f.DisplayParent != "[Gmail]/工作" || f.DisplayDepth != 1 {
		t.Fatalf("expected grandchild depth=1 under [Gmail]/工作, got %+v", f)
	}
	if !byName["[Gmail]/工作"].DuplicateDisplayName || !byName["工作"].DuplicateDisplayName {
		t.Fatalf("expected duplicate top-level display name flagged: %+v vs %+v", byName["[Gmail]/工作"], byName["工作"])
	}
	if f := byName["孤儿/子项"]; f.DisplayParent != "" || f.DisplayDepth != 0 {
		t.Fatalf("expected orphan child attached to root without dropping, got %+v", f)
	}
	if f := byName["有父/缺失中层/叶子"]; f.DisplayParent != "有父" || f.DisplayDepth != 1 {
		t.Fatalf("expected missing middle parent attached to nearest visible ancestor 有父, got %+v", f)
	}
	if f := byName["A/B"]; f.DisplayParent != "" || f.DisplayDepth != 0 || f.DisplayName != "A/B" || !f.DelimiterKnown || f.Delimiter != "" {
		t.Fatalf("expected NIL delimiter folder A/B kept flat and whole, got %+v", f)
	}
	if f := byName["点分.子项"]; f.DisplayParent != "点分" || f.DisplayDepth != 1 {
		t.Fatalf("expected dot-delimited child under 点分, got %+v", f)
	}

	// 非 Gmail 服务商的同名可选目录 [Gmail] 不应被隐藏。
	if err := db.ReconcileFolders(qq.ID, qq.Provider, []FolderRecord{
		{AccountID: qq.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: qq.ID, Name: "[Gmail]", DisplayName: "[Gmail]", NoSelect: false, Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	qqGot, err := db.ListFolders(qq.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(folderNames(qqGot), "[Gmail]") {
		t.Fatalf("expected non-Gmail selectable [Gmail] folder preserved, got %v", folderNames(qqGot))
	}
}

func TestFolderDefaultSemanticOrderCustomOrderAndReconcile(t *testing.T) {
	dir := t.TempDir()
	secrets := macos.NewMemorySecretStore()
	db, err := OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	acc, _, err := db.AddAccount(AccountRecord{
		Provider: "163", Email: "u@163.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw", secrets)
	if err != nil {
		t.Fatal(err)
	}

	syncedAt := time.Now().Truncate(time.Second)
	initial := []FolderRecord{
		{AccountID: acc.ID, Name: "病毒文件夹", DisplayName: "病毒文件夹", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "已删除", DisplayName: "已删除", SpecialUse: "trash", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "垃圾邮件", DisplayName: "垃圾邮件", SpecialUse: "junk", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "草稿箱", DisplayName: "草稿箱", SpecialUse: "drafts", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "已发送", DisplayName: "已发送", SpecialUse: "sent", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true, UIDValidity: 42, UnreadCount: 7, UnreadKnown: true, OldestLoadedUID: 100, HasMore: true, SyncedAt: syncedAt},
	}
	if err := db.ReconcileFolders(acc.ID, acc.Provider, initial, true); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateFolderIncrementalState(acc.ID, "INBOX", 42, 999, 500); err != nil {
		t.Fatal(err)
	}

	got, err := db.ListFolders(acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantDefault := []string{"INBOX", "已发送", "草稿箱", "垃圾邮件", "已删除", "病毒文件夹"}
	if !slices.Equal(folderNames(got), wantDefault) {
		t.Fatalf("default semantic order mismatch: got %v, want %v", folderNames(got), wantDefault)
	}

	// 手动调整顺序（故意把 INBOX 放中间以验证 SaveFolderOrder 强制收件箱固定首位）。
	if err := db.SaveFolderOrder(acc.ID, "", []string{"病毒文件夹", "INBOX", "草稿箱", "已发送", "已删除", "垃圾邮件"}); err != nil {
		t.Fatal(err)
	}
	afterDrag, err := db.ListFolders(acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantCustom := []string{"INBOX", "病毒文件夹", "草稿箱", "已发送", "已删除", "垃圾邮件"}
	if !slices.Equal(folderNames(afterDrag), wantCustom) {
		t.Fatalf("custom order mismatch: got %v, want %v", folderNames(afterDrag), wantCustom)
	}

	// 验证 SaveFolderOrder 只写排序列，不覆盖同步游标、UIDVALIDITY 和未读状态。
	inbox, err := db.GetFolder(acc.ID, "INBOX")
	if err != nil || inbox == nil {
		t.Fatalf("GetFolder INBOX: %+v err=%v", inbox, err)
	}
	if inbox.UIDValidity != 42 || inbox.UnreadCount != 7 || !inbox.UnreadKnown || inbox.OldestLoadedUID != 100 || inbox.HighestModSeq != 999 || inbox.LastUIDNext != 500 {
		t.Fatalf("SaveFolderOrder clobbered sync state: %+v", inbox)
	}

	// 后续同步新增多个目录：已有顺序保持不动，新目录按语义→展示名→原路径稳定排序后追加到末尾。
	withNew := append(append([]FolderRecord(nil), initial...),
		FolderRecord{AccountID: acc.ID, Name: "自定义B", DisplayName: "自定义B", Delimiter: "/", DelimiterKnown: true},
		FolderRecord{AccountID: acc.ID, Name: "星标邮件", DisplayName: "星标邮件", SpecialUse: "flagged", Delimiter: "/", DelimiterKnown: true},
		FolderRecord{AccountID: acc.ID, Name: "自定义A", DisplayName: "自定义A", Delimiter: "/", DelimiterKnown: true},
	)
	if err := db.ReconcileFolders(acc.ID, acc.Provider, withNew, true); err != nil {
		t.Fatal(err)
	}
	afterAdd, err := db.ListFolders(acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantAfterAdd := []string{"INBOX", "病毒文件夹", "草稿箱", "已发送", "已删除", "垃圾邮件", "星标邮件", "自定义A", "自定义B"}
	if !slices.Equal(folderNames(afterAdd), wantAfterAdd) {
		t.Fatalf("reconcile append order mismatch: got %v, want %v", folderNames(afterAdd), wantAfterAdd)
	}
}

func TestFolderMissingHiddenPreservesCacheAndReappearance(t *testing.T) {
	dir := t.TempDir()
	secrets := macos.NewMemorySecretStore()
	db, err := OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	acc, _, err := db.AddAccount(AccountRecord{
		Provider: "qq", Email: "u@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw", secrets)
	if err != nil {
		t.Fatal(err)
	}

	if err := db.ReconcileFolders(acc.ID, acc.Provider, []FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 10, Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Work", DisplayName: "Work", UIDValidity: 20, Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Temp", DisplayName: "Temp", UIDValidity: 30, Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveFolderOrder(acc.ID, "", []string{"INBOX", "Temp", "Work"}); err != nil {
		t.Fatal(err)
	}

	// 在 Temp 下写入缓存邮件和待提交已读操作，确认隐藏目录时不会级联删除。
	msgID := MessageIdentity{AccountID: acc.ID, FolderName: "Temp", UIDValidity: 30, UID: 1}
	if err := db.UpsertMessageHeaders([]MessageRecord{{
		Identity: msgID, FromName: "A", Subject: "Preserve Me", ReceivedAt: time.Now(), Unread: true,
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.QueuePendingFlagOp(msgID, true); err != nil {
		t.Fatal(err)
	}

	// 完整成功 LIST 中 Temp 消失：仅标记隐藏，不删除邮件缓存和 pending_ops。
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Work", DisplayName: "Work", Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	visible, err := db.ListFolders(acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(folderNames(visible), []string{"INBOX", "Work"}) {
		t.Fatalf("expected Temp hidden from ListFolders, got %v", folderNames(visible))
	}
	hiddenRec, err := db.GetFolder(acc.ID, "Temp")
	if err != nil || hiddenRec == nil || !hiddenRec.Missing || hiddenRec.HasSortOrder {
		t.Fatalf("expected Temp marked missing with cleared sort_order, got %+v err=%v", hiddenRec, err)
	}
	msgs, _ := db.ListMessages(acc.ID, "Temp", 10)
	ops, _ := db.ListPendingFlagOps(acc.ID)
	if len(msgs) != 1 || len(ops) != 1 {
		t.Fatalf("expected cached messages and pending ops preserved on missing folder, msgs=%d ops=%d", len(msgs), len(ops))
	}

	// Temp 日后重新出现：恢复可见并作为新项追加到已定制同级末尾（排在 Work 之后）。
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Work", DisplayName: "Work", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Temp", DisplayName: "Temp", Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	reappeared, err := db.ListFolders(acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(folderNames(reappeared), []string{"INBOX", "Work", "Temp"}) {
		t.Fatalf("expected reappeared Temp appended to end of customized group, got %v", folderNames(reappeared))
	}
}

func TestEmptyNoSelectPlaceholdersHiddenUntilChildrenAppear(t *testing.T) {
	dir := t.TempDir()
	secrets := macos.NewMemorySecretStore()
	db, err := OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	acc, _, err := db.AddAccount(AccountRecord{
		Provider: "qq", Email: "u@foxmail.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw", secrets)
	if err != nil {
		t.Fatal(err)
	}

	// 空的 \Noselect 节点（包括只含空 \Noselect 子项的嵌套占位）在 ListFolders 中应自动隐藏，但数据库原记录保留。
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Sent Messages", DisplayName: "已发送", SpecialUse: "sent", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "其他文件夹", DisplayName: "其他文件夹", NoSelect: true, Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "空分组", DisplayName: "空分组", NoSelect: true, Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "空分组/空子分组", DisplayName: "空子分组", NoSelect: true, Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}

	visible, err := db.ListFolders(acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(folderNames(visible), []string{"INBOX", "Sent Messages"}) {
		t.Fatalf("expected empty NoSelect placeholders hidden, got %v", folderNames(visible))
	}
	rawOther, err := db.GetFolder(acc.ID, "其他文件夹")
	if err != nil || rawOther == nil || rawOther.Missing {
		t.Fatalf("expected raw DB row for 其他文件夹 preserved, got %+v err=%v", rawOther, err)
	}

	// 一旦同步到可选子文件夹，其他文件夹自动恢复展示并承托子项。
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Sent Messages", DisplayName: "已发送", SpecialUse: "sent", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "其他文件夹", DisplayName: "其他文件夹", NoSelect: true, Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "其他文件夹/QQ邮件订阅", DisplayName: "QQ邮件订阅", Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	withChild, err := db.ListFolders(acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(folderNames(withChild), []string{"INBOX", "Sent Messages", "其他文件夹", "其他文件夹/QQ邮件订阅"}) {
		t.Fatalf("expected 其他文件夹 visible once selectable child exists, got %v", folderNames(withChild))
	}
	if withChild[3].DisplayParent != "其他文件夹" || withChild[3].DisplayDepth != 1 {
		t.Fatalf("expected child indented under 其他文件夹, got %+v", withChild[3])
	}
}

func TestDevelopmentSchemaUpgradePreservesFoldersAndAppliesDefaults(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mailo.db")

	rawSQL, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawSQL.Close()
	if _, err := rawSQL.Exec(initialSchema); err != nil {
		t.Fatal(err)
	}
	// 还原开发版第六次迁移后的账户和文件夹结构。
	if _, err := rawSQL.Exec(`
		CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at INTEGER NOT NULL DEFAULT 0);
		INSERT INTO schema_migrations (version, name) VALUES (6, 'folder_incremental_sync');
		ALTER TABLE accounts ADD COLUMN oauth_client_id TEXT NOT NULL DEFAULT '';
		ALTER TABLE folders DROP COLUMN delimiter;
		ALTER TABLE folders DROP COLUMN sort_order;
		ALTER TABLE folders DROP COLUMN sort_parent;
		ALTER TABLE folders DROP COLUMN missing;
		ALTER TABLE folders DROP COLUMN needs_recheck;
	`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	if _, err := rawSQL.Exec(`
		INSERT INTO accounts (id, provider, email, normalized_email, display_name, sort_order, enabled, notify_badge, network_mode, created_at, updated_at)
		VALUES ('acc-v6', 'gmail', 'u@gmail.com', 'u@gmail.com', '', 0, 1, 1, 'direct', ?, ?)
	`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := rawSQL.Exec(`
		INSERT INTO folders (account_id, name, display_name, special_use, no_select, uid_validity, unread_count, unread_known)
		VALUES
			('acc-v6', 'INBOX', '收件箱', '', 0, 55, 2, 1),
			('acc-v6', '[Gmail]', '[Gmail]', '', 1, 0, 0, 0),
			('acc-v6', '[Gmail]/Sent', '已发送', 'sent', 0, 66, 0, 1)
	`); err != nil {
		t.Fatal(err)
	}
	_ = rawSQL.Close()

	db, err := OpenDB(dir)
	if err != nil {
		t.Fatalf("开发版数据库升级失败：%v", err)
	}
	defer db.Close()

	var version, obsolete int
	if err := db.SQL().QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("数据库版本异常，版本 %d，错误 %v", version, err)
	}
	if err := db.SQL().QueryRow(`SELECT COUNT(*) FROM pragma_table_info('accounts') WHERE name = 'oauth_client_id'`).Scan(&obsolete); err != nil || obsolete != 0 {
		t.Fatalf("废弃的客户端标识列未清理，列数 %d，错误 %v", obsolete, err)
	}
	got, err := db.ListFolders("acc-v6")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(folderNames(got), []string{"INBOX", "[Gmail]/Sent"}) {
		t.Fatalf("expected v6 folders migrated and flattened, got %v", folderNames(got))
	}
	if got[1].DelimiterKnown || got[1].HasSortOrder || got[1].DisplayDepth != 0 || got[1].UIDValidity != 66 {
		t.Fatalf("unexpected migrated folder state: %+v", got[1])
	}
}

func TestSaveFolderOrderValidatesCurrentTreeAndNeedsRecheck(t *testing.T) {
	dir := t.TempDir()
	secrets := macos.NewMemorySecretStore()
	db, err := OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	acc, _, err := db.AddAccount(AccountRecord{
		Provider: "qq", Email: "u@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw", secrets)
	if err != nil {
		t.Fatal(err)
	}

	// 初始存在顶层孤儿目录 Work/Sub（父目录 Work 缺失）以及 A、B。
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "A", DisplayName: "A", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "B", DisplayName: "B", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Work/Sub", DisplayName: "Sub", Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}

	// 后台补出父目录 Work 与新顶层目录 C（此时 Work/Sub 的展示父级已变为 Work）。
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "A", DisplayName: "A", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "B", DisplayName: "B", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Work", DisplayName: "Work", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Work/Sub", DisplayName: "Sub", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "C", DisplayName: "C", Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}

	// 用旧顶层快照（仍包含已迁出的 Work/Sub，且不含新目录 Work 和 C）调用 SaveFolderOrder：
	// 应忽略 Work/Sub，保留 Work/Sub 归属 Work，且把新增的 C/Work 稳定补齐并连续编号。
	if err := db.SaveFolderOrder(acc.ID, "", []string{"INBOX", "Work/Sub", "B", "A"}); err != nil {
		t.Fatal(err)
	}
	subRec, _ := db.GetFolder(acc.ID, "Work/Sub")
	if subRec.HasSortOrder {
		t.Fatalf("stale top-level SaveFolderOrder must not assign sort_order to moved child Work/Sub: %+v", subRec)
	}
	list, err := db.ListFolders(acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"INBOX", "B", "A", "C", "Work", "Work/Sub"}
	if !slices.Equal(folderNames(list), want) {
		t.Fatalf("expected validated merge order %v, got %v", want, folderNames(list))
	}

	// 消失再重现的目录应标记 NeedsRecheck=true，同步 UpdateFolderSyncState 后清零。
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "B", DisplayName: "B", Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	bRec, _ := db.GetFolder(acc.ID, "B")
	if bRec == nil || !bRec.NeedsRecheck {
		t.Fatalf("expected reappeared folder B marked NeedsRecheck=true, got %+v", bRec)
	}
	if err := db.UpdateFolderSyncState(acc.ID, "B", 77, 0, true, 0, false); err != nil {
		t.Fatal(err)
	}
	bAfter, _ := db.GetFolder(acc.ID, "B")
	if bAfter == nil || bAfter.NeedsRecheck {
		t.Fatalf("expected NeedsRecheck cleared after UpdateFolderSyncState, got %+v", bAfter)
	}

	// NoSelect 占位节点恢复为可选目录时同样触发 NeedsRecheck=true。
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "B", DisplayName: "B", NoSelect: true, Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "B", DisplayName: "B", NoSelect: false, Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	bRestored, _ := db.GetFolder(acc.ID, "B")
	if bRestored == nil || !bRestored.NeedsRecheck {
		t.Fatalf("expected NoSelect->selectable transition to set NeedsRecheck=true, got %+v", bRestored)
	}
}

func TestSearchFolderMessagesBlocksMissingNoSelectAndNeedsRecheck(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDB(filepath.Join(dir, "mailo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	secrets := macos.NewMemorySecretStore()
	acc, _, err := db.AddAccount(AccountRecord{
		Provider: "gmail", Email: "search@gmail.com", Enabled: true, NotifyBadge: true, NetworkMode: "direct",
	}, "pw", secrets)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Work", DisplayName: "Work", Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	id := MessageIdentity{AccountID: acc.ID, FolderName: "Work", UIDValidity: 55, UID: 1}
	if err := db.UpsertMessageHeaders([]MessageRecord{
		{Identity: id, FromName: "Alice", Subject: "季度预算报告", Snippet: "预算", ReceivedAt: time.Now()},
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveMessageBody(id, "正文包含关键字：秘密预算方案", "", "正文包含关键字", nil, nil); err != nil {
		t.Fatal(err)
	}

	assertFound := func(label string, want int) {
		t.Helper()
		for _, q := range []string{"", "预算", "秘密预算"} {
			got, err := db.SearchFolderMessages(acc.ID, "Work", q, 50)
			if err != nil {
				t.Fatalf("%s query %q failed: %v", label, q, err)
			}
			if len(got) != want {
				t.Fatalf("%s query %q: got %d results, want %d", label, q, len(got), want)
			}
		}
	}

	assertFound("normal", 1)

	// 1. Missing 目录禁止被搜索命中。
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	assertFound("missing", 0)

	// 2. 重现后处于 NeedsRecheck=true：核对 UIDVALIDITY 前同样禁止通过搜索透出旧缓存。
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Work", DisplayName: "Work", Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	assertFound("needs_recheck", 0)

	// 3. 核对完成清零 NeedsRecheck 后恢复搜索。
	if err := db.UpdateFolderSyncState(acc.ID, "Work", 55, 0, true, 1, false); err != nil {
		t.Fatal(err)
	}
	assertFound("rechecked", 1)

	// 4. 退化为 NoSelect 占位目录后禁止被搜索命中。
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Work", DisplayName: "Work", NoSelect: true, Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	assertFound("no_select", 0)
}
