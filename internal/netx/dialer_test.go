package netx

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
	"encoding/binary"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"mailo/internal/platform/macos"
)

func TestParseProxyURL(t *testing.T) {
	scheme, host, port, err := ParseProxyURL("socks5://127.0.0.1:1080")
	if err != nil || scheme != ProxySchemeSOCKS5 || host != "127.0.0.1" || port != 1080 {
		t.Fatalf("unexpected parse result: %v %s %d %v", scheme, host, port, err)
	}

	scheme, host, port, err = ParseProxyURL("http://proxy.example.com:8080")
	if err != nil || scheme != ProxySchemeHTTP || host != "proxy.example.com" || port != 8080 {
		t.Fatalf("unexpected http parse result: %v %s %d %v", scheme, host, port, err)
	}

	for _, bad := range []string{
		"",
		"socks5://user:pass@127.0.0.1:1080",
		"https://127.0.0.1:8080",
		"socks5://127.0.0.1",
		"http://127.0.0.1:99999",
		"http://127.0.0.1:8080/path",
	} {
		if _, _, _, err := ParseProxyURL(bad); err == nil {
			t.Errorf("expected error for invalid proxy URL %q", bad)
		}
	}
}

func TestExplicitProxyNeverFallsBackToDirectAndRespectsAuth(t *testing.T) {
	// Target echo server that counts direct connections.
	var targetHits atomic.Int32
	targetLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot bind local TCP listener in current environment: %v", err)
	}
	defer targetLn.Close()
	go func() {
		for {
			c, err := targetLn.Accept()
			if err != nil {
				return
			}
			targetHits.Add(1)
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	d := NewDialer()

	// 1. Unreachable global proxy must fail at StageProxy and NEVER hit target directly.
	deadPolicy := Policy{
		Mode: ModeGlobal,
		Proxy: &ProxyConfig{
			Scheme: ProxySchemeHTTP,
			Host:   "127.0.0.1",
			Port:   1, // closed port
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = d.DialContext(ctx, deadPolicy, "tcp", targetLn.Addr().String())
	if err == nil {
		t.Fatalf("expected unreachable proxy error")
	}
	var se *StageError
	if !errors.As(err, &se) || se.Stage != StageProxy {
		t.Fatalf("expected StageProxy error, got %v", err)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("explicit proxy failed over to direct! targetHits=%d", targetHits.Load())
	}

	// 2. Working HTTP CONNECT proxy with auth.
	httpProxyAddr := startTestHTTPConnectProxy(t, "alice", "s3cr3t")
	httpHost, httpPortStr, _ := net.SplitHostPort(httpProxyAddr)
	var httpPort int
	_, _ = io.WriteString(io.Discard, httpPortStr)
	httpScheme, _, parsedPort, err := ParseProxyURL("http://" + httpProxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	httpPort = parsedPort

	// Wrong password must fail without leaking password.
	badAuthPolicy := Policy{
		Mode: ModeCustom,
		Proxy: &ProxyConfig{
			Scheme:   httpScheme,
			Host:     httpHost,
			Port:     httpPort,
			Username: "alice",
			Password: "wrong-password-xyz",
		},
	}
	if _, err := d.DialContext(ctx, badAuthPolicy, "tcp", targetLn.Addr().String()); err == nil {
		t.Fatalf("expected 407 proxy auth error")
	} else if strings.Contains(err.Error(), "wrong-password-xyz") {
		t.Fatalf("error leaked proxy password: %v", err)
	}

	// Correct password tunnels to target.
	goodHTTPPolicy := Policy{
		Mode: ModeCustom,
		Proxy: &ProxyConfig{
			Scheme:   httpScheme,
			Host:     httpHost,
			Port:     httpPort,
			Username: "alice",
			Password: "s3cr3t",
		},
	}
	conn, err := d.DialContext(ctx, goodHTTPPolicy, "tcp", targetLn.Addr().String())
	if err != nil {
		t.Fatalf("HTTP CONNECT dial failed: %v", err)
	}
	_, _ = conn.Write([]byte("ping"))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo through HTTP CONNECT failed: %q %v", buf, err)
	}
	_ = conn.Close()

	// 3. Working SOCKS5 proxy with username/password auth and remote hostname resolution.
	socksAddr, lastRequestedHost := startTestSOCKS5Proxy(t, "bob", "socks-pass", targetLn.Addr().String())
	sScheme, sHost, sPort, err := ParseProxyURL("socks5://" + socksAddr)
	if err != nil {
		t.Fatal(err)
	}
	socksPolicy := Policy{
		Mode: ModeGlobal,
		Proxy: &ProxyConfig{
			Scheme:   sScheme,
			Host:     sHost,
			Port:     sPort,
			Username: "bob",
			Password: "socks-pass",
		},
	}
	sConn, err := d.DialContext(ctx, socksPolicy, "tcp", "imap.gmail.com:993")
	if err != nil {
		t.Fatalf("SOCKS5 dial failed: %v", err)
	}
	_, _ = sConn.Write([]byte("ok"))
	buf2 := make([]byte, 2)
	if _, err := io.ReadFull(sConn, buf2); err != nil || string(buf2) != "ok" {
		t.Fatalf("echo through SOCKS5 failed: %q %v", buf2, err)
	}
	_ = sConn.Close()
	if got := lastRequestedHost.Load().(string); got != "imap.gmail.com" {
		t.Fatalf("expected SOCKS5 remote DNS hostname imap.gmail.com, got %q", got)
	}
}

func TestSystemProxyPACRefusesDirectFallback(t *testing.T) {
	d := &Dialer{
		SystemProxyResolver: func(targetURL string) (macos.SystemProxyRoute, error) {
			return macos.SystemProxyRoute{Kind: macos.SystemProxyPAC}, macos.ErrSystemProxyPAC
		},
	}

	_, err := d.ResolveRoute(Policy{Mode: ModeSystem}, "imap.qq.com:993")
	if !IsSystemProxyPAC(err) {
		t.Fatalf("expected ErrSystemProxyPAC, got %v", err)
	}
}

func TestIsNonPublicIPAndHost(t *testing.T) {
	for _, h := range []string{"localhost", "foo.local", "127.0.0.1", "10.0.0.1", "192.168.1.5", "169.254.169.254", "100.64.0.1", "::1"} {
		if !IsExplicitNonPublicHost(h) {
			t.Errorf("expected %q to be classified non-public", h)
		}
	}
	for _, h := range []string{"imap.qq.com", "8.8.8.8", "1.1.1.1"} {
		if IsExplicitNonPublicHost(h) {
			t.Errorf("expected %q to be classified public", h)
		}
	}
}

func startTestHTTPConnectProxy(t *testing.T, wantUser, wantPass string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	wantHeader := "Basic " + base64.StdEncoding.EncodeToString([]byte(wantUser+":"+wantPass))
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(client net.Conn) {
				defer client.Close()
				req, err := http.ReadRequest(bufio.NewReader(client))
				if err != nil || req.Method != http.MethodConnect {
					return
				}
				if req.Header.Get("Proxy-Authorization") != wantHeader {
					_, _ = io.WriteString(client, "HTTP/1.1 407 Proxy Authentication Required\r\nContent-Length: 0\r\n\r\n")
					return
				}
				up, err := net.DialTimeout("tcp", req.Host, 2*time.Second)
				if err != nil {
					_, _ = io.WriteString(client, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
					return
				}
				defer up.Close()
				_, _ = io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n")
				go io.Copy(up, client)
				_, _ = io.Copy(client, up)
			}(c)
		}
	}()
	return ln.Addr().String()
}

func startTestSOCKS5Proxy(t *testing.T, wantUser, wantPass, forwardTo string) (string, *atomic.Value) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var lastHost atomic.Value

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(client net.Conn) {
				defer client.Close()
				var hdr [2]byte
				if _, err := io.ReadFull(client, hdr[:]); err != nil {
					return
				}
				methods := make([]byte, hdr[1])
				if _, err := io.ReadFull(client, methods); err != nil {
					return
				}
				_, _ = client.Write([]byte{0x05, 0x02})

				var authHdr [2]byte
				if _, err := io.ReadFull(client, authHdr[:]); err != nil {
					return
				}
				uBuf := make([]byte, authHdr[1])
				_, _ = io.ReadFull(client, uBuf)
				var pLen [1]byte
				_, _ = io.ReadFull(client, pLen[:])
				pBuf := make([]byte, pLen[0])
				_, _ = io.ReadFull(client, pBuf)
				if string(uBuf) != wantUser || string(pBuf) != wantPass {
					_, _ = client.Write([]byte{0x01, 0x01})
					return
				}
				_, _ = client.Write([]byte{0x01, 0x00})

				var reqHdr [4]byte
				if _, err := io.ReadFull(client, reqHdr[:]); err != nil {
					return
				}
				switch reqHdr[3] {
				case 0x03:
					var l [1]byte
					_, _ = io.ReadFull(client, l[:])
					h := make([]byte, l[0])
					_, _ = io.ReadFull(client, h)
					lastHost.Store(string(h))
				case 0x01:
					var ip [4]byte
					_, _ = io.ReadFull(client, ip[:])
					lastHost.Store(net.IP(ip[:]).String())
				}
				var portBuf [2]byte
				_, _ = io.ReadFull(client, portBuf[:])
				_ = binary.BigEndian.Uint16(portBuf[:])

				up, err := net.DialTimeout("tcp", forwardTo, 2*time.Second)
				if err != nil {
					_, _ = client.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
					return
				}
				defer up.Close()
				_, _ = client.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
				go io.Copy(up, client)
				_, _ = io.Copy(client, up)
			}(c)
		}
	}()
	return ln.Addr().String(), &lastHost
}

