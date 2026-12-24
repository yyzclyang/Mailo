package mail

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"mailo/internal/netx"
	"mailo/internal/platform/macos"
)

var ErrReauthRequired = errors.New("邮箱授权已失效，请重新授权")

// 零值沿用内置微软客户端，Google 的端点只由程序指定。
type OAuthConfig struct {
	AuthorizeURL string
	TokenURL     string
	RedirectBase string
	Scope        string
	google       *googleDesktopClient
	userInfoURL  string
}

func (c OAuthConfig) clientID() string {
	if c.google != nil {
		return c.google.ID
	}
	return microsoftClientID
}

func (c OAuthConfig) authorizeURL() string {
	if c.AuthorizeURL != "" {
		return c.AuthorizeURL
	}
	return DefaultMicrosoftAuthorizeURL
}

func (c OAuthConfig) tokenURL() string {
	if c.TokenURL != "" {
		return c.TokenURL
	}
	return DefaultMicrosoftTokenURL
}

func (c OAuthConfig) redirectBase() string {
	if s := strings.TrimSpace(c.RedirectBase); s != "" {
		return s
	}
	return DefaultMicrosoftRedirectBase
}

func (c OAuthConfig) scope() string {
	if c.Scope != "" {
		return c.Scope
	}
	return MicrosoftIMAPScope
}

type pkceCallbackResult struct {
	code string
	err  error
}

// PKCEAuthSession 通过本地回环地址接收一次浏览器登录回调。
type PKCEAuthSession struct {
	AuthURL      string
	RedirectURI  string
	State        string
	CodeVerifier string

	cfg       OAuthConfig
	email     string
	servers   []*http.Server
	listeners []net.Listener
	resultCh  chan pkceCallbackResult
	deliver   sync.Once
	closeOnce sync.Once
}

