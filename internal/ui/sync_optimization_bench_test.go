package ui

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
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
	"mailo/internal/sample"
	"mailo/internal/store"
	msync "mailo/internal/sync"
)

func seedLargeUIBenchApp(tb testing.TB) (*PrototypeApp, *store.DB, string) {
	tb.Helper()
	db, err := store.OpenDB(tb.TempDir())
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = db.Close() })
	secrets := macos.NewMemorySecretStore()
	acc, _, err := db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "uibench@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw", secrets)
	if err != nil {
		tb.Fatal(err)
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
		tb.Fatal(err)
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
				ToAddr:         "uibench@qq.com",
				Subject:        fmt.Sprintf("项目同步邮件主题 #%04d", i),
				Snippet:        fmt.Sprintf("这是一段正文摘要内容用于模拟缓存字段大小 #%04d。", i),
				ReceivedAt:     baseTime.Add(time.Duration(i) * time.Minute),
				Unread:         i > fd.count-10,
				HasAttachments: i%3 == 0,
				Attachments: []store.AttachmentMeta{
					{ID: "att-1", PartID: "2", Filename: "report.pdf", ContentType: "application/pdf", Size: 102400},
				},
			})
		}
		if err := db.UpsertMessageHeaders(msgs); err != nil {
			tb.Fatal(err)
		}
	}

	app := NewPrototypeApp(store.NewPrefsStore(tb.TempDir()))
	app.db = db
	app.secrets = secrets
	app.useSampleFallback = false
	app.mu.Lock()
	app.state.Accounts = []*sample.Account{
		{
			ID:          acc.ID,
			DisplayName: "基准邮箱",
			Email:       acc.Email,
			Enabled:     true,
		},
	}
	app.state.SelectedAccountID = acc.ID
	app.state.SelectedFolder = "INBOX"
	app.mu.Unlock()
	app.loadCachedAccountView(acc.ID)
	return app, db, acc.ID
}

func BenchmarkUIHandleBackgroundNoChangeSync(b *testing.B) {
	app, _, accID := seedLargeUIBenchApp(b)
	var reloads atomic.Int64
	app.onAccountReloadStart = func(string) { reloads.Add(1) }

	ev := msync.SyncEvent{
		AccountID:   accID,
		FolderName:  "INBOX",
		UIDValidity: 100,
		UnreadCount: 10,
		UnreadKnown: true,
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		app.handleBackgroundSyncEvent(ev)
	}
	b.StopTimer()
	b.ReportMetric(float64(reloads.Load())/float64(b.N), "reloads/op")
}

func BenchmarkUIHistorySafeNewMailUpdate(b *testing.B) {
	app, db, accID := seedLargeUIBenchApp(b)
	if err := db.UpsertMessageHeaders([]store.MessageRecord{
		{
			Identity: store.MessageIdentity{
				AccountID:   accID,
				FolderName:  "INBOX",
				UIDValidity: 100,
				UID:         501,
			},
			FromName:   "新发件人",
			FromAddr:   "new@example.com",
			ToAddr:     "uibench@qq.com",
			Subject:    "新到达的邮件",
			ReceivedAt: time.Now(),
			Unread:     true,
		},
	}); err != nil {
		b.Fatal(err)
	}
	app.mu.Lock()
	app.listScrollSnapshotY = 500
	app.mu.Unlock()

	ev := msync.SyncEvent{
		AccountID:   accID,
		FolderName:  "INBOX",
		UIDValidity: 100,
		NewUIDs:     []uint32{501},
		UnreadCount: 11,
		UnreadKnown: true,
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		app.mu.Lock()
		app.state.PendingNew = nil
		app.mu.Unlock()
		app.applyHistorySafeFolderUpdate(ev)
	}
}

