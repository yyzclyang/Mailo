package mail

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-sasl"
	"mailo/internal/netx"
)

// 直接使用 Go 工具构建时保留默认版本，打包时由链接器注入应用版本。
var clientVersion = "0.2.0"

// ProviderSpec describes connection defaults for each supported email provider (design 0003).
type ProviderSpec struct {
	ID             string
	DisplayName    string
	IMAPHost       string
	IMAPPort       int
	DefaultMode    netx.NetworkMode
	AuthLabel      string
	RequiresIMAPID bool
}

var Providers = map[string]ProviderSpec{
	"qq": {
		ID:          "qq",
		DisplayName: "QQ 邮箱",
		IMAPHost:    "imap.qq.com",
		IMAPPort:    993,
		DefaultMode: netx.ModeDirect,
		AuthLabel:   "邮箱授权码",
	},
	"163": {
		ID:             "163",
		DisplayName:    "163 邮箱",
		IMAPHost:       "imap.163.com",
		IMAPPort:       993,
		DefaultMode:    netx.ModeDirect,
		AuthLabel:      "邮箱授权码",
		RequiresIMAPID: true,
	},
	"gmail": {
		ID:          "gmail",
		DisplayName: "Gmail",
		IMAPHost:    "imap.gmail.com",
		IMAPPort:    993,
		DefaultMode: netx.ModeGlobal,
		AuthLabel:   "应用专用密码",
	},
	"outlook": {
		ID:          "outlook",
		DisplayName: "Outlook / Hotmail",
		IMAPHost:    "outlook.office365.com",
		IMAPPort:    993,
		DefaultMode: netx.ModeGlobal,
		AuthLabel:   "微软 OAuth 2.0",
	},
}

// ProviderByID returns the ProviderSpec for provider.
func ProviderByID(provider string) (ProviderSpec, error) {
	spec, ok := Providers[strings.ToLower(strings.TrimSpace(provider))]
	if !ok {
		return ProviderSpec{}, fmt.Errorf("不支持的邮箱服务商: %q", provider)
	}
	return spec, nil
}

// DetectProviderFromEmail infers a supported ProviderSpec from the email address domain.
// Returns (spec, true) only when the email has both a non-empty local part and a supported domain.
func DetectProviderFromEmail(email string) (ProviderSpec, bool) {
	email = strings.TrimSpace(strings.ToLower(email))
	at := strings.LastIndexByte(email, '@')
	if at <= 0 || at >= len(email)-1 {
		return ProviderSpec{}, false
	}
	local := strings.TrimSpace(email[:at])
	domain := strings.TrimSpace(email[at+1:])
	if local == "" || domain == "" || strings.ContainsAny(email, " \t\r\n") {
		return ProviderSpec{}, false
	}
	switch domain {
	case "qq.com", "foxmail.com", "vip.qq.com":
		return Providers["qq"], true
	case "163.com", "vip.163.com":
		return Providers["163"], true
	case "gmail.com", "googlemail.com":
		return Providers["gmail"], true
	case "outlook.com", "hotmail.com", "live.com", "msn.com", "outlook.cn":
		return Providers["outlook"], true
	default:
		return ProviderSpec{}, false
	}
}

// ConnectOptions configures an IMAP dial and optional test overrides.
type ConnectOptions struct {
	HostOverride string      // optional override for local integration tests
	PortOverride int         // optional override for local integration tests
	TLSConfig    *tls.Config // optional custom TLS config (e.g. test CA root)
	ClientOpts   *imapclient.Options
}

// Session wraps an imapclient.Client, its underlying connection wrapper, and lifetime cancel/cleanup hooks.
type Session struct {
	Client *imapclient.Client
	conn   *imapIDFixConn

	mu       sync.Mutex
	closed   bool
	cleanups []func()
}

// AddCleanup registers a callback invoked once when Close runs (or immediately if already closed).
func (s *Session) AddCleanup(fn func()) {
	if s == nil || fn == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		fn()
		return
	}
	s.cleanups = append(s.cleanups, fn)
	s.mu.Unlock()
}

// BindContext ensures canceling ctx tears down the underlying socket for the entire lifetime of s.
// The AfterFunc registration is released automatically when s.Close() is called.
func (s *Session) BindContext(ctx context.Context) {
	if s == nil || ctx == nil {
		return
	}
	stop := context.AfterFunc(ctx, func() { _ = s.Close() })
	s.AddCleanup(func() { stop() })
}

