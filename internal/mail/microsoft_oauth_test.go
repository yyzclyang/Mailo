package mail

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mailo/internal/netx"
	"mailo/internal/platform/macos"
)

func TestMicrosoftCoalescedRefreshAndInvalidGrantIsolation(t *testing.T) {
	var refreshCalls atomic.Int32
	var failRefresh atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.URL.Path {
		case "/token":
			grant := r.Form.Get("grant_type")
			if grant == "refresh_token" {
				refreshCalls.Add(1)
				time.Sleep(60 * time.Millisecond) // allow concurrent callers to coalesce!
				if failRefresh.Load() {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]string{
						"error":             "invalid_grant",
						"error_description": "refresh token revoked",
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "refreshed-access-token",
					"refresh_token": "refresh-token-v2",
					"expires_in":    3600,
				})
			}
		}
	}))
	defer srv.Close()

	cfg := MicrosoftOAuthConfig{
		TokenURL: srv.URL + "/token",
	}
	dialer := netx.NewDialer()
	policy := netx.Policy{Mode: netx.ModeDirect}

	secrets := macos.NewMemorySecretStore()
	mgr := NewOAuthTokenManager(dialer, secrets, cfg)
	if err := mgr.SetInitialTokens("acc-ms", OAuthTokenSet{RefreshToken: "refresh-token-v1"}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	results := make([]string, 5)
	errs := make([]error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = mgr.AccessToken(context.Background(), "acc-ms", policy)
		}(i)
	}
	wg.Wait()

	for i := 0; i < 5; i++ {
		if errs[i] != nil || results[i] != "refreshed-access-token" {
			t.Fatalf("caller %d got tok=%q err=%v", i, results[i], errs[i])
		}
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("expected 5 concurrent callers to coalesce into 1 refresh call, got %d", got)
	}
	if rot, _ := secrets.Get(macos.AccountRefreshTokenKey("acc-ms")); rot != "refresh-token-v2" {
		t.Fatalf("expected rotated refresh token stored in keychain, got %q", rot)
	}

	// 刷新令牌被撤销时仅要求此账户重新授权。
	failRefresh.Store(true)
	mgr.ClearMemoryToken("acc-ms")
	_, err := mgr.AccessToken(context.Background(), "acc-ms", policy)
	if !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("expected ErrReauthRequired on invalid_grant, got %v", err)
	}
}

func TestOAuthTokenManagerSharedClientIsolatesAccounts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.FormValue("client_id") != microsoftClientID {
			t.Error("刷新令牌未使用内置微软客户端标识")
		}
		refresh := r.FormValue("refresh_token")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "tok-for-" + refresh,
			"refresh_token": "rot-" + refresh,
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	secrets := macos.NewMemorySecretStore()
	_ = secrets.Set(macos.AccountRefreshTokenKey("acc-1"), "ref-1")
	_ = secrets.Set(macos.AccountRefreshTokenKey("acc-2"), "ref-2")

	mgr := NewOAuthTokenManager(netx.NewDialer(), secrets, MicrosoftOAuthConfig{
		TokenURL: srv.URL,
	})
	policy := netx.Policy{Mode: netx.ModeDirect}

	tok1, err := mgr.AccessToken(context.Background(), "acc-1", policy)
	if err != nil {
		if strings.Contains(err.Error(), "operation not permitted") {
			t.Skip("sandbox blocks local TCP connect")
		}
		t.Fatalf("AccessToken acc-1: %v", err)
	}
	if tok1 != "tok-for-ref-1" {
		t.Fatalf("unexpected tok1: %q", tok1)
	}

	tok2, err := mgr.AccessToken(context.Background(), "acc-2", policy)
	if err != nil {
		t.Fatalf("AccessToken acc-2: %v", err)
	}
	if tok2 != "tok-for-ref-2" {
		t.Fatalf("unexpected tok2: %q", tok2)
	}

	// acc-1's cached token must still be intact (never clobbered by adding acc-2).
	tok1Again, err := mgr.AccessToken(context.Background(), "acc-1", policy)
	if err != nil || tok1Again != "tok-for-ref-1" {
		t.Fatalf("expected acc-1 cached token preserved, got %q err=%v", tok1Again, err)
	}
}

