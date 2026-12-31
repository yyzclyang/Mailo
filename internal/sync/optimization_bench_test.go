package sync

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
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

type countingIMAPMetrics struct {
	conns            atomic.Int32
	listCalls        atomic.Int32
	selectCalls      atomic.Int32
	selectFailures   atomic.Int32
	searchFailures   atomic.Int32
	idleCalls        atomic.Int32
	idleEntered      atomic.Int32
	failSelectBudget atomic.Int32
	failSearchBudget atomic.Int32
	failLoginBudget  atomic.Int32
}

func (m *countingIMAPMetrics) reset() {
	m.conns.Store(0)
	m.listCalls.Store(0)
	m.selectCalls.Store(0)
	m.selectFailures.Store(0)
	m.searchFailures.Store(0)
	m.idleCalls.Store(0)
	m.idleEntered.Store(0)
}

func consumeBudget(budget *atomic.Int32) bool {
	for {
		cur := budget.Load()
		if cur <= 0 {
			return false
		}
		if budget.CompareAndSwap(cur, cur-1) {
			return true
		}
	}
}

type countingIdleSession struct {
	imapserver.Session
	metrics *countingIMAPMetrics
}

func (s *countingIdleSession) Login(username, password string) error {
	if consumeBudget(&s.metrics.failLoginBudget) {
		return errors.New("simulated idle prep auth failure")
	}
	return s.Session.Login(username, password)
}

func (s *countingIdleSession) List(w *imapserver.ListWriter, ref string, patterns []string, options *imap.ListOptions) error {
	s.metrics.listCalls.Add(1)
	return s.Session.List(w, ref, patterns, options)
}

func (s *countingIdleSession) Select(mailbox string, options *imap.SelectOptions) (*imap.SelectData, error) {
	s.metrics.selectCalls.Add(1)
	if options != nil && options.ReadOnly && consumeBudget(&s.metrics.failSelectBudget) {
		s.metrics.selectFailures.Add(1)
		return nil, errors.New("simulated transient idle prep select failure")
	}
	return s.Session.Select(mailbox, options)
}

func (s *countingIdleSession) Search(kind imapserver.NumKind, criteria *imap.SearchCriteria, options *imap.SearchOptions) (*imap.SearchData, error) {
	if consumeBudget(&s.metrics.failSearchBudget) {
		s.metrics.searchFailures.Add(1)
		return nil, errors.New("simulated transient search failure")
	}
	return s.Session.Search(kind, criteria, options)
}

func (s *countingIdleSession) Idle(w *imapserver.UpdateWriter, stop <-chan struct{}) error {
	s.metrics.idleCalls.Add(1)
	s.metrics.idleEntered.Add(1)
	return s.Session.Idle(w, stop)
}

func startCountingIdleIMAPServer(t testing.TB, username, password string, enableIdle bool) (string, *x509.CertPool, *imapmemserver.User, *countingIMAPMetrics) {
	t.Helper()
	mem := imapmemserver.New()
	user := imapmemserver.NewUser(username, password)
	if err := user.Create("INBOX", nil); err != nil {
		t.Fatal(err)
	}
	if err := user.Create("Archive", nil); err != nil {
		t.Fatal(err)
	}
	mem.AddUser(user)

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)

	metrics := &countingIMAPMetrics{}
	caps := imap.CapSet{imap.CapIMAP4rev1: {}}
	if enableIdle {
		caps[imap.CapIdle] = struct{}{}
	}
	srv := imapserver.New(&imapserver.Options{
		NewSession: func(conn *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			metrics.conns.Add(1)
			return &countingIdleSession{
				Session: mem.NewSession(),
				metrics: metrics,
			}, nil, nil
		},
		Caps:         caps,
		InsecureAuth: true,
	})

	tlsCert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{tlsCert}})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return ln.Addr().String(), pool, user, metrics
}

