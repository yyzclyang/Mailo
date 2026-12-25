package sync

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"mailo/internal/mail"
	"mailo/internal/netx"
	"mailo/internal/platform/macos"
	"mailo/internal/store"
)

func TestSchedulerPauseSkipsNetworkRecoveryAndPollingFallbackWorks(t *testing.T) {
	srvAddr, rootPool, user := startTestIMAPMemServer(t, "user@qq.com", "pw-qq")
	host, portStr, _ := net.SplitHostPort(srvAddr)
	port, _ := strconv.Atoi(portStr)

	appendSampleRFC822(t, user, "INBOX", 1, false)

	dir := t.TempDir()
	db, err := store.OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	secrets := macos.NewMemorySecretStore()
	acc, _, err := db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "user@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw-qq", secrets)
	if err != nil {
		t.Fatal(err)
	}

	eng := NewEngine(db, secrets, netx.NewDialer())
	eng.ConnectOptionsFunc = func(store.AccountRecord) *mail.ConnectOptions {
		return &mail.ConnectOptions{
			HostOverride: host,
			PortOverride: port,
			TLSConfig:    &tls.Config{RootCAs: rootPool, ServerName: "127.0.0.1"},
		}
	}

	var mu sync.Mutex
	var events []SyncEvent
	sched := NewScheduler(eng, db, func(ev SyncEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	sched.PollInterval = 120 * time.Millisecond
	sched.BaseBackoff = 50 * time.Millisecond

	if err := sched.Reconcile(); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()

	// Wait for first sync event.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(events)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	mu.Lock()
	if len(events) == 0 {
		mu.Unlock()
		t.Fatalf("expected initial sync event")
	}
	firstEv := events[0]
	mu.Unlock()

	if firstEv.Offline && firstEv.Err != nil && strings.Contains(firstEv.Err.Error(), "operation not permitted") {
		t.Skip("sandbox blocks local TCP connect; run outside sandbox for full scheduler test")
	}
	if firstEv.Offline || !firstEv.UnreadKnown || firstEv.UnreadCount != 1 {
		t.Fatalf("unexpected first sync event: %+v", firstEv)
	}

	// Append a second message and verify polling fallback picks it up automatically!
	appendSampleRFC822(t, user, "INBOX", 2, false)
	deadline = time.Now().Add(3 * time.Second)
	pickedUp := false
	for time.Now().Before(deadline) {
		mu.Lock()
		for _, ev := range events {
			if ev.UnreadCount == 2 {
				pickedUp = true
				break
			}
		}
		mu.Unlock()
		if pickedUp {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !pickedUp {
		mu.Lock()
		evCopy := append([]SyncEvent(nil), events...)
		mu.Unlock()
		t.Fatalf("expected scheduler polling fallback to detect 2nd incoming message; events=%+v", evCopy)
	}

	// Manually pause account: worker stops immediately, network recovery & manual refresh MUST NOT touch it!
	if err := db.SetAccountEnabled(acc.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := sched.Reconcile(); err != nil {
		t.Fatal(err)
	}
	if sched.ActiveWorkerCount() != 0 {
		t.Fatalf("expected 0 active workers after pause, got %d", sched.ActiveWorkerCount())
	}

	mu.Lock()
	countAtPause := len(events)
	mu.Unlock()

	appendSampleRFC822(t, user, "INBOX", 3, false)
	sched.NotifyWakeOrNetworkRecovery()
	sched.RefreshAccount(acc.ID)
	sched.FlushBeforeQuit(500 * time.Millisecond)
	time.Sleep(250 * time.Millisecond)

	mu.Lock()
	countAfterPause := len(events)
	mu.Unlock()
	if countAfterPause != countAtPause {
		t.Fatalf("paused account received %d sync events after pause!", countAfterPause-countAtPause)
	}

	// Re-enable account: worker resumes cleanly and picks up message #3!
	if err := db.SetAccountEnabled(acc.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := sched.Reconcile(); err != nil {
		t.Fatal(err)
	}
	if sched.ActiveWorkerCount() != 1 {
		t.Fatalf("expected 1 active worker after resume, got %d", sched.ActiveWorkerCount())
	}
	deadline = time.Now().Add(3 * time.Second)
	resumed := false
	for time.Now().Before(deadline) {
		mu.Lock()
		for _, ev := range events {
			if ev.UnreadCount == 3 {
				resumed = true
				break
			}
		}
		mu.Unlock()
		if resumed {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !resumed {
		t.Fatalf("resumed account did not sync message #3")
	}

	// Also verify FlushBeforeQuit commits pending flag ops for enabled accounts cleanly!
	msgs, _ := db.ListMessages(acc.ID, "INBOX", 10)
	if len(msgs) > 0 {
		_, _ = db.QueuePendingFlagOp(msgs[0].Identity, true)
		sched.FlushBeforeQuit(2 * time.Second)
		remaining, _ := db.ListPendingFlagOps(acc.ID)
		if len(remaining) != 0 {
			t.Fatalf("expected FlushBeforeQuit to commit pending ops, remaining=%d", len(remaining))
		}
	}
	_ = context.Background()
}

func TestPausedAccountRejectsQueuedSessions(t *testing.T) {
	db, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets := macos.NewMemorySecretStore()
	acc, _, err := db.AddAccount(store.AccountRecord{
		Provider: "gmail", Email: "queued@gmail.com", Enabled: true, UsesOAuth: true, NetworkMode: netx.ModeDirect,
	}, "refresh", secrets)
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(db, secrets, netx.NewDialer())
	engine.ConnectOptionsFunc = func(store.AccountRecord) *mail.ConnectOptions {
		t.Fatal("已取消或暂停的任务尝试建立连接")
		return nil
	}
	s := NewScheduler(engine, db, nil)
	defer s.Stop()
	queued := engine.AccountContext(acc.ID)
	if err := db.SetAccountEnabled(acc.ID, false); err != nil {
		t.Fatal(err)
	}
	s.CancelAccount(acc.ID)
	if _, err := engine.OpenSession(engine.AccountContext(acc.ID), acc); err == nil {
		t.Fatal("旧的启用状态绕过暂停检查")
	}
	if err := db.SetAccountEnabled(acc.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.OpenSession(queued, acc); !errors.Is(err, context.Canceled) {
		t.Fatalf("恢复后旧任务仍可运行：%v", err)
	}
	if err := db.DeleteAccount(acc.ID, secrets); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.OpenSession(t.Context(), acc); err == nil {
		t.Fatal("已移除的账户仍可联网")
	}
}

func TestSchedulerWorkerExitAndConcurrentResume(t *testing.T) {
	db, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets := macos.NewMemorySecretStore()
	acc, _, err := db.AddAccount(store.AccountRecord{
		Provider: "gmail", Email: "resume@gmail.com", Enabled: true, NetworkMode: netx.ModeGlobal,
	}, "test", secrets)
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan SyncEvent, 8)
	s := NewScheduler(NewEngine(db, secrets, netx.NewDialer()), db, func(ev SyncEvent) { events <- ev })
	defer s.Stop()
	resume := func() *accountWorker {
		t.Helper()
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				if err := s.Reconcile(); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		// 未配置全局代理，任务应直接报告配置错误，不访问外网。
		select {
		case ev := <-events:
			if !ev.Offline || ev.AccountID != acc.ID {
				t.Fatal("未收到预期的账户事件")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("恢复后没有运行中的任务")
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		w := s.workers[acc.ID]
		if w == nil || len(s.workers) != 1 {
			t.Fatal("并发恢复未保留唯一任务")
		}
		return w
	}
	old := resume()
	if err := db.SetAccountEnabled(acc.ID, false); err != nil {
		t.Fatal(err)
	}
	s.RefreshAccount(acc.ID)
	select {
	case <-old.done:
	case <-time.After(3 * time.Second):
		t.Fatal("任务没有自行退出")
	}
	if s.ActiveWorkerCount() != 0 {
		t.Fatal("已退出的任务仍占用账户")
	}
	if err := db.SetAccountEnabled(acc.ID, true); err != nil {
		t.Fatal(err)
	}
	current := resume()
	s.mu.Lock()
	s.removeWorkerLocked(acc.ID, old)
	preserved := s.workers[acc.ID] == current
	s.mu.Unlock()
	if !preserved {
		t.Fatal("迟到的退出操作移除了新任务")
	}
}

func TestCtxLockRespectsCancellationAndWaitAccount(t *testing.T) {
	eng := NewEngine(nil, nil, nil)

	// 1. 锁被占用时必须响应 ctx 超时，避免 FlushBeforeQuit 卡死。
	l := eng.accountLock("acc-1")
	if err := l.acquire(context.Background()); err != nil {
		t.Fatalf("first acquire failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := l.acquire(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded while lock held, got %v", err)
	}
	l.release()

	// 2. MarkAccountBlocked 后新任务立即拒绝，WaitAccount 准确等待在途任务退出。
	doneOp, err := eng.beginAccountOp("acc-2")
	if err != nil {
		t.Fatalf("beginAccountOp failed: %v", err)
	}
	eng.MarkAccountBlocked("acc-2")
	if _, err := eng.beginAccountOp("acc-2"); !errors.Is(err, ErrAccountUnavailable) {
		t.Fatalf("expected ErrAccountUnavailable after MarkAccountBlocked, got %v", err)
	}

	waited := make(chan struct{})
	go func() {
		eng.WaitAccount("acc-2")
		close(waited)
	}()
	select {
	case <-waited:
		t.Fatalf("WaitAccount returned while op still in flight")
	case <-time.After(30 * time.Millisecond):
	}
	doneOp()
	select {
	case <-waited:
	case <-time.After(time.Second):
		t.Fatalf("WaitAccount did not wake after in-flight op completed")
	}

	// 3. UnblockAccount 解除屏蔽、CleanupAccount 清理全部内存索引表项
	eng.UnblockAccount("acc-2")
	if eng.IsAccountBlocked("acc-2") {
		t.Fatal("expected IsAccountBlocked=false after UnblockAccount")
	}
	_ = eng.folderLock("acc-2")
	_ = eng.syncFolderLock("acc-2", "INBOX")
	eng.recordLocalStore("acc-2")
	if !eng.recentLocalStore("acc-2", time.Minute) {
		t.Fatal("expected recentLocalStore=true immediately after recordLocalStore")
	}
	eng.CleanupAccount("acc-2")
	if eng.recentLocalStore("acc-2", time.Minute) {
		t.Fatal("expected lastStoreAt cleared by CleanupAccount")
	}
	eng.accMu.Lock()
	_, hasLock := eng.locks["acc-2"]
	_, hasFLock := eng.folderLocks["acc-2"]
	_, hasSLock := eng.syncLocks["acc-2\x00INBOX"]
	eng.accMu.Unlock()
	if hasLock || hasFLock || hasSLock {
		t.Fatalf("CleanupAccount left stale lock entries: lock=%v flock=%v slock=%v", hasLock, hasFLock, hasSLock)
	}
}

func TestSyncPendingOpsSkipsRecheckAndMissingFolderWithoutBlockingInbox(t *testing.T) {
	srvAddr, rootPool, user := startTestIMAPMemServer(t, "ops@qq.com", "pw-ops")
	host, portStr, _ := net.SplitHostPort(srvAddr)
	port, _ := strconv.Atoi(portStr)
	appendSampleRFC822(t, user, "INBOX", 1, false)
	// 创建字典序晚于 GhostFolder 的正常目录 Zeta，真正验证 GhostFolder 的 SELECT NO 不阻断后续目录
	if err := user.Create("Zeta", nil); err != nil {
		t.Fatal(err)
	}
	appendSampleRFC822(t, user, "Zeta", 2, false)

	db, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets := macos.NewMemorySecretStore()
	acc, _, err := db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "ops@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw-ops", secrets)
	if err != nil {
		t.Fatal(err)
	}

	eng := NewEngine(db, secrets, netx.NewDialer())
	eng.ConnectOptionsFunc = func(store.AccountRecord) *mail.ConnectOptions {
		return &mail.ConnectOptions{
			HostOverride: host,
			PortOverride: port,
			TLSConfig:    &tls.Config{RootCAs: rootPool, ServerName: "127.0.0.1"},
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 先做一次正常同步获取 INBOX 与 Zeta 的真实 UIDValidity 与消息
	if _, err := eng.SyncFolder(ctx, acc, "INBOX", 50); err != nil {
		if strings.Contains(err.Error(), "operation not permitted") {
			t.Skip("sandbox blocks local TCP connect")
		}
		t.Fatalf("initial SyncFolder INBOX: %v", err)
	}
	if _, err := eng.SyncFolder(ctx, acc, "Zeta", 50); err != nil {
		t.Fatalf("initial SyncFolder Zeta: %v", err)
	}
	msgs, err := db.ListMessages(acc.ID, "INBOX", 10)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("expected 1 inbox message, got %d err=%v", len(msgs), err)
	}
	zetaMsgs, err := db.ListMessages(acc.ID, "Zeta", 10)
	if err != nil || len(zetaMsgs) != 1 {
		t.Fatalf("expected 1 zeta message, got %d err=%v", len(zetaMsgs), err)
	}

	// 插入一个 NeedsRecheck 目录和一个服务端不存在的目录，并都排入 pending_op
	if err := db.UpsertFolders(acc.ID, []store.FolderRecord{
		{AccountID: acc.ID, Name: "Archive", DisplayName: "归档", UIDValidity: 55},
		{AccountID: acc.ID, Name: "GhostFolder", DisplayName: "幽灵", UIDValidity: 66},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL().Exec(`UPDATE folders SET needs_recheck = 1 WHERE account_id = ? AND name = 'Archive'`, acc.ID); err != nil {
		t.Fatal(err)
	}
	recheckID := store.MessageIdentity{AccountID: acc.ID, FolderName: "Archive", UIDValidity: 55, UID: 1}
	ghostID := store.MessageIdentity{AccountID: acc.ID, FolderName: "GhostFolder", UIDValidity: 66, UID: 1}
	_ = db.UpsertMessageHeaders([]store.MessageRecord{
		{Identity: recheckID, Subject: "R", Unread: true, ReceivedAt: time.Now()},
		{Identity: ghostID, Subject: "G", Unread: true, ReceivedAt: time.Now()},
	})

	// 通过 QueueAcceptedSeen 写入四个目录的 pending_op
	if err := eng.QueueAcceptedSeen(msgs[0].Identity, true); err != nil {
		t.Fatalf("QueueAcceptedSeen INBOX: %v", err)
	}
	if err := eng.QueueAcceptedSeen(zetaMsgs[0].Identity, true); err != nil {
		t.Fatalf("QueueAcceptedSeen Zeta: %v", err)
	}
	if err := eng.QueueAcceptedSeen(recheckID, true); err != nil {
		t.Fatalf("QueueAcceptedSeen Archive: %v", err)
	}
	if err := eng.QueueAcceptedSeen(ghostID, true); err != nil {
		t.Fatalf("QueueAcceptedSeen GhostFolder: %v", err)
	}

	// SyncPendingOps 必须提交 INBOX 与排在 GhostFolder 之后的 Zeta，跳过 NeedsRecheck，且返回 GhostFolder 的错误并保留其 op
	confirmed, syncErr := eng.SyncPendingOps(ctx, acc)
	if confirmed != 2 {
		t.Fatalf("expected 2 confirmed ops (INBOX + Zeta), got %d err=%v", confirmed, syncErr)
	}
	if syncErr == nil || !strings.Contains(syncErr.Error(), "GhostFolder") {
		t.Fatalf("expected GhostFolder SELECT error reported, got %v", syncErr)
	}
	inboxOps, _ := db.ListPendingFlagOpsByFolder(acc.ID, "INBOX")
	zetaOps, _ := db.ListPendingFlagOpsByFolder(acc.ID, "Zeta")
	recheckOps, _ := db.ListPendingFlagOpsByFolder(acc.ID, "Archive")
	ghostOps, _ := db.ListPendingFlagOpsByFolder(acc.ID, "GhostFolder")
	if len(inboxOps) != 0 || len(zetaOps) != 0 || len(recheckOps) != 1 || len(ghostOps) != 1 {
		t.Fatalf("unexpected remaining ops: inbox=%d zeta=%d archive=%d ghost=%d", len(inboxOps), len(zetaOps), len(recheckOps), len(ghostOps))
	}

	// SetSeen 拦截暂停与 blocked 账户；QueueAcceptedSeen 拦截已移除账户
	pausedAcc := acc
	pausedAcc.Enabled = false
	if err := eng.SetSeen(ctx, pausedAcc, msgs[0].Identity, false); err == nil {
		t.Fatal("SetSeen should reject paused account")
	}
	eng.MarkAccountBlocked(acc.ID)
	if err := eng.SetSeen(ctx, acc, msgs[0].Identity, false); !errors.Is(err, ErrAccountUnavailable) {
		t.Fatalf("SetSeen should reject blocked account, got %v", err)
	}
	eng.UnblockAccount(acc.ID)

	if err := db.DeleteAccount(acc.ID, secrets); err != nil {
		t.Fatal(err)
	}
	if err := eng.QueueAcceptedSeen(msgs[0].Identity, false); !errors.Is(err, ErrAccountRemoved) {
		t.Fatalf("QueueAcceptedSeen on deleted account should return ErrAccountRemoved, got %v", err)
	}
}

func TestSchedulerStopAndRestartAccountRespectsBlocked(t *testing.T) {
	db, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets := macos.NewMemorySecretStore()
	acc, _, err := db.AddAccount(store.AccountRecord{
		Provider: "gmail", Email: "restart@gmail.com", Enabled: true, NetworkMode: netx.ModeGlobal,
	}, "pw", secrets)
	if err != nil {
		t.Fatal(err)
	}

	eng := NewEngine(db, secrets, netx.NewDialer())
	sched := NewScheduler(eng, db, nil)
	sched.BaseBackoff = 5 * time.Second
	defer sched.Stop()

	if err := sched.Reconcile(); err != nil {
		t.Fatal(err)
	}
	if sched.ActiveWorkerCount() != 1 {
		t.Fatalf("expected 1 worker after Reconcile, got %d", sched.ActiveWorkerCount())
	}

	// StopAccount 同步停止并清空 worker
	sched.StopAccount(acc.ID)
	if sched.ActiveWorkerCount() != 0 {
		t.Fatalf("expected 0 workers after StopAccount, got %d", sched.ActiveWorkerCount())
	}

	// RestartAccount 在账户未屏蔽时重新拉起 worker
	sched.RestartAccount(acc.ID)
	if sched.ActiveWorkerCount() != 1 {
		t.Fatalf("expected 1 worker after RestartAccount, got %d", sched.ActiveWorkerCount())
	}

	// MarkAccountBlocked 后 RestartAccount 必须只停不重启
	eng.MarkAccountBlocked(acc.ID)
	sched.RestartAccount(acc.ID)
	if sched.ActiveWorkerCount() != 0 {
		t.Fatalf("expected 0 workers after RestartAccount on blocked account, got %d", sched.ActiveWorkerCount())
	}
}

func TestSchedulerConsecutivePasswordAuthFailuresBackoffAndManualRetry(t *testing.T) {
	srvAddr, rootPool, _ := startTestIMAPMemServer(t, "auth@qq.com", "real-password")
	host, portStr, _ := net.SplitHostPort(srvAddr)
	port, _ := strconv.Atoi(portStr)

	db, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets := macos.NewMemorySecretStore()
	acc, _, err := db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "auth@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "wrong-password", secrets)
	if err != nil {
		t.Fatal(err)
	}

	eng := NewEngine(db, secrets, netx.NewDialer())
	eng.ConnectOptionsFunc = func(store.AccountRecord) *mail.ConnectOptions {
		return &mail.ConnectOptions{
			HostOverride: host,
			PortOverride: port,
			TLSConfig:    &tls.Config{RootCAs: rootPool, ServerName: "127.0.0.1"},
		}
	}

	var authEventCount atomic.Int32
	var firstErrMu sync.Mutex
	var firstErr error
	sched := NewScheduler(eng, db, func(ev SyncEvent) {
		firstErrMu.Lock()
		if firstErr == nil {
			firstErr = ev.Err
		}
		firstErrMu.Unlock()
		var se *netx.StageError
		if ev.Offline && errors.As(ev.Err, &se) && se.Stage == netx.StageAuth {
			authEventCount.Add(1)
		}
	})
	sched.BaseBackoff = 15 * time.Millisecond
	sched.MaxBackoff = 30 * time.Millisecond
	defer sched.Stop()

	if err := sched.Reconcile(); err != nil {
		t.Fatal(err)
	}

	// 等待连续 3 次密码认证失败触发 15 分钟低频退避
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		firstErrMu.Lock()
		fe := firstErr
		firstErrMu.Unlock()
		if fe != nil && strings.Contains(fe.Error(), "operation not permitted") {
			t.Skip("sandbox blocks local TCP connect")
		}
		if authEventCount.Load() >= maxConsecutiveAuthFails {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if authEventCount.Load() < maxConsecutiveAuthFails {
		t.Fatalf("expected %d auth failure events, got %d", maxConsecutiveAuthFails, authEventCount.Load())
	}

	// 进入 15 分钟低频退避后，短时间内（远大于 MaxBackoff=30ms）不应继续高频重试
	countAtLockout := authEventCount.Load()
	time.Sleep(150 * time.Millisecond)
	if authEventCount.Load() != countAtLockout {
		t.Fatalf("expected worker to back off after %d auth failures, count rose from %d to %d", maxConsecutiveAuthFails, countAtLockout, authEventCount.Load())
	}

	// 手动触发 RefreshAccount 仍可立即唤醒重试
	sched.RefreshAccount(acc.ID)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && authEventCount.Load() == countAtLockout {
		time.Sleep(15 * time.Millisecond)
	}
	if authEventCount.Load() <= countAtLockout {
		t.Fatal("manual RefreshAccount did not wake backed-off auth worker")
	}
}

type noBodyStructureSession struct {
	imapserver.Session
	strippedCount *atomic.Int32
	rawFetchCount *atomic.Int32
}

func (s *noBodyStructureSession) Fetch(w *imapserver.FetchWriter, numSet imap.NumSet, options *imap.FetchOptions) error {
	// 当客户端仅探查 BODYSTRUCTURE（不拉 Envelope 与 BodySection）时剥离 BodyStructure，迫使引擎走 fetchRawMessagePeek 回退路径。
	if options != nil && options.BodyStructure != nil && !options.Envelope && len(options.BodySection) == 0 {
		if s.strippedCount != nil {
			s.strippedCount.Add(1)
		}
		stripped := *options
		stripped.BodyStructure = nil
		return s.Session.Fetch(w, numSet, &stripped)
	}
	if options != nil {
		for _, sec := range options.BodySection {
			if sec.Specifier == imap.PartSpecifierNone && len(sec.Part) == 0 && s.rawFetchCount != nil {
				s.rawFetchCount.Add(1)
			}
		}
	}
	return s.Session.Fetch(w, numSet, options)
}

func TestFetchBodyFallbackToRawMessagePeekAndGuards(t *testing.T) {
	var strippedCount, rawFetchCount atomic.Int32
	srvAddr, rootPool, user := startTestIMAPServer(t, "raw@qq.com", "pw-raw", func(base imapserver.Session) imapserver.Session {
		return &noBodyStructureSession{
			Session:       base,
			strippedCount: &strippedCount,
			rawFetchCount: &rawFetchCount,
		}
	})
	host, portStr, _ := net.SplitHostPort(srvAddr)
	port, _ := strconv.Atoi(portStr)

	rawMIME := fmt.Sprintf(
		"From: Alice <alice@example.com>\r\n"+
			"To: raw@qq.com\r\n"+
			"Subject: Raw Fallback\r\n"+
			"Date: %s\r\n"+
			"MIME-Version: 1.0\r\n"+
			"Content-Type: multipart/mixed; boundary=\"mix\"\r\n\r\n"+
			"--mix\r\n"+
			"Content-Type: text/html; charset=utf-8\r\n\r\n"+
			"<p>回退整封下载正文</p><img src=\"cid:pic@1\">\r\n"+
			"--mix\r\n"+
			"Content-Type: image/png\r\n"+
			"Content-ID: <pic@1>\r\n"+
			"Content-Disposition: inline\r\n"+
			"Content-Transfer-Encoding: base64\r\n\r\n"+
			"%s\r\n"+
			"--mix\r\n"+
			"Content-Type: application/pdf\r\n"+
			"Content-Disposition: attachment; filename=\"doc.pdf\"\r\n"+
			"Content-Transfer-Encoding: base64\r\n\r\n"+
			"%s\r\n"+
			"--mix--\r\n",
		time.Now().Format(time.RFC1123Z),
		base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nFAKE")),
		base64.StdEncoding.EncodeToString([]byte("%PDF-1.4")),
	)
	us := imapmemserver.NewUserSession(user)
	if _, err := us.Append("INBOX", bytes.NewReader([]byte(rawMIME)), &imap.AppendOptions{Time: time.Now()}); err != nil {
		us.Close()
		t.Fatal(err)
	}
	us.Close()

	db, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets := macos.NewMemorySecretStore()
	acc, _, err := db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "raw@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw-raw", secrets)
	if err != nil {
		t.Fatal(err)
	}

	eng := NewEngine(db, secrets, netx.NewDialer())
	eng.ConnectOptionsFunc = func(store.AccountRecord) *mail.ConnectOptions {
		return &mail.ConnectOptions{
			HostOverride: host,
			PortOverride: port,
			TLSConfig:    &tls.Config{RootCAs: rootPool, ServerName: "127.0.0.1"},
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := eng.SyncFolder(ctx, acc, "INBOX", 50); err != nil {
		if strings.Contains(err.Error(), "operation not permitted") {
			t.Skip("sandbox blocks local TCP connect")
		}
		t.Fatalf("SyncFolder failed: %v", err)
	}
	msgs, err := db.ListMessages(acc.ID, "INBOX", 10)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d err=%v", len(msgs), err)
	}
	id := msgs[0].Identity

	// 1. 暂停账户未命中本地正文缓存时拒绝联网下载
	paused := acc
	paused.Enabled = false
	if _, _, err := eng.FetchBody(ctx, paused, id); err == nil {
		t.Fatal("paused account should not download uncached body")
	}

	// 2. 正常触发 fetchRawMessagePeek 回退，完整解析 HTML、内联图与附件元数据，且保持未读
	loaded, inlines, err := eng.FetchBody(ctx, acc, id)
	if err != nil {
		t.Fatalf("FetchBody raw fallback failed: %v", err)
	}
	if !loaded.BodyCached || !strings.Contains(loaded.BodyHTML, "回退整封下载正文") || !loaded.Unread {
		t.Fatalf("unexpected fallback body: cached=%v unread=%v html=%q", loaded.BodyCached, loaded.Unread, loaded.BodyHTML)
	}
	if len(inlines) != 1 || inlines[0].CID != "pic@1" {
		t.Fatalf("expected 1 inline resource from raw fallback, got %+v", inlines)
	}
	if len(loaded.Attachments) != 1 || loaded.Attachments[0].Filename != "doc.pdf" || loaded.Attachments[0].PartID != "" {
		t.Fatalf("expected 1 raw-fallback attachment metadata with empty PartID, got %+v", loaded.Attachments)
	}
	if strippedCount.Load() == 0 || rawFetchCount.Load() == 0 {
		t.Fatalf("expected raw fallback path invoked, got stripped=%d rawFetch=%d", strippedCount.Load(), rawFetchCount.Load())
	}

	// 3. UIDValidity 不匹配时 fetchRawMessagePeek 必须拒绝读取旧代邮件
	badID := id
	badID.UIDValidity++
	if _, err := eng.fetchRawMessagePeek(ctx, acc, badID); err == nil {
		t.Fatal("fetchRawMessagePeek should reject mismatched UIDValidity")
	}
}