// Close closes the underlying IMAP client/connection and releases all registered cleanup hooks.
func (s *Session) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	cleanups := s.cleanups
	s.cleanups = nil
	s.mu.Unlock()

	for _, fn := range cleanups {
		fn()
	}
	if s.Client != nil {
		return s.Client.Close()
	}
	if s.conn != nil {
		return s.conn.Close()
	}
	return nil
}

// SendIMAPID sends RFC 2971 IMAP ID required by NetEase 163 before SELECT INBOX,
// working around go-imap/v2 beta.10's ExpectNIL() bug when servers reply with `* ID (...)`.
func (s *Session) SendIMAPID() error {
	if s.conn != nil {
		s.conn.rewriteID.Store(true)
		defer s.conn.rewriteID.Store(false)
	}
	_, err := s.Client.ID(&imap.IDData{
		Name:    "Mailo",
		Version: clientVersion,
		Vendor:  "Mailo",
	}).Wait()
	return err
}

// 只有服务端明确拒绝认证时才报告授权问题，断线交由同步任务重试。
func AuthenticateXOAUTH2(client *imapclient.Client, email, accessToken string) error {
	auth := &xoauth2Client{user: email, token: accessToken}
	err := client.Authenticate(auth)
	if err == nil {
		return nil
	}
	return auth.loginError(err)
}

type xoauth2Client struct {
	user   string
	token  string
	status int
}

func (a *xoauth2Client) Start() (string, []byte, error) {
	ir := fmt.Sprintf("user=%s\x01auth=Bearer %s\x01\x01", a.user, a.token)
	return "XOAUTH2", []byte(ir), nil
}

func (a *xoauth2Client) Next(challenge []byte) ([]byte, error) {
	// 只保留错误状态，并回空行等待服务器的最终响应。
	var detail struct {
		Status json.Number `json:"status"`
	}
	if json.Unmarshal(challenge, &detail) == nil {
		a.status, _ = strconv.Atoi(detail.Status.String())
	}
	return nil, nil
}

func (a *xoauth2Client) loginError(err error) error {
	var reply *imap.Error
	var code imap.ResponseCode
	var rejected, temporary bool
	if errors.As(err, &reply) {
		code = reply.Code
		if code == "" && reply.Type == imap.StatusResponseTypeNo {
			msg := strings.ToLower(reply.Text)
			temporary = strings.Contains(msg, "temporar") || strings.Contains(msg, "try again") || strings.Contains(msg, "unavailable")
			rejected = strings.Contains(msg, "authenticat") && strings.Contains(msg, "fail") ||
				strings.Contains(msg, "invalid credentials") || strings.Contains(msg, "invalid token") ||
				strings.Contains(msg, "login failed")
		}
	}
	switch {
	case a.status == 408 || a.status == 429 || a.status >= 500 || code == imap.ResponseCodeUnavailable || code == imap.ResponseCodeLimit || temporary:
		return &netx.StageError{Stage: netx.StageMailbox, Message: "IMAP 服务暂时不可用，请稍后重试", Err: err}
	case a.status == 403 || code == imap.ResponseCodeAuthorizationFailed || code == imap.ResponseCodeNoPerm:
		return &netx.StageError{Stage: netx.StageAuth, Message: "缺少 IMAP 访问权限，请检查邮箱设置并重新授权", Err: ErrReauthRequired}
	case a.status == 401 || code == imap.ResponseCodeAuthenticationFailed || code == imap.ResponseCodeExpired || rejected:
		return &netx.StageError{Stage: netx.StageAuth, Message: "IMAP 拒绝访问令牌，请检查邮箱授权", Err: err}
	default:
		return &netx.StageError{Stage: netx.StageMailbox, Message: "IMAP 连接中断或服务暂时不可用", Err: err}
	}
}

var _ sasl.Client = (*xoauth2Client)(nil)