func TestMeasureIdleArrivalAndPrepFailure(t *testing.T) {
	srvAddr, rootPool, user, metrics := startCountingIdleIMAPServer(t, "idle@qq.com", "pw-idle", true)
	host, portStr, _ := net.SplitHostPort(srvAddr)
	port, _ := strconv.Atoi(portStr)

	appendSampleRFC822(t, user, "INBOX", 1, false)

	db, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets := macos.NewMemorySecretStore()
	_, _, err = db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "idle@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw-idle", secrets)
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
	var armIdlePrepFail atomic.Int32
	sched := NewScheduler(eng, db, func(ev SyncEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
		if ev.UnreadCount == 3 && armIdlePrepFail.CompareAndSwap(1, 0) {
			metrics.failSelectBudget.Store(1)
		}
	})
	sched.PollInterval = 800 * time.Millisecond
	sched.BaseBackoff = 50 * time.Millisecond
	sched.IdlePrepBackoffs = []time.Duration{40 * time.Millisecond, 120 * time.Millisecond}
	if err := sched.Reconcile(); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()

	waitUntil := func(cond func() bool, timeout time.Duration) bool {
		dl := time.Now().Add(timeout)
		for time.Now().Before(dl) {
			if cond() {
				return true
			}
			time.Sleep(5 * time.Millisecond)
		}
		return cond()
	}

	if !waitUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) > 0
	}, 4*time.Second) {
		t.Fatal("initial sync did not finish")
	}
	mu.Lock()
	firstEv := events[0]
	mu.Unlock()
	if firstEv.Offline && firstEv.Err != nil && strings.Contains(firstEv.Err.Error(), "operation not permitted") {
		t.Skip("sandbox blocks local TCP connect")
	}
	if !waitUntil(func() bool { return metrics.idleEntered.Load() >= 1 }, 3*time.Second) {
		t.Fatalf("did not enter initial IDLE; conns=%d idleCalls=%d", metrics.conns.Load(), metrics.idleCalls.Load())
	}

	// 采集单次 IDLE 推送新邮件触发同步到重新进入 IDLE 的指标。
	metrics.reset()
	arrivalStart := time.Now()
	appendSampleRFC822(t, user, "INBOX", 2, false)
	if !waitUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, ev := range events {
			if ev.UnreadCount == 2 {
				return true
			}
		}
		return false
	}, 4*time.Second) {
		t.Fatal("did not receive IDLE-triggered arrival sync")
	}
	arrivalElapsed := time.Since(arrivalStart)
	if !waitUntil(func() bool { return metrics.idleEntered.Load() >= 1 }, 3*time.Second) {
		t.Fatal("did not re-enter IDLE after arrival")
	}
	t.Logf("METRIC_IDLE_ARRIVAL conns=%d listCalls=%d selectCalls=%d arrivalLatency=%v",
		metrics.conns.Load(), metrics.listCalls.Load(), metrics.selectCalls.Load(), arrivalElapsed)
	if metrics.conns.Load() != 2 || metrics.listCalls.Load() != 0 {
		t.Fatalf("expected IDLE arrival to use 2 conns and 0 LIST calls, got conns=%d list=%d",
			metrics.conns.Load(), metrics.listCalls.Load())
	}
	mu.Lock()
	lastEv := events[len(events)-1]
	mu.Unlock()
	if lastEv.FoldersSynced {
		t.Fatalf("expected IDLE-triggered sync to report FoldersSynced=false, got %+v", lastEv)
	}

	// 采集 IDLE 准备期（SELECT）临时故障 1 次后的恢复等待时间：
	// 在 SyncFolder 同步第 3 封邮件成功发出事件瞬间注入 1 次 SELECT 失败，精准命中紧随其后的 IDLE 准备期。
	metrics.reset()
	armIdlePrepFail.Store(1)
	failStart := time.Now()
	appendSampleRFC822(t, user, "INBOX", 3, false)
	if !waitUntil(func() bool { return metrics.idleEntered.Load() >= 1 }, 5*time.Second) {
		t.Fatalf("did not recover into IDLE after transient failure; idleCalls=%d", metrics.idleCalls.Load())
	}
	recoverElapsed := time.Since(failStart)
	t.Logf("METRIC_IDLE_PREP_FAIL_RECOVER recoverElapsed=%v idleCalls=%d conns=%d listCalls=%d selectFailures=%d",
		recoverElapsed, metrics.idleCalls.Load(), metrics.conns.Load(), metrics.listCalls.Load(), metrics.selectFailures.Load())
	if metrics.selectFailures.Load() != 1 {
		t.Fatalf("expected exactly 1 injected IDLE prep SELECT failure, got %d", metrics.selectFailures.Load())
	}
	if recoverElapsed >= 550*time.Millisecond {
		t.Fatalf("expected short IDLE prep retry (<550ms vs 800ms poll), got %v", recoverElapsed)
	}
	if metrics.listCalls.Load() != 0 {
		t.Fatalf("expected 0 LIST calls during transient IDLE prep recovery, got %d", metrics.listCalls.Load())
	}
}

func TestSchedulerServerRejectsInboxTriggersFallbackListAndSync(t *testing.T) {
	srvAddr, rootPool, user, metrics := startCountingIdleIMAPServer(t, "fallback@qq.com", "pw-fb", true)
	host, portStr, _ := net.SplitHostPort(srvAddr)
	port, _ := strconv.Atoi(portStr)
	appendSampleRFC822(t, user, "INBOX", 1, false)

	db, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets := macos.NewMemorySecretStore()
	_, _, err = db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "fallback@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw-fb", secrets)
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
	// 定期目录核对与轮询周期设为长间隔，确保只能由 shouldFallbackFolderSync 同轮兜底触发 LIST 并成功。
	sched.FolderSyncPeriod = 10 * time.Minute
	sched.PollInterval = 10 * time.Minute
	sched.BaseBackoff = 50 * time.Millisecond
	if err := sched.Reconcile(); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()

	waitUntil := func(cond func() bool, timeout time.Duration) bool {
		dl := time.Now().Add(timeout)
		for time.Now().Before(dl) {
			if cond() {
				return true
			}
			time.Sleep(5 * time.Millisecond)
		}
		return cond()
	}

	if !waitUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) > 0
	}, 4*time.Second) {
		t.Fatal("initial sync timeout")
	}
	mu.Lock()
	if events[0].Offline && events[0].Err != nil && strings.Contains(events[0].Err.Error(), "operation not permitted") {
		mu.Unlock()
		t.Skip("sandbox blocks local TCP connect")
	}
	mu.Unlock()
	if !waitUntil(func() bool { return metrics.idleEntered.Load() >= 1 }, 3*time.Second) {
		t.Fatal("did not enter IDLE before injecting SyncFolder SELECT error")
	}

	// 此时 worker 稳定停留在 IDLE，重置计数后注入 1 次 SELECT 拒绝并追加新邮件：
	// 退出 IDLE 后先走跳过 SyncFolders 的普通 SyncFolder，该次 SELECT 被精准拒绝并立刻触发 shouldFallbackFolderSync。
	metrics.reset()
	mu.Lock()
	evBefore := len(events)
	mu.Unlock()
	metrics.failSelectBudget.Store(1)
	appendSampleRFC822(t, user, "INBOX", 2, false)

	if !waitUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, ev := range events[evBefore:] {
			if !ev.Offline && ev.UnreadCount == 2 {
				return true
			}
		}
		return false
	}, 4*time.Second) {
		mu.Lock()
		evCopy := append([]SyncEvent(nil), events[evBefore:]...)
		mu.Unlock()
		t.Fatalf("fallback SyncFolders + retry SyncFolder did not succeed; events=%+v listCalls=%d selectCalls=%d",
			evCopy, metrics.listCalls.Load(), metrics.selectCalls.Load())
	}
	if !waitUntil(func() bool { return metrics.idleEntered.Load() >= 1 }, 3*time.Second) {
		t.Fatal("did not re-enter IDLE after fallback recovery")
	}

	mu.Lock()
	afterEvents := append([]SyncEvent(nil), events[evBefore:]...)
	mu.Unlock()
	for _, ev := range afterEvents {
		if ev.Offline {
			t.Fatalf("same-round shouldFallbackFolderSync should recover without emitting offline event: %+v", afterEvents)
		}
	}
	lastEv := afterEvents[len(afterEvents)-1]
	if !lastEv.FoldersSynced {
		t.Fatalf("expected FoldersSynced=true after fallback SyncFolders, got %+v", lastEv)
	}
	if metrics.selectFailures.Load() != 1 {
		t.Fatalf("expected exactly 1 injected SyncFolder SELECT failure, got %d", metrics.selectFailures.Load())
	}
	if metrics.listCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 fallback LIST call, got %d", metrics.listCalls.Load())
	}
	if metrics.selectCalls.Load() < 3 {
		t.Fatalf("expected >=3 SELECT calls (1 rejected SyncFolder + 1 fallback SyncFolder + 1 IDLE), got %d", metrics.selectCalls.Load())
	}
}

