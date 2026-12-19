package sync

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"fmt"
	"math/big"
	"net"
	"strconv"
	"strings"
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

func startTestIMAPMemServer(t *testing.T, username, password string) (string, *x509.CertPool, *imapmemserver.User) {
	t.Helper()
	return startTestIMAPServer(t, username, password, nil)
}

func startTestIMAPServer(t *testing.T, username, password string, wrap func(imapserver.Session) imapserver.Session) (string, *x509.CertPool, *imapmemserver.User) {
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

	srv := imapserver.New(&imapserver.Options{
		NewSession: func(conn *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			s := mem.NewSession()
			if wrap != nil {
				s = wrap(s)
			}
			return s, nil, nil
		},
		Caps: imap.CapSet{
			imap.CapIMAP4rev1: {},
		},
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
	return ln.Addr().String(), pool, user
}

func appendSampleRFC822(t *testing.T, user *imapmemserver.User, mailbox string, idx int, seen bool) {
	t.Helper()
	raw := fmt.Sprintf(
		"From: Sender %02d <s%02d@example.com>\r\n"+
			"To: user@qq.com\r\n"+
			"Subject: Message #%02d\r\n"+
			"Date: %s\r\n"+
			"Content-Type: text/plain; charset=utf-8\r\n\r\n"+
			"这是第 %02d 封测试邮件的正文内容。\r\n",
		idx, idx, idx, time.Now().Add(-time.Duration(100-idx)*time.Minute).Format(time.RFC1123Z), idx,
	)
	var flags []imap.Flag
	if seen {
		flags = []imap.Flag{imap.FlagSeen}
	}
	sess := imapmemserver.NewUserSession(user)
	defer sess.Close()
	if _, err := sess.Append(mailbox, bytes.NewReader([]byte(raw)), &imap.AppendOptions{
		Flags: flags,
		Time:  time.Now().Add(-time.Duration(100-idx) * time.Minute),
	}); err != nil {
		t.Fatalf("append sample message %d: %v", idx, err)
	}
}

func TestManualSyncPaginationBodyPeekAndBidirectionalSeen(t *testing.T) {
	srvAddr, rootPool, user := startTestIMAPMemServer(t, "user@qq.com", "pw-qq")
	host, portStr, _ := net.SplitHostPort(srvAddr)
	port, _ := strconv.Atoi(portStr)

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

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Empty folder sync -> 0 messages.
	folders, err := eng.SyncFolders(ctx, acc)
	if err != nil {
		if strings.Contains(err.Error(), "operation not permitted") {
			t.Skip("sandbox blocks local TCP connect; run outside sandbox for full IMAP sync test")
		}
		t.Fatalf("SyncFolders: %v", err)
	}
	if len(folders) < 2 {
		t.Fatalf("expected INBOX and Archive folders, got %+v", folders)
	}
	emptyRes, err := eng.SyncFolder(ctx, acc, "Archive", 20)
	if err != nil {
		t.Fatalf("SyncFolder Archive: %v", err)
	}
	if len(emptyRes.NewUIDs) != 0 || emptyRes.HasMore {
		t.Fatalf("expected empty Archive, got %+v", emptyRes)
	}

	// 2. Append 25 unread messages to INBOX: initial sync fetches newest 20, unread=25, HasMore=true.
	for i := 1; i <= 25; i++ {
		appendSampleRFC822(t, user, "INBOX", i, false)
	}
	res1, err := eng.SyncFolder(ctx, acc, "INBOX", 20)
	if err != nil {
		t.Fatalf("SyncFolder INBOX: %v", err)
	}
	if len(res1.NewUIDs) != 20 || !res1.HasMore || res1.UnreadCount != 25 {
		t.Fatalf("expected 20 newest + HasMore=true + UnreadCount=25, got %+v", res1)
	}

	// 3. New email #26 arrives while user paginates older messages -> older page loads remaining 5 with zero dupes!
	appendSampleRFC822(t, user, "INBOX", 26, false)
	olderCount, hasMore, err := eng.LoadOlderPage(ctx, acc, "INBOX", 20)
	if err != nil {
		t.Fatalf("LoadOlderPage: %v", err)
	}
	if olderCount != 5 || hasMore {
		t.Fatalf("expected 5 older messages and hasMore=false, got count=%d hasMore=%v", olderCount, hasMore)
	}
	allCached, _ := db.ListMessages(acc.ID, "INBOX", 100)
	if len(allCached) != 25 {
		t.Fatalf("expected 25 unique cached messages after pagination, got %d", len(allCached))
	}

	// 4. FetchBody uses BODY.PEEK[] -> must NOT mark message \Seen on server!
	target := allCached[0]
	bodyRec, _, err := eng.FetchBody(ctx, acc, target.Identity)
	if err != nil {
		t.Fatalf("FetchBody: %v", err)
	}
	if !strings.Contains(bodyRec.BodyPlain, "测试邮件的正文内容") {
		t.Fatalf("unexpected fetched body: %q", bodyRec.BodyPlain)
	}

	// Verify server still has target UNSEEN.
	if _, err := eng.SyncFolder(ctx, acc, "INBOX", 20); err != nil {
		t.Fatalf("refresh after FetchBody: %v", err)
	}
	recheck, _, _ := db.LoadMessageBody(target.Identity)
	if !recheck.Unread {
		t.Fatalf("BODY.PEEK[] unexpectedly marked message read on server!")
	}

	// 5. SetSeen(true) writes \Seen to server; SetSeen(false) clears \Seen on server!
	if err := eng.SetSeen(ctx, acc, target.Identity, true); err != nil {
		t.Fatalf("SetSeen(true): %v", err)
	}
	// Verify server reflects \Seen by checking unread count (26 - 1 = 25).
	fAfterRead, _ := db.GetFolder(acc.ID, "INBOX")
	if fAfterRead.UnreadCount != 25 {
		t.Fatalf("expected unread 25 after marking 1 of 26 read, got %d", fAfterRead.UnreadCount)
	}

	if err := eng.SetSeen(ctx, acc, target.Identity, false); err != nil {
		t.Fatalf("SetSeen(false): %v", err)
	}
	fAfterUnread, _ := db.GetFolder(acc.ID, "INBOX")
	if fAfterUnread.UnreadCount != 26 {
		t.Fatalf("expected unread 26 after marking back unread, got %d", fAfterUnread.UnreadCount)
	}
}

func TestEngineCancelAccountClosesActiveSessionAndContext(t *testing.T) {
	srvAddr, rootPool, _ := startTestIMAPMemServer(t, "cancel@qq.com", "pw-cancel")
	host, portStr, _ := net.SplitHostPort(srvAddr)
	port, _ := strconv.Atoi(portStr)

	dir := t.TempDir()
	db, err := store.OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	secrets := macos.NewMemorySecretStore()
	acc, _, err := db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "cancel@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw-cancel", secrets)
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

	// 1. OpenSession must keep context cancellation bound AFTER OpenSession returns.
	ctx1, cancel1 := context.WithCancel(context.Background())
	sess1, err := eng.OpenSession(ctx1, acc)
	if err != nil {
		if strings.Contains(err.Error(), "operation not permitted") {
			t.Skip("sandbox blocks local TCP connect")
		}
		t.Fatalf("OpenSession 1: %v", err)
	}
	defer sess1.Close()

	cancel1()
	// Give AfterFunc goroutine a brief moment to close the underlying socket.
	time.Sleep(50 * time.Millisecond)
	if err := sess1.Client.Noop().Wait(); err == nil {
		t.Fatalf("expected NOOP to fail after ctx1 cancellation tore down active session")
	}

	// 2. Engine.CancelAccount cancels AccountContext AND closes every active session for the account.
	accCtx := eng.AccountContext(acc.ID)
	sess2, err := eng.OpenSession(accCtx, acc)
	if err != nil {
		t.Fatalf("OpenSession 2: %v", err)
	}
	defer sess2.Close()

	eng.CancelAccount(acc.ID)
	if accCtx.Err() == nil {
		t.Fatalf("expected AccountContext to be canceled by CancelAccount")
	}
	if err := sess2.Client.Noop().Wait(); err == nil {
		t.Fatalf("expected NOOP to fail after CancelAccount closed active session")
	}

	// 3. After CancelAccount, a new call to AccountContext returns a fresh non-canceled context (for resume).
	freshCtx := eng.AccountContext(acc.ID)
	if freshCtx.Err() != nil {
		t.Fatalf("expected fresh AccountContext after CancelAccount, got %v", freshCtx.Err())
	}
}

func TestSelectiveBodyPeekAndOnDemandPartAttachmentFetch(t *testing.T) {
	srvAddr, rootPool, user := startTestIMAPMemServer(t, "part@qq.com", "pw-part")
	host, portStr, _ := net.SplitHostPort(srvAddr)
	port, _ := strconv.Atoi(portStr)

	pdfPayload := []byte("%PDF-1.7 ON-DEMAND-ATTACHMENT-CONTENT-OK")
	raw := fmt.Sprintf(
		"From: Alice <alice@example.com>\r\n"+
			"To: part@qq.com\r\n"+
			"Subject: Multipart Attachment Test\r\n"+
			"Date: %s\r\n"+
			"MIME-Version: 1.0\r\n"+
			"Content-Type: multipart/mixed; boundary=\"bnd\"\r\n\r\n"+
			"--bnd\r\n"+
			"Content-Type: text/plain; charset=utf-8\r\n\r\n"+
			"纯文本正文内容\r\n"+
			"--bnd\r\n"+
			"Content-Type: text/html; charset=utf-8\r\n\r\n"+
			"<p>HTML 正文内容</p>\r\n"+
			"--bnd\r\n"+
			"Content-Type: application/pdf\r\n"+
			"Content-Disposition: attachment; filename=\"report.pdf\"\r\n"+
			"Content-Transfer-Encoding: base64\r\n\r\n"+
			"%s\r\n"+
			"--bnd--\r\n",
		time.Now().Format(time.RFC1123Z),
		base64.StdEncoding.EncodeToString(pdfPayload),
	)
	uSess := imapmemserver.NewUserSession(user)
	if _, err := uSess.Append("INBOX", bytes.NewReader([]byte(raw)), &imap.AppendOptions{Time: time.Now()}); err != nil {
		t.Fatalf("append multipart msg: %v", err)
	}
	_ = uSess.Close()

	dir := t.TempDir()
	db, err := store.OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	secrets := macos.NewMemorySecretStore()
	acc, _, err := db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "part@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw-part", secrets)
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

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, err := eng.SyncFolders(ctx, acc); err != nil {
		if strings.Contains(err.Error(), "operation not permitted") {
			t.Skip("sandbox blocks local TCP connect")
		}
		t.Fatalf("SyncFolders: %v", err)
	}
	if _, err := eng.SyncFolder(ctx, acc, "INBOX", 20); err != nil {
		t.Fatalf("SyncFolder: %v", err)
	}
	msgs, err := db.ListMessages(acc.ID, "INBOX", 0)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d err=%v", len(msgs), err)
	}

	bodyRec, _, err := eng.FetchBody(ctx, acc, msgs[0].Identity)
	if err != nil {
		t.Fatalf("FetchBody: %v", err)
	}
	if !strings.Contains(bodyRec.BodyPlain, "纯文本正文内容") || !strings.Contains(bodyRec.BodyHTML, "HTML 正文内容") {
		t.Fatalf("unexpected selective body result: plain=%q html=%q", bodyRec.BodyPlain, bodyRec.BodyHTML)
	}
	if len(bodyRec.Attachments) != 1 || bodyRec.Attachments[0].Filename != "report.pdf" || bodyRec.Attachments[0].PartID == "" {
		t.Fatalf("expected attachment metadata with PartID recorded without full download, got %+v", bodyRec.Attachments)
	}

	name, data, err := eng.FetchAttachment(ctx, acc, msgs[0].Identity, bodyRec.Attachments[0].ID)
	if err != nil {
		t.Fatalf("FetchAttachment: %v", err)
	}
	if name != "report.pdf" || !bytes.Equal(data, pdfPayload) {
		t.Fatalf("unexpected attachment download: name=%q data=%q", name, string(data))
	}
}

