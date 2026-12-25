package mail

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"mailo/internal/netx"
)

func TestIMAP163IDAuthTLSAndCancellation(t *testing.T) {
	srvAddr, rootPool, sawID := startMockTLSIMAPServer(t, "user@163.com", "secret-auth-163", true)
	host, portStr, _ := net.SplitHostPort(srvAddr)
	port, _ := strconv.Atoi(portStr)

	dialer := netx.NewDialer()
	policy := netx.Policy{Mode: netx.ModeDirect}
	validTLS := &tls.Config{RootCAs: rootPool, ServerName: "127.0.0.1"}

	// 1. Successful 163 login sends IMAP ID before SELECT INBOX.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := TestPasswordLogin(ctx, dialer, policy, "163", "user@163.com", "secret-auth-163", &ConnectOptions{
		HostOverride: host,
		PortOverride: port,
		TLSConfig:    validTLS,
	})
	if err != nil {
		t.Fatalf("expected successful 163 login, got %v", err)
	}
	if !res.SentIMAPID || !sawID.Load() {
		t.Fatalf("expected 163 login to send IMAP ID before SELECT INBOX")
	}
	if res.NumMessages != 25 || res.UIDValidity != 42 {
		t.Fatalf("unexpected inbox status: %+v", res)
	}

	// 2. Wrong password fails at StageAuth and never leaks password.
	_, err = TestPasswordLogin(ctx, dialer, policy, "163", "user@163.com", "wrong-secret-999", &ConnectOptions{
		HostOverride: host,
		PortOverride: port,
		TLSConfig:    validTLS,
	})
	var se *netx.StageError
	if !errors.As(err, &se) || se.Stage != netx.StageAuth {
		t.Fatalf("expected StageAuth error, got %v", err)
	}
	if strings.Contains(err.Error(), "wrong-secret-999") {
		t.Fatalf("auth error leaked password: %v", err)
	}

	// 3. Certificate verification failure (wrong ServerName / untrusted CA) fails at StageTLS.
	_, err = TestPasswordLogin(ctx, dialer, policy, "163", "user@163.com", "secret-auth-163", &ConnectOptions{
		HostOverride: host,
		PortOverride: port,
		TLSConfig:    &tls.Config{ServerName: "wrong.example.com"},
	})
	if !errors.As(err, &se) || se.Stage != netx.StageTLS {
		t.Fatalf("expected StageTLS error on bad cert, got %v", err)
	}
}

func startMockTLSIMAPServer(t *testing.T, wantUser, wantPass string, requireID bool) (string, *x509.CertPool, *atomic.Bool) {
	t.Helper()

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

	tlsCert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{tlsCert}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var sawID atomic.Bool
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				w := bufio.NewWriter(conn)
				r := bufio.NewScanner(conn)
				send := func(line string) {
					_, _ = fmt.Fprintf(w, "%s\r\n", line)
					_ = w.Flush()
				}
				send("* OK [CAPABILITY IMAP4rev1 ID] Mock IMAP Ready")
				authed := false
				gotID := false
				for r.Scan() {
					line := r.Text()
					parts := strings.SplitN(line, " ", 3)
					if len(parts) < 2 {
						continue
					}
					tag := parts[0]
					cmd := strings.ToUpper(parts[1])
					args := ""
					if len(parts) == 3 {
						args = parts[2]
					}
					switch cmd {
					case "CAPABILITY":
						send("* CAPABILITY IMAP4rev1 ID")
						send(tag + " OK CAPABILITY completed")
					case "LOGIN":
						if strings.Contains(args, wantUser) && strings.Contains(args, wantPass) {
							authed = true
							send(tag + " OK LOGIN completed")
						} else {
							send(tag + " NO [AUTHENTICATIONFAILED] Invalid credentials")
						}
					case "ID":
						gotID = true
						sawID.Store(true)
						send(`* ID ("name" "MockIMAP")`)
						send(tag + " OK ID completed")
					case "SELECT", "EXAMINE":
						if !authed {
							send(tag + " NO Not authenticated")
							continue
						}
						if requireID && !gotID {
							send(tag + " NO Unsafe Login. Please contact kefu@188.com")
							continue
						}
						send("* 25 EXISTS")
						send("* OK [UIDVALIDITY 42] UIDs valid")
						send(tag + " OK [READ-ONLY] SELECT completed")
					case "LOGOUT":
						send("* BYE Logging out")
						send(tag + " OK LOGOUT completed")
						return
					default:
						send(tag + " BAD Unsupported command")
					}
				}
			}(c)
		}
	}()

	return ln.Addr().String(), pool, &sawID
}

