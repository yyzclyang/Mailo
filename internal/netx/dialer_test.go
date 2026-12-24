package netx

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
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
}
