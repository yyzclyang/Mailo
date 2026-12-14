package netx

import (
	"errors"
	"fmt"
	"net"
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

// ProxyConfig holds a validated explicit proxy configuration.
// Password is stored only in macOS Keychain and injected in-memory at dial time.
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

// IsNonPublicIP reports whether ip is loopback, private, link-local, multicast,
// unspecified, CGNAT (100.64.0.0/10), or unique-local IPv6.
func IsNonPublicIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
		// 100.64.0.0/10 CGNAT & 0.0.0.0/8 & 192.0.0.0/24 & 192.0.2.0/24 & 198.18.0.0/15
		if ip[0] == 0 ||
			(ip[0] == 100 && ip[1] >= 64 && ip[1] <= 127) ||
			(ip[0] == 198 && (ip[1] == 18 || ip[1] == 19)) {
			return true
		}
	}
	return ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified()
}

// IsExplicitNonPublicHost reports whether a hostname literal explicitly targets localhost,
// .local/.internal, or a non-public IP address literal.
func IsExplicitNonPublicHost(host string) bool {
	h := strings.TrimSpace(strings.TrimSuffix(strings.ToLower(host), "."))
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return IsNonPublicIP(ip)
	}
	return false
}