// DialIMAP establishes a TLS-verified IMAP session through dialer strictly following policy.
func DialIMAP(ctx context.Context, dialer *netx.Dialer, policy netx.Policy, spec ProviderSpec, opts *ConnectOptions) (*Session, error) {
	host := spec.IMAPHost
	port := spec.IMAPPort
	var tlsCfg *tls.Config
	var clientOpts *imapclient.Options
	if opts != nil {
		if opts.HostOverride != "" {
			host = opts.HostOverride
		}
		if opts.PortOverride > 0 {
			port = opts.PortOverride
		}
		tlsCfg = opts.TLSConfig
		clientOpts = opts.ClientOpts
	}

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	tlsConn, err := dialer.DialTLSContext(ctx, policy, addr, tlsCfg)
	if err != nil {
		return nil, err
	}

	wrapped := newIMAPIDFixConn(tlsConn)
	client := imapclient.New(wrapped, clientOpts)
	sess := &Session{Client: client, conn: wrapped}
	// Keep context cancellation bound for the entire session lifetime (released on sess.Close).
	sess.BindContext(ctx)
	if err := client.WaitGreeting(); err != nil {
		_ = sess.Close()
		return nil, &netx.StageError{
			Stage:   netx.StageTLS,
			Message: fmt.Sprintf("IMAP 服务欢迎握手失败: %v", err),
			Err:     err,
		}
	}
	return sess, nil
}

// imapIDFixConn works around a decoder bug in go-imap/v2@v2.0.0-beta.10 where
// readID calls ExpectNIL() before ExpectList(), failing when servers reply `* ID (...)`.
// Checking rewriteID AFTER Conn.Read returns handles the already-blocked reader goroutine.
type imapIDFixConn struct {
	net.Conn
	rewriteID atomic.Bool
}

func newIMAPIDFixConn(c net.Conn) *imapIDFixConn {
	return &imapIDFixConn{Conn: c}
}

func (c *imapIDFixConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.rewriteID.Load() {
		n = rewriteUntaggedIDLine(p[:n])
	}
	return n, err
}

func rewriteUntaggedIDLine(buf []byte) int {
	for _, prefix := range [][]byte{[]byte("* ID ("), []byte("* id (")} {
		idx := bytes.Index(buf, prefix)
		if idx < 0 {
			continue
		}
		if idx > 0 && buf[idx-1] != '\n' {
			continue
		}
		endRel := bytes.IndexByte(buf[idx:], '\n')
		if endRel < 0 {
			continue
		}
		lineEnd := idx + endRel + 1
		repl := []byte("* ID NIL\r\n")
		if len(repl) <= lineEnd-idx {
			copy(buf[idx:], repl)
			tailLen := copy(buf[idx+len(repl):], buf[lineEnd:])
			return idx + len(repl) + tailLen
		}
	}
	return len(buf)
}

// TestLoginResult summarizes a successful staged IMAP connection test.
type TestLoginResult struct {
	NumMessages uint32
	UIDValidity uint32
	SentIMAPID  bool
}

// TestPasswordLogin performs a full staged connection verification (design 0003):
// 1) proxy connect -> 2) TLS handshake & cert/SNI check -> 3) LOGIN (+ 163 IMAP ID) -> 4) SELECT INBOX.
// Closes the connection cleanly before returning and scrubs all secrets from errors.
func TestPasswordLogin(ctx context.Context, dialer *netx.Dialer, policy netx.Policy, provider, email, password string, opts *ConnectOptions) (*TestLoginResult, error) {
	spec, err := ProviderByID(provider)
	if err != nil {
		return nil, &netx.StageError{Stage: netx.StageConfig, Message: err.Error(), Err: err}
	}
	email = strings.TrimSpace(email)
	if email == "" || password == "" {
		return nil, &netx.StageError{Stage: netx.StageConfig, Message: "邮箱地址和凭据不能为空"}
	}

	proxyPw := ""
	if policy.Proxy != nil {
		proxyPw = policy.Proxy.Password
	}

	sess, err := DialIMAP(ctx, dialer, policy, spec, opts)
	if err != nil {
		return nil, scrubStageError(err, password, proxyPw)
	}
	defer func() {
		_ = sess.Close()
	}()
	client := sess.Client

	stopCancel := context.AfterFunc(ctx, func() { _ = sess.Close() })
	defer stopCancel()

	if err := client.Login(email, password).Wait(); err != nil {
		if ctx.Err() != nil {
			return nil, &netx.StageError{Stage: netx.StageAuth, Message: "连接测试已取消", Err: ctx.Err()}
		}
		return nil, &netx.StageError{
			Stage:   netx.StageAuth,
			Message: netx.ScrubSecrets(friendlyAuthError(spec, err), password, proxyPw),
			Err:     err,
		}
	}

	sentID := false
	if spec.RequiresIMAPID || client.Caps().Has(imap.CapID) {
		if err := sess.SendIMAPID(); err == nil {
			sentID = true
		} else if spec.RequiresIMAPID {
			// NetEase 163 strictly requires ID before SELECT INBOX.
			return nil, &netx.StageError{
				Stage:   netx.StageMailbox,
				Message: netx.ScrubSecrets(fmt.Sprintf("163 客户端身份声明（IMAP ID）失败: %v", err), password, proxyPw),
				Err:     err,
			}
		}
	}

	mbox, err := client.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		if ctx.Err() != nil {
			return nil, &netx.StageError{Stage: netx.StageMailbox, Message: "连接测试已取消", Err: ctx.Err()}
		}
		return nil, &netx.StageError{
			Stage:   netx.StageMailbox,
			Message: netx.ScrubSecrets(fmt.Sprintf("无法访问收件箱（INBOX）: %v", err), password, proxyPw),
			Err:     err,
		}
	}

	_ = client.Logout().Wait()
	return &TestLoginResult{
		NumMessages: mbox.NumMessages,
		UIDValidity: mbox.UIDValidity,
		SentIMAPID:  sentID,
	}, nil
}

