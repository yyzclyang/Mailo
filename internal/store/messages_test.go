package store

import (
	"errors"
	"testing"
	"time"

	"mailo/internal/netx"
	"mailo/internal/platform/macos"
)

func TestMessagesCascadeUIDValidityAndPendingOps(t *testing.T) {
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
		Provider: "163", Email: "b@163.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw2", secrets)
	if err != nil {
		t.Fatal(err)
	}

	if err := db.UpsertFolders(acc1.ID, []FolderRecord{{
		AccountID: acc1.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 100, UnreadCount: 120, UnreadKnown: true,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertFolders(acc2.ID, []FolderRecord{{
		AccountID: acc2.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 200, UnreadCount: 5, UnreadKnown: true,
	}}); err != nil {
		t.Fatal(err)
	}

	id1 := MessageIdentity{AccountID: acc1.ID, FolderName: "INBOX", UIDValidity: 100, UID: 10}
	id2 := MessageIdentity{AccountID: acc2.ID, FolderName: "INBOX", UIDValidity: 200, UID: 20}

	if err := db.UpsertMessageHeaders([]MessageRecord{
		{Identity: id1, FromName: "Alice", Subject: "Hello", ReceivedAt: time.Now(), Unread: true},
		{Identity: id2, FromName: "Bob", Subject: "Keep Me", ReceivedAt: time.Now(), Unread: true},
	}); err != nil {
		t.Fatal(err)
	}

	if err := db.SaveMessageBody(id1, "正文内容", "<p>正文内容</p>", "正文内容", nil, []InlineResourceRecord{
		{CID: "img1", ContentType: "image/png", Data: []byte("PNGDATA")},
	}); err != nil {
		t.Fatal(err)
	}

	// Queue pending read op: unread drops once from 120 -> 119.
	changed, err := db.QueuePendingFlagOp(id1, true)
	if err != nil || !changed {
		t.Fatalf("QueuePendingFlagOp: changed=%v err=%v", changed, err)
	}
	f1, _ := db.GetFolder(acc1.ID, "INBOX")
	if f1.UnreadCount != 119 {
		t.Fatalf("expected unread 119 after single local read, got %d", f1.UnreadCount)
	}

	// Header refresh while pending op exists must NOT overwrite local read state!
	if err := db.UpsertMessageHeaders([]MessageRecord{
		{Identity: id1, FromName: "Alice", Subject: "Hello", ReceivedAt: time.Now(), Unread: true},
	}); err != nil {
		t.Fatal(err)
	}
	loaded, inlines, err := db.LoadMessageBody(id1)
	if err != nil || loaded == nil || loaded.Unread || !loaded.BodyCached || len(inlines) != 1 {
		t.Fatalf("expected pending local read and cached body preserved: %+v inlines=%d err=%v", loaded, len(inlines), err)
	}

	// UIDVALIDITY change drops stale messages + pending ops and returns dropped ops.
	dropped, rebuilt, err := db.HandleUIDValidityChange(acc1.ID, "INBOX", 101)
	if err != nil || !rebuilt || len(dropped) != 1 || dropped[0].Identity != id1 {
		t.Fatalf("HandleUIDValidityChange failed: rebuilt=%v dropped=%+v err=%v", rebuilt, dropped, err)
	}
	msgsAfter, _ := db.ListMessages(acc1.ID, "INBOX", 50)
	if len(msgsAfter) != 0 {
		t.Fatalf("expected folder messages cleared on UIDVALIDITY change, got %d", len(msgsAfter))
	}

	// Removing acc1 cascades cleanly without affecting acc2!
	if err := db.DeleteAccount(acc1.ID, secrets); err != nil {
		t.Fatal(err)
	}
	msgs2, _ := db.ListMessages(acc2.ID, "INBOX", 50)
	if len(msgs2) != 1 || msgs2[0].Subject != "Keep Me" {
		t.Fatalf("acc2 messages should remain intact after acc1 deletion: %+v", msgs2)
	}
}

func TestUIDValidityProtectionAndVersionedPendingOps(t *testing.T) {
	dir := t.TempDir()
	secrets := macos.NewMemorySecretStore()
	db, err := OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	acc, _, err := db.AddAccount(AccountRecord{
		Provider: "qq", Email: "ver@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw", secrets)
	if err != nil {
		t.Fatal(err)
	}

	if err := db.UpsertFolders(acc.ID, []FolderRecord{{
		AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 100, UnreadCount: 3, UnreadKnown: true,
	}}); err != nil {
		t.Fatal(err)
	}

	// UpsertFolders must NOT silently overwrite an existing non-zero UIDVALIDITY (e.g. during SyncFolders).
	if err := db.UpsertFolders(acc.ID, []FolderRecord{{
		AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 200, UnreadCount: 3, UnreadKnown: true,
	}}); err != nil {
		t.Fatal(err)
	}
	f, _ := db.GetFolder(acc.ID, "INBOX")
	if f == nil || f.UIDValidity != 100 {
		t.Fatalf("expected UpsertFolders to preserve existing UIDValidity=100, got %+v", f)
	}

	// UpdateFolderSyncState must reject a mismatched UIDVALIDITY instead of silently flipping generations.
	if err := db.UpdateFolderSyncState(acc.ID, "INBOX", 200, 3, true, 1, false); !errors.Is(err, ErrUIDValidityMismatch) {
		t.Fatalf("expected ErrUIDValidityMismatch, got %v", err)
	}

	id := MessageIdentity{AccountID: acc.ID, FolderName: "INBOX", UIDValidity: 100, UID: 42}
	if err := db.UpsertMessageHeaders([]MessageRecord{
		{Identity: id, FromName: "Alice", Subject: "Toggle Race", ReceivedAt: time.Now(), Unread: true},
	}); err != nil {
		t.Fatal(err)
	}

	// User marks message read (op_version=1).
	if _, err := db.QueuePendingFlagOp(id, true); err != nil {
		t.Fatal(err)
	}
	ops, err := db.ListPendingFlagOps(acc.ID)
	if err != nil || len(ops) != 1 || ops[0].OpVersion != 1 || !ops[0].TargetSeen {
		t.Fatalf("expected op_version=1 target_seen=true, got %+v err=%v", ops, err)
	}

	// While STORE +FLAGS (\Seen) is in flight, user immediately marks message unread (op_version=2).
	if _, err := db.QueuePendingFlagOp(id, false); err != nil {
		t.Fatal(err)
	}

	// Slow worker finishes v1 and attempts to confirm it: must NOT delete v2 or overwrite unread=true!
	confirmed, err := db.ConfirmPendingFlagOp(id, 1, true)
	if err != nil {
		t.Fatal(err)
	}
	if confirmed {
		t.Fatalf("expected stale op_version=1 confirmation to return confirmed=false")
	}
	ops, _ = db.ListPendingFlagOps(acc.ID)
	if len(ops) != 1 || ops[0].OpVersion != 2 || ops[0].TargetSeen {
		t.Fatalf("expected v2 unread op preserved, got %+v", ops)
	}
	msg, _, _ := db.LoadMessageBody(id)
	if msg == nil || !msg.Unread {
		t.Fatalf("expected local message unread=true preserved after stale confirmation, got %+v", msg)
	}

	// Server flag reconciliation must also not overwrite unread while v2 pending op exists.
	if err := db.UpdateMessageUnreadFromServer(id, false); err != nil {
		t.Fatal(err)
	}
	msg, _, _ = db.LoadMessageBody(id)
	if msg == nil || !msg.Unread {
		t.Fatalf("expected UpdateMessageUnreadFromServer to skip message with pending op")
	}

	// Confirming v2 succeeds and clears pending_ops.
	confirmed, err = db.ConfirmPendingFlagOp(id, 2, false)
	if err != nil || !confirmed {
		t.Fatalf("expected op_version=2 confirmation to succeed, confirmed=%v err=%v", confirmed, err)
	}
	ops, _ = db.ListPendingFlagOps(acc.ID)
	if len(ops) != 0 {
		t.Fatalf("expected pending_ops empty after v2 confirm, got %+v", ops)
	}

	// Re-queue an op and trigger HandleUIDValidityChange -> must atomically clear messages, pending_ops, FTS.
	if _, err := db.QueuePendingFlagOp(id, true); err != nil {
		t.Fatal(err)
	}
	dropped, rebuilt, err := db.HandleUIDValidityChange(acc.ID, "INBOX", 200)
	if err != nil || !rebuilt || len(dropped) != 1 || dropped[0].Identity != id {
		t.Fatalf("HandleUIDValidityChange: rebuilt=%v dropped=%+v err=%v", rebuilt, dropped, err)
	}
	fAfter, _ := db.GetFolder(acc.ID, "INBOX")
	if fAfter == nil || fAfter.UIDValidity != 200 {
		t.Fatalf("expected folder UIDValidity updated to 200, got %+v", fAfter)
	}
}

func TestListMessagesUnlimitedWhenLimitZero(t *testing.T) {
	dir := t.TempDir()
	secrets := macos.NewMemorySecretStore()
	db, err := OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	acc, _, err := db.AddAccount(AccountRecord{
		Provider: "qq", Email: "many@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw", secrets)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertFolders(acc.ID, []FolderRecord{{
		AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 1, UnreadCount: 0, UnreadKnown: true,
	}}); err != nil {
		t.Fatal(err)
	}

	const total = 520
	batch := make([]MessageRecord, 0, total)
	base := time.Now()
	for i := 1; i <= total; i++ {
		batch = append(batch, MessageRecord{
			Identity:   MessageIdentity{AccountID: acc.ID, FolderName: "INBOX", UIDValidity: 1, UID: uint32(i)},
			FromName:   "Sender",
			Subject:    "Msg",
			ReceivedAt: base.Add(time.Duration(i) * time.Second),
		})
	}
	if err := db.UpsertMessageHeaders(batch); err != nil {
		t.Fatal(err)
	}

	all, err := db.ListMessages(acc.ID, "INBOX", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != total {
		t.Fatalf("expected ListMessages(limit=0) to return all %d messages, got %d", total, len(all))
	}
	limited, err := db.ListMessages(acc.ID, "INBOX", 10)
	if err != nil || len(limited) != 10 {
		t.Fatalf("expected ListMessages(limit=10) to return 10 messages, got %d err=%v", len(limited), err)
	}
}

func TestUnreadCountsBatchUpdateAndPendingOpRemoval(t *testing.T) {
	db, err := OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets := macos.NewMemorySecretStore()

	acc, _, err := db.AddAccount(AccountRecord{
		Provider: "qq", Email: "u@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw", secrets)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertFolders(acc.ID, []FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", UIDValidity: 0},
		{AccountID: acc.ID, Name: "Archive", DisplayName: "归档", UIDValidity: 50},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL().Exec(`UPDATE folders SET needs_recheck = 1 WHERE account_id = ? AND name = 'Archive'`, acc.ID); err != nil {
		t.Fatal(err)
	}

	// HandleUIDValidityChange 从 0 初始化时不应触发重建
	dropped, rebuilt, err := db.HandleUIDValidityChange(acc.ID, "INBOX", 77)
	if err != nil || rebuilt || len(dropped) != 0 {
		t.Fatalf("init uidvalidity from 0 should not rebuild: rebuilt=%v dropped=%v err=%v", rebuilt, dropped, err)
	}

	// UpdateFolderUnreadCount 仅更新正常且代次匹配的目录，跳过 needs_recheck 或不匹配代次
	if err := db.UpdateFolderUnreadCount(acc.ID, "INBOX", 77, 9); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateFolderUnreadCount(acc.ID, "INBOX", 88, 99); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateFolderUnreadCount(acc.ID, "Archive", 50, 5); err != nil {
		t.Fatal(err)
	}
	inbox, _ := db.GetFolder(acc.ID, "INBOX")
	archive, _ := db.GetFolder(acc.ID, "Archive")
	if inbox.UnreadCount != 9 || !inbox.UnreadKnown {
		t.Fatalf("unexpected INBOX unread state: %+v", inbox)
	}
	if archive.UnreadCount != 0 {
		t.Fatalf("needs_recheck folder unread should not be updated: %+v", archive)
	}

	id1 := MessageIdentity{AccountID: acc.ID, FolderName: "INBOX", UIDValidity: 77, UID: 1}
	id2 := MessageIdentity{AccountID: acc.ID, FolderName: "INBOX", UIDValidity: 77, UID: 2}
	if err := db.UpsertMessageHeaders([]MessageRecord{
		{Identity: id1, Subject: "M1", Unread: true, ReceivedAt: time.Now()},
		{Identity: id2, Subject: "M2", Unread: true, ReceivedAt: time.Now()},
	}); err != nil {
		t.Fatal(err)
	}

	// id1 存在本地 pending_op，批量更新服务端状态时必须保护 id1 只改 id2，且精确返回实际变更条数
	if _, err := db.QueuePendingFlagOp(id1, false); err != nil {
		t.Fatal(err)
	}
	changed, err := db.UpdateMessagesUnreadFromServer(map[MessageIdentity]bool{
		id1: false,
		id2: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if changed != 1 {
		t.Fatalf("expected 1 actually changed row, got %d", changed)
	}
	// 再次写入相同状态应返回 0 条变更
	changedAgain, err := db.UpdateMessagesUnreadFromServer(map[MessageIdentity]bool{
		id1: false,
		id2: false,
	})
	if err != nil || changedAgain != 0 {
		t.Fatalf("expected 0 changed rows on repeat update, got %d err=%v", changedAgain, err)
	}
	// 校验 ListMessageUIDs 与 ListMessagesByUIDs 仅返回同 UIDVALIDITY 的目标记录
	uidSet, err := db.ListMessageUIDs(acc.ID, "INBOX", 77)
	if err != nil || len(uidSet) != 2 {
		t.Fatalf("ListMessageUIDs got %+v err=%v", uidSet, err)
	}
	if otherSet, err := db.ListMessageUIDs(acc.ID, "INBOX", 99); err != nil || len(otherSet) != 0 {
		t.Fatalf("ListMessageUIDs mismatched uid_validity got %+v err=%v", otherSet, err)
	}
	byUIDs, err := db.ListMessagesByUIDs(acc.ID, "INBOX", 77, []uint32{2})
	if err != nil || len(byUIDs) != 1 || byUIDs[0].Identity.UID != 2 {
		t.Fatalf("ListMessagesByUIDs got %+v err=%v", byUIDs, err)
	}
	m1, _, _ := db.LoadMessageBody(id1)
	m2, _, _ := db.LoadMessageBody(id2)
	if !m1.Unread || m2.Unread {
		t.Fatalf("expected m1 unread=true (pending protected) and m2 unread=false, got m1=%v m2=%v", m1.Unread, m2.Unread)
	}

	// ListPendingFlagOpsByFolder & RemovePendingFlagOpVersion & RemovePendingFlagOp
	byFolder, err := db.ListPendingFlagOpsByFolder(acc.ID, "INBOX")
	if err != nil || len(byFolder) != 1 || byFolder[0].Identity != id1 {
		t.Fatalf("ListPendingFlagOpsByFolder got %+v err=%v", byFolder, err)
	}
	if removed, err := db.RemovePendingFlagOpVersion(id1, 999); err != nil || removed {
		t.Fatalf("wrong op_version should not remove pending op: removed=%v err=%v", removed, err)
	}
	if removed, err := db.RemovePendingFlagOpVersion(id1, byFolder[0].OpVersion); err != nil || !removed {
		t.Fatalf("matching op_version should remove pending op: removed=%v err=%v", removed, err)
	}
	if _, err := db.QueuePendingFlagOp(id2, true); err != nil {
		t.Fatal(err)
	}
	if err := db.RemovePendingFlagOp(id2); err != nil {
		t.Fatal(err)
	}
	if rem, _ := db.ListPendingFlagOpsByFolder(acc.ID, "INBOX"); len(rem) != 0 {
		t.Fatalf("expected empty pending_ops after RemovePendingFlagOp, got %+v", rem)
	}

	// HandleUIDValidityChange 变化后重置 unread_count=0 与 unread_known=false
	if _, rebuilt, err := db.HandleUIDValidityChange(acc.ID, "INBOX", 78); err != nil || !rebuilt {
		t.Fatalf("expected rebuild on uidvalidity 77->78, rebuilt=%v err=%v", rebuilt, err)
	}
	inboxAfter, _ := db.GetFolder(acc.ID, "INBOX")
	if inboxAfter.UnreadCount != 0 || inboxAfter.UnreadKnown {
		t.Fatalf("expected unread reset after UIDValidity change, got %+v", inboxAfter)
	}
}