func TestDetectProviderFromEmail(t *testing.T) {
	cases := []struct {
		email  string
		wantID string
		wantOK bool
	}{
		{"", "", false},
		{"no-at-sign", "", false},
		{"@qq.com", "", false},
		{"user@", "", false},
		{"user@qq.com", "qq", true},
		{"USER@FOXMAIL.COM", "qq", true},
		{"user@163.com", "163", true},
		{"user@gmail.com", "gmail", true},
		{"user@googlemail.com", "gmail", true},
		{"user@outlook.com", "outlook", true},
		{"user@hotmail.com", "outlook", true},
		{"user@live.com", "outlook", true},
		{"user@company.example", "", false},
	}
	for _, tc := range cases {
		spec, ok := DetectProviderFromEmail(tc.email)
		if ok != tc.wantOK || (ok && spec.ID != tc.wantID) {
			t.Fatalf("DetectProviderFromEmail(%q) = (%q, %v), want (%q, %v)", tc.email, spec.ID, ok, tc.wantID, tc.wantOK)
		}
	}
}

func TestXOAUTH2LoginErrors(t *testing.T) {
	no := func(code imap.ResponseCode, msg string) error {
		return &imap.Error{Type: imap.StatusResponseTypeNo, Code: code, Text: msg}
	}
	for _, tc := range []struct {
		name, challenge string
		reply           error
		stage           netx.Stage
		reauth          bool
	}{
		{"拒绝访问令牌", `{"status":"401"}`, no("", "NO"), netx.StageAuth, false},
		{"权限不足", `{"status":403}`, no(imap.ResponseCodeAuthenticationFailed, ""), netx.StageAuth, true},
		{"限流", `{"status":"429"}`, no(imap.ResponseCodeAuthenticationFailed, ""), netx.StageMailbox, false},
		{"服务故障", `{"status":"503"}`, no("", "AUTHENTICATE failed"), netx.StageMailbox, false},
		{"无状态码", "", no("", "AUTHENTICATE failed"), netx.StageAuth, false},
		{"明确失效", "", no(imap.ResponseCodeExpired, ""), netx.StageAuth, false},
		{"暂时失败", "", no("", "Temporary authentication failure"), netx.StageMailbox, false},
		{"服务不可用", "", no(imap.ResponseCodeUnavailable, ""), netx.StageMailbox, false},
		{"连接中断", "", io.EOF, netx.StageMailbox, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := &xoauth2Client{}
			if tc.challenge != "" {
				if res, err := auth.Next([]byte(tc.challenge)); err != nil || len(res) != 0 {
					t.Fatal("未正确应答认证错误")
				}
			}
			err := auth.loginError(tc.reply)
			var stage *netx.StageError
			if !errors.As(err, &stage) || stage.Stage != tc.stage || errors.Is(err, ErrReauthRequired) != tc.reauth {
				t.Fatalf("认证错误分类不符：%v", err)
			}
		})
	}
}