func randomBase64URL(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func pkceS256Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// StartPKCEAuthSession 启动回环监听并生成带有 S256 校验的授权链接。
func StartPKCEAuthSession(cfg OAuthConfig, loginHint string) (*PKCEAuthSession, error) {
	verifier, err := randomBase64URL(32)
	if err != nil {
		return nil, fmt.Errorf("生成 PKCE 校验码失败: %w", err)
	}
	state, err := randomBase64URL(32)
	if err != nil {
		return nil, fmt.Errorf("生成 OAuth state 失败: %w", err)
	}

	baseURL, err := url.Parse(cfg.redirectBase())
	if err != nil || baseURL.Scheme != "http" || baseURL.Hostname() == "" {
		return nil, &netx.StageError{
			Stage:   netx.StageConfig,
			Message: fmt.Sprintf("无效的 OAuth 回调地址配置: %q", cfg.redirectBase()),
		}
	}

	var (
		listeners []net.Listener
		port      int
	)
	needIPv6 := strings.EqualFold(baseURL.Hostname(), "localhost")
	var lastListenErr error
	// 浏览器解析 localhost 时常优先连接 [::1]，若同端口 IPv6 已被其他进程占用须换端口重试，避免回调劫持。
	for range 8 {
		ln4, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			lastListenErr = err
			break
		}
		p := ln4.Addr().(*net.TCPAddr).Port
		if !needIPv6 {
			listeners = []net.Listener{ln4}
			port = p
			lastListenErr = nil
			break
		}
		ln6, err6 := net.Listen("tcp6", fmt.Sprintf("[::1]:%d", p))
		if err6 == nil {
			listeners = []net.Listener{ln4, ln6}
			port = p
			lastListenErr = nil
			break
		}
		// 仅在系统本身不支持 IPv6 时允许回退为单 IPv4 监听；端口冲突时换新端口重试。
		if errors.Is(err6, syscall.EAFNOSUPPORT) || errors.Is(err6, syscall.EADDRNOTAVAIL) || errors.Is(err6, syscall.EPROTONOSUPPORT) {
			listeners = []net.Listener{ln4}
			port = p
			lastListenErr = nil
			break
		}
		_ = ln4.Close()
		lastListenErr = err6
	}
	if len(listeners) == 0 {
		return nil, &netx.StageError{
			Stage:   netx.StageConfig,
			Message: fmt.Sprintf("启动本地 OAuth 回调监听失败: %v", lastListenErr),
			Err:     lastListenErr,
		}
	}

	callbackPath := baseURL.Path
	if callbackPath == "" {
		callbackPath = "/"
	}
	redirectURL := &url.URL{
		Scheme: "http",
		Host:   net.JoinHostPort(baseURL.Hostname(), strconv.Itoa(port)),
		Path:   baseURL.Path,
	}
	redirectURI := redirectURL.String()

	authEndpoint, err := url.Parse(cfg.authorizeURL())
	if err != nil {
		for _, ln := range listeners {
			_ = ln.Close()
		}
		return nil, &netx.StageError{
			Stage:   netx.StageConfig,
			Message: fmt.Sprintf("无效的授权端点: %v", err),
			Err:     err,
		}
	}
	q := authEndpoint.Query()
	q.Set("client_id", cfg.clientID())
	q.Set("response_type", "code")
	q.Set("redirect_uri", redirectURI)
	if cfg.google != nil {
		q.Set("access_type", "offline")
		q.Set("prompt", "consent")
	} else {
		q.Set("response_mode", "query")
	}
	q.Set("scope", cfg.scope())
	q.Set("code_challenge", pkceS256Challenge(verifier))
	q.Set("code_challenge_method", "S256")
	q.Set("state", state)
	if hint := strings.TrimSpace(loginHint); hint != "" {
		q.Set("login_hint", hint)
	}
	authEndpoint.RawQuery = q.Encode()

	sess := &PKCEAuthSession{
		AuthURL:      authEndpoint.String(),
		RedirectURI:  redirectURI,
		State:        state,
		CodeVerifier: verifier,
		cfg:          cfg,
		email:        strings.TrimSpace(loginHint),
		listeners:    listeners,
		resultCh:     make(chan pkceCallbackResult, 1),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != callbackPath {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")

		rq := r.URL.Query()
		gotState := rq.Get("state")
		if len(gotState) != len(sess.State) || subtle.ConstantTimeCompare([]byte(gotState), []byte(sess.State)) != 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, renderOAuthCallbackHTML("授权状态校验失败", "收到无效或过期的回调请求，请返回 Mailo 重新发起登录。", false))
			return
		}

		if errCode := strings.TrimSpace(rq.Get("error")); errCode != "" {
			outErr := &netx.StageError{Stage: netx.StageAuth, Message: "浏览器授权受限或失败，请检查授权配置"}
			if errCode == "access_denied" {
				outErr.Message = "用户已拒绝授权"
				if cfg.google == nil {
					outErr.Err = ErrMicrosoftAuthDeclined
				}
			}
			sess.deliver.Do(func() {
				sess.resultCh <- pkceCallbackResult{err: outErr}
			})
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, renderOAuthCallbackHTML("授权未完成", outErr.Error(), false))
			return
		}

		code := strings.TrimSpace(rq.Get("code"))
		if code == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, renderOAuthCallbackHTML("缺少授权码", "授权回调未返回授权码，请返回 Mailo 重试。", false))
			return
		}

		sess.deliver.Do(func() {
			sess.resultCh <- pkceCallbackResult{code: code}
		})
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, renderOAuthCallbackHTML("授权成功", "已完成账户授权，请关闭此标签页并返回 Mailo 查看连接结果。", true))
	})

	for _, ln := range listeners {
		srv := &http.Server{
			Handler:           mux,
			ReadHeaderTimeout: 10 * time.Second,
		}
		sess.servers = append(sess.servers, srv)
		go func(s *http.Server, l net.Listener) {
			_ = s.Serve(l)
		}(srv, ln)
	}
	return sess, nil
}

// Close 停止本地回调监听并等待正在发送的响应完成。
func (s *PKCEAuthSession) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		for _, srv := range s.servers {
			if err := srv.Shutdown(shutdownCtx); err != nil {
				_ = srv.Close()
			}
		}
		for _, ln := range s.listeners {
			_ = ln.Close()
		}
	})
}