func TestUISyncOptimizationCorrectness(t *testing.T) {
	app, db, accID := seedLargeUIBenchApp(t)
	var reloads atomic.Int32
	app.onAccountReloadStart = func(string) { reloads.Add(1) }

	// 1. 确认无变化后台事件跳过全账户重载。
	app.handleBackgroundSyncEvent(msync.SyncEvent{
		AccountID:   accID,
		FolderName:  "INBOX",
		UIDValidity: 100,
		UnreadCount: 10,
		UnreadKnown: true,
	})
	if reloads.Load() != 0 {
		t.Fatalf("expected 0 reloads on no-change sync event, got %d", reloads.Load())
	}

	// 2. 他端已读状态变更（FlagsChanged=true）必须触发刷新，不能被空同步短路吞掉。
	targetID := store.MessageIdentity{AccountID: accID, FolderName: "INBOX", UIDValidity: 100, UID: 500}
	changed, err := db.UpdateMessagesUnreadFromServer(map[store.MessageIdentity]bool{targetID: false})
	if err != nil || changed != 1 {
		t.Fatalf("expected 1 unread flip in DB, got %d err=%v", changed, err)
	}
	app.handleBackgroundSyncEvent(msync.SyncEvent{
		AccountID:    accID,
		FolderName:   "INBOX",
		UIDValidity:  100,
		UnreadCount:  9,
		UnreadKnown:  true,
		FlagsChanged: true,
	})
	if reloads.Load() != 1 {
		t.Fatalf("expected reload when FlagsChanged=true, got %d", reloads.Load())
	}
	app.mu.Lock()
	var found500, unread500 bool
	for _, em := range app.state.CurrentFolder().Emails {
		if em.Key.UID == 500 {
			found500 = true
			unread500 = em.Unread
			break
		}
	}
	app.mu.Unlock()
	if !found500 || unread500 {
		t.Fatalf("expected UID 500 present and read after FlagsChanged reload, got found=%v unread=%v", found500, unread500)
	}

	// 3. 即使在历史滚动位置，收到他端已读变更也应就地同步已读态而不触发表整账户重载或列表跳动。
	targetID2 := store.MessageIdentity{AccountID: accID, FolderName: "INBOX", UIDValidity: 100, UID: 499}
	if _, err := db.UpdateMessagesUnreadFromServer(map[store.MessageIdentity]bool{targetID2: false}); err != nil {
		t.Fatal(err)
	}
	app.mu.Lock()
	app.listScrollSnapshotY = 400
	app.mu.Unlock()
	app.handleBackgroundSyncEvent(msync.SyncEvent{
		AccountID:    accID,
		FolderName:   "INBOX",
		UIDValidity:  100,
		UnreadCount:  8,
		UnreadKnown:  true,
		FlagsChanged: true,
	})
	if reloads.Load() != 1 {
		t.Fatalf("expected history scroll FlagsChanged=true to update in place without full reload, got reloads=%d", reloads.Load())
	}
	app.mu.Lock()
	var found499, unread499 bool
	for _, em := range app.state.CurrentFolder().Emails {
		if em.Key.UID == 499 {
			found499 = true
			unread499 = em.Unread
			break
		}
	}
	app.mu.Unlock()
	if !found499 || unread499 {
		t.Fatalf("expected UID 499 present and read in history scroll, got found=%v unread=%v", found499, unread499)
	}

	// 4. 浏览历史时按需读取新邮件（ListMessagesByUIDs）正确落入 PendingNew 且保留原有历史邮件。
	if err := db.UpsertMessageHeaders([]store.MessageRecord{
		{
			Identity:   store.MessageIdentity{AccountID: accID, FolderName: "INBOX", UIDValidity: 100, UID: 501},
			FromName:   "新发件人",
			FromAddr:   "new@example.com",
			ToAddr:     "uibench@qq.com",
			Subject:    "按需读取的新邮件",
			ReceivedAt: time.Now(),
			Unread:     true,
		},
	}); err != nil {
		t.Fatal(err)
	}
	reloadsBeforeHistory := reloads.Load()
	app.handleBackgroundSyncEvent(msync.SyncEvent{
		AccountID:   accID,
		FolderName:  "INBOX",
		UIDValidity: 100,
		NewUIDs:     []uint32{501},
		UnreadCount: 9,
		UnreadKnown: true,
	})
	if reloads.Load() != reloadsBeforeHistory {
		t.Fatalf("history-safe new mail should not trigger full account reload")
	}
	app.mu.Lock()
	pendingLen := len(app.state.PendingNew)
	pendingSubj := ""
	if pendingLen > 0 {
		pendingSubj = app.state.PendingNew[0].Subject
	}
	inboxCount := len(app.state.CurrentFolder().Emails)
	app.mu.Unlock()
	if pendingLen != 1 || pendingSubj != "按需读取的新邮件" || inboxCount != 500 {
		t.Fatalf("unexpected history update state: pendingLen=%d subj=%q inboxCount=%d", pendingLen, pendingSubj, inboxCount)
	}

	// 5. FoldersSynced=true 时即使无新邮件也必须重载以同步目录树变更。
	app.mu.Lock()
	app.listScrollSnapshotY = 0
	app.state.PendingNew = nil
	app.mu.Unlock()
	app.handleBackgroundSyncEvent(msync.SyncEvent{
		AccountID:     accID,
		FolderName:    "INBOX",
		UIDValidity:   100,
		UnreadCount:   9,
		UnreadKnown:   true,
		FoldersSynced: true,
	})
	if reloads.Load() != reloadsBeforeHistory+1 {
		t.Fatalf("expected reload when FoldersSynced=true, got reloads=%d", reloads.Load())
	}
}