func TestSchedulerNonFolderErrorDoesNotFallbackListOrForceNextList(t *testing.T) {
	srvAddr, rootPool, user, metrics := startCountingIdleIMAPServer(t, "nofallback@qq.com", "pw-nf", true)
	host, portStr, _ := net.SplitHostPort(srvAddr)
	port, _ := strconv.Atoi(portStr)
	appendSampleRFC822(t, user, "INBOX", 1, false)

	db, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets := macos.NewMemorySecretStore()
	_, _, err = db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "nofallback@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw-nf", secrets)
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
	sched.FolderSyncPeriod = 10 * time.Minute
	sched.PollInterval = 10 * time.Minute
	sched.BaseBackoff = 30 * time.Millisecond
	sched.MaxBackoff = 60 * time.Millisecond
	if err := sched.Reconcile(); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()

	waitUntil := func(cond func() bool, timeout time.Duration) bool {
		dl := time.Now().Add(timeout)
		for time.Now().Before(dl) {
			if cond() {
				return true
			}
			time.Sleep(5 * time.Millisecond)
		}
		return cond()
	}

	if !waitUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) > 0
	}, 4*time.Second) {
		t.Fatal("initial sync timeout")
	}
	mu.Lock()
	if events[0].Offline && events[0].Err != nil && strings.Contains(events[0].Err.Error(), "operation not permitted") {
		mu.Unlock()
		t.Skip("sandbox blocks local TCP connect")
	}
	mu.Unlock()
	if !waitUntil(func() bool { return metrics.idleEntered.Load() >= 1 }, 3*time.Second) {
		t.Fatal("did not enter IDLE before injecting Search error")
	}

	// 注入 2 次 SEARCH 错误（分别命中窗口 UID SEARCH 与其回退的 UID SEARCH ALL），让 SyncFolder 真实返回拉取失败：
	// 必须走正常退避重试，既不当轮兜底 LIST，也不置 needFolderSync 让下一轮重复 LIST。
	metrics.reset()
	mu.Lock()
	evBefore := len(events)
	mu.Unlock()
	metrics.failSearchBudget.Store(2)
	appendSampleRFC822(t, user, "INBOX", 2, false)

	if !waitUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, ev := range events[evBefore:] {
			if !ev.Offline && ev.UnreadCount == 2 {
				return true
			}
		}
		return false
	}, 4*time.Second) {
		t.Fatalf("expected normal retry to succeed after transient search error; searchFailures=%d listCalls=%d",
			metrics.searchFailures.Load(), metrics.listCalls.Load())
	}
	if !waitUntil(func() bool { return metrics.idleEntered.Load() >= 1 }, 3*time.Second) {
		t.Fatal("did not re-enter IDLE after retry recovery")
	}

	if metrics.searchFailures.Load() != 2 {
		t.Fatalf("expected exactly 2 injected search failures (window + fallback search), got %d", metrics.searchFailures.Load())
	}
	if metrics.listCalls.Load() != 0 {
		t.Fatalf("non-folder search error must not trigger immediate or next-round LIST, got listCalls=%d", metrics.listCalls.Load())
	}
	mu.Lock()
	sawOffline := false
	for _, ev := range events[evBefore:] {
		if ev.Offline {
			sawOffline = true
		}
	}
	mu.Unlock()
	if !sawOffline {
		t.Fatal("expected transient search error to go through normal offline retry path")
	}
}