func TestMicrosoftPKCEBrowserAuthFlowAndDefaultConfig(t *testing.T) {
	// 1. 验证内置微软公共客户端默认配置与用户提供的 Entra 应用参数一致。
	defaultCfg := MicrosoftOAuthConfig{}
	if got := microsoftClientID; got != "9c203206-e5a1-40d9-a4a7-2e6862a9c7a5" {
		t.Fatalf("unexpected default Microsoft client ID: %q", got)
	}
	if defaultCfg.authorizeURL() != "https://login.microsoftonline.com/common/oauth2/v2.0/authorize" {
		t.Fatalf("unexpected authorize URL: %q", defaultCfg.authorizeURL())
	}
	if defaultCfg.tokenURL() != "https://login.microsoftonline.com/common/oauth2/v2.0/token" {
		t.Fatalf("unexpected token URL: %q", defaultCfg.tokenURL())
	}
	if defaultCfg.redirectBase() != "http://localhost" {
		t.Fatalf("unexpected redirect base: %q", defaultCfg.redirectBase())
	}
	if defaultCfg.scope() != "https://outlook.office.com/IMAP.AccessAsUser.All offline_access" {
		t.Fatalf("unexpected scope: %q", defaultCfg.scope())
	}

	// 2. 端到端验证 PKCE S256 授权码回环回调、state 防伪造、无 client_secret 换取令牌。
	var gotGrant, gotClientID, gotCode, gotVerifier, gotRedirect, gotSecret string
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotGrant = r.FormValue("grant_type")
		gotClientID = r.FormValue("client_id")
		gotCode = r.FormValue("code")
		gotVerifier = r.FormValue("code_verifier")
		gotRedirect = r.FormValue("redirect_uri")
		gotSecret = r.FormValue("client_secret")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "pkce-access-token",
			"refresh_token": "pkce-refresh-token",
			"expires_in":    3600,
		})
	}))
	defer tokenSrv.Close()

	cfg := MicrosoftOAuthConfig{
		TokenURL: tokenSrv.URL,
	}
	sess, err := StartPKCEAuthSession(cfg, "demo@outlook.com")
	if err != nil {
		if strings.Contains(err.Error(), "operation not permitted") {
			t.Skip("sandbox blocks local TCP listen")
		}
		t.Fatalf("StartPKCEAuthSession: %v", err)
	}
	defer sess.Close()

	parsedAuth, err := url.Parse(sess.AuthURL)
	if err != nil {
		t.Fatalf("invalid AuthURL: %v", err)
	}
	aq := parsedAuth.Query()
	if aq.Get("client_id") != microsoftClientID {
		t.Fatalf("expected built-in client_id, got %q", aq.Get("client_id"))
	}
	if aq.Get("response_type") != "code" || aq.Get("code_challenge_method") != "S256" {
		t.Fatalf("unexpected PKCE params: response_type=%q method=%q", aq.Get("response_type"), aq.Get("code_challenge_method"))
	}
	if aq.Get("code_challenge") != pkceS256Challenge(sess.CodeVerifier) {
		t.Fatalf("code_challenge does not match SHA256(code_verifier)")
	}
	if aq.Get("login_hint") != "demo@outlook.com" {
		t.Fatalf("expected login_hint=demo@outlook.com, got %q", aq.Get("login_hint"))
	}
	if !strings.HasPrefix(sess.RedirectURI, "http://localhost:") {
		t.Fatalf("expected dynamic localhost redirect URI, got %q", sess.RedirectURI)
	}

	// 启动异步等待并模拟浏览器先发错误 state（应返回 400 且不终止会话），再发合法回调。
	type resPair struct {
		tok *OAuthTokenSet
		err error
	}
	done := make(chan resPair, 1)
	go func() {
		tok, err := sess.WaitAndExchange(context.Background(), netx.NewDialer(), netx.Policy{Mode: netx.ModeDirect})
		done <- resPair{tok, err}
	}()

	badResp, err := http.Get(sess.RedirectURI + "?code=bad&state=wrong-state")
	if err != nil {
		if strings.Contains(err.Error(), "operation not permitted") {
			t.Skip("sandbox blocks local TCP connect")
		}
		t.Fatalf("bad state callback GET failed: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on state mismatch, got %d", badResp.StatusCode)
	}

	okResp, err := http.Get(sess.RedirectURI + "?code=auth-code-xyz&state=" + url.QueryEscape(sess.State))
	if err != nil {
		t.Fatalf("valid callback GET failed: %v", err)
	}
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on valid callback, got %d", okResp.StatusCode)
	}

	res := <-done
	if res.err != nil {
		t.Fatalf("WaitAndExchange failed: %v", res.err)
	}
	if res.tok.AccessToken != "pkce-access-token" || res.tok.RefreshToken != "pkce-refresh-token" {
		t.Fatalf("unexpected token set: %+v", res.tok)
	}
	if gotGrant != "authorization_code" || gotClientID != microsoftClientID || gotCode != "auth-code-xyz" ||
		gotVerifier != sess.CodeVerifier || gotRedirect != sess.RedirectURI || gotSecret != "" {
		t.Fatalf("unexpected token exchange form: grant=%q cid=%q code=%q verifierMatch=%v redirect=%q secret=%q",
			gotGrant, gotClientID, gotCode, gotVerifier == sess.CodeVerifier, gotRedirect, gotSecret)
	}

	// 3. 验证用户拒绝授权回调返回 ErrMicrosoftAuthDeclined。
	sessDecline, err := StartPKCEAuthSession(cfg, "")
	if err != nil {
		t.Fatalf("StartPKCEAuthSession decline: %v", err)
	}
	defer sessDecline.Close()
	declineDone := make(chan error, 1)
	go func() {
		_, err := sessDecline.WaitAndExchange(context.Background(), netx.NewDialer(), netx.Policy{Mode: netx.ModeDirect})
		declineDone <- err
	}()
	respDec, err := http.Get(sessDecline.RedirectURI + "?error=access_denied&state=" + url.QueryEscape(sessDecline.State))
	if err != nil {
		t.Fatalf("decline callback GET failed: %v", err)
	}
	_ = respDec.Body.Close()
	if err := <-declineDone; !errors.Is(err, ErrMicrosoftAuthDeclined) {
		t.Fatalf("expected ErrMicrosoftAuthDeclined, got %v", err)
	}
}
