package mail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"mailo/internal/netx"
	"mailo/internal/platform/macos"
)

const (
	DefaultMicrosoftDeviceCodeURL = "https://login.microsoftonline.com/common/oauth2/v2.0/devicecode"
	DefaultMicrosoftTokenURL      = "https://login.microsoftonline.com/common/oauth2/v2.0/token"
	MicrosoftIMAPScope            = "https://outlook.office.com/IMAP.AccessAsUser.All offline_access"
)

// DefaultMicrosoftClientID can be injected at build time via -ldflags
// or overridden at runtime with MAILO_MS_CLIENT_ID / Settings UI.
var DefaultMicrosoftClientID = ""

// ErrReauthRequired indicates the Microsoft refresh token is invalid/revoked and the user
// must sign in again for this specific account.
var ErrReauthRequired = errors.New("微软授权已失效，请重新登录该账户")

// ErrDeviceAuthDeclined indicates the user declined authorization in the browser.
var ErrDeviceAuthDeclined = errors.New("用户已拒绝微软授权")

// ErrDeviceAuthExpired indicates the one-time device code expired before completion.
var ErrDeviceAuthExpired = errors.New("一次性授权代码已过期，请重新获取")

// MicrosoftOAuthConfig configures endpoints and public client ID for Microsoft OAuth 2.0.
type MicrosoftOAuthConfig struct {
	ClientID      string
	DeviceCodeURL string
	TokenURL      string
	Scope         string
}

// EffectiveClientID resolves ClientID from config, env, or build-time default.
func (c MicrosoftOAuthConfig) EffectiveClientID() string {
	if s := strings.TrimSpace(c.ClientID); s != "" {
		return s
	}
	if s := strings.TrimSpace(os.Getenv("MAILO_MS_CLIENT_ID")); s != "" {
		return s
	}
	return strings.TrimSpace(DefaultMicrosoftClientID)
}

func (c MicrosoftOAuthConfig) deviceCodeURL() string {
	if c.DeviceCodeURL != "" {
		return c.DeviceCodeURL
	}
	return DefaultMicrosoftDeviceCodeURL
}

func (c MicrosoftOAuthConfig) tokenURL() string {
	if c.TokenURL != "" {
		return c.TokenURL
	}
	return DefaultMicrosoftTokenURL
}

func (c MicrosoftOAuthConfig) scope() string {
	if c.Scope != "" {
		return c.Scope
	}
	return MicrosoftIMAPScope
}

// DeviceCodeChallenge holds the verification URI and one-time user code returned by Microsoft.
type DeviceCodeChallenge struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
	Message         string `json:"message"`
	ExpiresAt       time.Time
}

// OAuthTokenSet holds an in-memory access token and its Keychain-bound refresh token.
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

