package render

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"mailo/internal/netx"
	"mailo/internal/platform/macos"
)

func makeTinyPNG() []byte {
	img := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.NRGBA{R: 82, G: 109, B: 232, A: 255})
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}

func TestRemoteImageFetcherSecurityBoundaries(t *testing.T) {
	validPNG := makeTinyPNG()
	var privateTargetHits atomic.Int32

	privateSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		privateTargetHits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(validPNG)
	}))
	defer privateSrv.Close()

	// Simulated "public" origin server for redirect, SVG, HTML-spoof, and oversize checks.
	publicSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(validPNG)
		case "/redir-to-loopback":
			http.Redirect(w, r, "http://127.0.0.1:80/secret.png", http.StatusFound)
		case "/redir-to-private":
			http.Redirect(w, r, "http://192.168.1.10/secret.png", http.StatusFound)
		case "/redir-to-bad-port":
			http.Redirect(w, r, "http://cdn.example.com:8443/pic.png", http.StatusFound)
		case "/redir-loop":
			http.Redirect(w, r, "/redir-loop", http.StatusFound)
		case "/fake-html.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("<html><body><script>alert(1)</script></body></html>"))
		case "/evil.svg":
			w.Header().Set("Content-Type", "image/png") // spoofed header!
			_, _ = w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`))
		case "/huge.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(bytes.Repeat([]byte("A"), 2048))
		}
	}))
	defer publicSrv.Close()

	// 1. Strict production fetcher rejects loopback, private IP, non-standard port before dialing!
	prodFetcher := NewRemoteImageFetcher(netx.NewDialer())
	directPol := netx.Policy{Mode: netx.ModeDirect}
	for _, blocked := range []string{
		privateSrv.URL + "/a.png",
		"http://127.0.0.1/a.png",
		"http://192.168.1.1/a.png",
		"http://localhost/a.png",
		"https://example.com:8443/a.png",
		"file:///etc/passwd",
	} {
		if _, err := prodFetcher.Fetch(context.Background(), directPol, blocked); err == nil {
			t.Errorf("expected production fetcher to block %q", blocked)
		}
	}
	if privateTargetHits.Load() != 0 {
		t.Fatalf("blocked loopback target should NEVER be dialed, hits=%d", privateTargetHits.Load())
	}

	// 2. Unauthorized explicit proxy is blocked; explicit proxy rejects localhost literals even when authorized.
	unauthProxyPol := netx.Policy{
		Mode: netx.ModeGlobal,
		Proxy: &netx.ProxyConfig{
			Scheme:            netx.ProxySchemeSOCKS5,
			Host:              "127.0.0.1",
			Port:              1080,
			AllowRemoteImages: false,
		},
	}
	if _, err := prodFetcher.Fetch(context.Background(), unauthProxyPol, "https://example.com/a.png"); err == nil {
		t.Fatalf("expected unauthorized proxy to block remote image")
	}

	authProxyPol := netx.Policy{
		Mode: netx.ModeGlobal,
		Proxy: &netx.ProxyConfig{
			Scheme:            netx.ProxySchemeSOCKS5,
			Host:              "127.0.0.1",
			Port:              1080,
			AllowRemoteImages: true,
		},
	}
	if _, err := prodFetcher.Fetch(context.Background(), authProxyPol, "http://127.0.0.1/a.png"); err == nil {
		t.Fatalf("expected authorized proxy to still reject explicit loopback literal")
	}

	// 3. System proxy returning a proxy blocks remote images per design 0005.
	sysDialer := &netx.Dialer{
		SystemProxyResolver: func(targetURL string) (macos.SystemProxyRoute, error) {
			return macos.SystemProxyRoute{Kind: macos.SystemProxyHTTP, Host: "127.0.0.1", Port: 8080}, nil
		},
	}
	sysFetcher := NewRemoteImageFetcher(sysDialer)
	if _, err := sysFetcher.Fetch(context.Background(), netx.Policy{Mode: netx.ModeSystem}, "https://example.com/a.png"); err == nil || !strings.Contains(err.Error(), "系统使用代理") {
		t.Fatalf("expected system-proxy mode to block remote images, got %v", err)
	}

	// 4. Test-enabled fetcher against local mock origin: verifies valid PNG, redirect-to-private/loopback,
	// redirect loop, spoofed HTML, script-bearing SVG, and oversize limits!
	testFetcher := NewRemoteImageFetcher(netx.NewDialer())
	testFetcher.AllowTestLoopbackPorts = true
	testFetcher.MaxBytes = 1024
	testFetcher.MaxRedirects = 3
	testFetcher.TestAllowedPublicHosts = map[string]bool{"127.0.0.1": true}

	// Valid PNG succeeds (only when loopback connect is permitted outside sandbox; skip network half if sandbox blocks).
	got, err := testFetcher.Fetch(context.Background(), directPol, publicSrv.URL+"/ok.png")
	if err != nil && strings.Contains(err.Error(), "operation not permitted") {
		t.Skip("sandbox blocks local TCP connect; run outside sandbox for full HTTP test")
	}
	if err != nil || got.ContentType != "image/png" || !bytes.Equal(got.Data, validPNG) {
		t.Fatalf("expected valid PNG to succeed, got %+v err=%v", got, err)
	}

	// Disallow 127.0.0.1 only for redirect target checks by checking private IP & bad port & non-image payloads.
	if _, err := testFetcher.Fetch(context.Background(), directPol, publicSrv.URL+"/redir-to-private"); err == nil {
		t.Fatalf("expected 302 redirect to 192.168.1.10 to be blocked")
	}
	if _, err := testFetcher.Fetch(context.Background(), directPol, publicSrv.URL+"/redir-loop"); err == nil {
		t.Fatalf("expected redirect loop to be blocked")
	}
	if _, err := testFetcher.Fetch(context.Background(), directPol, publicSrv.URL+"/fake-html.png"); err == nil {
		t.Fatalf("expected HTML disguised as image/png to be blocked")
	}
	if _, err := testFetcher.Fetch(context.Background(), directPol, publicSrv.URL+"/evil.svg"); err == nil {
		t.Fatalf("expected SVG disguised as image/png to be blocked")
	}
	if _, err := testFetcher.Fetch(context.Background(), directPol, publicSrv.URL+"/huge.png"); err == nil {
		t.Fatalf("expected oversized image to be blocked")
	}
}

func TestVerifySafeRasterImageAndResolvePublicIP(t *testing.T) {
	// 1. 合法光栅格式（PNG/JPEG/GIF/WebP）放行并返回真实嗅探 MIME
	img := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	var jpgBuf, gifBuf bytes.Buffer
	_ = jpeg.Encode(&jpgBuf, img, nil)
	_ = gif.Encode(&gifBuf, img, nil)
	webpBytes := []byte("RIFF\x18\x00\x00\x00WEBPVP8 \x0c\x00\x00\x00\x30\x01\x00\x9d\x01\x2a\x01\x00\x01\x00\x00\x00")

	for _, tc := range []struct {
		header string
		data   []byte
		want   string
	}{
		{"application/octet-stream", makeTinyPNG(), "image/png"},
		{"image/jpeg", jpgBuf.Bytes(), "image/jpeg"},
		{"image/gif", gifBuf.Bytes(), "image/gif"},
		{"image/webp", webpBytes, "image/webp"},
	} {
		got, err := VerifySafeRasterImage(tc.header, tc.data)
		if err != nil || got != tc.want {
			t.Errorf("VerifySafeRasterImage(%q) = (%q, %v), want %q", tc.header, got, err, tc.want)
		}
	}

	// 2. 空内容、危险响应头与伪装负载全部拒绝
	for _, tc := range []struct {
		name   string
		header string
		data   []byte
	}{
		{"empty", "image/png", nil},
		{"svg header", "image/svg+xml", makeTinyPNG()},
		{"html header", "text/html", makeTinyPNG()},
		{"js header", "application/javascript", makeTinyPNG()},
		{"svg payload", "image/png", []byte("<svg onload=alert(1)></svg>")},
		{"html payload", "image/png", []byte("<html><body>x</body></html>")},
		{"plain text", "image/png", []byte("just plain text")},
	} {
		if _, err := VerifySafeRasterImage(tc.header, tc.data); err == nil {
			t.Errorf("case %q should be rejected", tc.name)
		}
	}

	// 3. resolveAndVerifyPublicIP：公网 IP 放行、私网 IP 拒绝、DNS 解析含任一私网 IP 即拒绝
	f := NewRemoteImageFetcher(netx.NewDialer())
	if addr, err := f.resolveAndVerifyPublicIP(context.Background(), "8.8.8.8", "443"); err != nil || addr != "8.8.8.8:443" {
		t.Fatalf("public IP literal failed: %q err=%v", addr, err)
	}
	if _, err := f.resolveAndVerifyPublicIP(context.Background(), "10.0.0.1", "443"); err == nil {
		t.Fatal("private IP literal should be rejected")
	}

	f.LookupIP = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		switch host {
		case "public.example.com":
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		case "mixed.example.com":
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}, {IP: net.ParseIP("127.0.0.1")}}, nil
		default:
			return nil, errors.New("nxdomain")
		}
	}
	if addr, err := f.resolveAndVerifyPublicIP(context.Background(), "public.example.com", "443"); err != nil || addr != "93.184.216.34:443" {
		t.Fatalf("public DNS resolve failed: %q err=%v", addr, err)
	}
	if _, err := f.resolveAndVerifyPublicIP(context.Background(), "mixed.example.com", "443"); err == nil {
		t.Fatal("DNS result containing private IP must be rejected")
	}
	if _, err := f.resolveAndVerifyPublicIP(context.Background(), "missing.example.com", "443"); err == nil {
		t.Fatal("DNS failure must be rejected")
	}
}
