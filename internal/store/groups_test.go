package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"mailo/internal/netx"
	"mailo/internal/platform/macos"
)

func addTestAccount(t *testing.T, db *DB, secrets macos.SecretStore, id, email, groupID string) AccountRecord {
	t.Helper()
	acc, _, err := db.AddAccountWithProxy(context.Background(), AccountRecord{
		ID:          id,
		GroupID:     groupID,
		Provider:    "qq",
		Email:       email,
		Enabled:     true,
		NotifyBadge: true,
		NetworkMode: netx.ModeDirect,
	}, "secret-"+id, nil, secrets)
	if err != nil {
		t.Fatalf("添加测试账户 %s 失败：%v", id, err)
	}
	return acc
}

func accountIDs(accounts []AccountRecord) []string {
	out := make([]string, len(accounts))
	for i, a := range accounts {
		out[i] = a.ID
	}
	return out
}

func accountOrders(accounts []AccountRecord) []int {
	out := make([]int, len(accounts))
	for i, a := range accounts {
		out[i] = a.SortOrder
	}
	return out
}

// 验证真实版本 2 数据库升级至版本 3 时，完整保留账户顺序、认证方式、代理、文件夹、邮件与待提交已读操作。
func TestMigrateV2ToV3PreservesDataAndOrder(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mailo.db")

	raw, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatalf("打开原始版本 2 数据库失败：%v", err)
	}
	if _, err := raw.Exec(initialSchema); err != nil {
		_ = raw.Close()
		t.Fatalf("初始化版本 2 基础表失败：%v", err)
	}
	if _, err := raw.Exec(`
		ALTER TABLE accounts ADD COLUMN uses_oauth INTEGER NOT NULL DEFAULT 0;
		INSERT INTO proxies (id, scope, name, url, username, allow_remote_images, updated_at)
		VALUES ('global', 'global', '全局代理', 'socks5://127.0.0.1:1080', '', 0, 100);
		INSERT INTO accounts (
			id, provider, uses_oauth, email, normalized_email, display_name, sort_order,
			enabled, notify_badge, network_mode, custom_proxy_id, created_at, updated_at
		) VALUES
			('acc-b', 'outlook', 1, 'b@outlook.com', 'b@outlook.com', '工作主号', 0, 1, 1, 'global', NULL, 10, 10),
			('acc-a', 'qq', 0, 'a@qq.com', 'a@qq.com', '', 1, 1, 1, 'direct', NULL, 20, 20);
		INSERT INTO folders (account_id, name, display_name, unread_count, unread_known)
		VALUES ('acc-b', 'INBOX', '收件箱', 3, 1);
		INSERT INTO messages (account_id, folder_name, uid_validity, uid, subject, unread)
		VALUES ('acc-b', 'INBOX', 11, 101, '旧库测试邮件', 1);
		INSERT INTO pending_ops (account_id, folder_name, uid_validity, uid, target_seen, op_version, updated_at)
		VALUES ('acc-b', 'INBOX', 11, 101, 1, 1, 200);
		PRAGMA user_version = 2;
	`); err != nil {
		_ = raw.Close()
		t.Fatalf("写入版本 2 测试数据失败：%v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("关闭原始版本 2 数据库失败：%v", err)
	}

	db, err := OpenDB(dir)
	if err != nil {
		t.Fatalf("从版本 2 升级打开数据库失败：%v", err)
	}
	defer db.Close()

	var version int
	if err := db.SQL().QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 3 {
		t.Fatalf("升级后数据库版本异常：got=%d err=%v", version, err)
	}

	groups, accounts, err := db.ListGroupsAndAccounts()
	if err != nil {
		t.Fatalf("读取升级后的分组与账户失败：%v", err)
	}
	if len(groups) != 0 {
		t.Fatalf("升级后初始分组应为空，got=%d", len(groups))
	}
	if got := accountIDs(accounts); !slices.Equal(got, []string{"acc-b", "acc-a"}) {
		t.Fatalf("升级后账户顺序被破坏：got=%v", got)
	}
	if accounts[0].GroupID != "" || accounts[1].GroupID != "" {
		t.Fatalf("旧账户升级后应默认未分组：got=%+v", accounts)
	}
	if !accounts[0].UsesOAuth || accounts[1].UsesOAuth || accounts[0].NetworkMode != netx.ModeGlobal {
		t.Fatalf("升级后认证方式或网络模式异常：got=%+v", accounts)
	}

	var msgCount, opCount int
	if err := db.SQL().QueryRow(`SELECT COUNT(*) FROM messages WHERE account_id = 'acc-b'`).Scan(&msgCount); err != nil || msgCount != 1 {
		t.Fatalf("升级后邮件记录缺失：count=%d err=%v", msgCount, err)
	}
	if err := db.SQL().QueryRow(`SELECT COUNT(*) FROM pending_ops WHERE account_id = 'acc-b'`).Scan(&opCount); err != nil || opCount != 1 {
		t.Fatalf("升级后待提交已读操作缺失：count=%d err=%v", opCount, err)
	}
}