func TestShouldFallbackFolderSyncClassification(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"本地目录失效", fmt.Errorf("%w: 文件夹已在服务器移除", ErrFolderInvalid), true},
		{"UIDVALIDITY冲突", store.ErrUIDValidityMismatch, true},
		{"服务器明确NO拒绝SELECT", &folderSelectError{folder: "INBOX", err: &imap.Error{Type: imap.StatusResponseTypeNo, Text: "NONEXISTENT"}}, true},
		{"SELECT阶段超时不补LIST", &folderSelectError{folder: "INBOX", err: context.DeadlineExceeded}, false},
		{"SELECT阶段连接中断不补LIST", &folderSelectError{folder: "INBOX", err: io.EOF}, false},
		{"普通拉取邮件失败不补LIST", errors.New("UID FETCH headers: EOF"), false},
		{"数据库读写错误不补LIST", errors.New("database is locked"), false},
		{"代理阶段错误不补LIST", &netx.StageError{Stage: netx.StageProxy, Message: "代理不可达"}, false},
		{"认证阶段错误不补LIST", &netx.StageError{Stage: netx.StageAuth, Message: "密码错误"}, false},
	}
	for _, tc := range cases {
		if got := shouldFallbackFolderSync(tc.err); got != tc.want {
			t.Errorf("%s: shouldFallbackFolderSync(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}

func TestSchedulerPeriodicFolderSyncNotDelayedByIdleAndFallbackOnError(t *testing.T) {
	srvAddr, rootPool, user, metrics := startCountingIdleIMAPServer(t, "period@qq.com", "pw-period", true)
	host, portStr, _ := net.SplitHostPort(srvAddr)
	port, _ := strconv.Atoi(portStr)
	appendSampleRFC822(t, user, "INBOX", 1, false)

	db, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets := macos.NewMemorySecretStore()
	acc, _, err := db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "period@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw-period", secrets)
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
	sched.PollInterval = 500 * time.Millisecond
	sched.FolderSyncPeriod = 150 * time.Millisecond
	sched.BaseBackoff = 40 * time.Millisecond
	if err := sched.Reconcile(); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()

	waitUntil := func(cond func() bool, timeout time.Duration) bool {
		dl := time.Now().Add(timeout)
		for time.Now().Before(dl) {
			if cond() {
				return true
			}
			time.Sleep(5 * time.Millisecond)
		}
		return cond()
	}

	if !waitUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) > 0
	}, 4*time.Second) {
		t.Fatal("initial sync timeout")
	}
	mu.Lock()
	if events[0].Offline && events[0].Err != nil && strings.Contains(events[0].Err.Error(), "operation not permitted") {
		mu.Unlock()
		t.Skip("sandbox blocks local TCP connect")
	}
	mu.Unlock()
	if !waitUntil(func() bool { return metrics.idleEntered.Load() >= 1 }, 3*time.Second) {
		t.Fatal("did not enter IDLE")
	}

	// 1. 持续来信在周期内跳过 LIST，但超过 FolderSyncPeriod 后必须按期触发一次 LIST，不被来信推迟。
	metrics.reset()
	appendSampleRFC822(t, user, "INBOX", 2, false)
	if !waitUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return events[len(events)-1].UnreadCount == 2
	}, 3*time.Second) {
		t.Fatal("2nd mail not synced")
	}
	if metrics.listCalls.Load() != 0 {
		t.Fatalf("expected 0 LIST within FolderSyncPeriod, got %d", metrics.listCalls.Load())
	}

	time.Sleep(180 * time.Millisecond)
	appendSampleRFC822(t, user, "INBOX", 3, false)
	if !waitUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return events[len(events)-1].UnreadCount == 3
	}, 3*time.Second) {
		t.Fatal("3rd mail not synced after FolderSyncPeriod")
	}
	if metrics.listCalls.Load() < 1 {
		t.Fatalf("expected periodic LIST after FolderSyncPeriod despite continuous arrivals, got %d", metrics.listCalls.Load())
	}

	// 2. 手动刷新必须触发 LIST 核对目录树。
	if !waitUntil(func() bool { return metrics.idleEntered.Load() >= 1 }, 3*time.Second) {
		t.Fatal("did not re-enter IDLE before manual refresh")
	}
	metrics.reset()
	mu.Lock()
	evBeforeManual := len(events)
	mu.Unlock()
	sched.RefreshAccount(acc.ID)
	if !waitUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) > evBeforeManual
	}, 3*time.Second) {
		t.Fatal("manual refresh did not emit event")
	}
	if metrics.listCalls.Load() < 1 {
		t.Fatalf("expected manual RefreshAccount to run SyncFolders, listCalls=%d", metrics.listCalls.Load())
	}

	// 3. 当本地目录被标为 NeedsRecheck 时，后台同步必须自动回退执行 SyncFolders。
	if !waitUntil(func() bool { return metrics.idleEntered.Load() >= 1 }, 3*time.Second) {
		t.Fatal("did not re-enter IDLE before NeedsRecheck test")
	}
	// 用同名消失再恢复制造 NeedsRecheck 状态。
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []store.FolderRecord{
		{AccountID: acc.ID, Name: "Archive", DisplayName: "归档"},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []store.FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱"},
		{AccountID: acc.ID, Name: "Archive", DisplayName: "归档"},
	}, true); err != nil {
		t.Fatal(err)
	}
	metrics.reset()
	appendSampleRFC822(t, user, "INBOX", 4, false)
	if !waitUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return events[len(events)-1].UnreadCount == 4
	}, 3*time.Second) {
		t.Fatal("4th mail not synced after NeedsRecheck")
	}
	if metrics.listCalls.Load() < 1 {
		t.Fatalf("expected NeedsRecheck inbox to trigger SyncFolders fallback, got listCalls=%d", metrics.listCalls.Load())
	}
}