// WaitAndExchange 等待浏览器回调并按账户网络策略换取令牌。
func (s *PKCEAuthSession) WaitAndExchange(ctx context.Context, dialer *netx.Dialer, policy netx.Policy) (*OAuthTokenSet, error) {
	if s == nil {
		return nil, &netx.StageError{Stage: netx.StageConfig, Message: "无效的 OAuth 授权会话"}
	}
	defer s.Close()

	var res pkceCallbackResult
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res = <-s.resultCh:
	}
	// 浏览器回调响应已发送，立即关闭本地回环端口。
	s.Close()

	if res.err != nil {
		return nil, res.err
	}

	client := dialer.NewHTTPClient(policy, 20*time.Second)
	defer client.CloseIdleConnections()
	tok, err := s.cfg.requestToken(ctx, client, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {res.code},
		"redirect_uri":  {s.RedirectURI},
		"code_verifier": {s.CodeVerifier},
	})
	if err != nil {
		return nil, err
	}
	if tok.RefreshToken == "" {
		return nil, &netx.StageError{Stage: netx.StageAuth, Message: "未获得离线刷新令牌，请重新授权并同意离线访问"}
	}
	if s.cfg.google != nil {
		if err := s.cfg.verifyGoogleEmail(ctx, client, tok.AccessToken, s.email); err != nil {
			return nil, err
		}
	}
	return tok, nil
}

// 两种授权共用账户网络策略，禁止重定向携带授权码或客户端凭据。
func (c OAuthConfig) requestToken(ctx context.Context, client *http.Client, form url.Values) (*OAuthTokenSet, error) {
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	form.Set("client_id", c.clientID())
	if c.google != nil {
		form.Set("client_secret", c.google.Secret)
	} else {
		form.Set("scope", c.scope())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenURL(), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return nil, oauthNetworkError(ctx, err)
	}
	defer resp.Body.Close()
	var tr oauthTokenResponse
	err = json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&tr)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if resp.StatusCode >= 500 || resp.StatusCode == 429 || resp.StatusCode == 408 || err != nil ||
		tr.Error == "temporarily_unavailable" || tr.Error == "server_error" {
		return nil, oauthNetworkError(ctx, err)
	}
	if resp.StatusCode != http.StatusOK || tr.Error != "" {
		switch tr.Error {
		case "invalid_grant", "interaction_required", "invalid_token":
			if form.Get("grant_type") == "refresh_token" {
				return nil, &netx.StageError{Stage: netx.StageAuth, Message: ErrReauthRequired.Error(), Err: ErrReauthRequired}
			}
		case "invalid_client", "unauthorized_client":
			return nil, &netx.StageError{Stage: netx.StageConfig, Message: "请检查 OAuth 客户端配置"}
		}
		return nil, &netx.StageError{Stage: netx.StageAuth, Message: fmt.Sprintf("请求授权令牌失败（HTTP %d）", resp.StatusCode)}
	}
	if tr.AccessToken == "" {
		return nil, oauthNetworkError(ctx, nil)
	}
	if tr.ExpiresIn <= 0 {
		tr.ExpiresIn = 3600
	}
	return &OAuthTokenSet{
		AccessToken:  tr.AccessToken,
		RefreshToken: tr.RefreshToken,
		ExpiresAt:    time.Now().Add(time.Duration(tr.ExpiresIn) * time.Second),
	}, nil
}

func oauthNetworkError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return &netx.StageError{Stage: netx.StageProxy, Message: "授权服务暂时不可用，请检查网络或代理", Err: err}
}