// TestOAuthLogin performs a full staged IMAP XOAUTH2 verification:
// 1) proxy connect -> 2) TLS handshake -> 3) AUTHENTICATE XOAUTH2 -> 4) SELECT INBOX.
func TestOAuthLogin(ctx context.Context, dialer *netx.Dialer, policy netx.Policy, provider, email, accessToken string, opts *ConnectOptions) (*TestLoginResult, error) {
	spec, err := ProviderByID(provider)
	if err != nil {
		return nil, &netx.StageError{Stage: netx.StageConfig, Message: err.Error(), Err: err}
	}
	email = strings.TrimSpace(email)
	if email == "" || accessToken == "" {
		return nil, &netx.StageError{Stage: netx.StageConfig, Message: "邮箱地址或 OAuth 访问令牌不能为空"}
	}

	proxyPw := ""
	if policy.Proxy != nil {
		proxyPw = policy.Proxy.Password
	}

	sess, err := DialIMAP(ctx, dialer, policy, spec, opts)
	if err != nil {
		return nil, scrubStageError(err, accessToken, proxyPw)
	}
	defer func() {
		_ = sess.Close()
	}()
	client := sess.Client

	if err := AuthenticateXOAUTH2(client, email, accessToken); err != nil {
		if ctx.Err() != nil {
			return nil, &netx.StageError{Stage: netx.StageAuth, Message: "连接测试已取消", Err: ctx.Err()}
		}
		return nil, err
	}

	mbox, err := client.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		if ctx.Err() != nil {
			return nil, &netx.StageError{Stage: netx.StageMailbox, Message: "连接测试已取消", Err: ctx.Err()}
		}
		return nil, &netx.StageError{
			Stage:   netx.StageMailbox,
			Message: netx.ScrubSecrets(fmt.Sprintf("无法访问收件箱（INBOX）: %v", err), accessToken, proxyPw),
			Err:     err,
		}
	}

	_ = client.Logout().Wait()
	return &TestLoginResult{
		NumMessages: mbox.NumMessages,
		UIDValidity: mbox.UIDValidity,
	}, nil
}

func friendlyAuthError(spec ProviderSpec, err error) string {
	msg := err.Error()
	lower := strings.ToLower(msg)
	if spec.ID == "gmail" && (strings.Contains(lower, "application-specific password") || strings.Contains(lower, "web login required")) {
		return "Gmail 账户策略限制登录：请确认已开启两步验证并填入应用专用密码，勿使用普通登录密码"
	}
	if spec.ID == "163" && strings.Contains(lower, "unsafe login") {
		return "163 邮箱拒绝访问：请确认已开启 IMAP 服务、使用授权码登录并通过客户端身份声明"
	}
	return fmt.Sprintf("邮箱登录失败，请检查邮箱地址与%s（%s）", spec.AuthLabel, msg)
}

func scrubStageError(err error, secrets ...string) error {
	var se *netx.StageError
	if errors.As(err, &se) {
		return &netx.StageError{
			Stage:   se.Stage,
			Message: netx.ScrubSecrets(se.Message, secrets...),
			Err:     se.Err,
		}
	}
	return &netx.StageError{
		Stage:   netx.StageProxy,
		Message: netx.ScrubSecrets(err.Error(), secrets...),
		Err:     err,
	}
}