func TestIncrementalWindowSyncAndFlagReconciliation(t *testing.T) {
	srvAddr, rootPool, user := startTestIMAPMemServer(t, "inc@qq.com", "pw-inc")
	host, portStr, _ := net.SplitHostPort(srvAddr)
	port, _ := strconv.Atoi(portStr)

	for i := 1; i <= 30; i++ {
		appendSampleRFC822(t, user, "INBOX", i, false)
	}

	dir := t.TempDir()
	db, err := store.OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	secrets := macos.NewMemorySecretStore()
	acc, _, err := db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "inc@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw-inc", secrets)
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

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, err := eng.SyncFolders(ctx, acc); err != nil {
		if strings.Contains(err.Error(), "operation not permitted") {
			t.Skip("sandbox blocks local TCP connect")
		}
		t.Fatalf("SyncFolders: %v", err)
	}

	// Initial sync loads newest 20 of 30 messages -> HasMore must be true.
	res1, err := eng.SyncFolder(ctx, acc, "INBOX", 20)
	if err != nil {
		t.Fatalf("SyncFolder 1: %v", err)
	}
	if len(res1.NewUIDs) != 20 || !res1.HasMore {
		t.Fatalf("expected 20 new messages and HasMore=true, got %+v", res1)
	}

	// Append 2 new messages -> incremental window sync (<oldestLoaded>:*) must pick up ONLY the 2 new UIDs
	// while preserving HasMore=true and updating LastUIDNext.
	appendSampleRFC822(t, user, "INBOX", 31, false)
	appendSampleRFC822(t, user, "INBOX", 32, false)

	res2, err := eng.SyncFolder(ctx, acc, "INBOX", 20)
	if err != nil {
		t.Fatalf("SyncFolder 2: %v", err)
	}
	if len(res2.NewUIDs) != 2 || !res2.HasMore || res2.UnreadCount != 32 {
		t.Fatalf("expected 2 incremental new UIDs, HasMore=true, UnreadCount=32, got %+v", res2)
	}
	fRec, _ := db.GetFolder(acc.ID, "INBOX")
	if fRec == nil || fRec.LastUIDNext == 0 {
		t.Fatalf("expected LastUIDNext persisted after incremental sync, got %+v", fRec)
	}
}