func renderOAuthCallbackHTML(title, body string, ok bool) string {
	accent := "#D93025"
	if ok {
		accent = "#1A7F37"
	}
	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<title>Mailo · %s</title>
<style>
body { font-family: -apple-system, BlinkMacSystemFont, "SF Pro Text", sans-serif; margin: 0; min-height: 100vh; display: flex; align-items: center; justify-content: center; background: #f5f7fa; color: #1c1d21; }
.card { max-width: 420px; background: #fff; border: 1px solid #e5e7eb; border-radius: 14px; padding: 28px 30px; box-shadow: 0 8px 24px rgba(0,0,0,0.06); text-align: center; }
h1 { font-size: 18px; margin: 0 0 10px; color: %s; }
p { font-size: 14px; line-height: 1.6; margin: 0; color: #525866; }
</style>
</head>
<body>
<div class="card"><h1>%s</h1><p>%s</p></div>
</body>
</html>`, html.EscapeString(title), accent, html.EscapeString(title), html.EscapeString(body))
}

// 授权返回的访问令牌与刷新令牌。
type OAuthTokenSet struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
}

type oauthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	TokenType    string `json:"token_type"`
	Error        string `json:"error"`
}

type refreshCall struct {
	done        chan struct{}
	ctx         context.Context
	cancel      context.CancelFunc
	canceled    bool
	retryWaiter bool
	token       string
	err         error
}

// 访问令牌只缓存在内存中，同一账户的并发刷新请求合并处理。
type OAuthTokenManager struct {
	dialer       *netx.Dialer
	secrets      macos.SecretStore
	cfg          OAuthConfig
	googleConfig func() (OAuthConfig, error)

	mu       sync.Mutex
	cached   map[string]OAuthTokenSet
	inflight map[string]*refreshCall
}

func NewOAuthTokenManager(dialer *netx.Dialer, secrets macos.SecretStore, cfg OAuthConfig) *OAuthTokenManager {
	return &OAuthTokenManager{
		dialer:       dialer,
		secrets:      secrets,
		cfg:          cfg,
		googleConfig: GoogleOAuthConfig,
		cached:       make(map[string]OAuthTokenSet),
		inflight:     make(map[string]*refreshCall),
	}
}

// 缓存访问令牌并持久化刷新令牌。
func (m *OAuthTokenManager) SetInitialTokens(accountID string, tok OAuthTokenSet) error {
	if tok.RefreshToken != "" && m.secrets != nil {
		if err := m.secrets.Set(macos.AccountRefreshTokenKey(accountID), tok.RefreshToken); err != nil {
			return err
		}
	}
	m.CacheAccessToken(accountID, tok)
	return nil
}

// 账户事务已保存刷新令牌，提交后只需缓存访问令牌。
func (m *OAuthTokenManager) CacheAccessToken(accountID string, tok OAuthTokenSet) {
	m.mu.Lock()
	tok.RefreshToken = ""
	m.cached[accountID] = tok
	m.mu.Unlock()
}

// 暂停或移除账户时，同时撤销正在进行的刷新和重新授权。
func (m *OAuthTokenManager) ClearMemoryToken(accountID string) {
	m.mu.Lock()
	delete(m.cached, accountID)
	if call := m.inflight[accountID]; call != nil {
		call.canceled = true
		call.cancel()
	}
	m.mu.Unlock()
}

// 旧连接的认证失败不能清掉其他连接刚刷新的令牌。
func (m *OAuthTokenManager) RejectAccessToken(accountID, token string) {
	m.mu.Lock()
	if m.cached[accountID].AccessToken == token {
		delete(m.cached, accountID)
	}
	m.mu.Unlock()
}

// AccessToken 按账户缓存访问令牌并合并同一账户的并发刷新请求。
func (m *OAuthTokenManager) AccessToken(ctx context.Context, accountID string, policy netx.Policy) (string, error) {
	return m.accessToken(ctx, accountID, policy, false)
}

func (m *OAuthTokenManager) GmailAccessToken(ctx context.Context, accountID string, policy netx.Policy) (string, error) {
	return m.accessToken(ctx, accountID, policy, true)
}

// 登录方式切换与后台刷新按账户串行，只有落盘成功后才替换缓存。
func (m *OAuthTokenManager) ReplaceLogin(ctx context.Context, accountID string, tok *OAuthTokenSet, save func(context.Context) error) error {
	if tok != nil && (tok.RefreshToken == "" || tok.AccessToken == "") {
		return ErrReauthRequired
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		m.mu.Lock()
		call := m.inflight[accountID]
		if call == nil {
			break
		}
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-call.done:
		}
	}
	callCtx, call := m.startRefreshLocked(ctx, accountID)
	m.mu.Unlock()

	err := save(callCtx)
	return m.finishReplaceLogin(callCtx, accountID, call, tok, err)
}

func (m *OAuthTokenManager) accessToken(ctx context.Context, accountID string, policy netx.Policy, gmail bool) (string, error) {
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		m.mu.Lock()
		if call, ok := m.inflight[accountID]; ok {
			// 已取消的刷新仍保留在 inflight 中等待安全退出，新请求只等待其结束而不复用取消结果。
			stale := call.ctx.Err() != nil
			m.mu.Unlock()
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-call.done:
			}
			if stale || call.retryWaiter {
				continue
			}
			return call.token, call.err
		}
		// macOS 睡眠时单调时钟可能暂停，令牌有效期须按实际时间计算。
		if cur, ok := m.cached[accountID]; ok && cur.AccessToken != "" && time.Until(cur.ExpiresAt.Round(0)) > 60*time.Second {
			m.mu.Unlock()
			return cur.AccessToken, nil
		}

		callCtx, call := m.startRefreshLocked(ctx, accountID)
		m.mu.Unlock()
		tok, err := m.doRefresh(callCtx, accountID, policy, gmail)
		return m.finishRefresh(callCtx, accountID, call, tok, err)
	}
}

func (m *OAuthTokenManager) startRefreshLocked(ctx context.Context, accountID string) (context.Context, *refreshCall) {
	ctx, cancel := context.WithCancel(ctx)
	call := &refreshCall{done: make(chan struct{}), ctx: ctx, cancel: cancel}
	m.inflight[accountID] = call
	return ctx, call
}

// 与清除缓存使用同一把锁，取消后的请求不能再发布令牌。
func (m *OAuthTokenManager) finishRefresh(ctx context.Context, accountID string, call *refreshCall, tok *OAuthTokenSet, err error) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx.Err() != nil {
		err = ctx.Err()
		call.retryWaiter = !call.canceled
	} else if err == nil {
		m.cached[accountID] = OAuthTokenSet{AccessToken: tok.AccessToken, ExpiresAt: tok.ExpiresAt}
		call.token = tok.AccessToken
	} else if errors.Is(err, ErrReauthRequired) {
		delete(m.cached, accountID)
	}
	if err != nil {
		call.err = err
	}
	call.cancel()
	delete(m.inflight, accountID)
	close(call.done)
	return call.token, err
}

// 事务提交结果与缓存发布分开处理：落盘成功后即使上下文取消也不误报失败，同时清除旧缓存。
func (m *OAuthTokenManager) finishReplaceLogin(ctx context.Context, accountID string, call *refreshCall, tok *OAuthTokenSet, saveErr error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if saveErr == nil {
		switch {
		case ctx.Err() != nil:
			delete(m.cached, accountID)
			call.err = ctx.Err()
			call.retryWaiter = !call.canceled && tok != nil
		case tok == nil:
			// 切回密码后，等待旧授权的连接必须重新建连。
			delete(m.cached, accountID)
			call.err = context.Canceled
		default:
			m.cached[accountID] = OAuthTokenSet{AccessToken: tok.AccessToken, ExpiresAt: tok.ExpiresAt}
			call.token = tok.AccessToken
		}
	} else {
		call.err = saveErr
		call.retryWaiter = !call.canceled
	}
	call.cancel()
	delete(m.inflight, accountID)
	close(call.done)
	return saveErr
}

func (m *OAuthTokenManager) doRefresh(ctx context.Context, accountID string, policy netx.Policy, gmail bool) (*OAuthTokenSet, error) {
	if m.secrets == nil {
		return nil, ErrReauthRequired
	}
	key := macos.AccountRefreshTokenKey(accountID)
	refreshToken, err := m.secrets.GetContext(ctx, key)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err == nil && refreshToken == "" {
		err = macos.ErrSecretNotFound
	}
	if err != nil {
		return nil, &netx.StageError{Stage: netx.StageAuth, Message: macos.CredentialErrorMessage(err), Err: err}
	}

	cfg := m.cfg
	if gmail {
		cfg, err = m.googleConfig()
		if err != nil {
			return nil, err
		}
	}
	client := m.dialer.NewHTTPClient(policy, 20*time.Second)
	defer client.CloseIdleConnections()
	tok, err := cfg.requestToken(ctx, client, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	})
	if err != nil {
		return nil, err
	}
	if tok.RefreshToken != "" && tok.RefreshToken != refreshToken {
		// 服务端可能已作废旧 refresh_token，落盘新令牌不受调用方取消中断，但仍受 5s 超时保护。
		saveCtx, saveCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		saveErr := m.secrets.UpdateExisting(saveCtx, key, tok.RefreshToken)
		saveCancel()
		if saveErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, &netx.StageError{Stage: netx.StageAuth, Message: "保存刷新令牌失败", Err: saveErr}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return tok, nil
}
