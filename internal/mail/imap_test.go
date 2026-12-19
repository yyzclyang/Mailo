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
