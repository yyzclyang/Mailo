package store

import (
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