func TestIMAPIDFixConnChunkedAndEmptyList(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	wrapped := newIMAPIDFixConn(c1)
	wrapped.rewriteID.Store(true)

	go func() {
		// 故意按极小分片发送混合大小写与空列表 * Id ()，验证行缓冲与扩展长度重写。
		chunks := []string{"* Id ", "()\r\n", "* ID (\"name\" \"Coremail\")\r\nA001 OK ID completed\r\n"}
		for _, ch := range chunks {
			_, _ = c2.Write([]byte(ch))
		}
		_ = c2.Close()
	}()

	got, err := io.ReadAll(wrapped)
	if err != nil {
		t.Fatalf("ReadAll failed: %v", err)
	}
	want := "* ID NIL\r\n* ID NIL\r\nA001 OK ID completed\r\n"
	if string(got) != want {
		t.Fatalf("rewritten stream = %q, want %q", string(got), want)
	}

	// 验证后台 reader 先阻塞在 Read() 上、之后才置 rewriteID=true（真实 163 SendIMAPID 时序）时仍能正确重写。
	p1, p2 := net.Pipe()
	defer p1.Close()
	defer p2.Close()
	w2 := newIMAPIDFixConn(p1)
	readDone := make(chan string, 1)
	go func() {
		buf := make([]byte, 128)
		n, _ := w2.Read(buf)
		readDone <- string(buf[:n])
	}()
	time.Sleep(10 * time.Millisecond)
	w2.rewriteID.Store(true)
	_, _ = p2.Write([]byte("* ID (\"name\" \"Coremail\")\r\n"))
	if gotLine := <-readDone; gotLine != "* ID NIL\r\n" {
		t.Fatalf("already-blocked reader got %q, want %q", gotLine, "* ID NIL\r\n")
	}

	// 验证未换行残余字节在随后收到 n==0, io.EOF 时不会丢失。
	e1, e2 := net.Pipe()
	defer e1.Close()
	defer e2.Close()
	w3 := newIMAPIDFixConn(e1)
	w3.rewriteID.Store(true)
	go func() {
		_, _ = e2.Write([]byte("PARTIAL-NO-NEWLINE"))
		time.Sleep(10 * time.Millisecond)
		_ = e2.Close()
	}()
	partialGot, err := io.ReadAll(w3)
	if err != nil || string(partialGot) != "PARTIAL-NO-NEWLINE" {
		t.Fatalf("partial tail lost on EOF: got %q err=%v", string(partialGot), err)
	}

	// 验证 googlemail.com 别名核对与 XOAUTH2 重复 challenge 限制。
	if !sameGoogleEmail("Alice@GoogleMail.com", "alice@gmail.com") {
		t.Fatalf("expected googlemail.com to match gmail.com")
	}
	auth := &xoauth2Client{user: "u", token: "t"}
	if _, err := auth.Next([]byte(`{"status":"401"}`)); err != nil {
		t.Fatalf("first challenge should succeed: %v", err)
	}
	if _, err := auth.Next([]byte(`{"status":"401"}`)); err == nil {
		t.Fatalf("second challenge should be rejected")
	}

	// 验证 rewriteID 切回 false 时，上次残留的未换行 lineBuf 会在下一次 Read 直接刷出且不阻塞。
	f1, f2 := net.Pipe()
	defer f1.Close()
	defer f2.Close()
	wf := newIMAPIDFixConn(f1)
	wf.mu.Lock()
	wf.lineBuf = append(wf.lineBuf, "LEFT"...)
	wf.mu.Unlock()
	wf.rewriteID.Store(false)
	buf := make([]byte, 16)
	n, err := wf.Read(buf)
	if err != nil || string(buf[:n]) != "LEFT" {
		t.Fatalf("expected leftover lineBuf flush, got %q err=%v", string(buf[:n]), err)
	}
}