func TestUIHistoryScrollMixedNewFlagsAndRemoveNoJump(t *testing.T) {
	app, db, accID := seedLargeUIBenchApp(t)
	var reloads atomic.Int32
	app.onAccountReloadStart = func(string) { reloads.Add(1) }

	// 模拟用户正在历史位置阅读 UID 450。
	app.mu.Lock()
	var selectedKey string
	for _, em := range app.state.CurrentFolder().Emails {
		if em.Key.UID == 450 {
			selectedKey = em.Key.String()
			app.state.SelectedEmailKey = selectedKey
			break
		}
	}
	app.listScrollSnapshotY = 500
	app.pendingListScrollReset = false
	app.mu.Unlock()
	if selectedKey == "" {
		t.Fatal("failed to locate UID 450 in seeded INBOX")
	}

	// 同一轮同步同时发生：新增 UID 502、他端已读 UID 498、服务端删除 UID 497。
	if err := db.UpsertMessageHeaders([]store.MessageRecord{
		{
			Identity:   store.MessageIdentity{AccountID: accID, FolderName: "INBOX", UIDValidity: 100, UID: 502},
			FromName:   "混合事件发件人",
			FromAddr:   "mix@example.com",
			ToAddr:     "uibench@qq.com",
			Subject:    "历史混合事件新邮件",
			ReceivedAt: time.Now(),
			Unread:     true,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpdateMessagesUnreadFromServer(map[store.MessageIdentity]bool{
		{AccountID: accID, FolderName: "INBOX", UIDValidity: 100, UID: 498}: false,
	}); err != nil {
		t.Fatal(err)
	}
	present := make(map[uint32]bool, 502)
	for u := uint32(1); u <= 502; u++ {
		if u != 497 {
			present[u] = true
		}
	}
	if _, err := db.RemoveMissingUIDsInRange(accID, "INBOX", 100, 1, 502, present); err != nil {
		t.Fatal(err)
	}

	app.handleBackgroundSyncEvent(msync.SyncEvent{
		AccountID:    accID,
		FolderName:   "INBOX",
		UIDValidity:  100,
		NewUIDs:      []uint32{502},
		RemovedUIDs:  []uint32{497},
		FlagsChanged: true,
		UnreadCount:  9,
		UnreadKnown:  true,
	})

	app.mu.Lock()
	defer app.mu.Unlock()
	if reloads.Load() != 0 {
		t.Fatalf("expected history-safe incremental path without full account reload, got reloads=%d", reloads.Load())
	}
	if app.pendingListScrollReset {
		t.Fatal("history scroll position must not be reset")
	}
	if app.state.SelectedEmailKey != selectedKey {
		t.Fatalf("selected email changed: got %+v, want %+v", app.state.SelectedEmailKey, selectedKey)
	}
	if len(app.state.PendingNew) != 1 || app.state.PendingNew[0].Key.UID != 502 {
		t.Fatalf("expected UID 502 in PendingNew, got %+v", app.state.PendingNew)
	}
	curFolder := app.state.CurrentFolder()
	if !curFolder.UnreadKnown || curFolder.UnreadCount != 9 {
		t.Fatalf("expected unread count 9, got known=%v count=%d", curFolder.UnreadKnown, curFolder.UnreadCount)
	}
	var seen502, seen497, found498 bool
	var unread498 bool
	for _, em := range curFolder.Emails {
		switch em.Key.UID {
		case 502:
			seen502 = true
		case 497:
			seen497 = true
		case 498:
			found498 = true
			unread498 = em.Unread
		}
	}
	if seen502 {
		t.Fatal("UID 502 must not be directly inserted into visible list while browsing history")
	}
	if seen497 {
		t.Fatal("removed UID 497 must be removed from visible list")
	}
	if !found498 || unread498 {
		t.Fatalf("expected UID 498 present with unread=false, got found=%v unread=%v", found498, unread498)
	}
}

type uiTestIMAPCounters struct {
	conns       atomic.Int32
	listCalls   atomic.Int32
	idleEntered atomic.Int32

	hookMu sync.Mutex
	onList func() error
}

func (c *uiTestIMAPCounters) reset() {
	c.conns.Store(0)
	c.listCalls.Store(0)
	c.idleEntered.Store(0)
}

func (c *uiTestIMAPCounters) setOnList(fn func() error) {
	c.hookMu.Lock()
	c.onList = fn
	c.hookMu.Unlock()
}

type uiCountingSession struct {
	imapserver.Session
	counters *uiTestIMAPCounters
}

func (s *uiCountingSession) List(w *imapserver.ListWriter, ref string, patterns []string, options *imap.ListOptions) error {
	s.counters.listCalls.Add(1)
	s.counters.hookMu.Lock()
	fn := s.counters.onList
	s.counters.hookMu.Unlock()
	if fn != nil {
		if err := fn(); err != nil {
			return err
		}
	}
	return s.Session.List(w, ref, patterns, options)
}

func (s *uiCountingSession) Idle(w *imapserver.UpdateWriter, stop <-chan struct{}) error {
	s.counters.idleEntered.Add(1)
	return s.Session.Idle(w, stop)
}

func startUITestIMAPServer(t *testing.T, username, password string) (string, *x509.CertPool, *imapmemserver.User, *uiTestIMAPCounters) {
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
		SerialNumber: big.NewInt(11),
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

	counters := &uiTestIMAPCounters{}
	srv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			counters.conns.Add(1)
			return &uiCountingSession{Session: mem.NewSession(), counters: counters}, nil, nil
		},
		Caps:         imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapIdle: {}},
		InsecureAuth: true,
	})
	tlsCert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{tlsCert}})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return ln.Addr().String(), pool, user, counters
}

