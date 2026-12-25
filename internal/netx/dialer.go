package netx

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"mailo/internal/platform/macos"
)

const defaultDialTimeout = 15 * time.Second

// SystemProxyResolver resolves macOS system proxy settings for a target URL.
type SystemProxyResolver func(targetURL string) (macos.SystemProxyRoute, error)

// Dialer establishes TCP and TLS connections strictly following an account's Policy.
// Explicit proxies NEVER fall back to direct connections on error.
type Dialer struct {
	BaseDialer          *net.Dialer
	SystemProxyResolver SystemProxyResolver
}

// NewDialer returns a Dialer backed by macOS CFNetwork system proxy resolution.
func NewDialer() *Dialer {
	return &Dialer{
		BaseDialer: &net.Dialer{
			Timeout:   defaultDialTimeout,
			KeepAlive: 30 * time.Second,
		},
		SystemProxyResolver: macos.ResolveSystemProxy,
	}
}

// RouteDecision describes the resolved route chosen for a given Policy and target address.
type RouteDecision struct {
	ViaProxy  bool
	ViaSystem bool
	Proxy     *ProxyConfig
}

// ResolveRoute determines how addr (host:port) will be reached under policy without dialing.
func (d *Dialer) ResolveRoute(policy Policy, addr string) (RouteDecision, error) {
	return d.ResolveRouteWithScheme(policy, "https", addr)
}

// ResolveRouteWithScheme determines how addr (host:port) will be reached under policy
// while preserving the caller's URL scheme (http/https) for macOS system proxy lookup.
func (d *Dialer) ResolveRouteWithScheme(policy Policy, scheme, addr string) (RouteDecision, error) {
	switch policy.Mode {
	case ModeDirect:
		return RouteDecision{ViaProxy: false}, nil

	case ModeGlobal, ModeCustom:
		if policy.Proxy == nil {
			if policy.Mode == ModeGlobal {
				return RouteDecision{}, &StageError{Stage: StageConfig, Message: "尚未配置全局代理，请先配置或改选其他网络模式"}
			}
			return RouteDecision{}, &StageError{Stage: StageConfig, Message: "尚未配置自定义代理"}
		}
		p := *policy.Proxy
		if p.Scheme == "" || p.Host == "" || p.Port == 0 {
			scheme, host, port, err := ParseProxyURL(p.RawURL)
			if err != nil {
				return RouteDecision{}, &StageError{Stage: StageConfig, Message: err.Error(), Err: err}
			}
			p.Scheme, p.Host, p.Port = scheme, host, port
		}
		return RouteDecision{ViaProxy: true, Proxy: &p}, nil

	case ModeSystem:
		resolver := d.SystemProxyResolver
		if resolver == nil {
			resolver = macos.ResolveSystemProxy
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return RouteDecision{}, &StageError{Stage: StageProxy, Message: "目标地址格式无效", Err: err}
		}
		urlScheme := strings.ToLower(strings.TrimSpace(scheme))
		if urlScheme != "http" && urlScheme != "https" {
			urlScheme = "https"
		}
		targetURL := urlScheme + "://" + net.JoinHostPort(host, port)
		route, err := resolver(targetURL)
		if err != nil {
			return RouteDecision{}, &StageError{Stage: StageProxy, Message: err.Error(), Err: err}
		}
		switch route.Kind {
		case macos.SystemProxyDirect:
			return RouteDecision{ViaProxy: false, ViaSystem: true}, nil
		case macos.SystemProxySOCKS:
			return RouteDecision{
				ViaProxy:  true,
				ViaSystem: true,
				Proxy: &ProxyConfig{
					Scheme: ProxySchemeSOCKS5,
					Host:   route.Host,
					Port:   route.Port,
				},
			}, nil
		case macos.SystemProxyHTTP, macos.SystemProxyHTTPS:
			return RouteDecision{
				ViaProxy:  true,
				ViaSystem: true,
				Proxy: &ProxyConfig{
					Scheme: ProxySchemeHTTP,
					Host:   route.Host,
					Port:   route.Port,
				},
			}, nil
		default:
			return RouteDecision{}, &StageError{Stage: StageProxy, Message: macos.ErrSystemProxyIndeterminate.Error(), Err: macos.ErrSystemProxyIndeterminate}
		}

	default:
		return RouteDecision{}, &StageError{Stage: StageConfig, Message: fmt.Sprintf("未知网络模式 %q", policy.Mode)}
	}
}