// 验证分组名称校验（单行、去首尾空白、禁空与保留名、忽略大小写重名、改名排除自身）。
func TestGroupNameValidationAndRenameRules(t *testing.T) {
	db, err := OpenDB(t.TempDir())
	if err != nil {
		t.Fatalf("OpenDB 失败：%v", err)
	}
	defer db.Close()

	for _, tc := range []struct {
		name string
		want error
	}{
		{"", ErrInvalidGroupName},
		{"   \t ", ErrInvalidGroupName},
		{"工作\n生活", ErrGroupNameNewline},
		{"工作\r", ErrGroupNameNewline},
		{"未分组", ErrReservedGroupName},
		{"  未分组  ", ErrReservedGroupName},
	} {
		if _, err := db.CreateAccountGroup(tc.name); !errors.Is(err, tc.want) {
			t.Fatalf("新建非法分组名 %q：期望 %v，实际 %v", tc.name, tc.want, err)
		}
	}

	work, err := db.CreateAccountGroup("  Work  ")
	if err != nil {
		t.Fatalf("新建分组失败：%v", err)
	}
	if work.Name != "Work" {
		t.Fatalf("分组名应去掉首尾空白：got=%q", work.Name)
	}
	if _, err := db.CreateAccountGroup("work"); !errors.Is(err, ErrDuplicateGroupName) {
		t.Fatalf("忽略大小写重名应被拒绝：got=%v", err)
	}

	personal, err := db.CreateAccountGroup("个人")
	if err != nil {
		t.Fatalf("新建第二分组失败：%v", err)
	}

	// 改名需排除自身：仅改大小写或保持原名均允许，编号保持不变。
	renamed, err := db.RenameAccountGroup(work.ID, "  WORK ")
	if err != nil {
		t.Fatalf("同组仅改大小写应允许：%v", err)
	}
	if renamed.ID != work.ID || renamed.Name != "WORK" {
		t.Fatalf("改名后编号或名称异常：got=%+v", renamed)
	}
	if _, err := db.RenameAccountGroup(personal.ID, "work"); !errors.Is(err, ErrDuplicateGroupName) {
		t.Fatalf("改名与其他组忽略大小写冲突应被拒绝：got=%v", err)
	}
	if _, err := db.RenameAccountGroup(personal.ID, "未分组"); !errors.Is(err, ErrReservedGroupName) {
		t.Fatalf("改名为保留名「未分组」应被拒绝：got=%v", err)
	}
	if _, err := db.RenameAccountGroup("grp-missing", "新名字"); !errors.Is(err, ErrGroupNotFound) {
		t.Fatalf("改名不存在的分组应返回 ErrGroupNotFound：got=%v", err)
	}
}