func TestSchedulerIdlePrepRetryScheduleNotResetBySyncAndUnsupportedIdlePolls(t *testing.T) {
	srvAddr, rootPool, user, metrics := startCountingIdleIMAPServer(t, "prep@qq.com", "pw-prep", true)
	host, portStr, _ := net.SplitHostPort(srvAddr)
	port, _ := strconv.Atoi(portStr)
	appendSampleRFC822(t, user, "INBOX", 1, false)

	db, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets := macos.NewMemorySecretStore()
	_, _, err = db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "prep@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw-prep", secrets)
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
	var syncTimes []time.Time
	var firstErr error
	var failRemaining atomic.Int32
	failRemaining.Store(3) // 连续 3 次 IDLE 准备期失败：40ms -> 110ms -> 260ms，第 4 次成功进入 IDLE。

	sched := NewScheduler(eng, db, func(ev SyncEvent) {
		mu.Lock()
		if firstErr == nil && ev.Err != nil {
			firstErr = ev.Err
		}
		if !ev.Offline {
			syncTimes = append(syncTimes, time.Now())
			if failRemaining.Add(-1) >= 0 {
				metrics.failSelectBudget.Store(1)
			}
		}
		mu.Unlock()
	})
	sched.IdlePrepBackoffs = []time.Duration{40 * time.Millisecond, 120 * time.Millisecond}
	sched.PollInterval = 360 * time.Millisecond
	sched.BaseBackoff = 30 * time.Millisecond
	if err := sched.Reconcile(); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		fe := firstErr
		n := len(syncTimes)
		mu.Unlock()
		if fe != nil && strings.Contains(fe.Error(), "operation not permitted") {
			t.Skip("sandbox blocks local TCP connect")
		}
		if n >= 4 && metrics.idleEntered.Load() >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	times := append([]time.Time(nil), syncTimes...)
	mu.Unlock()
	if len(times) < 4 {
		t.Fatalf("expected at least 4 sync completions covering 3 prep failures + recovery, got %d", len(times))
	}
	d1 := times[1].Sub(times[0])
	d2 := times[2].Sub(times[1])
	d3 := times[3].Sub(times[2])
	t.Logf("METRIC_IDLE_PREP_SCHEDULE d1=%v d2=%v d3=%v", d1, d2, d3)
	if metrics.selectFailures.Load() != 3 {
		t.Fatalf("expected exactly 3 injected IDLE prep SELECT failures, got %d", metrics.selectFailures.Load())
	}
	if d1 < 25*time.Millisecond || d1 >= d2 || d1 >= 250*time.Millisecond {
		t.Fatalf("expected 1st retry in short first backoff (<d2 and <250ms), got d1=%v d2=%v d3=%v", d1, d2, d3)
	}
	if d2 < 85*time.Millisecond || d2 >= d3 || d2 >= 320*time.Millisecond {
		t.Fatalf("expected 2nd retry in second backoff (not reset by SyncFolder success, <d3), got d1=%v d2=%v d3=%v", d1, d2, d3)
	}
	if d3 < 280*time.Millisecond {
		t.Fatalf("expected 3rd retry to fall back to PollInterval (~360ms), got d1=%v d2=%v d3=%v", d1, d2, d3)
	}

	// 不支持 IDLE 的服务端（CAPABILITY 仅声明 IMAP4rev1，不含 IDLE）应直接按 PollInterval 轮询，不走短退避。
	srvNoIdle, poolNoIdle := startNoIdleIMAPStub(t)
	niHost, niPortStr, _ := net.SplitHostPort(srvNoIdle)
	niPort, _ := strconv.Atoi(niPortStr)

	db2, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	secrets2 := macos.NewMemorySecretStore()
	_, _, err = db2.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "noidle@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw-ni", secrets2)
	if err != nil {
		t.Fatal(err)
	}
	eng2 := NewEngine(db2, secrets2, netx.NewDialer())
	eng2.ConnectOptionsFunc = func(store.AccountRecord) *mail.ConnectOptions {
		return &mail.ConnectOptions{
			HostOverride: niHost,
			PortOverride: niPort,
			TLSConfig:    &tls.Config{RootCAs: poolNoIdle, ServerName: "127.0.0.1"},
		}
	}
	var niMu sync.Mutex
	var niTimes []time.Time
	var niOffline []error
	sched2 := NewScheduler(eng2, db2, func(ev SyncEvent) {
		niMu.Lock()
		if ev.Offline {
			niOffline = append(niOffline, ev.Err)
		} else {
			niTimes = append(niTimes, time.Now())
		}
		niMu.Unlock()
	})
	sched2.IdlePrepBackoffs = []time.Duration{20 * time.Millisecond, 40 * time.Millisecond}
	sched2.PollInterval = 180 * time.Millisecond
	if err := sched2.Reconcile(); err != nil {
		t.Fatal(err)
	}
	defer sched2.Stop()

	dl2 := time.Now().Add(3 * time.Second)
	for time.Now().Before(dl2) {
		niMu.Lock()
		n := len(niTimes)
		niMu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	niMu.Lock()
	if len(niTimes) < 2 {
		niMu.Unlock()
		t.Fatalf("expected unsupported-IDLE server to poll twice, got ok=%d offline=%v", len(niTimes), niOffline)
	}
	pollDelta := niTimes[1].Sub(niTimes[0])
	niMu.Unlock()
	if pollDelta < 140*time.Millisecond {
		t.Fatalf("unsupported-IDLE server should wait PollInterval (~180ms), got %v", pollDelta)
	}
}

func startNoIdleIMAPStub(t testing.TB) (string, *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	tlsCert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{tlsCert}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = conn.Write([]byte("* OK [CAPABILITY IMAP4rev1] ready\r\n"))
				sc := bufio.NewScanner(conn)
				for sc.Scan() {
					line := strings.TrimSpace(sc.Text())
					parts := strings.Fields(line)
					if len(parts) < 2 {
						continue
					}
					tag, cmd := parts[0], strings.ToUpper(parts[1])
					switch cmd {
					case "CAPABILITY":
						_, _ = conn.Write([]byte("* CAPABILITY IMAP4rev1\r\n" + tag + " OK CAPABILITY completed\r\n"))
					case "LOGIN":
						_, _ = conn.Write([]byte(tag + " OK [CAPABILITY IMAP4rev1] LOGIN completed\r\n"))
					case "LIST":
						_, _ = conn.Write([]byte("* LIST () \"/\" \"INBOX\"\r\n" + tag + " OK LIST completed\r\n"))
					case "STATUS":
						_, _ = conn.Write([]byte("* STATUS \"INBOX\" (UIDVALIDITY 1 UNSEEN 0)\r\n" + tag + " OK STATUS completed\r\n"))
					case "SELECT", "EXAMINE":
						_, _ = conn.Write([]byte("* 0 EXISTS\r\n* OK [UIDVALIDITY 1] ok\r\n* OK [UIDNEXT 1] ok\r\n" + tag + " OK [READ-ONLY] SELECT completed\r\n"))
					case "LOGOUT":
						_, _ = conn.Write([]byte("* BYE bye\r\n" + tag + " OK LOGOUT completed\r\n"))
						return
					default:
						_, _ = conn.Write([]byte(tag + " OK completed\r\n"))
					}
				}
			}(c)
		}
	}()
	return ln.Addr().String(), pool
}