// DialContext opens a raw TCP connection (or tunneled proxy stream) to addr under policy.
func (d *Dialer) DialContext(ctx context.Context, policy Policy, network, addr string) (net.Conn, error) {
	decision, err := d.ResolveRoute(policy, addr)
	if err != nil {
		return nil, err
	}
	base := d.baseDialer()
	if !decision.ViaProxy {
		conn, err := base.DialContext(ctx, network, addr)
		if err != nil {
			return nil, &StageError{Stage: StageProxy, Message: fmt.Sprintf("连接目标服务器失败: %v", err), Err: err}
		}
		return conn, nil
	}

	p := decision.Proxy
	switch p.Scheme {
	case ProxySchemeSOCKS5:
		return dialSOCKS5(ctx, base, p, addr)
	case ProxySchemeHTTP:
		return dialHTTPConnect(ctx, base, p, addr)
	default:
		return nil, &StageError{Stage: StageProxy, Message: fmt.Sprintf("不支持的代理协议 %q", p.Scheme)}
	}
}

// DialTLSContext establishes a TCP/proxy tunnel and performs a verified TLS handshake
// (checking certificate chain and ServerName / SNI).
func (d *Dialer) DialTLSContext(ctx context.Context, policy Policy, addr string, tlsCfg *tls.Config) (*tls.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, &StageError{Stage: StageConfig, Message: "服务器地址格式无效", Err: err}
	}

	rawConn, err := d.DialContext(ctx, policy, "tcp", addr)
	if err != nil {
		return nil, err
	}

	cfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: host,
	}
	if tlsCfg != nil {
		cfg = tlsCfg.Clone()
		if cfg.ServerName == "" {
			cfg.ServerName = host
		}
		if cfg.MinVersion == 0 {
			cfg.MinVersion = tls.VersionTLS12
		}
	}

	tlsConn := tls.Client(rawConn, cfg)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = rawConn.Close()
		msg := ScrubSecrets(err.Error())
		if policy.Proxy != nil {
			msg = ScrubSecrets(msg, policy.Proxy.Password)
		}
		return nil, &StageError{Stage: StageTLS, Message: fmt.Sprintf("TLS 加密握手或证书校验失败: %s", msg), Err: err}
	}
	return tlsConn, nil
}

// NewHTTPClient builds an *http.Client that strictly honors the account's Policy
// without using environment or system proxies behind Mailo's back.
func (d *Dialer) NewHTTPClient(policy Policy, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	tr := &http.Transport{
		Proxy: nil, // Never let net/http bypass Mailo's per-account network policy.
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return d.DialContext(ctx, policy, network, addr)
		},
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          8,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}
}

func (d *Dialer) baseDialer() *net.Dialer {
	if d != nil && d.BaseDialer != nil {
		return d.BaseDialer
	}
	return &net.Dialer{Timeout: defaultDialTimeout, KeepAlive: 30 * time.Second}
}