func TestIsExplicitNonPublicHostAndHTTPConnectHeaderInjection(t *testing.T) {
	for _, blocked := range []string{
		"127.1",
		"0x7f000001",
		"2130706433",
		"0177.0.0.1",
		"fe80::1%en0",
		"64:ff9b::127.0.0.1",
		"64:ff9b::169.254.169.254",
		"192.0.0.1",
		"192.0.2.1",
		"198.51.100.1",
		"203.0.113.1",
		"255.255.255.255",
		"2001:db8::1",
		"::ffff:127.0.0.1",
	} {
		if !IsExplicitNonPublicHost(blocked) {
			t.Errorf("expected non-public/ambiguous host %q to be blocked", blocked)
		}
	}
	for _, allowed := range []string{"8.8.8.8", "example.com", "2606:4700:4700::1111"} {
		if IsExplicitNonPublicHost(allowed) {
			t.Errorf("expected public host %q to be allowed", allowed)
		}
	}

	// HTTP CONNECT 拒绝含 CRLF 的目标地址，避免请求头注入。
	_, err := dialHTTPConnect(context.Background(), &net.Dialer{}, &ProxyConfig{
		Scheme: ProxySchemeHTTP, Host: "127.0.0.1", Port: 8080,
	}, "evil.com\r\nX-Injected: 1:443")
	if err == nil {
		t.Fatalf("expected CRLF targetAddr to be rejected")
	}
	// HTTP CONNECT 拒绝含冒号的用户名（必须在拨号前报 StageConfig）。
	_, err = dialHTTPConnect(context.Background(), &net.Dialer{}, &ProxyConfig{
		Scheme: ProxySchemeHTTP, Host: "127.0.0.1", Port: 8080, Username: "a:b", Password: "p",
	}, "example.com:443")
	var se *StageError
	if !errors.As(err, &se) || se.Stage != StageConfig || !strings.Contains(err.Error(), "冒号") {
		t.Fatalf("expected StageConfig error for proxy username containing ':', got %v", err)
	}
}