func appendUISampleMail(t *testing.T, user *imapmemserver.User, mailbox, subject string) {
	t.Helper()
	raw := fmt.Sprintf("From: S <s@example.com>\r\nTo: u@qq.com\r\nSubject: %s\r\nDate: %s\r\n\r\nbody\r\n",
		subject, time.Now().Format(time.RFC1123Z))
	sess := imapmemserver.NewUserSession(user)
	defer sess.Close()
	if _, err := sess.Append(mailbox, bytes.NewReader([]byte(raw)), &imap.AppendOptions{Time: time.Now()}); err != nil {
		t.Fatalf("append %s/%s: %v", mailbox, subject, err)
	}
}

func TestUIManualRefreshWakesAuthWaitingAccountWithoutDuplicatingHealthy(t *testing.T) {
	srvAddr, pool, user, counters := startUITestIMAPServer(t, "manual@qq.com", "good-pw")
	host, portStr, _ := net.SplitHostPort(srvAddr)
	port, _ := strconv.Atoi(portStr)
	appendUISampleMail(t, user, "INBOX", "收件箱初始邮件")
	appendUISampleMail(t, user, "Archive", "归档初始邮件")

	db, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets := macos.NewMemorySecretStore()
	// 初始放入错误密码，让后台 worker 连续认证失败 3 次进入 15 分钟等待。
	acc, _, err := db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "manual@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "wrong-pw", secrets)
	if err != nil {
		t.Fatal(err)
	}

	app := NewPrototypeApp(store.NewPrefsStore(t.TempDir()))
	app.db = db
	app.secrets = secrets
	app.dialer = netx.NewDialer()
	app.useSampleFallback = false
	app.syncEngine = msync.NewEngine(db, secrets, app.dialer)
	app.syncEngine.ConnectOptionsFunc = func(store.AccountRecord) *mail.ConnectOptions {
		return &mail.ConnectOptions{
			HostOverride: host,
			PortOverride: port,
			TLSConfig:    &tls.Config{RootCAs: pool, ServerName: "127.0.0.1"},
		}
	}

	var evMu sync.Mutex
	var authFails int
	var firstErr error
	app.scheduler = msync.NewScheduler(app.syncEngine, db, func(ev msync.SyncEvent) {
		evMu.Lock()
		if ev.Offline && ev.Err != nil {
			if firstErr == nil {
				firstErr = ev.Err
			}
			var se *netx.StageError
			if seOk := isStageAuthErr(ev.Err, &se); seOk {
				authFails++
			}
		}
		evMu.Unlock()
		app.handleBackgroundSyncEvent(ev)
	})
	app.scheduler.BaseBackoff = 15 * time.Millisecond
	app.scheduler.MaxBackoff = 30 * time.Millisecond
	app.scheduler.PollInterval = 5 * time.Minute
	app.scheduler.FolderSyncPeriod = 10 * time.Minute

	app.mu.Lock()
	app.state.Accounts = []*sample.Account{
		{
			ID:          acc.ID,
			DisplayName: "主测邮箱",
			Email:       acc.Email,
			Enabled:     true,
			Folders: []*sample.Folder{
				{Name: "INBOX", DisplayName: "收件箱"},
				{Name: "Archive", DisplayName: "归档"},
			},
		},
	}
	app.state.SelectedAccountID = acc.ID
	app.state.SelectedFolder = "Archive"
	app.mu.Unlock()

	if err := app.scheduler.Reconcile(); err != nil {
		t.Fatal(err)
	}
	defer app.scheduler.Stop()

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

	if !waitUntil(func() bool {
		evMu.Lock()
		defer evMu.Unlock()
		if firstErr != nil && strings.Contains(firstErr.Error(), "operation not permitted") {
			t.Skip("sandbox blocks local TCP connect")
		}
		return authFails >= 3
	}, 4*time.Second) {
		t.Fatalf("expected 3 auth failures to enter 15m wait, got %d", authFails)
	}

	// 将本地保存的密码恢复为正确密码（不重启 worker，后台此时仍卡在 15 分钟认证等待中）。
	if err := secrets.Set(macos.AccountPasswordKey(acc.ID), "good-pw"); err != nil {
		t.Fatal(err)
	}

	// 1. 普通切换文件夹（syncAccountManual 非手动刷新入口）即使拉取成功，也不得误解除后台认证等待。
	app.syncAccountManual(acc.ID, "Archive")
	if !waitUntil(func() bool {
		msgs, _ := db.ListMessages(acc.ID, "Archive", 10)
		return len(msgs) == 1
	}, 3*time.Second) {
		t.Fatal("folder browse syncAccountManual did not load Archive")
	}
	time.Sleep(120 * time.Millisecond)
	if counters.idleEntered.Load() != 0 {
		t.Fatalf("ordinary folder browse must not wake auth-waiting background worker, idleEntered=%d", counters.idleEntered.Load())
	}

	// 2. 通过主窗口明确手动刷新入口 triggerRefreshCurrent（当前仍停在非收件箱 Archive）：
	// 既保留刷新 Archive，又能及时恢复卡在认证等待中的后台 worker 进入 IDLE 接收 INBOX 新邮件。
	appendUISampleMail(t, user, "Archive", "归档新邮件")
	app.triggerRefreshCurrent()
	if !waitUntil(func() bool {
		msgs, _ := db.ListMessages(acc.ID, "Archive", 10)
		return len(msgs) == 2
	}, 3*time.Second) {
		t.Fatal("triggerRefreshCurrent did not refresh current non-INBOX folder Archive")
	}
	if !waitUntil(func() bool { return counters.idleEntered.Load() >= 1 }, 4*time.Second) {
		t.Fatal("triggerRefreshCurrent did not wake auth-waiting background worker into IDLE")
	}

	// 后台恢复后，往 INBOX 发新邮件必须自动通过 IDLE 同步到库。
	appendUISampleMail(t, user, "INBOX", "后台恢复后新邮件")
	if !waitUntil(func() bool {
		msgs, _ := db.ListMessages(acc.ID, "INBOX", 10)
		return len(msgs) == 2
	}, 4*time.Second) {
		t.Fatal("recovered background worker did not receive new INBOX email via IDLE")
	}
	if !waitUntil(func() bool { return counters.idleEntered.Load() >= 2 }, 3*time.Second) {
		t.Fatal("worker did not re-enter IDLE after INBOX arrival")
	}

	// 3. 健康账户在主窗口执行 triggerRefreshCurrent：只执行手动刷新本身的 LIST+SyncFolder，不得打断健康 IDLE 或触发重复建连。
	counters.reset()
	appendUISampleMail(t, user, "Archive", "健康手刷归档邮件")
	app.triggerRefreshCurrent()
	if !waitUntil(func() bool {
		msgs, _ := db.ListMessages(acc.ID, "Archive", 10)
		return len(msgs) == 3
	}, 3*time.Second) {
		t.Fatal("healthy manual refresh did not sync Archive")
	}
	time.Sleep(120 * time.Millisecond)
	if counters.idleEntered.Load() != 0 {
		t.Fatalf("healthy manual refresh must not interrupt or rebuild healthy IDLE, idleEntered=%d", counters.idleEntered.Load())
	}
	if counters.listCalls.Load() != 1 || counters.conns.Load() != 2 {
		t.Fatalf("healthy manual refresh should only run manual SyncFolders+SyncFolder (list=1, conns=2), got list=%d conns=%d",
			counters.listCalls.Load(), counters.conns.Load())
	}
}