// dialHTTPConnect establishes an HTTP CONNECT tunnel through proxy p to targetAddr.
func dialHTTPConnect(ctx context.Context, base *net.Dialer, p *ProxyConfig, targetAddr string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(targetAddr)
	if err != nil || host == "" {
		return nil, &StageError{Stage: StageProxy, Message: "目标地址格式无效", Err: err}
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return nil, &StageError{Stage: StageProxy, Message: "目标端口无效"}
	}
	// 严禁目标主机包含空白或控制字符，防止 HTTP CONNECT 请求头注入。
	for i := 0; i < len(host); i++ {
		if host[i] <= 0x20 || host[i] == 0x7f {
			return nil, &StageError{Stage: StageProxy, Message: "目标主机名包含非法字符"}
		}
	}
	if strings.ContainsRune(p.Username, ':') {
		return nil, &StageError{Stage: StageConfig, Message: "代理用户名不能包含冒号"}
	}
	canonicalTarget := net.JoinHostPort(host, strconv.Itoa(port))

	conn, err := base.DialContext(ctx, "tcp", p.Address())
	if err != nil {
		return nil, &StageError{
			Stage:   StageProxy,
			Message: ScrubSecrets(fmt.Sprintf("无法连接代理 %s: %v", p.SanitizedURL(), err), p.Password),
			Err:     err,
		}
	}

	stopCancel := context.AfterFunc(ctx, func() { _ = conn.Close() })

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(defaultDialTimeout))
	}

	var req strings.Builder
	req.WriteString("CONNECT ")
	req.WriteString(canonicalTarget)
	req.WriteString(" HTTP/1.1\r\nHost: ")
	req.WriteString(canonicalTarget)
	req.WriteString("\r\n")
	if p.Username != "" || p.Password != "" {
		cred := base64.StdEncoding.EncodeToString([]byte(p.Username + ":" + p.Password))
		req.WriteString("Proxy-Authorization: Basic ")
		req.WriteString(cred)
		req.WriteString("\r\n")
	}
	req.WriteString("\r\n")

	if _, err := io.WriteString(conn, req.String()); err != nil {
		stopCancel()
		_ = conn.Close()
		if ctxErr := handshakeContextErr(ctx, err); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, &StageError{Stage: StageProxy, Message: "代理握手发送失败", Err: err}
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		stopCancel()
		_ = conn.Close()
		if ctxErr := handshakeContextErr(ctx, err); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, &StageError{Stage: StageProxy, Message: "代理握手响应无效", Err: err}
	}
	_ = resp.Body.Close()

	if resp.StatusCode == http.StatusProxyAuthRequired {
		stopCancel()
		_ = conn.Close()
		return nil, &StageError{Stage: StageProxy, Message: "代理认证失败（407），请检查代理账户和密码"}
	}
	if resp.StatusCode != http.StatusOK {
		stopCancel()
		_ = conn.Close()
		return nil, &StageError{Stage: StageProxy, Message: fmt.Sprintf("代理拒绝建立连接（HTTP %d）", resp.StatusCode)}
	}

	// 若取消回调已在返回瞬间触发，则立即关闭并返回上下文错误，避免调用方拿到将被异步关闭的连接。
	if !stopCancel() {
		_ = conn.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, &StageError{Stage: StageProxy, Message: "代理连接已取消"}
	}
	_ = conn.SetDeadline(time.Time{})
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}

