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
	"fmt"
	"math/big"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"mailo/internal/mail"
	"mailo/internal/netx"
	"mailo/internal/platform/macos"
	"mailo/internal/store"
)

func TestBuildFolderRecordsTwoPassAndProviders(t *testing.T) {
	// 1. Gmail：扩展 LIST 下 [Gmail] 可能返回 \NonExistent 而非 \Noselect，必须同样视为不可选虚拟容器并平铺子项；
	// 明确 SPECIAL-USE（含 \Important、多属性固定优先级），且已有真实 \Sent 时不误改用户自建 Sent。
	gmailRaw := []*imap.ListData{
		{Mailbox: "INBOX", Delim: '/'},
		{Mailbox: "[Gmail]", Delim: '/', Attrs: []imap.MailboxAttr{imap.MailboxAttrHasChildren, imap.MailboxAttrNonExistent}},
		{Mailbox: "[Gmail]/重要", Delim: '/', Attrs: []imap.MailboxAttr{imap.MailboxAttrImportant}},
		{Mailbox: "[Gmail]/已发邮件", Delim: '/', Attrs: []imap.MailboxAttr{imap.MailboxAttrAll, imap.MailboxAttrSent}},
		{Mailbox: "Sent", Delim: '/'},
		{Mailbox: "All Mail", Delim: '/'},
		{Mailbox: " Sent ", Delim: '/'},
		{Mailbox: "工作/已发送", Delim: '/'},
		{Mailbox: "A/B", Delim: 0},
	}
	gmailRecs := buildFolderRecords("acc-gmail", "gmail", gmailRaw)
	byName := make(map[string]store.FolderRecord, len(gmailRecs))
	for _, r := range gmailRecs {
		byName[r.Name] = r
	}
	if r := byName["[Gmail]"]; !r.NoSelect {
		t.Fatalf("expected \\NonExistent Gmail container to set NoSelect=true, got %+v", r)
	}
	arrangedGmail := store.ArrangeFolders("gmail", gmailRecs)
	for _, f := range arrangedGmail {
		if f.Name == "[Gmail]" {
			t.Fatalf("expected \\NonExistent [Gmail] container hidden after ArrangeFolders")
		}
		if f.Name == "[Gmail]/重要" && (f.DisplayParent != "" || f.DisplayDepth != 0) {
			t.Fatalf("expected [Gmail]/重要 flattened to depth 0, got %+v", f)
		}
	}
	if r := byName["[Gmail]/重要"]; r.SpecialUse != "important" || r.DisplayName != "重要邮件" {
		t.Fatalf("expected [Gmail]/重要 recognized as important/重要邮件, got %+v", r)
	}
	if r := byName["[Gmail]/已发邮件"]; r.SpecialUse != "sent" || r.DisplayName != "已发送" {
		t.Fatalf("expected multi-attr folder to follow fixed priority sent > all, got %+v", r)
	}
	if r := byName["Sent"]; r.SpecialUse != "" || r.DisplayName != "Sent" {
		t.Fatalf("expected custom top-level Sent NOT overridden when explicit \\Sent exists, got %+v", r)
	}
	if r := byName["All Mail"]; r.SpecialUse != "" || r.DisplayName != "All Mail" {
		t.Fatalf("expected custom top-level All Mail NOT overridden when secondary explicit \\All exists, got %+v", r)
	}
	if r := byName[" Sent "]; r.SpecialUse != "" || r.DisplayName != " Sent " {
		t.Fatalf("expected padded custom folder ' Sent ' NOT matched by alias, got %+v", r)
	}
	if r := byName["工作/已发送"]; r.SpecialUse != "" || r.DisplayName != "已发送" {
		t.Fatalf("expected nested custom folder 工作/已发送 to have empty SpecialUse and leaf name, got %+v", r)
	}
	if r := byName["A/B"]; !r.DelimiterKnown || r.Delimiter != "" || r.DisplayName != "A/B" {
		t.Fatalf("expected NIL delimiter folder A/B preserved whole, got %+v", r)
	}

	// 2. Foxmail / QQ：无 SPECIAL-USE 属性，顶层英文别名回退，深层自定义目录不被误判。
	qqRaw := []*imap.ListData{
		{Mailbox: "INBOX", Delim: '/'},
		{Mailbox: "Deleted Messages", Delim: '/'},
		{Mailbox: "Drafts", Delim: '/'},
		{Mailbox: "Junk", Delim: '/'},
		{Mailbox: "Sent Messages", Delim: '/'},
		{Mailbox: "项目/Deleted Messages", Delim: '/'},
		{Mailbox: "项目/ Sent ", Delim: '/'},
	}
	qqRecs := buildFolderRecords("acc-qq", "qq", qqRaw)
	qqByName := make(map[string]store.FolderRecord, len(qqRecs))
	for _, r := range qqRecs {
		qqByName[r.Name] = r
	}
	checks := map[string][2]string{
		"INBOX":               {"", "收件箱"},
		"Deleted Messages":    {"trash", "已删除"},
		"Drafts":              {"drafts", "草稿箱"},
		"Junk":                {"junk", "垃圾邮件"},
		"Sent Messages":       {"sent", "已发送"},
		"项目/Deleted Messages": {"", "Deleted Messages"},
		"项目/ Sent ":           {"", " Sent "},
	}
	for name, want := range checks {
		got := qqByName[name]
		if got.SpecialUse != want[0] || got.DisplayName != want[1] {
			t.Fatalf("qq folder %q: got (%q, %q), want (%q, %q)", name, got.SpecialUse, got.DisplayName, want[0], want[1])
		}
	}

	// 3. 163 邮箱：中文系统文件夹识别 + 病毒文件夹归入普通目录。
	neteaseRaw := []*imap.ListData{
		{Mailbox: "INBOX", Delim: '/'},
		{Mailbox: "垃圾邮件", Delim: '/'},
		{Mailbox: "已删除", Delim: '/'},
		{Mailbox: "已发送", Delim: '/'},
		{Mailbox: "病毒文件夹", Delim: '/'},
		{Mailbox: "草稿箱", Delim: '/'},
	}
	neteaseRecs := buildFolderRecords("acc-163", "163", neteaseRaw)
	nByName := make(map[string]store.FolderRecord, len(neteaseRecs))
	for _, r := range neteaseRecs {
		nByName[r.Name] = r
	}
	if nByName["病毒文件夹"].SpecialUse != "" || nByName["病毒文件夹"].DisplayName != "病毒文件夹" {
		t.Fatalf("expected 163 病毒文件夹 as non-special folder, got %+v", nByName["病毒文件夹"])
	}
	if nByName["已发送"].SpecialUse != "sent" || nByName["草稿箱"].SpecialUse != "drafts" || nByName["垃圾邮件"].SpecialUse != "junk" || nByName["已删除"].SpecialUse != "trash" {
		t.Fatalf("expected 163 chinese system folders recognized, got %+v", nByName)
	}
}

