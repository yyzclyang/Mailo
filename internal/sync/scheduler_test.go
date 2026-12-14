package sync

import (
	"context"
	"crypto/tls"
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