func TestIsNonPublicIP(t *testing.T) {
	if !IsNonPublicIP(nil) {
		t.Fatal("nil IP must be non-public")
	}
	if !IsNonPublicIP(net.IP{1, 2, 3}) {
		t.Fatal("malformed IP slice must be non-public")
	}
	for _, raw := range []string{
		"0.0.0.0",
		"10.1.2.3",
		"100.64.0.1",
		"127.0.0.1",
		"169.254.169.254",
		"172.16.0.1",
		"192.0.0.1",
		"192.0.2.1",
		"192.168.1.1",
		"198.18.0.1",
		"198.51.100.1",
		"203.0.113.1",
		"224.0.0.1",
		"240.0.0.1",
		"255.255.255.255",
		"::",
		"::1",
		"::ffff:127.0.0.1",
		"::ffff:10.0.0.5",
		"64:ff9b::127.0.0.1",
		"64:ff9b:1::1",
		"100::1",
		"2001::1",
		"2001:db8::1",
		"2002:7f00:1::1",
		"fc00::1",
		"fd12:3456::1",
		"fe80::1",
		"ff02::1",
	} {
		ip := net.ParseIP(raw)
		if ip == nil {
			t.Fatalf("net.ParseIP(%q) returned nil", raw)
		}
		if !IsNonPublicIP(ip) {
			t.Errorf("expected IsNonPublicIP(%q) == true", raw)
		}
	}
	for _, raw := range []string{"1.1.1.1", "8.8.8.8", "93.184.216.34", "::ffff:8.8.8.8", "2606:4700:4700::1111"} {
		ip := net.ParseIP(raw)
		if ip == nil {
			t.Fatalf("net.ParseIP(%q) returned nil", raw)
		}
		if IsNonPublicIP(ip) {
			t.Errorf("expected IsNonPublicIP(%q) == false", raw)
		}
	}
}