func TestSyncFolderBlocksMissingAndNoSelectFolders(t *testing.T) {
	dir := t.TempDir()
	secrets := macos.NewMemorySecretStore()
	db, err := store.OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	acc, _, err := db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "u@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw", secrets)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []store.FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Gone", DisplayName: "Gone", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Group", DisplayName: "Group", NoSelect: true, Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	// 标记 Gone 为已消失。
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []store.FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Group", DisplayName: "Group", NoSelect: true, Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}

	eng := NewEngine(db, secrets, netx.NewDialer())
	if _, err := eng.SyncFolder(context.Background(), acc, "Gone", 20); err == nil || !strings.Contains(err.Error(), "已") {
		t.Fatalf("expected SyncFolder to reject missing folder before dialing, got %v", err)
	}
	if _, err := eng.SyncFolder(context.Background(), acc, "Group", 20); err == nil || !strings.Contains(err.Error(), "不可打开") {
		t.Fatalf("expected SyncFolder to reject NoSelect folder before dialing, got %v", err)
	}
	if _, _, err := eng.LoadOlderPage(context.Background(), acc, "Gone", 20); err == nil || !strings.Contains(err.Error(), "已") {
		t.Fatalf("expected LoadOlderPage to reject missing folder before dialing, got %v", err)
	}
	if _, _, _, _, _, _, err := eng.fetchSelectiveBodyPeek(context.Background(), acc, store.MessageIdentity{AccountID: acc.ID, FolderName: "Gone", UIDValidity: 1, UID: 1}); err == nil || !strings.Contains(err.Error(), "已") {
		t.Fatalf("expected fetchSelectiveBodyPeek to reject missing folder before dialing, got %v", err)
	}
	// 验证 FetchBody / FetchAttachment / LoadOlderPage 在 NeedsRecheck 状态下拒绝返回旧 SQLite 缓存正文。
	recheckID := store.MessageIdentity{AccountID: acc.ID, FolderName: "Drafts", UIDValidity: 42, UID: 1}
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []store.FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Drafts", DisplayName: "草稿箱", SpecialUse: "drafts", Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertMessageHeaders([]store.MessageRecord{
		{Identity: recheckID, FromName: "D", Subject: "Cached Draft", ReceivedAt: time.Now()},
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveMessageBody(recheckID, "stale cached body", "", "stale", nil, nil); err != nil {
		t.Fatal(err)
	}
	// 先移除再重现 Drafts -> NeedsRecheck=true。
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []store.FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := db.ReconcileFolders(acc.ID, acc.Provider, []store.FolderRecord{
		{AccountID: acc.ID, Name: "INBOX", DisplayName: "收件箱", Delimiter: "/", DelimiterKnown: true},
		{AccountID: acc.ID, Name: "Drafts", DisplayName: "草稿箱", SpecialUse: "drafts", Delimiter: "/", DelimiterKnown: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := eng.FetchBody(context.Background(), acc, recheckID); err == nil || !strings.Contains(err.Error(), "重新核对") {
		t.Fatalf("expected FetchBody to reject cached body read on NeedsRecheck folder, got %v", err)
	}
	if _, _, err := eng.FetchAttachment(context.Background(), acc, recheckID, "att-1"); err == nil || !strings.Contains(err.Error(), "重新核对") {
		t.Fatalf("expected FetchAttachment to reject NeedsRecheck folder, got %v", err)
	}
	if _, _, err := eng.LoadOlderPage(context.Background(), acc, "Drafts", 20); err == nil || !strings.Contains(err.Error(), "重新核对") {
		t.Fatalf("expected LoadOlderPage to reject NeedsRecheck folder, got %v", err)
	}
	// 核对完成清零 NeedsRecheck 后，命中本地缓存正文可直接返回（不联网）。
	if err := db.UpdateFolderSyncState(acc.ID, "Drafts", 42, 0, true, 1, false); err != nil {
		t.Fatal(err)
	}
	bodyRec, _, err := eng.FetchBody(context.Background(), acc, recheckID)
	if err != nil || bodyRec == nil || bodyRec.BodyPlain != "stale cached body" {
		t.Fatalf("expected cached body readable after NeedsRecheck cleared, got rec=%+v err=%v", bodyRec, err)
	}

	// 数据库查询失败时 guardSelectableFolder 必须返回错误而非放行 SELECT。
	_ = db.Close()
	if err := eng.guardSelectableFolder(acc.ID, "INBOX"); err == nil {
		t.Fatalf("expected guardSelectableFolder to propagate DB query error when DB is closed")
	}
}

func TestSyncFoldersReturnSpecialUseFallbackAndPendingOpsSkipMissing(t *testing.T) {
	// 1. 测试服务端声明 SPECIAL-USE 但拒绝 RETURN (SPECIAL-USE) 时自动回退普通 LIST。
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
	defer ln.Close()

	var cmdMu sync.Mutex
	var listCmds []string
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = fmt.Fprint(c, "* OK [CAPABILITY IMAP4rev1 SPECIAL-USE LIST-EXTENDED] ready\r\n")
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					line := sc.Text()
					parts := strings.SplitN(line, " ", 3)
					if len(parts) < 2 {
						continue
					}
					tag, verb := parts[0], strings.ToUpper(parts[1])
					switch verb {
					case "CAPABILITY":
						_, _ = fmt.Fprintf(c, "* CAPABILITY IMAP4rev1 SPECIAL-USE LIST-EXTENDED\r\n%s OK CAPABILITY done\r\n", tag)
					case "LOGIN":
						_, _ = fmt.Fprintf(c, "%s OK [CAPABILITY IMAP4rev1 SPECIAL-USE LIST-EXTENDED] logged in\r\n", tag)
					case "LIST":
						cmdMu.Lock()
						listCmds = append(listCmds, line)
						cmdMu.Unlock()
						upper := strings.ToUpper(line)
						if strings.Contains(upper, "RETURN (SPECIAL-USE)") {
							_, _ = fmt.Fprintf(c, "%s BAD RETURN SPECIAL-USE unsupported\r\n", tag)
							continue
						}
						_, _ = fmt.Fprint(c, "* LIST () \"/\" \"INBOX\"\r\n")
						_, _ = fmt.Fprint(c, "* LIST (\\HasChildren \\NonExistent) \"/\" \"[Gmail]\"\r\n")
						_, _ = fmt.Fprint(c, "* LIST (\\Important) \"/\" \"[Gmail]/Important\"\r\n")
						_, _ = fmt.Fprintf(c, "%s OK LIST done\r\n", tag)
					case "STATUS":
						_, _ = fmt.Fprintf(c, "* STATUS \"INBOX\" (UNSEEN 3 UIDVALIDITY 10)\r\n%s OK STATUS done\r\n", tag)
					case "LOGOUT":
						_, _ = fmt.Fprintf(c, "* BYE\r\n%s OK LOGOUT\r\n", tag)
						return
					default:
						_, _ = fmt.Fprintf(c, "%s OK\r\n", tag)
					}
				}
			}(conn)
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)

	dir := t.TempDir()
	secrets := macos.NewMemorySecretStore()
	db, err := store.OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	acc, _, err := db.AddAccount(store.AccountRecord{
		Provider: "gmail", Email: "u@gmail.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw", secrets)
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(db, secrets, netx.NewDialer())
	eng.ConnectOptionsFunc = func(store.AccountRecord) *mail.ConnectOptions {
		return &mail.ConnectOptions{
			HostOverride: host,
			PortOverride: port,
			TLSConfig:    &tls.Config{ServerName: "127.0.0.1", RootCAs: pool},
		}
	}

	gotFolders, err := eng.SyncFolders(context.Background(), acc)
	if err != nil {
		if strings.Contains(err.Error(), "operation not permitted") {
			t.Skip("sandbox blocks local TCP connect; run outside sandbox for full IMAP folder test")
		}
		t.Fatalf("SyncFolders fallback failed: %v", err)
	}
	cmdMu.Lock()
	cmds := append([]string(nil), listCmds...)
	cmdMu.Unlock()
	if len(cmds) != 2 || !strings.Contains(strings.ToUpper(cmds[0]), "RETURN (SPECIAL-USE)") || strings.Contains(strings.ToUpper(cmds[0]), "SELECT") {
		t.Fatalf("expected ReturnSpecialUse first then plain LIST fallback, got %v", cmds)
	}
	if len(gotFolders) != 2 || gotFolders[1].Name != "[Gmail]/Important" || gotFolders[1].DisplayDepth != 0 {
		t.Fatalf("expected flattened Important folder after fallback LIST, got %+v", gotFolders)
	}

	// 2. 验证隐藏目录存在 pending_ops 时，SyncPendingOps 跳过该目录并继续完成正常 INBOX 的已读回放。
	memAddr, memPool, memUser := startTestIMAPMemServer(t, "u2@qq.com", "pw2")
	appendSampleRFC822(t, memUser, "INBOX", 1, false)

	mHost, mPortStr, _ := net.SplitHostPort(memAddr)
	mPort, _ := strconv.Atoi(mPortStr)
	acc2, _, err := db.AddAccount(store.AccountRecord{
		Provider: "qq", Email: "u2@qq.com", Enabled: true, NotifyBadge: true, NetworkMode: netx.ModeDirect,
	}, "pw2", secrets)
	if err != nil {
		t.Fatal(err)
	}
	eng2 := NewEngine(db, secrets, netx.NewDialer())
	eng2.ConnectOptionsFunc = func(store.AccountRecord) *mail.ConnectOptions {
		return &mail.ConnectOptions{
			HostOverride: mHost,
			PortOverride: mPort,
			TLSConfig:    &tls.Config{ServerName: "127.0.0.1", RootCAs: memPool},
		}
	}
	if _, err := eng2.SyncFolders(context.Background(), acc2); err != nil {
		t.Fatalf("SyncFolders acc2: %v", err)
	}
	if _, err := eng2.SyncFolder(context.Background(), acc2, "INBOX", 20); err != nil {
		t.Fatalf("SyncFolder INBOX: %v", err)
	}
	msgs, _ := db.ListMessages(acc2.ID, "INBOX", 10)
	if len(msgs) != 1 {
		t.Fatalf("expected 1 synced message in INBOX, got %d", len(msgs))
	}
	// 插入一个已隐藏目录 Vanished 及其 pending_op，再给 INBOX 队列一个正常 pending_op。
	if err := db.ReconcileFolders(acc2.ID, acc2.Provider, []store.FolderRecord{
		{AccountID: acc2.ID, Name: "Vanished", DisplayName: "Vanished", UIDValidity: 99, Delimiter: "/", DelimiterKnown: true},
	}, false); err != nil {
		t.Fatal(err)
	}
	vanishedID := store.MessageIdentity{AccountID: acc2.ID, FolderName: "Vanished", UIDValidity: 99, UID: 1}
	if err := db.UpsertMessageHeaders([]store.MessageRecord{{
		Identity: vanishedID, FromName: "V", Subject: "In Vanished", ReceivedAt: time.Now(), Unread: true,
	}}); err != nil {
		t.Fatal(err)
	}
	if changed, err := db.QueuePendingFlagOp(vanishedID, true); err != nil || !changed {
		t.Fatalf("QueuePendingFlagOp Vanished: changed=%v err=%v", changed, err)
	}
	if _, err := eng2.SyncFolders(context.Background(), acc2); err != nil {
		t.Fatalf("SyncFolders to mark Vanished missing: %v", err)
	}
	if _, err := db.QueuePendingFlagOp(msgs[0].Identity, true); err != nil {
		t.Fatal(err)
	}

	confirmed, err := eng2.SyncPendingOps(context.Background(), acc2)
	if err != nil {
		t.Fatalf("SyncPendingOps should skip missing folder without error, got %v", err)
	}
	if confirmed != 1 {
		t.Fatalf("expected 1 INBOX op confirmed while skipping Vanished, got %d", confirmed)
	}
	remOps, _ := db.ListPendingFlagOps(acc2.ID)
	if len(remOps) != 1 || remOps[0].Identity.FolderName != "Vanished" {
		t.Fatalf("expected Vanished pending op preserved and INBOX op cleared, got %+v", remOps)
	}
}
