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
	"strings"
	"sync"
	"time"

	"mailo/internal/netx"
	"mailo/internal/platform/macos"
)

const (
	DefaultMicrosoftAuthorizeURL = "https://login.microsoftonline.com/common/oauth2/v2.0/authorize"
	DefaultMicrosoftTokenURL     = "https://login.microsoftonline.com/common/oauth2/v2.0/token"
	DefaultMicrosoftRedirectBase = "http://localhost"
	MicrosoftIMAPScope           = "https://outlook.office.com/IMAP.AccessAsUser.All offline_access"
)

const microsoftClientID = "9c203206-e5a1-40d9-a4a7-2e6862a9c7a5"

// ErrReauthRequired indicates the Microsoft refresh token is invalid/revoked and the user
// must sign in again for this specific account.
var ErrReauthRequired = errors.New("微软授权已失效，请重新登录该账户")

// ErrMicrosoftAuthDeclined 表示用户在浏览器中拒绝了授权。
var ErrMicrosoftAuthDeclined = errors.New("用户已拒绝微软授权")

// MicrosoftOAuthConfig configures endpoints and public client ID for Microsoft OAuth 2.0.
type MicrosoftOAuthConfig struct {
	AuthorizeURL string
	TokenURL     string
	RedirectBase string
	Scope        string
}

func (c MicrosoftOAuthConfig) authorizeURL() string {
	if c.AuthorizeURL != "" {
		return c.AuthorizeURL
	}
	return DefaultMicrosoftAuthorizeURL
}

func (c MicrosoftOAuthConfig) tokenURL() string {
	if c.TokenURL != "" {
		return c.TokenURL
	}
	return DefaultMicrosoftTokenURL
}

func (c MicrosoftOAuthConfig) redirectBase() string {
	if s := strings.TrimSpace(c.RedirectBase); s != "" {
		return s
	}
	return DefaultMicrosoftRedirectBase
}

func (c MicrosoftOAuthConfig) scope() string {
	if c.Scope != "" {
		return c.Scope
	}
	return MicrosoftIMAPScope
}

type pkceCallbackResult struct {
	code string
	err  error
}