func TestResolveRouteWithSchemeAndErrors(t *testing.T) {
	var seenURL string
	var nextRoute macos.SystemProxyRoute
	var nextErr error
	d := &Dialer{
		SystemProxyResolver: func(targetURL string) (macos.SystemProxyRoute, error) {
			seenURL = targetURL
			return nextRoute, nextErr
		},
	}

	// Direct 模式
	dec, err := d.ResolveRouteWithScheme(Policy{Mode: ModeDirect}, "http", "example.com:80")
	if err != nil || dec.ViaProxy || dec.ViaSystem {
		t.Fatalf("unexpected direct decision: %+v err=%v", dec, err)
	}

	// Global / Custom 缺少代理配置时必须报 StageConfig，绝不回退直连
	for _, mode := range []NetworkMode{ModeGlobal, ModeCustom} {
		_, err := d.ResolveRoute(Policy{Mode: mode}, "imap.example.com:993")
		var se *StageError
		if !errors.As(err, &se) || se.Stage != StageConfig {
			t.Fatalf("expected StageConfig error for nil proxy in mode %s, got %v", mode, err)
		}
	}

	// 仅提供 RawURL 时自动解析并补全 Scheme/Host/Port
	dec, err = d.ResolveRoute(Policy{
		Mode:  ModeCustom,
		Proxy: &ProxyConfig{RawURL: "socks5://127.0.0.1:1080"},
	}, "imap.example.com:993")
	if err != nil || !dec.ViaProxy || dec.Proxy == nil || dec.Proxy.Scheme != ProxySchemeSOCKS5 || dec.Proxy.Port != 1080 {
		t.Fatalf("unexpected RawURL resolve: %+v err=%v", dec, err)
	}
	if _, err := d.ResolveRoute(Policy{
		Mode:  ModeCustom,
		Proxy: &ProxyConfig{RawURL: "ftp://127.0.0.1:21"},
	}, "imap.example.com:993"); err == nil {
		t.Fatal("expected invalid RawURL error")
	}

	// ModeSystem 保留 http/https scheme，其余回退 https，并正确映射各返回类型
	nextRoute = macos.SystemProxyRoute{Kind: macos.SystemProxyHTTP, Host: "127.0.0.1", Port: 7890}
	dec, err = d.ResolveRouteWithScheme(Policy{Mode: ModeSystem}, "http", "cdn.example.com:80")
	if err != nil || seenURL != "http://cdn.example.com:80" || !dec.ViaProxy || !dec.ViaSystem || dec.Proxy.Scheme != ProxySchemeHTTP {
		t.Fatalf("unexpected system HTTP decision: url=%q dec=%+v err=%v", seenURL, dec, err)
	}

	nextRoute = macos.SystemProxyRoute{Kind: macos.SystemProxySOCKS, Host: "127.0.0.1", Port: 1080}
	dec, err = d.ResolveRouteWithScheme(Policy{Mode: ModeSystem}, "imaps", "imap.example.com:993")
	if err != nil || seenURL != "https://imap.example.com:993" || !dec.ViaProxy || dec.Proxy.Scheme != ProxySchemeSOCKS5 {
		t.Fatalf("unexpected system SOCKS decision: url=%q dec=%+v err=%v", seenURL, dec, err)
	}

	nextRoute = macos.SystemProxyRoute{Kind: macos.SystemProxyDirect}
	dec, err = d.ResolveRouteWithScheme(Policy{Mode: ModeSystem}, "https", "example.com:443")
	if err != nil || dec.ViaProxy || !dec.ViaSystem {
		t.Fatalf("unexpected system direct decision: %+v err=%v", dec, err)
	}

	nextRoute = macos.SystemProxyRoute{Kind: macos.SystemProxyUnknown}
	if _, err := d.ResolveRouteWithScheme(Policy{Mode: ModeSystem}, "https", "example.com:443"); !errors.Is(err, macos.ErrSystemProxyIndeterminate) {
		t.Fatalf("expected ErrSystemProxyIndeterminate, got %v", err)
	}

	// 非法地址与未知模式
	if _, err := d.ResolveRoute(Policy{Mode: ModeSystem}, "no-port-addr"); err == nil {
		t.Fatal("expected invalid addr error in ModeSystem")
	}
	if _, err := d.ResolveRoute(Policy{Mode: NetworkMode("weird")}, "example.com:443"); err == nil {
		t.Fatal("expected error for unknown network mode")
	}

	// StageError 格式化边界
	if got := (&StageError{Stage: StageProxy, Err: errors.New("boom")}).Error(); !strings.Contains(got, "boom") {
		t.Fatalf("unexpected StageError.Error with Err: %q", got)
	}
	if got := (&StageError{Stage: StageConfig}).Error(); !strings.Contains(got, "失败") {
		t.Fatalf("unexpected empty StageError.Error: %q", got)
	}
}

