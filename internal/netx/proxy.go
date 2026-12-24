package netx

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// NetworkMode selects how an account establishes outbound connections (design 0003).
type NetworkMode string

const (
	ModeDirect NetworkMode = "direct"
	ModeGlobal NetworkMode = "global"
	ModeCustom NetworkMode = "custom"
	ModeSystem NetworkMode = "system"
)

// ProxyScheme identifies supported explicit proxy protocols.
type ProxyScheme string

const (
	ProxySchemeSOCKS5 ProxyScheme = "socks5"
	ProxySchemeHTTP   ProxyScheme = "http"
)

// 连接时才将密码填入内存中的代理配置。
type ProxyConfig struct {
	ID                string
	Name              string
	RawURL            string
	Scheme            ProxyScheme
	Host              string
	Port              int
	Username          string
	Password          string
	AllowRemoteImages bool
}

// Address returns host:port for dialing the proxy server.
func (p ProxyConfig) Address() string {
	return net.JoinHostPort(p.Host, strconv.Itoa(p.Port))
}

// SanitizedURL returns scheme://host:port without any embedded credentials.
func (p ProxyConfig) SanitizedURL() string {
	return fmt.Sprintf("%s://%s", p.Scheme, p.Address())
}

// ParseProxyURL validates a proxy URL according to design 0003:
// only socks5://host:port and http://host:port are accepted, and credentials must be
// supplied separately (not embedded in the URL).
func ParseProxyURL(raw string) (ProxyScheme, string, int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", 0, errors.New("代理链接不能为空")
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", "", 0, errors.New("代理链接格式无效")
	}
	if u.User != nil {
		return "", "", 0, errors.New("请勿在代理链接中包含用户名或密码，请在下方单独填写")
	}
	var scheme ProxyScheme
	switch strings.ToLower(u.Scheme) {
	case "socks5", "socks5h":
		scheme = ProxySchemeSOCKS5
	case "http":
		scheme = ProxySchemeHTTP
	default:
		return "", "", 0, fmt.Errorf("不支持的代理协议 %q（仅支持 socks5:// 或 http://）", u.Scheme)
	}
	host := u.Hostname()
	portStr := u.Port()
	if host == "" || portStr == "" {
		return "", "", 0, errors.New("代理链接必须包含主机和端口，例如 socks5://127.0.0.1:1080")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", "", 0, errors.New("代理端口必须在 1 到 65535 之间")
	}
	if u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" {
		return "", "", 0, errors.New("代理链接不应包含路径或查询参数")
	}
	return scheme, host, port, nil
}

// Policy defines the effective outbound network strategy for an account or test probe.
type Policy struct {
	Mode   NetworkMode
	Proxy  *ProxyConfig // required for ModeGlobal and ModeCustom
	Direct bool         // informational flag for diagnostics
}

// Stage identifies which phase of connection testing or dialing failed (design 0003).
type Stage string

const (
	StageConfig  Stage = "配置检查"
	StageProxy   Stage = "代理连接"
	StageTLS     Stage = "加密握手"
	StageAuth    Stage = "登录认证"
	StageMailbox Stage = "收件箱访问"
)

// StageError wraps an underlying error with a human-readable stage while scrubbing secrets.
type StageError struct {
	Stage   Stage
	Message string
	Err     error
}

func (e *StageError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("[%s] %s", e.Stage, e.Message)
	}
	if e.Err != nil {
		return fmt.Sprintf("[%s] %s", e.Stage, e.Err.Error())
	}
	return fmt.Sprintf("[%s] 失败", e.Stage)
}

func (e *StageError) Unwrap() error { return e.Err }

// ScrubSecrets removes any known secret substrings from an error message before display or logging.
func ScrubSecrets(msg string, secrets ...string) string {
	out := msg
	for _, sec := range secrets {
		if sec != "" {
			out = strings.ReplaceAll(out, sec, "***")
		}
	}
	return out
}

var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // 本网络 / 未指定
	netip.MustParsePrefix("10.0.0.0/8"),      // RFC 1918
	netip.MustParsePrefix("100.64.0.0/10"),   // CGNAT (RFC 6598)
	netip.MustParsePrefix("127.0.0.0/8"),     // 回环
	netip.MustParsePrefix("169.254.0.0/16"),  // 链路本地 / 云元数据
	netip.MustParsePrefix("172.16.0.0/12"),   // RFC 1918
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF 协议分配
	netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
	netip.MustParsePrefix("192.168.0.0/16"),  // RFC 1918
	netip.MustParsePrefix("198.18.0.0/15"),   // 基准测试
	netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
	netip.MustParsePrefix("224.0.0.0/4"),     // 组播
	netip.MustParsePrefix("240.0.0.0/4"),     // 保留地址及受限广播 255.255.255.255
	netip.MustParsePrefix("::/128"),          // 未指定
	netip.MustParsePrefix("::1/128"),         // 回环
	netip.MustParsePrefix("64:ff9b::/96"),    // NAT64 (RFC 6052)
	netip.MustParsePrefix("64:ff9b:1::/48"),  // 本地 NAT64 (RFC 8215)
	netip.MustParsePrefix("100::/64"),        // 丢弃前缀 (RFC 6666)
	netip.MustParsePrefix("2001::/32"),       // Teredo
	netip.MustParsePrefix("2001:db8::/32"),   // 文档前缀
	netip.MustParsePrefix("2002::/16"),       // 6to4
	netip.MustParsePrefix("fc00::/7"),        // 唯一本地地址 (ULA)
	netip.MustParsePrefix("fe80::/10"),       // 链路本地
	netip.MustParsePrefix("ff00::/8"),        // 组播
}

// IsNonPublicIP reports whether ip is loopback, private, link-local, multicast,
// unspecified, CGNAT, reserved/documentation, NAT64/6to4/Teredo, or unique-local IPv6.
func IsNonPublicIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	return isNonPublicAddr(addr)
}

func isNonPublicAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	// 去除 IPv6 Zone 并解映射 ::ffff:a.b.c.d，避免借 IPv4-mapped IPv6 绕过过滤。
	addr = addr.WithZone("").Unmap()
	for _, p := range nonPublicPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return !addr.IsGlobalUnicast() || addr.IsPrivate()
}

// isAmbiguousNumericHost 识别可能被上游代理 getaddrinfo/inet_aton 解析为内网 IP 的非标准 IPv4 写法
// （如 127.1、0x7f000001、2130706433、0177.0.0.1）。
func isAmbiguousNumericHost(h string) bool {
	if h == "" {
		return true
	}
	parts := strings.Split(h, ".")
	if len(parts) > 4 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return true
		}
		if _, err := strconv.ParseUint(part, 0, 64); err != nil {
			return false
		}
	}
	return true
}

// IsExplicitNonPublicHost reports whether a hostname literal explicitly targets localhost,
// .local/.internal, an ambiguous numeric IPv4 literal, or a non-public IP address literal.
func IsExplicitNonPublicHost(host string) bool {
	h := strings.TrimSpace(strings.TrimRight(strings.ToLower(host), "."))
	h = strings.TrimPrefix(strings.TrimSuffix(h, "]"), "[")
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") {
		return true
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return isNonPublicAddr(addr)
	}
	if isAmbiguousNumericHost(h) {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return IsNonPublicIP(ip)
	}
	return false
}
