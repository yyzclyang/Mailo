package sync

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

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
}