func TestSOCKS5AuthRejectionsAndContextCancel(t *testing.T) {
	// 1. 挂起型代理：验证 ctx 取消会立即关闭握手并返回 ctx.Err()
	hangLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot bind local listener: %v", err)
	}
	defer hangLn.Close()
	go func() {
		for {
			c, err := hangLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(io.Discard, conn)
			}(c)
		}
	}()
	hangHost, hangPortStr, _ := net.SplitHostPort(hangLn.Addr().String())
	_, _, hangPort, _ := ParseProxyURL("http://" + hangLn.Addr().String())
	_ = hangPortStr

	for _, scheme := range []ProxyScheme{ProxySchemeHTTP, ProxySchemeSOCKS5} {
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		d := NewDialer()
		_, err := d.DialContext(ctx, Policy{
			Mode:  ModeCustom,
			Proxy: &ProxyConfig{Scheme: scheme, Host: hangHost, Port: hangPort},
		}, "tcp", "example.com:443")
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("scheme=%s expected DeadlineExceeded on hung proxy, got %v", scheme, err)
		}

		// 显式取消 ctx 必须返回 context.Canceled
		cctx, ccancel := context.WithCancel(context.Background())
		time.AfterFunc(40*time.Millisecond, ccancel)
		_, err = d.DialContext(cctx, Policy{
			Mode:  ModeCustom,
			Proxy: &ProxyConfig{Scheme: scheme, Host: hangHost, Port: hangPort},
		}, "tcp", "example.com:443")
		ccancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("scheme=%s expected Canceled on canceled ctx, got %v", scheme, err)
		}
	}

	// 直接单测 handshakeContextErr 各边界分支
	if err := handshakeContextErr(context.Background(), os.ErrDeadlineExceeded); err != nil {
		t.Fatalf("no-deadline ctx should not classify socket timeout as ctx error: %v", err)
	}
	futureCtx, futureCancel := context.WithTimeout(context.Background(), time.Minute)
	defer futureCancel()
	if err := handshakeContextErr(futureCtx, os.ErrDeadlineExceeded); err != nil {
		t.Fatalf("future-deadline ctx should not classify early socket timeout as DeadlineExceeded: %v", err)
	}
	pastCtx, pastCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Millisecond))
	if err := handshakeContextErr(pastCtx, os.ErrDeadlineExceeded); !errors.Is(err, context.DeadlineExceeded) {
		pastCancel()
		t.Fatalf("expired-deadline ctx should classify as DeadlineExceeded, got %v", err)
	}
	pastCancel()

	// 2. SOCKS5 协议拒绝：要求认证但客户端未配置 / RFC 1929 响应版本非 0x01
	badVerLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer badVerLn.Close()
	go func() {
		for {
			c, err := badVerLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				var hdr [2]byte
				if _, err := io.ReadFull(conn, hdr[:]); err != nil {
					return
				}
				methods := make([]byte, hdr[1])
				if _, err := io.ReadFull(conn, methods); err != nil {
					return
				}
				_, _ = conn.Write([]byte{0x05, 0x02})
				var authHdr [2]byte
				if _, err := io.ReadFull(conn, authHdr[:]); err != nil {
					return
				}
				u := make([]byte, authHdr[1])
				_, _ = io.ReadFull(conn, u)
				var pLen [1]byte
				_, _ = io.ReadFull(conn, pLen[:])
				p := make([]byte, pLen[0])
				_, _ = io.ReadFull(conn, p)
				// 返回错误子协商版本 0x02（RFC 1929 必须为 0x01）
				_, _ = conn.Write([]byte{0x02, 0x00})
			}(c)
		}
	}()
	_, badHost, badPort, _ := ParseProxyURL("socks5://" + badVerLn.Addr().String())
	d := NewDialer()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// 未提供凭据但服务端要求 0x02
	_, err = d.DialContext(ctx, Policy{
		Mode:  ModeCustom,
		Proxy: &ProxyConfig{Scheme: ProxySchemeSOCKS5, Host: badHost, Port: badPort},
	}, "tcp", "example.com:443")
	var se *StageError
	if !errors.As(err, &se) || se.Stage != StageProxy || !strings.Contains(err.Error(), "要求认证") {
		t.Fatalf("expected StageProxy auth-required error, got %v", err)
	}

	// 提供凭据但服务端返回非 0x01 RFC 1929 版本
	_, err = d.DialContext(ctx, Policy{
		Mode:  ModeCustom,
		Proxy: &ProxyConfig{Scheme: ProxySchemeSOCKS5, Host: badHost, Port: badPort, Username: "u", Password: "p"},
	}, "tcp", "example.com:443")
	if !errors.As(err, &se) || se.Stage != StageProxy || !strings.Contains(err.Error(), "认证失败") {
		t.Fatalf("expected StageProxy auth failure on invalid RFC 1929 version byte, got %v", err)
	}
}

