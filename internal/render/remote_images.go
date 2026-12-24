package render

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"mailo/internal/netx"
)

const (
	DefaultMaxRemoteImageBytes      = 10 * 1024 * 1024 // 10 MiB per image
	DefaultMaxRemoteRedirects       = 5
	DefaultRemoteImageTimeout       = 15 * time.Second
	DefaultMaxRemoteImagesPerEmail  = 50
	DefaultMaxRemoteImagesTotalSize = 32 * 1024 * 1024 // 单封邮件批量远图内存上限 32 MiB
	DefaultRemoteImagesBatchTimeout = 45 * time.Second // 单封邮件批量远图总超时
)

// FetchedImage holds a verified raster image downloaded by Go.
type FetchedImage struct {
	ContentType string
	Data        []byte
}

// RemoteImageFetcher fetches user-authorized remote email images strictly enforcing
// design 0005: standard ports, per-hop route/SSRF verification, proxy permission check,
// system-proxy refusal, size/redirect limits, and strict raster-only sniffing (blocking SVG/HTML).
type RemoteImageFetcher struct {
	Dialer       *netx.Dialer
	MaxBytes     int64
	MaxRedirects int
	Timeout      time.Duration
	LookupIP     func(ctx context.Context, host string) ([]net.IPAddr, error)

	// AllowTestLoopbackPorts is ONLY for unit tests exercising local HTTP servers.
	// Must remain false in production.
	AllowTestLoopbackPorts bool
	// AllowPublicTestHosts is ONLY for unit tests to treat specific hostnames as public IPs.
	TestAllowedPublicHosts map[string]bool
}

// NewRemoteImageFetcher returns a hardened production RemoteImageFetcher.
func NewRemoteImageFetcher(dialer *netx.Dialer) *RemoteImageFetcher {
	return &RemoteImageFetcher{
		Dialer:       dialer,
		MaxBytes:     DefaultMaxRemoteImageBytes,
		MaxRedirects: DefaultMaxRemoteRedirects,
		Timeout:      DefaultRemoteImageTimeout,
		LookupIP: func(ctx context.Context, host string) ([]net.IPAddr, error) {
			return net.DefaultResolver.LookupIPAddr(ctx, host)
		},
	}
}

// Fetch downloads and validates a single remote image under policy.
func (f *RemoteImageFetcher) Fetch(ctx context.Context, policy netx.Policy, rawURL string) (*FetchedImage, error) {
	maxBytes := f.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxRemoteImageBytes
	}
	maxRedirects := f.MaxRedirects
	if maxRedirects <= 0 {
		maxRedirects = DefaultMaxRemoteRedirects
	}
	timeout := f.Timeout
	if timeout <= 0 {
		timeout = DefaultRemoteImageTimeout
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	curURL, err := f.validateURL(rawURL)
	if err != nil {
		return nil, err
	}

	for hop := 0; hop <= maxRedirects; hop++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		resp, err := f.doSingleHop(ctx, policy, curURL)
		if err != nil {
			return nil, err
		}

		if isRedirectStatus(resp.StatusCode) {
			loc := resp.Header.Get("Location")
			_ = resp.Body.Close()
			if loc == "" {
				return nil, errors.New("远程图片重定向缺少目标地址")
			}
			if hop == maxRedirects {
				return nil, fmt.Errorf("远程图片重定向次数超过上限（%d 次）", maxRedirects)
			}
			nextParsed, err := curURL.Parse(loc)
			if err != nil {
				return nil, errors.New("远程图片重定向目标无效")
			}
			validated, err := f.validateURL(nextParsed.String())
			if err != nil {
				return nil, fmt.Errorf("重定向目标被拦截：%w", err)
			}
			curURL = validated
			continue
		}

		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("远程图片请求失败（HTTP %d）", resp.StatusCode)
		}
		if resp.ContentLength > maxBytes {
			return nil, fmt.Errorf("远程图片超过大小限制（上限 %d MB）", maxBytes/(1024*1024))
		}

		data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
		if err != nil {
			return nil, fmt.Errorf("读取远程图片失败：%w", err)
		}
		if int64(len(data)) > maxBytes {
			return nil, fmt.Errorf("远程图片超过大小限制（上限 %d MB）", maxBytes/(1024*1024))
		}

		ct, err := verifySafeRasterImage(resp.Header.Get("Content-Type"), data)
		if err != nil {
			return nil, err
		}
		return &FetchedImage{ContentType: ct, Data: data}, nil
	}

	return nil, errors.New("远程图片重定向过多")
}

func (f *RemoteImageFetcher) validateURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, errors.New("图片链接格式无效")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("仅允许 HTTP/HTTPS 远程图片（拒绝 %q）", u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return nil, errors.New("图片链接缺少主机名")
	}
	portStr := u.Port()
	if portStr != "" {
		port, err := strconv.Atoi(portStr)
		if err != nil {
			return nil, errors.New("图片链接端口无效")
		}
		isStandard := (scheme == "http" && port == 80) || (scheme == "https" && port == 443)
		if !isStandard && !f.AllowTestLoopbackPorts {
			return nil, fmt.Errorf("仅允许标准 80/443 端口的远程图片（拒绝端口 %d）", port)
		}
	}
	return u, nil
}