func TestUIOverlappingManualRefreshReusesInFlightBrowseAndResumesWaitingAccount(t *testing.T) {
	srvAddr, pool, user, counters := startUITestIMAPServer(t, "overlap@qq.com", "good-pw")
	host, portStr, _ := net.SplitHostPort(srvAddr)
	port, _ := strconv.Atoi(portStr)
	appendUISampleMail(t, user, "INBOX", "收件箱邮件")
	appendUISampleMail(t, user, "Archive", "归档邮件")

	db, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets := macos.NewMemorySecretStore()
	acc, _, err := db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "overlap@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "wrong-pw", secrets)
	if err != nil {
		t.Fatal(err)
	}

	app := NewPrototypeApp(store.NewPrefsStore(t.TempDir()))
	app.db = db
	app.secrets = secrets
	app.dialer = netx.NewDialer()
	app.useSampleFallback = false
	app.syncEngine = msync.NewEngine(db, secrets, app.dialer)
	app.syncEngine.ConnectOptionsFunc = func(store.AccountRecord) *mail.ConnectOptions {
		return &mail.ConnectOptions{
			HostOverride: host,
			PortOverride: port,
			TLSConfig:    &tls.Config{RootCAs: pool, ServerName: "127.0.0.1"},
		}
	}

	var evMu sync.Mutex
	var authFails int
	var firstErr error
	app.scheduler = msync.NewScheduler(app.syncEngine, db, func(ev msync.SyncEvent) {
		evMu.Lock()
		if ev.Offline && ev.Err != nil {
			if firstErr == nil {
				firstErr = ev.Err
			}
			var se *netx.StageError
			if isStageAuthErr(ev.Err, &se) {
				authFails++
			}
		}
		evMu.Unlock()
		app.handleBackgroundSyncEvent(ev)
	})
	app.scheduler.BaseBackoff = 15 * time.Millisecond
	app.scheduler.MaxBackoff = 30 * time.Millisecond
	app.scheduler.PollInterval = 5 * time.Minute
	app.scheduler.FolderSyncPeriod = 10 * time.Minute

	app.mu.Lock()
	app.state.Accounts = []*sample.Account{
		{
			ID:          acc.ID,
			DisplayName: "重叠测邮箱",
			Email:       acc.Email,
			Enabled:     true,
			Folders: []*sample.Folder{
				{Name: "INBOX", DisplayName: "收件箱"},
				{Name: "Archive", DisplayName: "归档"},
			},
		},
	}
	app.state.SelectedAccountID = acc.ID
	app.state.SelectedFolder = "Archive"
	app.mu.Unlock()

	if err := app.scheduler.Reconcile(); err != nil {
		t.Fatal(err)
	}
	defer app.scheduler.Stop()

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

	if !waitUntil(func() bool {
		evMu.Lock()
		defer evMu.Unlock()
		if firstErr != nil && strings.Contains(firstErr.Error(), "operation not permitted") {
			t.Skip("sandbox blocks local TCP connect")
		}
		return authFails >= 3
	}, 4*time.Second) {
		t.Fatalf("expected 3 auth failures to enter 15m wait, got %d", authFails)
	}

	// 恢复正确密码，但后台 worker 仍停在 15 分钟认证等待中。
	if err := secrets.Set(macos.AccountPasswordKey(acc.ID), "good-pw"); err != nil {
		t.Fatal(err)
	}

	// 场景 1：在途普通浏览失败期间收到重叠 triggerRefreshCurrent，不得误唤醒，且恢复标记不得残留到下一轮普通浏览。
	failEntered := make(chan struct{}, 1)
	failRelease := make(chan struct{})
	counters.reset()
	counters.setOnList(func() error {
		select {
		case failEntered <- struct{}{}:
		default:
		}
		<-failRelease
		return fmt.Errorf("simulated transient list failure")
	})
	app.syncAccountManual(acc.ID, "Archive")
	select {
	case <-failEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight browse sync did not reach LIST")
	}
	app.triggerRefreshCurrent()
	close(failRelease)
	if !waitUntil(func() bool {
		app.mu.Lock()
		defer app.mu.Unlock()
		return !app.manualFolderSyncing[folderPaginationKey(acc.ID, "Archive")]
	}, 3*time.Second) {
		t.Fatal("failed in-flight sync did not clean up syncing lock")
	}
	time.Sleep(100 * time.Millisecond)
	if counters.idleEntered.Load() != 0 {
		t.Fatalf("failed overlapping manual refresh must not wake auth-waiting worker, idleEntered=%d", counters.idleEntered.Load())
	}

	// 紧接着发起一次纯普通浏览（不点 triggerRefreshCurrent），即使成功也不得因残留标记误唤醒后台。
	counters.setOnList(nil)
	app.syncAccountManual(acc.ID, "Archive")
	if !waitUntil(func() bool {
		msgs, _ := db.ListMessages(acc.ID, "Archive", 10)
		return len(msgs) == 1
	}, 3*time.Second) {
		t.Fatal("subsequent ordinary browse did not succeed")
	}
	if !waitUntil(func() bool {
		app.mu.Lock()
		defer app.mu.Unlock()
		return !app.manualFolderSyncing[folderPaginationKey(acc.ID, "Archive")]
	}, 3*time.Second) {
		t.Fatal("subsequent ordinary browse did not release syncing lock")
	}
	time.Sleep(100 * time.Millisecond)
	if counters.idleEntered.Load() != 0 {
		t.Fatalf("stale resume flag must not leak into next ordinary browse, idleEntered=%d", counters.idleEntered.Load())
	}

	// 场景 2：在途普通浏览阻塞在 LIST 阶段，连续点击两次 triggerRefreshCurrent，放行后复用同一在途同步、
	// 不重复建连且精确唤醒后台进入 IDLE。
	appendUISampleMail(t, user, "Archive", "归档第二封")
	listEntered := make(chan struct{}, 1)
	listRelease := make(chan struct{})
	counters.reset()
	counters.setOnList(func() error {
		select {
		case listEntered <- struct{}{}:
		default:
		}
		<-listRelease
		return nil
	})
	app.syncAccountManual(acc.ID, "Archive")
	select {
	case <-listEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight browse sync did not block in LIST")
	}
	// 在途期间连续两次明确手动刷新：复用同一任务，记录恢复后台意图。
	app.triggerRefreshCurrent()
	app.triggerRefreshCurrent()
	counters.setOnList(nil)
	close(listRelease)

	if !waitUntil(func() bool {
		msgs, _ := db.ListMessages(acc.ID, "Archive", 10)
		return len(msgs) == 2
	}, 3*time.Second) {
		t.Fatal("reused in-flight sync did not update Archive")
	}
	if !waitUntil(func() bool { return counters.idleEntered.Load() >= 1 }, 4*time.Second) {
		t.Fatal("overlapping triggerRefreshCurrent did not wake auth-waiting background worker into IDLE")
	}
	time.Sleep(100 * time.Millisecond)
	// 手动同步复用 1 轮（SyncFolders + SyncFolder = 2 conns, 1 LIST）+ 后台恢复（SyncFolder + IDLE = 2 conns, 0 LIST）
	// 总计应为 listCalls=1、conns=4、idleEntered=1，无重复建连。
	if counters.listCalls.Load() != 1 {
		t.Fatalf("expected reused in-flight sync + background resume to run exactly 1 LIST, got %d", counters.listCalls.Load())
	}
	if counters.conns.Load() != 4 {
		t.Fatalf("expected 4 total conns (2 manual + 2 background SyncFolder/IDLE), got %d", counters.conns.Load())
	}
	if counters.idleEntered.Load() != 1 {
		t.Fatalf("expected background worker to enter IDLE exactly once, got %d", counters.idleEntered.Load())
	}
}

func isStageAuthErr(err error, out **netx.StageError) bool {
	if err == nil {
		return false
	}
	var se *netx.StageError
	if ok := func() bool {
		for e := err; e != nil; {
			if target, match := e.(*netx.StageError); match {
				se = target
				return true
			}
			type unwrapper interface{ Unwrap() error }
			u, ok := e.(unwrapper)
			if !ok {
				return false
			}
			e = u.Unwrap()
		}
		return false
	}(); ok && se.Stage == netx.StageAuth {
		if out != nil {
			*out = se
		}
		return true
	}
	return false
}