// StartDeviceCodeFlow initiates Microsoft OAuth 2.0 Device Code authorization using the
// account's exact network policy (never bypassing proxy).
func StartDeviceCodeFlow(ctx context.Context, dialer *netx.Dialer, policy netx.Policy, cfg MicrosoftOAuthConfig) (*DeviceCodeChallenge, error) {
	clientID := cfg.EffectiveClientID()
	if clientID == "" {
		return nil, &netx.StageError{
			Stage:   netx.StageConfig,
			Message: "尚未配置微软公共客户端 ID（请设置 MAILO_MS_CLIENT_ID 或在表单填写已注册的应用 ID）",
		}
	}

	client := dialer.NewHTTPClient(policy, 20*time.Second)
	form := url.Values{
		"client_id": {clientID},
		"scope":     {cfg.scope()},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.deviceCodeURL(), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := client.Do(req)
	if err != nil {
		return nil, &netx.StageError{Stage: netx.StageProxy, Message: fmt.Sprintf("请求微软设备代码失败: %v", err), Err: err}
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode != http.StatusOK {
		var errResp oauthTokenResponse
		_ = json.Unmarshal(body, &errResp)
		msg := errResp.ErrorDescription
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return nil, &netx.StageError{Stage: netx.StageAuth, Message: "获取微软授权代码失败：" + msg}
	}

	var ch DeviceCodeChallenge
	if err := json.Unmarshal(body, &ch); err != nil || ch.DeviceCode == "" || ch.UserCode == "" {
		return nil, &netx.StageError{Stage: netx.StageAuth, Message: "微软设备代码响应格式无效"}
	}
	if ch.Interval <= 0 {
		ch.Interval = 5
	}
	if ch.ExpiresIn <= 0 {
		ch.ExpiresIn = 900
	}
	ch.ExpiresAt = time.Now().Add(time.Duration(ch.ExpiresIn) * time.Second)
	return &ch, nil
}

// PollDeviceCodeToken polls Microsoft's token endpoint until the user completes sign-in,
// declines, the code expires, or ctx is canceled.
func PollDeviceCodeToken(ctx context.Context, dialer *netx.Dialer, policy netx.Policy, cfg MicrosoftOAuthConfig, ch *DeviceCodeChallenge) (*OAuthTokenSet, error) {
	clientID := cfg.EffectiveClientID()
	if clientID == "" || ch == nil || ch.DeviceCode == "" {
		return nil, &netx.StageError{Stage: netx.StageConfig, Message: "无效的设备代码状态"}
	}

	client := dialer.NewHTTPClient(policy, 20*time.Second)
	interval := time.Duration(ch.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}

	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !ch.ExpiresAt.IsZero() && time.Now().After(ch.ExpiresAt) {
			return nil, &netx.StageError{Stage: netx.StageAuth, Message: ErrDeviceAuthExpired.Error(), Err: ErrDeviceAuthExpired}
		}

		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}

		form := url.Values{
			"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
			"client_id":   {clientID},
			"device_code": {ch.DeviceCode},
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.tokenURL(), strings.NewReader(form.Encode()))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, &netx.StageError{Stage: netx.StageProxy, Message: fmt.Sprintf("轮询微软令牌失败: %v", err), Err: err}
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()

		var tr oauthTokenResponse
		_ = json.Unmarshal(body, &tr)

		if resp.StatusCode == http.StatusOK && tr.AccessToken != "" {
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

		switch tr.Error {
		case "authorization_pending":
			continue
		case "slow_down":
			interval += 5 * time.Second
			continue
		case "authorization_declined", "access_denied":
			return nil, &netx.StageError{Stage: netx.StageAuth, Message: ErrDeviceAuthDeclined.Error(), Err: ErrDeviceAuthDeclined}
		case "expired_token":
			return nil, &netx.StageError{Stage: netx.StageAuth, Message: ErrDeviceAuthExpired.Error(), Err: ErrDeviceAuthExpired}
		default:
			desc := tr.ErrorDescription
			if desc == "" {
				desc = tr.Error
			}
			if desc == "" {
				desc = fmt.Sprintf("HTTP %d", resp.StatusCode)
			}
			return nil, &netx.StageError{Stage: netx.StageAuth, Message: "微软授权受限或失败：" + desc}
		}
	}
}

type refreshCall struct {
	done  chan struct{}
	token string
	err   error
}

// OAuthTokenManager caches short-lived Microsoft access tokens ONLY in memory, reads/rotates
// refresh tokens in macOS Keychain, and coalesces concurrent refreshes per account.
type OAuthTokenManager struct {
	dialer  *netx.Dialer
	secrets macos.SecretStore
	cfg     MicrosoftOAuthConfig

	mu       sync.Mutex
	cached   map[string]OAuthTokenSet
	inflight map[string]*refreshCall
}

// NewOAuthTokenManager creates a token manager with in-memory access tokens and Keychain refresh tokens.
func NewOAuthTokenManager(dialer *netx.Dialer, secrets macos.SecretStore, cfg MicrosoftOAuthConfig) *OAuthTokenManager {
	return &OAuthTokenManager{
		dialer:   dialer,
		secrets:  secrets,
		cfg:      cfg,
		cached:   make(map[string]OAuthTokenSet),
		inflight: make(map[string]*refreshCall),
	}
}

// SetInitialTokens caches accessToken in memory and persists refreshToken to Keychain.
func (m *OAuthTokenManager) SetInitialTokens(accountID string, tok OAuthTokenSet) error {
	if tok.RefreshToken != "" && m.secrets != nil {
		if err := m.secrets.Set(macos.AccountRefreshTokenKey(accountID), tok.RefreshToken); err != nil {
			return err
		}
	}
	m.mu.Lock()
	m.cached[accountID] = OAuthTokenSet{
		AccessToken: tok.AccessToken,
		ExpiresAt:   tok.ExpiresAt,
	}
	m.mu.Unlock()
	return nil
}

// ClearMemoryToken drops an account's in-memory access token (e.g. on pause or removal).
func (m *OAuthTokenManager) ClearMemoryToken(accountID string) {
	m.mu.Lock()
	delete(m.cached, accountID)
	m.mu.Unlock()
}

// AccessToken returns a valid short-lived access token for accountID using the manager's default client ID.
func (m *OAuthTokenManager) AccessToken(ctx context.Context, accountID string, policy netx.Policy) (string, error) {
	return m.AccessTokenForClient(ctx, accountID, policy, "")
}

// AccessTokenForClient returns a valid short-lived access token for accountID, coalescing concurrent
// refresh requests so at most ONE refresh HTTP call executes per account at a time.
// When clientID is non-empty it takes precedence over the manager's default config/env client ID.
func (m *OAuthTokenManager) AccessTokenForClient(ctx context.Context, accountID string, policy netx.Policy, clientID string) (string, error) {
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

	tok, err := m.doRefresh(ctx, accountID, policy, clientID)

	m.mu.Lock()
	call.token, call.err = tok, err
	close(call.done)
	delete(m.inflight, accountID)
	m.mu.Unlock()

	return tok, err
}

func (m *OAuthTokenManager) doRefresh(ctx context.Context, accountID string, policy netx.Policy, overrideClientID string) (string, error) {
	clientID := strings.TrimSpace(overrideClientID)
	if clientID == "" {
		clientID = m.cfg.EffectiveClientID()
	}
	if clientID == "" {
		return "", &netx.StageError{Stage: netx.StageConfig, Message: "缺少微软公共客户端 ID"}
	}
	if m.secrets == nil {
		return "", ErrReauthRequired
	}
	refreshToken, err := m.secrets.Get(macos.AccountRefreshTokenKey(accountID))
	if err != nil || refreshToken == "" {
		return "", &netx.StageError{Stage: netx.StageAuth, Message: ErrReauthRequired.Error(), Err: ErrReauthRequired}
	}

	client := m.dialer.NewHTTPClient(policy, 20*time.Second)
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {clientID},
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

	if resp.StatusCode != http.StatusOK || tr.AccessToken == "" {
		if tr.Error == "invalid_grant" || tr.Error == "interaction_required" || tr.Error == "invalid_token" {
			m.ClearMemoryToken(accountID)
			return "", &netx.StageError{Stage: netx.StageAuth, Message: ErrReauthRequired.Error(), Err: ErrReauthRequired}
		}
		return "", &netx.StageError{Stage: netx.StageAuth, Message: "刷新微软令牌失败：" + netx.ScrubSecrets(tr.ErrorDescription, refreshToken)}
	}

	if tr.RefreshToken != "" {
		if err := m.secrets.Set(macos.AccountRefreshTokenKey(accountID), tr.RefreshToken); err != nil {
			return "", &netx.StageError{Stage: netx.StageAuth, Message: fmt.Sprintf("保存刷新后的微软令牌失败: %v", err), Err: err}
		}
	}
	exp := tr.ExpiresIn
	if exp <= 0 {
		exp = 3600
	}
	m.mu.Lock()
	m.cached[accountID] = OAuthTokenSet{
		AccessToken: tr.AccessToken,
		ExpiresAt:   time.Now().Add(time.Duration(exp) * time.Second),
	}
	m.mu.Unlock()
	return tr.AccessToken, nil
}