// 验证空组保存以及侧栏/设置两处折叠状态独立持久化并在重启后恢复。
func TestEmptyGroupAndIndependentCollapsePersistence(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDB(dir)
	if err != nil {
		t.Fatalf("OpenDB 失败：%v", err)
	}

	g1, err := db.CreateAccountGroup("空分组一")
	if err != nil {
		t.Fatalf("新建空分组一失败：%v", err)
	}
	g2, err := db.CreateAccountGroup("空分组二")
	if err != nil {
		t.Fatalf("新建空分组二失败：%v", err)
	}
	if g1.SidebarCollapsed || g1.SettingsCollapsed {
		t.Fatalf("新建分组默认应展开：got=%+v", g1)
	}

	// 仅折叠 g1 的侧栏与 g2 的设置，互不影响。
	if err := db.SetAccountGroupCollapsed(g1.ID, GroupCollapseSidebar, true); err != nil {
		t.Fatalf("保存侧栏折叠状态失败：%v", err)
	}
	if err := db.SetAccountGroupCollapsed(g2.ID, GroupCollapseSettings, true); err != nil {
		t.Fatalf("保存设置折叠状态失败：%v", err)
	}
	if err := db.SetAccountGroupCollapsed("grp-missing", GroupCollapseSidebar, true); !errors.Is(err, ErrGroupNotFound) {
		t.Fatalf("更新不存在分组折叠态应返回 ErrGroupNotFound：got=%v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("关闭数据库失败：%v", err)
	}

	db2, err := OpenDB(dir)
	if err != nil {
		t.Fatalf("重启打开数据库失败：%v", err)
	}
	defer db2.Close()

	groups, accounts, err := db2.ListGroupsAndAccounts()
	if err != nil {
		t.Fatalf("重启后读取分组失败：%v", err)
	}
	if len(accounts) != 0 || len(groups) != 2 {
		t.Fatalf("无邮箱重启后应保留 2 个空组：groups=%d accounts=%d", len(groups), len(accounts))
	}
	if groups[0].ID != g1.ID || !groups[0].SidebarCollapsed || groups[0].SettingsCollapsed {
		t.Fatalf("空分组一折叠状态恢复异常：got=%+v", groups[0])
	}
	if groups[1].ID != g2.ID || groups[1].SidebarCollapsed || !groups[1].SettingsCollapsed {
		t.Fatalf("空分组二折叠状态恢复异常：got=%+v", groups[1])
	}
}

// 验证非末组新增、跨组/组内移动、选回原组不变、整组换位、删除分组保留数据及移除最后邮箱保留空组。
func TestGroupOrderingMoveAndDeleteScenarios(t *testing.T) {
	dir := t.TempDir()
	secrets := macos.NewMemorySecretStore()
	db, err := OpenDB(dir)
	if err != nil {
		t.Fatalf("OpenDB 失败：%v", err)
	}
	defer db.Close()

	work, err := db.CreateAccountGroup("工作")
	if err != nil {
		t.Fatalf("新建「工作」分组失败：%v", err)
	}
	personal, err := db.CreateAccountGroup("个人")
	if err != nil {
		t.Fatalf("新建「个人」分组失败：%v", err)
	}

	// 初始布局：「工作」= [甲, 乙]，「个人」= [丙]，未分组 = [丁]。
	addTestAccount(t, db, secrets, "a", "a@qq.com", work.ID)
	addTestAccount(t, db, secrets, "b", "b@qq.com", work.ID)
	addTestAccount(t, db, secrets, "c", "c@qq.com", personal.ID)
	addTestAccount(t, db, secrets, "d", "d@qq.com", "")

	// 场景 1：新增戊到非末组「工作」，应插入乙后并顺延丙、丁。
	accE := addTestAccount(t, db, secrets, "e", "e@qq.com", work.ID)
	if accE.SortOrder != 2 || accE.GroupID != work.ID {
		t.Fatalf("新增戊到「工作」后序号或归属异常：got=%+v", accE)
	}
	list, err := db.ListAccounts()
	if err != nil {
		t.Fatalf("ListAccounts 失败：%v", err)
	}
	if got := accountIDs(list); !slices.Equal(got, []string{"a", "b", "e", "c", "d"}) {
		t.Fatalf("非末组新增后总顺序错误：got=%v", got)
	}
	if got := accountOrders(list); !slices.Equal(got, []int{0, 1, 2, 3, 4}) {
		t.Fatalf("非末组新增后 sort_order 未连续整理：got=%v", got)
	}

	// 场景 2：选回原组或拖到原组名上，位置不变。
	if err := db.MoveAccountToGroup("a", work.ID); err != nil {
		t.Fatalf("选回原组失败：%v", err)
	}
	list, _ = db.ListAccounts()
	if got := accountIDs(list); !slices.Equal(got, []string{"a", "b", "e", "c", "d"}) {
		t.Fatalf("选回原组不应改变位置：got=%v", got)
	}

	// 场景 3：把甲移到「个人」末尾 => [乙, 戊, 丙, 甲, 丁]。
	if err := db.MoveAccountToGroup("a", personal.ID); err != nil {
		t.Fatalf("移动甲到「个人」失败：%v", err)
	}
	list, _ = db.ListAccounts()
	if got := accountIDs(list); !slices.Equal(got, []string{"b", "e", "c", "a", "d"}) {
		t.Fatalf("拖到组名后总顺序错误：got=%v", got)
	}
	gotA, err := db.GetAccount("a")
	if err != nil || gotA == nil || gotA.GroupID != personal.ID {
		t.Fatalf("GetAccount 未读出最新分组编号：got=%+v err=%v", gotA, err)
	}

	// 场景 4：把乙拖到丙前的横线（跨组相对定位）=> [戊, 乙, 丙, 甲, 丁]。
	if err := db.MoveAccountRelative("b", personal.ID, "c", false); err != nil {
		t.Fatalf("跨组相对移动失败：%v", err)
	}
	list, _ = db.ListAccounts()
	if got := accountIDs(list); !slices.Equal(got, []string{"e", "b", "c", "a", "d"}) {
		t.Fatalf("跨组插入丙前后总顺序错误：got=%v", got)
	}

	// 场景 5：把「个人」整组拖到「工作」之前 => [乙, 丙, 甲, 戊, 丁]。
	if err := db.ReorderAccountGroup(personal.ID, work.ID, false); err != nil {
		t.Fatalf("整组换位失败：%v", err)
	}
	groups, list, err := db.ListGroupsAndAccounts()
	if err != nil {
		t.Fatalf("ListGroupsAndAccounts 失败：%v", err)
	}
	if len(groups) != 2 || groups[0].ID != personal.ID || groups[1].ID != work.ID {
		t.Fatalf("整组换位后分组顺序错误：got=%+v", groups)
	}
	if got := accountIDs(list); !slices.Equal(got, []string{"b", "c", "a", "e", "d"}) {
		t.Fatalf("整组换位后邮箱总顺序错误：got=%v", got)
	}

	// 给「个人」组内账户补充文件夹、邮件和待提交操作，验证删组保留全部数据且接在已有未分组「丁」之后。
	if _, err := db.SQL().Exec(`
		INSERT INTO folders (account_id, name, display_name) VALUES ('b', 'INBOX', '收件箱');
		INSERT INTO messages (account_id, folder_name, uid_validity, uid, subject) VALUES ('b', 'INBOX', 1, 9, '删组保留邮件');
		INSERT INTO pending_ops (account_id, folder_name, uid_validity, uid, target_seen, op_version, updated_at)
		VALUES ('b', 'INBOX', 1, 9, 1, 1, 300);
	`); err != nil {
		t.Fatalf("写入删组保留校验数据失败：%v", err)
	}

	// 场景 6：删除「个人」（含乙、丙、甲），原未分组为丁 => [戊, 丁, 乙, 丙, 甲]，且剩余「工作」组序归 0。
	if err := db.DeleteAccountGroup(personal.ID); err != nil {
		t.Fatalf("删除分组失败：%v", err)
	}
	groups, list, err = db.ListGroupsAndAccounts()
	if err != nil {
		t.Fatalf("删组后读取列表失败：%v", err)
	}
	if len(groups) != 1 || groups[0].ID != work.ID || groups[0].SortOrder != 0 {
		t.Fatalf("删组后剩余分组及序号异常：got=%+v", groups)
	}
	if got := accountIDs(list); !slices.Equal(got, []string{"e", "d", "b", "c", "a"}) {
		t.Fatalf("删组后邮箱应按原顺序排在已有未分组之后：got=%v", got)
	}
	for _, id := range []string{"d", "b", "c", "a"} {
		rec, err := db.GetAccount(id)
		if err != nil || rec == nil || rec.GroupID != "" {
			t.Fatalf("删组后账户 %s 应为未分组且保留：got=%+v err=%v", id, rec, err)
		}
	}
	if sec, err := secrets.Get(macos.AccountPasswordKey("b")); err != nil || sec != "secret-b" {
		t.Fatalf("删组不应清除账户凭据：got=%q err=%v", sec, err)
	}
	var keptMsgs, keptOps int
	if err := db.SQL().QueryRow(`SELECT COUNT(*) FROM messages WHERE account_id = 'b'`).Scan(&keptMsgs); err != nil || keptMsgs != 1 {
		t.Fatalf("删组不应删除邮件缓存：count=%d err=%v", keptMsgs, err)
	}
	if err := db.SQL().QueryRow(`SELECT COUNT(*) FROM pending_ops WHERE account_id = 'b'`).Scan(&keptOps); err != nil || keptOps != 1 {
		t.Fatalf("删组不应删除待提交已读操作：count=%d err=%v", keptOps, err)
	}

	// 场景 7：移除「工作」组内最后一个邮箱戊后，空组仍保留。
	if err := db.DeleteAccount("e", secrets); err != nil {
		t.Fatalf("移除最后一个邮箱失败：%v", err)
	}
	groups, err = db.ListAccountGroups()
	if err != nil || len(groups) != 1 || groups[0].ID != work.ID {
		t.Fatalf("移除组内最后一个邮箱后应保留空组：got=%+v err=%v", groups, err)
	}
}

// 验证目标组消失时添加回滚、重复添加不改原归属，以及失效锚点移动回滚。
func TestGroupFailureRollbackAndDuplicateAccount(t *testing.T) {
	secrets := macos.NewMemorySecretStore()
	db, err := OpenDB(t.TempDir())
	if err != nil {
		t.Fatalf("OpenDB 失败：%v", err)
	}
	defer db.Close()

	work, err := db.CreateAccountGroup("工作")
	if err != nil {
		t.Fatalf("新建分组失败：%v", err)
	}
	personal, err := db.CreateAccountGroup("个人")
	if err != nil {
		t.Fatalf("新建第二分组失败：%v", err)
	}

	existing := addTestAccount(t, db, secrets, "acc-1", "dup@qq.com", work.ID)
	addTestAccount(t, db, secrets, "acc-2", "other@qq.com", personal.ID)

	// 1. 目标分组已被删时，添加账户（含自定义代理和凭据）必须整体回滚并返回 ErrGroupNotFound。
	_, _, err = db.AddAccountWithProxy(context.Background(), AccountRecord{
		ID:          "acc-ghost",
		GroupID:     "grp-deleted",
		Provider:    "qq",
		Email:       "ghost@qq.com",
		Enabled:     true,
		NotifyBadge: true,
		NetworkMode: netx.ModeCustom,
	}, "ghost-secret", &netx.ProxyConfig{
		Name:     "临时代理",
		RawURL:   "socks5://127.0.0.1:1080",
		Password: "proxy-password",
	}, secrets)
	if !errors.Is(err, ErrGroupNotFound) {
		t.Fatalf("目标组不存在时应返回 ErrGroupNotFound：got=%v", err)
	}
	if rec, err := db.GetAccount("acc-ghost"); err != nil || rec != nil {
		t.Fatalf("添加回滚后不应残留账户记录：rec=%+v err=%v", rec, err)
	}
	var proxyCount int
	if err := db.SQL().QueryRow(`SELECT COUNT(*) FROM proxies`).Scan(&proxyCount); err != nil || proxyCount != 0 {
		t.Fatalf("添加回滚后不应残留自定义代理：count=%d err=%v", proxyCount, err)
	}
	if _, err := secrets.Get(macos.AccountPasswordKey("acc-ghost")); !errors.Is(err, macos.ErrSecretNotFound) {
		t.Fatalf("添加回滚后不应写入账户凭据：err=%v", err)
	}

	// 2. 重复添加同一邮箱并指定新分组，应返回 ErrDuplicateAccount 且不改变原归属与顺序。
	_, dupID, err := db.AddAccountWithProxy(context.Background(), AccountRecord{
		GroupID:     personal.ID,
		Provider:    "qq",
		Email:       "DUP@QQ.COM",
		Enabled:     true,
		NotifyBadge: true,
		NetworkMode: netx.ModeDirect,
	}, "new-secret", nil, secrets)
	if !errors.Is(err, ErrDuplicateAccount) || dupID != existing.ID {
		t.Fatalf("重复添加应返回 ErrDuplicateAccount 和原编号：dupID=%q err=%v", dupID, err)
	}
	reloaded, err := db.GetAccount(existing.ID)
	if err != nil || reloaded == nil || reloaded.GroupID != work.ID || reloaded.SortOrder != 0 {
		t.Fatalf("重复添加不应改变已有账户的分组与顺序：got=%+v err=%v", reloaded, err)
	}

	// 3. 锚点所属分组与目标分组不符时，相对移动应返回 ErrTargetChanged 且保持原序。
	if err := db.MoveAccountRelative("acc-1", work.ID, "acc-2", true); !errors.Is(err, ErrTargetChanged) {
		t.Fatalf("锚点归属变更时应返回 ErrTargetChanged：got=%v", err)
	}
	if err := db.MoveAccountToGroup("acc-1", "grp-deleted"); !errors.Is(err, ErrGroupNotFound) {
		t.Fatalf("移动到不存在的分组应返回 ErrGroupNotFound：got=%v", err)
	}
	list, err := db.ListAccounts()
	if err != nil {
		t.Fatalf("ListAccounts 失败：%v", err)
	}
	if got := accountIDs(list); !slices.Equal(got, []string{"acc-1", "acc-2"}) {
		t.Fatalf("失败操作不应破坏原有账户顺序：got=%v", got)
	}
}
