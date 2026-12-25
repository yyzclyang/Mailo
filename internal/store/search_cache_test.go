package store

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"mailo/internal/netx"
	"mailo/internal/platform/macos"
)

func TestChineseSearchLRUAndCacheCleanup(t *testing.T) {
	dir := t.TempDir()
	secrets := macos.NewMemorySecretStore()
	db, err := OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	acc1, _, err := db.AddAccount(AccountRecord{
		Provider: "qq", Email: "a@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw1", secrets)
	if err != nil {
		t.Fatal(err)
	}
	acc2, _, err := db.AddAccount(AccountRecord{
		Provider: "163", Email: "b@163.com", Enabled: false, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw2", secrets)
	if err != nil {
		t.Fatal(err)
	}

	_ = db.UpsertFolders(acc1.ID, []FolderRecord{
		{AccountID: acc1.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 1, UnreadCount: 2, UnreadKnown: true},
		{AccountID: acc1.ID, Name: "Sent", DisplayName: "已发送", UIDValidity: 2, UnreadCount: 0, UnreadKnown: true},
	})
	_ = db.UpsertFolders(acc2.ID, []FolderRecord{
		{AccountID: acc2.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 1, UnreadCount: 1, UnreadKnown: true},
	})

	idOld := MessageIdentity{AccountID: acc1.ID, FolderName: "INBOX", UIDValidity: 1, UID: 1}
	idNew := MessageIdentity{AccountID: acc1.ID, FolderName: "INBOX", UIDValidity: 1, UID: 2}
	idSent := MessageIdentity{AccountID: acc1.ID, FolderName: "Sent", UIDValidity: 2, UID: 3}
	idPaused := MessageIdentity{AccountID: acc2.ID, FolderName: "INBOX", UIDValidity: 1, UID: 4}

	now := time.Now()
	_ = db.UpsertMessageHeaders([]MessageRecord{
		{Identity: idOld, FromName: "财务部", Subject: "报销通知", ReceivedAt: now.Add(-2 * time.Hour), Unread: true},
		{Identity: idNew, FromName: "研发部", Subject: "季度总结会议", ReceivedAt: now.Add(-1 * time.Hour), Unread: true},
		{Identity: idSent, FromName: "我", Subject: "已发送的发票", ReceivedAt: now, Unread: false},
		{Identity: idPaused, FromName: "归档发件人", Subject: "暂停账户离线信", ReceivedAt: now, Unread: true},
	})

	// Cache bodies with distinct sizes & access timestamps.
	if err := db.SaveMessageBody(idOld, "请核对增值税电子发票明细"+strings.Repeat("x", 400), `<div style="background-color:red">html</div>`, "增值税电子发票摘要", nil, []InlineResourceRecord{
		{CID: "old-img", ContentType: "image/png", Data: make([]byte, 500)},
	}); err != nil {
		t.Fatal(err)
	}
	// Make idOld explicitly older in last_accessed_at so LRU evicts it first.
	_, _ = db.SQL().Exec(`UPDATE messages SET last_accessed_at = 100 WHERE uid = 1`)

	if err := db.SaveMessageBody(idNew, "本季度总结和架构评审文档"+strings.Repeat("y", 400), `<p>正文</p>`, "季度总结摘要", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveMessageBody(idSent, "发出去的发票", `<p>sent</p>`, "sent", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveMessageBody(idPaused, "暂停账户可读的离线正文", `<p>paused</p>`, "paused", nil, nil); err != nil {
		t.Fatal(err)
	}

	// Queue pending op on idOld to prove cache eviction preserves pending_ops!
	if _, err := db.QueuePendingFlagOp(idOld, true); err != nil {
		t.Fatal(err)
	}

	// 1. Single-char Chinese search ("税") hits ONLY idOld in acc1 INBOX.
	res1, err := db.SearchFolderMessages(acc1.ID, "INBOX", "税", 50)
	if err != nil || len(res1) != 1 || res1[0].Identity != idOld {
		t.Fatalf("1-char Chinese search failed: %+v err=%v", res1, err)
	}

	// 2. Two-char Chinese search ("发票") hits ONLY idOld in acc1 INBOX (NOT idSent in Sent!).
	res2, err := db.SearchFolderMessages(acc1.ID, "INBOX", "发票", 50)
	if err != nil || len(res2) != 1 || res2[0].Identity != idOld {
		t.Fatalf("2-char Chinese search leaked across folders: %+v err=%v", res2, err)
	}

	// 3. 3+ char Chinese FTS5 trigram search ("季度总结") hits idNew.
	res3, err := db.SearchFolderMessages(acc1.ID, "INBOX", "季度总结", 50)
	if err != nil || len(res3) != 1 || res3[0].Identity != idNew {
		t.Fatalf("3-char FTS5 search failed: %+v err=%v", res3, err)
	}

	// 4. HTML tag/style keywords must NOT match body search!
	resHTML, err := db.SearchFolderMessages(acc1.ID, "INBOX", "background-color", 50)
	if err != nil || len(resHTML) != 0 {
		t.Fatalf("HTML style should not match search: %+v err=%v", resHTML, err)
	}

	// 5. PausedAccountsWithCachedBodies must report acc2 before Clear All.
	pausedList, err := db.PausedAccountsWithCachedBodies()
	if err != nil || len(pausedList) != 1 || pausedList[0].AccountID != acc2.ID {
		t.Fatalf("expected acc2 in paused cached accounts, got %+v err=%v", pausedList, err)
	}

	// 6. Lower cache limit to evict oldest accessed message (idOld), preserving snippet, header, and pending_ops!
	sumBefore, err := db.GetCacheSummary()
	if err != nil || sumBefore.TotalBytes <= 1000 {
		t.Fatalf("unexpected cache summary: %+v err=%v", sumBefore, err)
	}
	evicted, err := db.SetCacheLimitBytes(sumBefore.TotalBytes - 500)
	if err != nil || evicted == 0 {
		t.Fatalf("expected LRU eviction, evicted=%d err=%v", evicted, err)
	}

	oldAfter, oldInlines, err := db.LoadMessageBody(idOld)
	if err != nil || oldAfter == nil {
		t.Fatalf("header for evicted message should remain: %+v err=%v", oldAfter, err)
	}
	if oldAfter.BodyCached || oldAfter.BodyPlain != "" || len(oldInlines) != 0 {
		t.Fatalf("evicted body and inline resources should be cleared: cached=%v inlines=%d", oldAfter.BodyCached, len(oldInlines))
	}
	if oldAfter.Snippet != "增值税电子发票摘要" {
		t.Fatalf("short snippet must be preserved after cache eviction, got %q", oldAfter.Snippet)
	}
	// Body search for evicted message's body-only keyword ("税") must no longer match!
	resEvicted, _ := db.SearchFolderMessages(acc1.ID, "INBOX", "税", 50)
	if len(resEvicted) != 0 {
		t.Fatalf("evicted body FTS index should be cleared, still matched %+v", resEvicted)
	}
	// Pending op must still be intact!
	ops, _ := db.ListPendingFlagOps(acc1.ID)
	if len(ops) != 1 || ops[0].Identity != idOld {
		t.Fatalf("pending_ops must survive cache eviction, got %+v", ops)
	}

	// 7. ClearAccountBodyCache clears acc1 without touching acc2's offline cache!
	if err := db.ClearAccountBodyCache(acc1.ID); err != nil {
		t.Fatal(err)
	}
	pausedAfter, _, _ := db.LoadMessageBody(idPaused)
	if !pausedAfter.BodyCached {
		t.Fatalf("acc2 paused cache should remain intact when clearing only acc1")
	}
}

func TestFTSOrphanCleanupAndSpecialPathForeignKeys(t *testing.T) {
	// 路径含 '#' 字符时 DSN 必须正确 URI 编码并保持外键开启。
	specialDir := t.TempDir() + "/mailo#cfg?v=1"
	db, err := OpenDB(specialDir)
	if err != nil {
		t.Fatalf("OpenDB with special chars failed: %v", err)
	}
	defer db.Close()

	secrets := macos.NewMemorySecretStore()
	acc, _, err := db.AddAccount(AccountRecord{
		Provider: "qq", Email: "orphan@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw", secrets)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertFolders(acc.ID, []FolderRecord{{Name: "INBOX", DisplayName: "收件箱", UIDValidity: 10}}); err != nil {
		t.Fatal(err)
	}
	id := MessageIdentity{AccountID: acc.ID, FolderName: "INBOX", UIDValidity: 10, UID: 1}
	if err := db.UpsertMessageHeaders([]MessageRecord{{Identity: id, Subject: "测试", ReceivedAt: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveMessageBody(id, "这是唯一的敏感密文测试词条", "", "摘要", nil, nil); err != nil {
		t.Fatal(err)
	}

	// 1. RemoveMissingUIDsInRange 必须同事务清理 message_fts。
	removed, err := db.RemoveMissingUIDsInRange(acc.ID, "INBOX", 10, 1, 10, map[uint32]bool{})
	if err != nil || len(removed) != 1 {
		t.Fatalf("RemoveMissingUIDsInRange got removed=%v err=%v", removed, err)
	}
	var ftsCount int
	if err := db.SQL().QueryRow(`SELECT COUNT(1) FROM message_fts WHERE account_id = ?`, acc.ID).Scan(&ftsCount); err != nil {
		t.Fatal(err)
	}
	if ftsCount != 0 {
		t.Fatalf("expected 0 FTS rows after RemoveMissingUIDsInRange, got %d", ftsCount)
	}

	// 2. SaveMessageBody 写入不存在的邮件或已删除账户时，绝不能留下孤儿 FTS 行。
	if err := db.SaveMessageBody(id, "绝不能残留的孤儿正文", "", "摘要", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.SQL().QueryRow(`SELECT COUNT(1) FROM message_fts WHERE account_id = ?`, acc.ID).Scan(&ftsCount); err != nil {
		t.Fatal(err)
	}
	if ftsCount != 0 {
		t.Fatalf("expected 0 orphan FTS rows after SaveMessageBody on missing message, got %d", ftsCount)
	}

	// 3. UpsertMessageHeaders 拒绝写入与目录当前 UIDVALIDITY 不符的旧代数据。
	staleID := MessageIdentity{AccountID: acc.ID, FolderName: "INBOX", UIDValidity: 9, UID: 2}
	if err := db.UpsertMessageHeaders([]MessageRecord{{Identity: staleID, Subject: "旧代邮件"}}); !errors.Is(err, ErrUIDValidityMismatch) {
		t.Fatalf("expected ErrUIDValidityMismatch for stale generation, got %v", err)
	}

	// 4. 删除账户在含 '#' 路径下也必须级联清理 folders。
	if err := db.DeleteAccount(acc.ID, secrets); err != nil {
		t.Fatal(err)
	}
	var folderCount int
	if err := db.SQL().QueryRow(`SELECT COUNT(1) FROM folders WHERE account_id = ?`, acc.ID).Scan(&folderCount); err != nil {
		t.Fatal(err)
	}
	if folderCount != 0 {
		t.Fatalf("expected foreign_keys cascade delete of folders, got %d", folderCount)
	}

	// 5. 相对路径传入 OpenDB 必须正常打开（不能产出非法 file://rel/path URI authority）。
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relRoot := t.TempDir()
	if err := os.Chdir(relRoot); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()
	relDB, err := OpenDB("rel-cfg#1")
	if err != nil {
		t.Fatalf("OpenDB with relative path failed: %v", err)
	}
	_ = relDB.Close()
}

func TestSearchSpecialCharsFTSHelpersAndClearAllCaches(t *testing.T) {
	db, err := OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets := macos.NewMemorySecretStore()

	acc, _, err := db.AddAccount(AccountRecord{
		Provider: "qq", Email: "s@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw", secrets)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.UpsertFolders(acc.ID, []FolderRecord{{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 1}})
	id := MessageIdentity{AccountID: acc.ID, FolderName: "INBOX", UIDValidity: 1, UID: 1}
	_ = db.UpsertMessageHeaders([]MessageRecord{{Identity: id, FromName: "Alice", Subject: `Quoted "Test" (Alpha)`, ReceivedAt: time.Now()}})
	if err := db.SaveMessageBody(id, "包含关键字 AlphaToken 的正文", "<p>x</p>", "摘要", nil, nil); err != nil {
		t.Fatal(err)
	}

	// NUL 字节与 FTS 语法符号不能触发 SQLite 错误
	for _, q := range []string{"Alpha\x00Token", `"Test"`, "(Alpha)", "a*b+c^d", "\x00\x00"} {
		if _, err := db.SearchFolderMessages(acc.ID, "INBOX", q, 20); err != nil {
			t.Fatalf("SearchFolderMessages(%q) returned error: %v", q, err)
		}
	}

	// UpsertMessageFTS / DeleteFolderFTS 直接操作与验证
	if err := db.UpsertMessageFTS(id, "额外全文索引词条"); err != nil {
		t.Fatalf("UpsertMessageFTS failed: %v", err)
	}
	if hits, err := db.SearchFolderMessages(acc.ID, "INBOX", "额外全文索引词条", 10); err != nil || len(hits) != 1 {
		t.Fatalf("expected FTS hit after UpsertMessageFTS, got %+v err=%v", hits, err)
	}
	if err := db.DeleteFolderFTS(acc.ID, "INBOX"); err != nil {
		t.Fatalf("DeleteFolderFTS failed: %v", err)
	}
	if hits, err := db.SearchFolderMessages(acc.ID, "INBOX", "额外全文索引词条", 10); err != nil || len(hits) != 0 {
		t.Fatalf("expected 0 hits after DeleteFolderFTS, got %+v err=%v", hits, err)
	}

	// GetCacheLimitBytes 与 ClearAllBodyCaches
	if lim := db.GetCacheLimitBytes(); lim <= 0 {
		t.Fatalf("expected positive default cache limit, got %d", lim)
	}
	if err := db.ClearAllBodyCaches(); err != nil {
		t.Fatalf("ClearAllBodyCaches failed: %v", err)
	}
	msgAfter, _, err := db.LoadMessageBody(id)
	if err != nil || msgAfter == nil || msgAfter.BodyCached {
		t.Fatalf("expected body cleared by ClearAllBodyCaches, got %+v err=%v", msgAfter, err)
	}
}