func TestSchedulerAutoRecoverRespectsAuthBackoffAndStaggersAccounts(t *testing.T) {
	// 1. 密码认证连续失败 3 次进入 15 分钟退避后，NotifyWakeOrNetworkRecovery 不得提前重试，手动 RefreshAccount 可以。
	srvAuth, poolAuth, _ := startTestIMAPMemServer(t, "auth@qq.com", "correct-pw")
	aHost, aPortStr, _ := net.SplitHostPort(srvAuth)
	aPort, _ := strconv.Atoi(aPortStr)

	db, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets := macos.NewMemorySecretStore()
	accPass, _, err := db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "auth@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "wrong-pw", secrets)
	if err != nil {
		t.Fatal(err)
	}
	accReauth, _, err := db.AddAccount(store.AccountRecord{
		Provider: "gmail", Email: "reauth@gmail.com", Enabled: true, UsesOAuth: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "expired", secrets)
	if err != nil {
		t.Fatal(err)
	}

	eng := NewEngine(db, secrets, netx.NewDialer())
	eng.ConnectOptionsFunc = func(store.AccountRecord) *mail.ConnectOptions {
		return &mail.ConnectOptions{
			HostOverride: aHost,
			PortOverride: aPort,
			TLSConfig:    &tls.Config{RootCAs: poolAuth, ServerName: "127.0.0.1"},
		}
	}
	eng.OAuthTokenFunc = func(ctx context.Context, acc store.AccountRecord) (string, error) {
		return "", fmt.Errorf("oauth expired: %w", mail.ErrReauthRequired)
	}

	var passFails atomic.Int32
	var reauthFails atomic.Int32
	var firstErrMu sync.Mutex
	var firstErr error
	sched := NewScheduler(eng, db, func(ev SyncEvent) {
		if ev.Offline && ev.Err != nil {
			firstErrMu.Lock()
			if firstErr == nil {
				firstErr = ev.Err
			}
			firstErrMu.Unlock()
		}
		if ev.AccountID == accPass.ID && ev.Offline {
			var se *netx.StageError
			if errors.As(ev.Err, &se) && se.Stage == netx.StageAuth {
				passFails.Add(1)
			}
		}
		if ev.AccountID == accReauth.ID && ev.Offline && errors.Is(ev.Err, mail.ErrReauthRequired) {
			reauthFails.Add(1)
		}
	})
	sched.BaseBackoff = 15 * time.Millisecond
	sched.MaxBackoff = 30 * time.Millisecond
	sched.RecoveryStagger = 10 * time.Millisecond
	if err := sched.Reconcile(); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()

	dl := time.Now().Add(4 * time.Second)
	for time.Now().Before(dl) {
		firstErrMu.Lock()
		fe := firstErr
		firstErrMu.Unlock()
		if fe != nil && strings.Contains(fe.Error(), "operation not permitted") {
			t.Skip("sandbox blocks local TCP connect")
		}
		if passFails.Load() >= maxConsecutiveAuthFails && reauthFails.Load() >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if passFails.Load() < maxConsecutiveAuthFails || reauthFails.Load() < 1 {
		t.Fatalf("did not reach auth backoff states: passFails=%d reauthFails=%d", passFails.Load(), reauthFails.Load())
	}

	passBefore := passFails.Load()
	reauthBefore := reauthFails.Load()
	// 连续多次系统唤醒/网络恢复都不得绕过密码认证退避和 ErrReauthRequired。
	sched.NotifyWakeOrNetworkRecovery()
	time.Sleep(30 * time.Millisecond)
	sched.NotifyWakeOrNetworkRecovery()
	time.Sleep(160 * time.Millisecond)
	if passFails.Load() != passBefore {
		t.Fatalf("auto recovery bypassed password auth backoff: before=%d after=%d", passBefore, passFails.Load())
	}
	if reauthFails.Load() != reauthBefore {
		t.Fatalf("auto recovery bypassed ErrReauthRequired wait: before=%d after=%d", reauthBefore, reauthFails.Load())
	}

	// 手动刷新仍应立刻唤醒两类账户。
	sched.RefreshAccount(accPass.ID)
	sched.RefreshAccount(accReauth.ID)
	dlManual := time.Now().Add(3 * time.Second)
	for time.Now().Before(dlManual) && (passFails.Load() == passBefore || reauthFails.Load() == reauthBefore) {
		time.Sleep(15 * time.Millisecond)
	}
	if passFails.Load() <= passBefore || reauthFails.Load() <= reauthBefore {
		t.Fatalf("manual RefreshAccount failed to wake auth-backed accounts: pass=%d->%d reauth=%d->%d",
			passBefore, passFails.Load(), reauthBefore, reauthFails.Load())
	}

	// 2. 多邮箱自动恢复错峰验证（3 个启用账户 + 1 个暂停账户）。
	type mockSrv struct {
		host    string
		port    int
		pool    *x509.CertPool
		metrics *countingIMAPMetrics
	}
	srvs := make(map[string]mockSrv, 3)
	dbM, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dbM.Close()
	secretsM := macos.NewMemorySecretStore()
	enabledIDs := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		email := fmt.Sprintf("m%d@qq.com", i)
		addr, pool, u, sm := startCountingIdleIMAPServer(t, email, "pw-m", true)
		h, ps, _ := net.SplitHostPort(addr)
		p, _ := strconv.Atoi(ps)
		appendSampleRFC822(t, u, "INBOX", 1, false)
		a, _, addErr := dbM.AddAccount(store.AccountRecord{
			Provider: "qq", Email: email, Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
		}, "pw-m", secretsM)
		if addErr != nil {
			t.Fatal(addErr)
		}
		srvs[a.ID] = mockSrv{host: h, port: p, pool: pool, metrics: sm}
		enabledIDs = append(enabledIDs, a.ID)
	}
	pausedAcc, _, err := dbM.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "paused@qq.com", Enabled: false, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw-m", secretsM)
	if err != nil {
		t.Fatal(err)
	}
	engM := NewEngine(dbM, secretsM, netx.NewDialer())
	engM.ConnectOptionsFunc = func(acc store.AccountRecord) *mail.ConnectOptions {
		s := srvs[acc.ID]
		return &mail.ConnectOptions{
			HostOverride: s.host,
			PortOverride: s.port,
			TLSConfig:    &tls.Config{RootCAs: s.pool, ServerName: "127.0.0.1"},
		}
	}

	var mMu sync.Mutex
	initDone := make(map[string]bool, 3)
	recoverTimes := make(map[string]time.Time, 3)
	var armed atomic.Bool
	var pausedEvents atomic.Int32
	schedM := NewScheduler(engM, dbM, func(ev SyncEvent) {
		if ev.AccountID == pausedAcc.ID {
			pausedEvents.Add(1)
			return
		}
		if ev.Offline {
			return
		}
		mMu.Lock()
		if !armed.Load() {
			initDone[ev.AccountID] = true
		} else if _, exists := recoverTimes[ev.AccountID]; !exists {
			recoverTimes[ev.AccountID] = time.Now()
		}
		mMu.Unlock()
	})
	schedM.PollInterval = 5 * time.Second
	schedM.RecoveryStagger = 60 * time.Millisecond
	if err := schedM.Reconcile(); err != nil {
		t.Fatal(err)
	}
	defer schedM.Stop()

	dlInit := time.Now().Add(4 * time.Second)
	for time.Now().Before(dlInit) {
		mMu.Lock()
		n := len(initDone)
		mMu.Unlock()
		if n == 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mMu.Lock()
	if len(initDone) != 3 {
		mMu.Unlock()
		t.Fatalf("expected all 3 accounts initialized, got %d", len(initDone))
	}
	mMu.Unlock()
	// 事件驱动等待 3 个启用账户全部真正进入 IDLE，避免固定 Sleep。
	dlIdleAll := time.Now().Add(4 * time.Second)
	for time.Now().Before(dlIdleAll) {
		allIdle := true
		for _, id := range enabledIDs {
			if srvs[id].metrics.idleEntered.Load() < 1 {
				allIdle = false
				break
			}
		}
		if allIdle {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, id := range enabledIDs {
		if srvs[id].metrics.idleEntered.Load() < 1 {
			t.Fatalf("account %s did not enter IDLE before recovery test", id)
		}
	}

	armed.Store(true)
	triggerAt := time.Now()
	schedM.NotifyWakeOrNetworkRecovery()
	dlRec := time.Now().Add(4 * time.Second)
	for time.Now().Before(dlRec) {
		mMu.Lock()
		n := len(recoverTimes)
		mMu.Unlock()
		if n == 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mMu.Lock()
	if len(recoverTimes) != 3 {
		mMu.Unlock()
		t.Fatalf("expected all 3 enabled accounts to recover, got %d", len(recoverTimes))
	}
	var earliest, latest time.Time
	for _, ts := range recoverTimes {
		if earliest.IsZero() || ts.Before(earliest) {
			earliest = ts
		}
		if latest.IsZero() || ts.After(latest) {
			latest = ts
		}
	}
	mMu.Unlock()
	spread := latest.Sub(earliest)
	t.Logf("METRIC_MULTI_ACCOUNT_STAGGER first=%v last=%v spread=%v", earliest.Sub(triggerAt), latest.Sub(triggerAt), spread)
	if spread < 80*time.Millisecond {
		t.Fatalf("expected staggered multi-account recovery (>=80ms for 3 accounts @ 60ms), got spread=%v", spread)
	}
	if pausedEvents.Load() != 0 {
		t.Fatalf("paused account must never be woken by network recovery, got %d events", pausedEvents.Load())
	}
	_ = enabledIDs
}

func TestSchedulerIdlePrepConsecutiveAuthFailuresBackoffAndRecovery(t *testing.T) {
	srvAddr, rootPool, user, metrics := startCountingIdleIMAPServer(t, "idleauth@qq.com", "pw-ia", true)
	host, portStr, _ := net.SplitHostPort(srvAddr)
	port, _ := strconv.Atoi(portStr)
	appendSampleRFC822(t, user, "INBOX", 1, false)

	db, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets := macos.NewMemorySecretStore()
	acc, _, err := db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "idleauth@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw-ia", secrets)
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

	// 使用按次数消费的预算精准控制每次 SyncFolder 成功后的 IDLE 准备期登录失败，
	// 从而能独立验证“不经过手动刷新或自动唤醒时，真正建立 IDLE 后会清零认证失败计数”。
	var idleAuthFailQuota atomic.Int32
	idleAuthFailQuota.Store(2) // 阶段 1：连续 2 次 IDLE 准备期认证失败，第 3 次自动重试放行进入 IDLE。
	var authErrCount atomic.Int32
	var okSyncCount atomic.Int32
	var firstErrMu sync.Mutex
	var firstErr error

	sched := NewScheduler(eng, db, func(ev SyncEvent) {
		if ev.Offline {
			firstErrMu.Lock()
			if firstErr == nil {
				firstErr = ev.Err
			}
			firstErrMu.Unlock()
			var se *netx.StageError
			if errors.As(ev.Err, &se) && se.Stage == netx.StageAuth {
				authErrCount.Add(1)
			}
			return
		}
		okSyncCount.Add(1)
		// 每轮普通 SyncFolder 成功发出事件瞬间，若预算未耗尽则为紧随其后的 IDLE 准备期注入 1 次 Login 失败。
		if idleAuthFailQuota.Add(-1) >= 0 {
			metrics.failLoginBudget.Store(1)
		}
	})
	sched.BaseBackoff = 15 * time.Millisecond
	sched.MaxBackoff = 30 * time.Millisecond
	sched.PollInterval = 400 * time.Millisecond
	if err := sched.Reconcile(); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()

	waitUntil := func(cond func() bool, timeout time.Duration) bool {
		dl := time.Now().Add(timeout)
		for time.Now().Before(dl) {
			if cond() {
				return true
			}
			time.Sleep(10 * time.Millisecond)
		}
		return cond()
	}

	// 阶段 1（不经过手动刷新或自动唤醒）：连续 2 次 IDLE 认证失败后自动重试成功并进入 IDLE；
	// 随后再触发 1 次 IDLE 认证失败，仍应在短时间内自动恢复进入 IDLE（证明进入 IDLE 独立清零了计数，未累加到 3 进 15 分钟等待）。
	if !waitUntil(func() bool {
		firstErrMu.Lock()
		fe := firstErr
		firstErrMu.Unlock()
		if fe != nil && strings.Contains(fe.Error(), "operation not permitted") {
			t.Skip("sandbox blocks local TCP connect")
		}
		return authErrCount.Load() >= 2 && metrics.idleEntered.Load() >= 1
	}, 4*time.Second) {
		t.Fatalf("stage 1 did not auto-recover into IDLE after 2 auth failures: authErr=%d idleEntered=%d",
			authErrCount.Load(), metrics.idleEntered.Load())
	}
	if authErrCount.Load() != 2 {
		t.Fatalf("expected exactly 2 auth failures in stage 1, got %d", authErrCount.Load())
	}

	idleAfterAutoRecover := metrics.idleEntered.Load()
	idleAuthFailQuota.Store(1) // 再注入 1 次失败，紧接着自动放行。
	appendSampleRFC822(t, user, "INBOX", 2, false)
	if !waitUntil(func() bool {
		return authErrCount.Load() >= 3 && metrics.idleEntered.Load() > idleAfterAutoRecover
	}, 4*time.Second) {
		t.Fatalf("expected IDLE entry to reset auth failure counter without manual refresh; authErr=%d idleEntered=%d->%d",
			authErrCount.Load(), idleAfterAutoRecover, metrics.idleEntered.Load())
	}

	// 阶段 2：连续 3 次 IDLE 准备期认证失败后必须进入 15 分钟等待（不得被普通 SyncFolder 成功反复清零），
	// 且自动恢复不能绕过，手动刷新可立即重试恢复。
	authBeforeLockout := authErrCount.Load()
	idleAuthFailQuota.Store(10) // 足够覆盖连续 3 次及若未锁定时多余的重试。
	appendSampleRFC822(t, user, "INBOX", 3, false)
	if !waitUntil(func() bool {
		return authErrCount.Load() >= authBeforeLockout+maxConsecutiveAuthFails
	}, 4*time.Second) {
		t.Fatalf("expected %d consecutive IDLE prep auth failures, got %d",
			maxConsecutiveAuthFails, authErrCount.Load()-authBeforeLockout)
	}
	countAtLockout := authErrCount.Load()
	// 自动恢复绝不能绕过 15 分钟等待；远大于 MaxBackoff=30ms 的观察窗内计数不得增长。
	sched.NotifyWakeOrNetworkRecovery()
	time.Sleep(160 * time.Millisecond)
	if authErrCount.Load() != countAtLockout {
		t.Fatalf("expected IDLE auth backoff to stay locked out (including across NotifyWakeOrNetworkRecovery), count rose from %d to %d",
			countAtLockout, authErrCount.Load())
	}

	// 手动刷新可立即唤醒重试并恢复进入 IDLE。
	idleAuthFailQuota.Store(0)
	metrics.failLoginBudget.Store(0)
	idleBeforeManual := metrics.idleEntered.Load()
	sched.RefreshAccount(acc.ID)
	if !waitUntil(func() bool { return metrics.idleEntered.Load() > idleBeforeManual }, 3*time.Second) {
		t.Fatalf("manual RefreshAccount did not recover and enter IDLE; okSync=%d idleEntered=%d",
			okSyncCount.Load(), metrics.idleEntered.Load())
	}
}

func seedLargeBenchDB(b *testing.B) (*store.DB, string) {
	b.Helper()
	db, err := store.OpenDB(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close() })
	secrets := macos.NewMemorySecretStore()
	acc, _, err := db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "bench@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw", secrets)
	if err != nil {
		b.Fatal(err)
	}
	folderDefs := []struct {
		name  string
		count int
	}{
		{"INBOX", 500},
		{"Archive", 200},
		{"Sent", 200},
		{"Work", 200},
		{"News", 200},
		{"Projects", 200},
	}
	folders := make([]store.FolderRecord, 0, len(folderDefs))
	for _, fd := range folderDefs {
		folders = append(folders, store.FolderRecord{
			AccountID:   acc.ID,
			Name:        fd.name,
			DisplayName: fd.name,
			UIDValidity: 100,
			UnreadCount: 10,
			UnreadKnown: true,
		})
	}
	if err := db.ReconcileFolders(acc.ID, acc.Provider, folders, true); err != nil {
		b.Fatal(err)
	}
	baseTime := time.Now().Add(-24 * time.Hour)
	for _, fd := range folderDefs {
		msgs := make([]store.MessageRecord, 0, fd.count)
		for i := 1; i <= fd.count; i++ {
			msgs = append(msgs, store.MessageRecord{
				Identity: store.MessageIdentity{
					AccountID:   acc.ID,
					FolderName:  fd.name,
					UIDValidity: 100,
					UID:         uint32(i),
				},
				FromName:       fmt.Sprintf("发件人 %04d", i),
				FromAddr:       fmt.Sprintf("sender%04d@example.com", i),
				ToAddr:         "bench@qq.com",
				Subject:        fmt.Sprintf("关于项目进度同步与季度复盘纪要 #%04d", i),
				Snippet:        fmt.Sprintf("这是一段较长的邮件正文摘要用于模拟真实缓存占用与字段读取成本 #%04d。", i),
				ReceivedAt:     baseTime.Add(time.Duration(i) * time.Minute),
				Unread:         i > fd.count-10,
				HasAttachments: i%3 == 0,
				Attachments: []store.AttachmentMeta{
					{ID: "att-1", PartID: "2", Filename: "report-2026.pdf", ContentType: "application/pdf", Size: 204800},
				},
			})
		}
		if err := db.UpsertMessageHeaders(msgs); err != nil {
			b.Fatal(err)
		}
	}
	return db, acc.ID
}

func BenchmarkSyncFolderLocalCompareBaseline(b *testing.B) {
	db, accID := seedLargeBenchDB(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		existingMsgs, err := db.ListMessages(accID, "INBOX", 0)
		if err != nil {
			b.Fatal(err)
		}
		existingByUID := make(map[uint32]struct{}, len(existingMsgs))
		for _, m := range existingMsgs {
			if m.Identity.UIDValidity == 100 {
				existingByUID[m.Identity.UID] = struct{}{}
			}
		}
		if len(existingByUID) != 500 {
			b.Fatalf("expected 500 uids, got %d", len(existingByUID))
		}
	}
}

func BenchmarkSyncFolderLocalCompareOptimized(b *testing.B) {
	db, accID := seedLargeBenchDB(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		existingByUID, err := db.ListMessageUIDs(accID, "INBOX", 100)
		if err != nil {
			b.Fatal(err)
		}
		if len(existingByUID) != 500 {
			b.Fatalf("expected 500 uids, got %d", len(existingByUID))
		}
	}
}
