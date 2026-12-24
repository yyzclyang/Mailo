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
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-sasl"
	"mailo/internal/netx"
)

// 直接使用 Go 工具构建时保留默认版本，打包时由链接器注入应用版本。
var clientVersion = "0.2.1"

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

// SetDeadline sets the read/write deadline on the underlying socket (e.g. before closing IDLE on half-open TCP).
func (s *Session) SetDeadline(t time.Time) error {
	if s == nil || s.conn == nil {
		return nil
	}
	return s.conn.SetDeadline(t)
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
	if containsASCIIControl(email) || containsASCIIControl(accessToken) {
		return &netx.StageError{Stage: netx.StageAuth, Message: "邮箱地址或访问令牌包含非法控制字符"}
	}
	auth := &xoauth2Client{user: email, token: accessToken}
	err := client.Authenticate(auth)
	if err == nil {
		return nil
	}
	return auth.loginError(err)
}

func containsASCIIControl(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

type xoauth2Client struct {
	user       string
	token      string
	status     int
	challenges int
}

func (a *xoauth2Client) Start() (string, []byte, error) {
	ir := fmt.Sprintf("user=%s\x01auth=Bearer %s\x01\x01", a.user, a.token)
	return "XOAUTH2", []byte(ir), nil
}

func (a *xoauth2Client) Next(challenge []byte) ([]byte, error) {
	a.challenges++
	if a.challenges > 1 {
		return nil, errors.New("unexpected repeated XOAUTH2 challenge")
	}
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
// 必须在底层 Conn.Read 返回之后再检查 rewriteID（以覆盖已阻塞在 Read 上的后台读协程），
// 同时按行缓冲并缓存待返回错误，兼容 TCP/TLS 任意分包、大小写混合及 `* ID ()` 空列表。
type imapIDFixConn struct {
	net.Conn
	rewriteID  atomic.Bool
	mu         sync.Mutex
	lineBuf    []byte
	outBuf     []byte
	pendingErr error
}

func newIMAPIDFixConn(c net.Conn) *imapIDFixConn {
	return &imapIDFixConn{Conn: c}
}

const maxIDRewriteLineBytes = 8192

func (c *imapIDFixConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.mu.Lock()
	// rewriteID 已切回 false 但仍有上次残留的未换行字节时，直接刷出避免阻塞在下次底层 Read。
	if len(c.outBuf) == 0 && !c.rewriteID.Load() && len(c.lineBuf) > 0 {
		c.outBuf = append(c.outBuf, c.lineBuf...)
		c.lineBuf = nil
	}
	if len(c.outBuf) > 0 {
		n := copy(p, c.outBuf)
		c.outBuf = c.outBuf[n:]
		var err error
		if len(c.outBuf) == 0 {
			c.outBuf = nil
			err = c.pendingErr
			c.pendingErr = nil
		}
		c.mu.Unlock()
		return n, err
	}
	if c.pendingErr != nil {
		err := c.pendingErr
		c.pendingErr = nil
		c.mu.Unlock()
		return 0, err
	}
	c.mu.Unlock()

	for {
		n, err := c.Conn.Read(p)
		c.mu.Lock()
		// 仅在底层 Read 返回后才检查 rewriteID，确保此前已阻塞在 Read 上的读协程也能正确重写 `* ID (...)`。
		if !c.rewriteID.Load() && len(c.lineBuf) == 0 {
			c.mu.Unlock()
			return n, err
		}
		if n > 0 {
			c.lineBuf = append(c.lineBuf, p[:n]...)
			for {
				nl := bytes.IndexByte(c.lineBuf, '\n')
				if nl < 0 {
					break
				}
				line := c.lineBuf[:nl+1]
				if c.rewriteID.Load() && isUntaggedIDListLine(line) {
					c.outBuf = append(c.outBuf, "* ID NIL\r\n"...)
				} else {
					c.outBuf = append(c.outBuf, line...)
				}
				c.lineBuf = append(c.lineBuf[:0], c.lineBuf[nl+1:]...)
			}
		}
		// 即使本次 n == 0 && err != nil（如 EOF/超时），也必须刷出 c.lineBuf 防止丢字节。
		if len(c.lineBuf) > maxIDRewriteLineBytes || (!c.rewriteID.Load() && len(c.lineBuf) > 0) || (err != nil && len(c.lineBuf) > 0) {
			c.outBuf = append(c.outBuf, c.lineBuf...)
			c.lineBuf = nil
		}
		if len(c.outBuf) > 0 {
			copied := copy(p, c.outBuf)
			c.outBuf = c.outBuf[copied:]
			if len(c.outBuf) == 0 {
				c.outBuf = nil
				c.mu.Unlock()
				return copied, err
			}
			// 还有未交付数据，先缓存 err 等 outBuf 排空后再返回，防止丢弃尾部字节。
			if err != nil {
				c.pendingErr = err
			}
			c.mu.Unlock()
			return copied, nil
		}
		c.mu.Unlock()
		if err != nil {
			return 0, err
		}
	}
}

func isUntaggedIDListLine(line []byte) bool {
	if len(line) < 6 {
		return false
	}
	return line[0] == '*' && line[1] == ' ' &&
		(line[2] == 'I' || line[2] == 'i') &&
		(line[3] == 'D' || line[3] == 'd') &&
		line[4] == ' ' && line[5] == '('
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

	if err := client.Login(email, password).Wait(); err != nil {
		if ctx.Err() != nil {
			return nil, &netx.StageError{Stage: netx.StageAuth, Message: "连接测试已取消", Err: ctx.Err()}
		}
		return nil, &netx.StageError{
			Stage:   netx.StageAuth,
			Message: netx.ScrubSecrets(friendlyAuthError(spec, err), password, proxyPw),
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
		}
	}

	_ = sess.conn.SetDeadline(time.Now().Add(2 * time.Second))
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
		return nil, scrubStageError(err, accessToken, proxyPw)
	}

	mbox, err := client.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		if ctx.Err() != nil {
			return nil, &netx.StageError{Stage: netx.StageMailbox, Message: "连接测试已取消", Err: ctx.Err()}
		}
		return nil, &netx.StageError{
			Stage:   netx.StageMailbox,
			Message: netx.ScrubSecrets(fmt.Sprintf("无法访问收件箱（INBOX）: %v", err), accessToken, proxyPw),
		}
	}

	_ = sess.conn.SetDeadline(time.Now().Add(2 * time.Second))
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