func TestOAuthLoginXOAUTH2AndSessionHelpers(t *testing.T) {
	// 1. 控制字符直接拒绝（无需建立网络连接）
	if err := AuthenticateXOAUTH2(nil, "a@gmail.com\r\n", "tok"); err == nil {
		t.Fatal("expected control char in email to be rejected")
	}
	if err := AuthenticateXOAUTH2(nil, "a@gmail.com", "tok\x01evil"); err == nil {
		t.Fatal("expected control char in token to be rejected")
	}

	// 2. 启动支持 AUTHENTICATE XOAUTH2 的本地模拟 TLS IMAP 服务
	srvAddr, rootPool := startMockOAuthTLSIMAPServer(t, "user@gmail.com", "valid-access-tok")
	host, portStr, _ := net.SplitHostPort(srvAddr)
	port, _ := strconv.Atoi(portStr)
	dialer := netx.NewDialer()
	policy := netx.Policy{Mode: netx.ModeDirect}
	validTLS := &tls.Config{RootCAs: rootPool, ServerName: "127.0.0.1"}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 成功路径
	res, err := TestOAuthLogin(ctx, dialer, policy, "gmail", "user@gmail.com", "valid-access-tok", &ConnectOptions{
		HostOverride: host,
		PortOverride: port,
		TLSConfig:    validTLS,
	})
	if err != nil {
		t.Fatalf("TestOAuthLogin failed: %v", err)
	}
	if res.NumMessages != 7 || res.UIDValidity != 99 {
		t.Fatalf("unexpected OAuth login mailbox result: %+v", res)
	}

	// 拒绝令牌路径：返回 401 JSON challenge 且不泄漏令牌原文
	_, err = TestOAuthLogin(ctx, dialer, policy, "gmail", "user@gmail.com", "secret-bad-token-xyz", &ConnectOptions{
		HostOverride: host,
		PortOverride: port,
		TLSConfig:    validTLS,
	})
	var se *netx.StageError
	if !errors.As(err, &se) || se.Stage != netx.StageAuth {
		t.Fatalf("expected StageAuth error on bad OAuth token, got %v", err)
	}
	if strings.Contains(err.Error(), "secret-bad-token-xyz") {
		t.Fatalf("OAuth auth error leaked access token: %v", err)
	}

	// 空参数与未知服务商必须直接报 StageConfig（无需拨号）
	if _, err := TestOAuthLogin(ctx, dialer, policy, "unknown", "user@gmail.com", "tok", nil); !errors.As(err, &se) || se.Stage != netx.StageConfig {
		t.Fatalf("expected StageConfig for unknown provider, got %v", err)
	}
	if _, err := TestOAuthLogin(ctx, dialer, policy, "gmail", "", "tok", nil); !errors.As(err, &se) || se.Stage != netx.StageConfig {
		t.Fatalf("expected StageConfig for empty email, got %v", err)
	}

	// 3. Session.AddCleanup / SetDeadline / Close 幂等性
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	sess := &Session{conn: newIMAPIDFixConn(c1)}
	if err := sess.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("SetDeadline failed: %v", err)
	}
	var cleanups atomic.Int32
	sess.AddCleanup(func() { cleanups.Add(1) })
	_ = sess.Close()
	_ = sess.Close()
	if cleanups.Load() != 1 {
		t.Fatalf("expected cleanup once on Close, got %d", cleanups.Load())
	}
	// Close 之后再注册 cleanup 应立即执行
	sess.AddCleanup(func() { cleanups.Add(10) })
	if cleanups.Load() != 11 {
		t.Fatalf("expected immediate cleanup after Close, got %d", cleanups.Load())
	}

	// 4. friendlyAuthError 提示分支
	if msg := friendlyAuthError(Providers["gmail"], errors.New("Application-specific password required")); !strings.Contains(msg, "应用专用密码") {
		t.Fatalf("unexpected gmail friendlyAuthError: %q", msg)
	}
	if msg := friendlyAuthError(Providers["163"], errors.New("Unsafe Login")); !strings.Contains(msg, "163 邮箱拒绝访问") {
		t.Fatalf("unexpected 163 friendlyAuthError: %q", msg)
	}
}

func startMockOAuthTLSIMAPServer(t *testing.T, wantUser, wantToken string) (string, *x509.CertPool) {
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

	wantRaw := fmt.Sprintf("user=%s\x01auth=Bearer %s\x01\x01", wantUser, wantToken)
	wantB64 := base64.StdEncoding.EncodeToString([]byte(wantRaw))
	errB64 := base64.StdEncoding.EncodeToString([]byte(`{"status":"401","schemes":"Bearer"}`))

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				w := bufio.NewWriter(conn)
				r := bufio.NewScanner(conn)
				send := func(line string) {
					_, _ = fmt.Fprintf(w, "%s\r\n", line)
					_ = w.Flush()
				}
				send("* OK [CAPABILITY IMAP4rev1 AUTH=XOAUTH2 SASL-IR] Mock OAuth IMAP Ready")
				authed := false
				for r.Scan() {
					line := r.Text()
					parts := strings.SplitN(line, " ", 4)
					if len(parts) < 2 {
						continue
					}
					tag := parts[0]
					cmd := strings.ToUpper(parts[1])
					switch cmd {
					case "AUTHENTICATE":
						var payload string
						if len(parts) >= 4 {
							payload = parts[3]
						} else {
							send("+ ")
							if !r.Scan() {
								return
							}
							payload = r.Text()
						}
						if payload == wantB64 {
							authed = true
							send(tag + " OK AUTHENTICATE completed")
						} else {
							send("+ " + errB64)
							if !r.Scan() {
								return
							}
							send(tag + " NO [AUTHENTICATIONFAILED] Invalid credentials")
						}
					case "SELECT", "EXAMINE":
						if !authed {
							send(tag + " NO Not authenticated")
							continue
						}
						send("* 7 EXISTS")
						send("* OK [UIDVALIDITY 99] UIDs valid")
						send(tag + " OK [READ-ONLY] SELECT completed")
					case "LOGOUT":
						send("* BYE Logging out")
						send(tag + " OK LOGOUT completed")
						return
					default:
						send(tag + " OK")
					}
				}
			}(c)
		}
	}()
	return ln.Addr().String(), pool
}