// PKCEAuthSession 通过本地回环地址接收一次微软浏览器登录回调。
type PKCEAuthSession struct {
	AuthURL      string
	RedirectURI  string
	State        string
	CodeVerifier string

	cfg       MicrosoftOAuthConfig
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
func StartPKCEAuthSession(cfg MicrosoftOAuthConfig, loginHint string) (*PKCEAuthSession, error) {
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
			Message: fmt.Sprintf("无效的微软 OAuth 回调地址配置: %q", cfg.redirectBase()),
		}
	}

	ln4, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, &netx.StageError{
			Stage:   netx.StageConfig,
			Message: fmt.Sprintf("启动本地 OAuth 回调监听失败: %v", err),
			Err:     err,
		}
	}
	port := ln4.Addr().(*net.TCPAddr).Port
	listeners := []net.Listener{ln4}
	// macOS 浏览器解析 localhost 时可能优先连接 IPv6 ::1，尽力同端口监听 ::1 避免回退延迟。
	if ln6, err6 := net.Listen("tcp6", fmt.Sprintf("[::1]:%d", port)); err6 == nil {
		listeners = append(listeners, ln6)
	}

	callbackPath := baseURL.Path
	if callbackPath == "" {
		callbackPath = "/"
	}
	redirectURL := &url.URL{
		Scheme: "http",
		Host:   fmt.Sprintf("%s:%d", baseURL.Hostname(), port),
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
			Message: fmt.Sprintf("无效的微软授权端点: %v", err),
			Err:     err,
		}
	}
	q := authEndpoint.Query()
	q.Set("client_id", microsoftClientID)
	q.Set("response_type", "code")
	q.Set("redirect_uri", redirectURI)
	q.Set("response_mode", "query")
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
			errDesc := strings.TrimSpace(rq.Get("error_description"))
			var outErr error
			if errCode == "access_denied" {
				outErr = &netx.StageError{Stage: netx.StageAuth, Message: ErrMicrosoftAuthDeclined.Error(), Err: ErrMicrosoftAuthDeclined}
			} else {
				msg := errDesc
				if msg == "" {
					msg = errCode
				}
				outErr = &netx.StageError{Stage: netx.StageAuth, Message: "微软授权受限或失败：" + msg}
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
			_, _ = io.WriteString(w, renderOAuthCallbackHTML("缺少授权码", "微软回调未返回授权码，请返回 Mailo 重试。", false))
			return
		}

		sess.deliver.Do(func() {
			sess.resultCh <- pkceCallbackResult{code: code}
		})
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, renderOAuthCallbackHTML("授权成功", "已完成微软账户授权，请关闭此标签页并返回 Mailo 查看连接结果。", true))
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
	form := url.Values{
		"client_id":     {microsoftClientID},
		"grant_type":    {"authorization_code"},
		"code":          {res.code},
		"redirect_uri":  {s.RedirectURI},
		"code_verifier": {s.CodeVerifier},
		"scope":         {s.cfg.scope()},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.tokenURL(), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &netx.StageError{
			Stage:   netx.StageProxy,
			Message: netx.ScrubSecrets(fmt.Sprintf("换取微软访问令牌失败: %v", err), res.code, s.CodeVerifier),
			Err:     err,
		}
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	var tr oauthTokenResponse
	_ = json.Unmarshal(body, &tr)

	if resp.StatusCode != http.StatusOK || tr.AccessToken == "" {
		desc := tr.ErrorDescription
		if desc == "" {
			desc = tr.Error
		}
		if desc == "" {
			desc = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return nil, &netx.StageError{
			Stage:   netx.StageAuth,
			Message: "换取微软访问令牌失败：" + netx.ScrubSecrets(desc, res.code, s.CodeVerifier),
		}
	}
	if tr.RefreshToken == "" {
		return nil, &netx.StageError{
			Stage:   netx.StageAuth,
			Message: "微软未返回离线刷新令牌，请确认已授予 offline_access 权限后重试",
		}
	}

	exp := tr.ExpiresIn
	if exp <= 0 {
		exp = 3600
	}
	return &OAuthTokenSet{
		AccessToken:  tr.AccessToken,
		RefreshToken: tr.RefreshToken,
		ExpiresAt:    time.Now().Add(time.Duration(exp) * time.Second),
	}, nil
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

// 微软授权返回的访问令牌与刷新令牌。
type OAuthTokenSet struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
}

type oauthTokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int    `json:"expires_in"`
	TokenType        string `json:"token_type"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

type refreshCall struct {
	done  chan struct{}
	token string
	err   error
}

// 访问令牌只缓存在内存中，同一账户的并发刷新请求合并处理。
type OAuthTokenManager struct {
	dialer  *netx.Dialer
	secrets macos.SecretStore
	cfg     MicrosoftOAuthConfig

	mu       sync.Mutex
	cached   map[string]OAuthTokenSet
	inflight map[string]*refreshCall
}

func NewOAuthTokenManager(dialer *netx.Dialer, secrets macos.SecretStore, cfg MicrosoftOAuthConfig) *OAuthTokenManager {
	return &OAuthTokenManager{
		dialer:   dialer,
		secrets:  secrets,
		cfg:      cfg,
		cached:   make(map[string]OAuthTokenSet),
		inflight: make(map[string]*refreshCall),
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
	m.cached[accountID] = OAuthTokenSet{
		AccessToken: tok.AccessToken,
		ExpiresAt:   tok.ExpiresAt,
	}
	m.mu.Unlock()
}

// ClearMemoryToken drops an account's in-memory access token (e.g. on pause or removal).
func (m *OAuthTokenManager) ClearMemoryToken(accountID string) {
	m.mu.Lock()
	delete(m.cached, accountID)
	m.mu.Unlock()
}

// AccessToken 按账户缓存访问令牌并合并同一账户的并发刷新请求。
func (m *OAuthTokenManager) AccessToken(ctx context.Context, accountID string, policy netx.Policy) (string, error) {
	m.mu.Lock()
	if cur, ok := m.cached[accountID]; ok && cur.AccessToken != "" && time.Until(cur.ExpiresAt) > 60*time.Second {
		m.mu.Unlock()
		return cur.AccessToken, nil
	}
	if call, ok := m.inflight[accountID]; ok {
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-call.done:
			return call.token, call.err
		}
	}

	call := &refreshCall{done: make(chan struct{})}
	m.inflight[accountID] = call
	m.mu.Unlock()

	tok, err := m.doRefresh(ctx, accountID, policy)

	m.mu.Lock()
	call.token, call.err = tok, err
	close(call.done)
	delete(m.inflight, accountID)
	m.mu.Unlock()

	return tok, err
}

func (m *OAuthTokenManager) doRefresh(ctx context.Context, accountID string, policy netx.Policy) (string, error) {
	if m.secrets == nil {
		return "", ErrReauthRequired
	}
	key := macos.AccountRefreshTokenKey(accountID)
	refreshToken, err := m.secrets.GetContext(ctx, key)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err == nil && refreshToken == "" {
		err = macos.ErrSecretNotFound
	}
	if err != nil {
		return "", &netx.StageError{Stage: netx.StageAuth, Message: macos.CredentialErrorMessage(err), Err: err}
	}

	client := m.dialer.NewHTTPClient(policy, 20*time.Second)
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {microsoftClientID},
		"refresh_token": {refreshToken},
		"scope":         {m.cfg.scope()},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.cfg.tokenURL(), strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := client.Do(req)
	if err != nil {
		return "", &netx.StageError{Stage: netx.StageProxy, Message: netx.ScrubSecrets(fmt.Sprintf("刷新微软令牌失败: %v", err), refreshToken), Err: err}
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	var tr oauthTokenResponse
	_ = json.Unmarshal(body, &tr)

	if err := ctx.Err(); err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK || tr.AccessToken == "" {
		if tr.Error == "invalid_grant" || tr.Error == "interaction_required" || tr.Error == "invalid_token" {
			m.ClearMemoryToken(accountID)
			return "", &netx.StageError{Stage: netx.StageAuth, Message: ErrReauthRequired.Error(), Err: ErrReauthRequired}
		}
		return "", &netx.StageError{Stage: netx.StageAuth, Message: "刷新微软令牌失败：" + netx.ScrubSecrets(tr.ErrorDescription, refreshToken)}
	}

	if tr.RefreshToken != "" {
		if err := m.secrets.UpdateExisting(ctx, key, tr.RefreshToken); err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", &netx.StageError{Stage: netx.StageAuth, Message: fmt.Sprintf("保存刷新后的微软令牌失败: %v", err), Err: err}
		}
	}
	exp := tr.ExpiresIn
	if exp <= 0 {
		exp = 3600
	}
	m.mu.Lock()
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		return "", err
	}
	m.cached[accountID] = OAuthTokenSet{
		AccessToken: tr.AccessToken,
		ExpiresAt:   time.Now().Add(time.Duration(exp) * time.Second),
	}
	m.mu.Unlock()
	return tr.AccessToken, nil
}