func TestDialTLSContextAndHTTPClientViaProxy(t *testing.T) {
	cert, pool := mustMakeSelfSignedTLS(t, "mail.test.local")
	tlsLn, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Skipf("cannot bind local TLS listener: %v", err)
	}
	defer tlsLn.Close()
	go func() {
		for {
			c, err := tlsLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = conn.Write([]byte("hello-tls"))
			}(c)
		}
	}()

	// 把代理密码故意设为会出现在 x509 证书错误文本中的字符串，真实验证 ScrubSecrets 脱敏逻辑
	proxyAddr := startTestHTTPConnectProxy(t, "u", "wrong.test.local")
	_, pHost, pPort, _ := ParseProxyURL("http://" + proxyAddr)
	policy := Policy{
		Mode: ModeCustom,
		Proxy: &ProxyConfig{
			Scheme:   ProxySchemeHTTP,
			Host:     pHost,
			Port:     pPort,
			Username: "u",
			Password: "wrong.test.local",
		},
	}

	d := NewDialer()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// 校验证书且通过显式代理连通
	conn, err := d.DialTLSContext(ctx, policy, tlsLn.Addr().String(), &tls.Config{
		ServerName: "mail.test.local",
		RootCAs:    pool,
	})
	if err != nil {
		t.Fatalf("DialTLSContext via proxy failed: %v", err)
	}
	got, _ := io.ReadAll(conn)
	_ = conn.Close()
	if string(got) != "hello-tls" {
		t.Fatalf("unexpected TLS payload: %q", got)
	}

	// 证书名称不匹配应归类 StageTLS 且真正脱敏代理密码（原错含 wrong.test.local，脱敏后应替换为 ***）
	_, err = d.DialTLSContext(ctx, policy, tlsLn.Addr().String(), &tls.Config{
		ServerName: "wrong.test.local",
		RootCAs:    pool,
	})
	var se *StageError
	if !errors.As(err, &se) || se.Stage != StageTLS {
		t.Fatalf("expected StageTLS error on cert mismatch, got %v", err)
	}
	if strings.Contains(err.Error(), "wrong.test.local") || !strings.Contains(err.Error(), "***") {
		t.Fatalf("TLS error did not scrub proxy password properly: %v", err)
	}

	// NewHTTPClient 走不可达代理绝不回退直连（指向真实可达的本地 httptest 服务并校验 0 命中与 StageProxy）
	var targetHits atomic.Int32
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		_, _ = w.Write([]byte("direct-ok"))
	}))
	defer httpSrv.Close()

	deadClient := d.NewHTTPClient(Policy{
		Mode:  ModeGlobal,
		Proxy: &ProxyConfig{Scheme: ProxySchemeHTTP, Host: "127.0.0.1", Port: 1},
	}, time.Second)
	_, err = deadClient.Get(httpSrv.URL)
	if !errors.As(err, &se) || se.Stage != StageProxy {
		t.Fatalf("expected StageProxy from NewHTTPClient on unreachable proxy, got %v", err)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("NewHTTPClient fell back to direct! targetHits=%d", targetHits.Load())
	}

	// 正向验证 NewHTTPClient 经可用显式代理成功访问目标
	okClient := d.NewHTTPClient(policy, 2*time.Second)
	resp, err := okClient.Get(httpSrv.URL)
	if err != nil {
		t.Fatalf("NewHTTPClient via working proxy failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "direct-ok" || targetHits.Load() != 1 {
		t.Fatalf("unexpected proxied HTTP response: body=%q hits=%d", body, targetHits.Load())
	}
}

func mustMakeSelfSignedTLS(t *testing.T, dnsName string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: dnsName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{dnsName},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
		Leaf:        parsed,
	}, pool
}