func (f *RemoteImageFetcher) doSingleHop(ctx context.Context, policy netx.Policy, u *url.URL) (*http.Response, error) {
	host := u.Hostname()
	port := u.Port()
	if port == "" {
		if strings.EqualFold(u.Scheme, "https") {
			port = "443"
		} else {
			port = "80"
		}
	}
	addr := net.JoinHostPort(host, port)

	dialer := f.Dialer
	if dialer == nil {
		dialer = netx.NewDialer()
	}

	decision, err := dialer.ResolveRouteWithScheme(policy, u.Scheme, addr)
	if err != nil {
		return nil, err
	}

	// Design 0005: System proxy mode blocks remote images whenever the system selects a proxy.
	if policy.Mode == netx.ModeSystem && decision.ViaProxy {
		return nil, errors.New("当前系统使用代理，默认阻止加载远程图片；请改用已开启图片许可的全局或自定义代理")
	}

	var dialFn func(ctx context.Context, network, _ string) (net.Conn, error)

	if decision.ViaProxy {
		// Global or custom proxy mode.
		if decision.Proxy == nil || !decision.Proxy.AllowRemoteImages {
			return nil, errors.New("当前代理未开启「允许通过此代理加载远程图片」，已阻止请求")
		}
		if netx.IsExplicitNonPublicHost(host) && !f.isTestAllowedHost(host) {
			return nil, fmt.Errorf("禁止通过代理访问本机或内网图片地址（%s）", host)
		}
		dialFn = func(ctx context.Context, network, dialAddr string) (net.Conn, error) {
			return dialer.DialContext(ctx, policy, network, dialAddr)
		}
	} else {
		// Direct mode (or system mode explicitly resolved to direct).
		if netx.IsExplicitNonPublicHost(host) && !f.isTestAllowedHost(host) {
			return nil, fmt.Errorf("禁止访问本机或非公网图片地址（%s）", host)
		}
		verifiedAddr, err := f.resolveAndVerifyPublicIP(ctx, host, port)
		if err != nil {
			return nil, err
		}
		dialFn = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, netx.Policy{Mode: netx.ModeDirect}, network, verifiedAddr)
		}
	}

	tr := &http.Transport{
		Proxy:               nil,
		DialContext:         dialFn,
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: 10 * time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: host,
		},
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "image/png,image/jpeg,image/gif,image/webp")
	return client.Do(req)
}

func (f *RemoteImageFetcher) resolveAndVerifyPublicIP(ctx context.Context, host, port string) (string, error) {
	if f.isTestAllowedHost(host) {
		return net.JoinHostPort(host, port), nil
	}
	if ip := net.ParseIP(host); ip != nil {
		if netx.IsNonPublicIP(ip) {
			return "", fmt.Errorf("禁止访问非公网地址（%s）", ip.String())
		}
		return net.JoinHostPort(ip.String(), port), nil
	}

	lookup := f.LookupIP
	if lookup == nil {
		lookup = func(ctx context.Context, h string) ([]net.IPAddr, error) {
			return net.DefaultResolver.LookupIPAddr(ctx, h)
		}
	}
	ips, err := lookup(ctx, host)
	if err != nil || len(ips) == 0 {
		return "", fmt.Errorf("无法解析图片主机地址（%s）", host)
	}
	for _, ipa := range ips {
		if netx.IsNonPublicIP(ipa.IP) {
			return "", fmt.Errorf("图片域名解析到非公网地址（%s），已阻止", ipa.IP.String())
		}
	}
	return net.JoinHostPort(ips[0].IP.String(), port), nil
}

func (f *RemoteImageFetcher) isTestAllowedHost(host string) bool {
	if f.TestAllowedPublicHosts == nil {
		return false
	}
	return f.TestAllowedPublicHosts[strings.ToLower(host)]
}

func isRedirectStatus(code int) bool {
	return code == http.StatusMovedPermanently ||
		code == http.StatusFound ||
		code == http.StatusSeeOther ||
		code == http.StatusTemporaryRedirect ||
		code == http.StatusPermanentRedirect
}

// VerifySafeRasterImage enforces strict raster-only content checking (PNG/JPEG/GIF/WebP),
// explicitly rejecting SVG (even with scripts) and HTML disguised as an image.
func VerifySafeRasterImage(headerCT string, data []byte) (string, error) {
	return verifySafeRasterImage(headerCT, data)
}

// verifySafeRasterImage enforces strict raster-only content checking (PNG/JPEG/GIF/WebP),
// explicitly rejecting SVG (even with scripts) and HTML disguised as an image.
func verifySafeRasterImage(headerCT string, data []byte) (string, error) {
	if len(data) == 0 {
		return "", errors.New("远程图片内容为空")
	}
	lowerHeader := strings.ToLower(strings.TrimSpace(headerCT))
	if strings.Contains(lowerHeader, "svg") || strings.Contains(lowerHeader, "html") || strings.Contains(lowerHeader, "javascript") {
		return "", fmt.Errorf("拒绝不安全的图片类型（%s）", headerCT)
	}

	// Sniff actual bytes to defeat spoofed Content-Type headers.
	trimmed := bytes.TrimSpace(data[:min(len(data), 512)])
	lowerPrefix := strings.ToLower(string(trimmed))
	if strings.Contains(lowerPrefix, "<svg") || strings.Contains(lowerPrefix, "<html") || strings.Contains(lowerPrefix, "<script") {
		return "", errors.New("检测到 SVG 或 HTML 内容伪装为图片，已阻止")
	}

	detected := strings.ToLower(http.DetectContentType(data))
	switch detected {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return detected, nil
	default:
		return "", fmt.Errorf("仅支持 PNG/JPEG/GIF/WebP 远程图片（检测到 %s）", detected)
	}
}