// dialSOCKS5 implements RFC 1928 + RFC 1929 SOCKS5 with ATYP=0x03 domain name so
// DNS resolution happens on the proxy side (design 0003).
func dialSOCKS5(ctx context.Context, base *net.Dialer, p *ProxyConfig, targetAddr string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(targetAddr)
	if err != nil || host == "" {
		return nil, &StageError{Stage: StageProxy, Message: "目标地址格式无效", Err: err}
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return nil, &StageError{Stage: StageProxy, Message: "目标端口无效"}
	}

	conn, err := base.DialContext(ctx, "tcp", p.Address())
	if err != nil {
		return nil, &StageError{
			Stage:   StageProxy,
			Message: ScrubSecrets(fmt.Sprintf("无法连接代理 %s: %v", p.SanitizedURL(), err), p.Password),
			Err:     err,
		}
	}

	stopCancel := context.AfterFunc(ctx, func() { _ = conn.Close() })
	fail := func(msg string, cause error) (net.Conn, error) {
		stopCancel()
		_ = conn.Close()
		if ctxErr := handshakeContextErr(ctx, cause); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, &StageError{Stage: StageProxy, Message: msg, Err: cause}
	}

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(defaultDialTimeout))
	}

	// 1. Method negotiation.
	hasAuth := p.Username != "" || p.Password != ""
	var greet []byte
	if hasAuth {
		greet = []byte{0x05, 0x02, 0x00, 0x02}
	} else {
		greet = []byte{0x05, 0x01, 0x00}
	}
	if _, err := conn.Write(greet); err != nil {
		return fail("SOCKS5 握手失败", err)
	}
	var methodResp [2]byte
	if _, err := io.ReadFull(conn, methodResp[:]); err != nil {
		return fail("SOCKS5 代理无响应", err)
	}
	if methodResp[0] != 0x05 {
		return fail("SOCKS5 代理协议版本不匹配", nil)
	}

	// 2. Optional RFC 1929 username/password auth.
	switch methodResp[1] {
	case 0x00:
		// No authentication required.
	case 0x02:
		if !hasAuth {
			return fail("代理要求认证，请填写代理账户和密码", nil)
		}
		if len(p.Username) > 255 || len(p.Password) > 255 {
			return fail("代理用户名或密码过长", nil)
		}
		authReq := make([]byte, 0, 3+len(p.Username)+len(p.Password))
		authReq = append(authReq, 0x01, byte(len(p.Username)))
		authReq = append(authReq, p.Username...)
		authReq = append(authReq, byte(len(p.Password)))
		authReq = append(authReq, p.Password...)
		if _, err := conn.Write(authReq); err != nil {
			return fail("SOCKS5 认证发送失败", err)
		}
		var authResp [2]byte
		if _, err := io.ReadFull(conn, authResp[:]); err != nil || authResp[0] != 0x01 || authResp[1] != 0x00 {
			return fail("SOCKS5 代理认证失败，请检查代理账户和密码", err)
		}
	default:
		return fail("SOCKS5 代理不支持当前认证方式", nil)
	}

	// 3. CONNECT request: use IP literal if given, else ATYP=0x03 domain name (remote DNS).
	req := make([]byte, 0, 7+len(host))
	req = append(req, 0x05, 0x01, 0x00)
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			req = append(req, 0x01)
			req = append(req, ip4...)
		} else {
			req = append(req, 0x04)
			req = append(req, ip.To16()...)
		}
	} else {
		if len(host) > 255 {
			return fail("目标域名过长", nil)
		}
		req = append(req, 0x03, byte(len(host)))
		req = append(req, host...)
	}
	var portBuf [2]byte
	binary.BigEndian.PutUint16(portBuf[:], uint16(port))
	req = append(req, portBuf[:]...)

	if _, err := conn.Write(req); err != nil {
		return fail("SOCKS5 连接请求发送失败", err)
	}

	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return fail("SOCKS5 连接响应失败", err)
	}
	if hdr[0] != 0x05 {
		return fail("SOCKS5 响应格式无效", nil)
	}
	if hdr[1] != 0x00 {
		return fail(fmt.Sprintf("SOCKS5 代理连接目标失败（code=%d）", hdr[1]), nil)
	}

	// Drain BND.ADDR + BND.PORT.
	var discardLen int
	switch hdr[3] {
	case 0x01:
		discardLen = 4 + 2
	case 0x04:
		discardLen = 16 + 2
	case 0x03:
		var l [1]byte
		if _, err := io.ReadFull(conn, l[:]); err != nil {
			return fail("SOCKS5 响应读取失败", err)
		}
		discardLen = int(l[0]) + 2
	default:
		return fail("SOCKS5 响应地址类型无效", nil)
	}
	if _, err := io.CopyN(io.Discard, conn, int64(discardLen)); err != nil {
		return fail("SOCKS5 响应读取失败", err)
	}

	if !stopCancel() {
		_ = conn.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, &StageError{Stage: StageProxy, Message: "代理连接已取消"}
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) {
	return b.r.Read(p)
}

// handshakeContextErr 在 conn.SetDeadline 比 ctx 定时器先微秒级触发时，仍准确归一化为 context.DeadlineExceeded。
func handshakeContextErr(ctx context.Context, cause error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if deadline, hasDeadline := ctx.Deadline(); hasDeadline && errors.Is(cause, os.ErrDeadlineExceeded) && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

// Helper to ensure errors.Is works cleanly for PAC checks.
func IsSystemProxyPAC(err error) bool {
	return errors.Is(err, macos.ErrSystemProxyPAC)
}
