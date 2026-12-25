package mail

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"mailo/internal/netx"
	"mailo/internal/platform/macos"
)

func testGoogleClient(t *testing.T) OAuthConfig {
	t.Helper()
	original := googleClient
	t.Cleanup(func() { googleClient = original })
	googleClient = googleDesktopClient{}
	if _, err := GoogleOAuthConfig(); err == nil || GoogleOAuthAvailable() {
		t.Fatal("没有配置时不应启用 Google 登录")
	}
	googleClient = googleDesktopClient{ID: "test", Secret: "fake"}
	cfg, err := GoogleOAuthConfig()
	if err != nil || cfg.TokenURL != "https://oauth2.googleapis.com/token" {
		t.Fatal("未使用固定的 Google 令牌端点")
	}
	return cfg
}

func TestGoogleBrowserLogin(t *testing.T) {
	cfg := testGoogleClient(t)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path == "/userinfo" {
			if r.Header.Get("Authorization") != "Bearer access" {
				t.Error("未使用当前访问令牌核对邮箱")
			}
			fmt.Fprint(w, `{"email":"a@gmail.com","email_verified":true}`)
			return
		}
		if r.FormValue("client_id") != "test" || r.FormValue("client_secret") != "fake" ||
			r.FormValue("grant_type") != "authorization_code" || r.FormValue("code") != "demo" ||
			r.FormValue("code_verifier") == "" || !strings.HasPrefix(r.FormValue("redirect_uri"), "http://localhost:") {
			t.Error("授权码交换参数不正确")
		}
		fmt.Fprint(w, `{"access_token":"access","refresh_token":"refresh","expires_in":3600}`)
	}))
	defer srv.Close()
	cfg.TokenURL, cfg.userInfoURL = srv.URL, srv.URL+"/userinfo"
	d := netx.NewDialer()
	login := func(email string, policy netx.Policy) (*OAuthTokenSet, error) {
		t.Helper()
		s, err := StartPKCEAuthSession(cfg, email)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		u, err := url.Parse(s.AuthURL)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		if u.Host != "accounts.google.com" || q.Get("scope") != "https://mail.google.com/ openid email" ||
			q.Get("access_type") != "offline" || q.Get("prompt") != "consent" || q.Has("client_secret") ||
			q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") != pkceS256Challenge(s.CodeVerifier) ||
			q.Get("state") == "" || q.Get("login_hint") != email {
			t.Fatal("浏览器授权参数错误")
		}
		for _, state := range []string{"bad", q.Get("state")} {
			resp, err := http.Get(s.RedirectURI + "?code=demo&state=" + state)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if (resp.StatusCode == 400) != (state == "bad") {
				t.Fatal("回调状态校验失败")
			}
		}
		return s.WaitAndExchange(t.Context(), d, policy)
	}
	broken := netx.Policy{Mode: netx.ModeCustom, Proxy: &netx.ProxyConfig{RawURL: "http://127.0.0.1:0"}}
	if _, err := login("a@gmail.com", broken); err == nil || requests.Load() != 0 {
		t.Fatal("代理失败时不应直连")
	}
	direct := netx.Policy{Mode: netx.ModeDirect}
	if _, err := login("b@gmail.com", direct); err == nil {
		t.Fatal("选错账号仍通过授权")
	}
	tok, err := login("a@gmail.com", direct)
	if err != nil || tok.RefreshToken != "refresh" || tok.AccessToken != "access" {
		t.Fatalf("授权失败：%v", err)
	}
}

func TestGoogleRefreshIsolationAndRecovery(t *testing.T) {
	cfg := testGoogleClient(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.FormValue("grant_type") != "refresh_token" || r.FormValue("client_secret") != "fake" || r.FormValue("client_id") != "test" {
			t.Error("刷新参数错误")
		}
		switch r.FormValue("refresh_token") {
		case "a":
			if n == 1 {
				w.WriteHeader(503)
				fmt.Fprint(w, `{"error":"invalid_grant"}`)
				return
			}
			fmt.Fprint(w, `{"access_token":"a1","expires_in":3600}`)
		case "b":
			fmt.Fprint(w, `{"access_token":"b1","refresh_token":"b2"}`)
		case "b2":
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":"invalid_grant"}`)
		default:
			t.Error("账户使用了错误的刷新令牌")
		}
	}))
	defer srv.Close()
	cfg.TokenURL = srv.URL
	vault := macos.NewMemorySecretStore()
	m := NewOAuthTokenManager(netx.NewDialer(), vault, MicrosoftOAuthConfig{TokenURL: "http://127.0.0.1:0"})
	for _, id := range []string{"a", "b"} {
		if err := m.SetInitialTokens(id, OAuthTokenSet{AccessToken: "old", RefreshToken: id, ExpiresAt: time.Now().Add(15 * time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	direct := netx.Policy{Mode: netx.ModeDirect}
	get := func(id string) (string, error) { return m.GmailAccessToken(t.Context(), id, direct) }
	for _, id := range []string{"a", "b"} {
		var hits atomic.Int32
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect || r.Host != "oauth2.googleapis.com:443" {
				t.Error("刷新请求未连接 Google 令牌端点")
			}
			hits.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		}))
		policy := netx.Policy{Mode: netx.ModeCustom, Proxy: &netx.ProxyConfig{RawURL: proxy.URL}}
		_, err := m.GmailAccessToken(t.Context(), id, policy)
		proxy.Close()
		if err == nil || errors.Is(err, ErrReauthRequired) || hits.Load() != 1 {
			t.Fatal("账户未使用指定代理或错误触发重新授权")
		}
	}
	m.googleConfig = func() (OAuthConfig, error) { return cfg, nil }
	if _, err := get("a"); err == nil || errors.Is(err, ErrReauthRequired) {
		t.Fatal("服务中断被误判为授权失效")
	}
	for _, id := range []string{"b", "a"} {
		if token, err := get(id); err != nil || token != id+"1" {
			t.Fatalf("账户 %s 刷新失败：%v", id, err)
		}
	}
	if old, _ := vault.Get(macos.AccountRefreshTokenKey("a")); old != "a" {
		t.Fatal("刷新响应缺少新令牌时未保留原值")
	}
	m.ClearMemoryToken("b")
	if _, err := get("b"); !errors.Is(err, ErrReauthRequired) {
		t.Fatal("未使用轮换令牌或未识别授权撤销")
	}
	if token, err := get("a"); err != nil || token != "a1" || calls.Load() != 4 {
		t.Fatal("另一个账户的授权失效影响了当前缓存")
	}
	tok := &OAuthTokenSet{AccessToken: "new", RefreshToken: "new-refresh", ExpiresAt: time.Now().Add(time.Hour)}
	if err := m.ReplaceLogin(t.Context(), "b", tok, func(ctx context.Context) error {
		return vault.UpdateExisting(ctx, macos.AccountRefreshTokenKey("b"), tok.RefreshToken)
	}); err != nil {
		t.Fatal(err)
	}
	if token, err := m.GmailAccessToken(t.Context(), "b", direct); err != nil || token != "new" {
		t.Fatal("重新授权后未使用新访问令牌")
	}
	if v, _ := vault.Get(macos.AccountRefreshTokenKey("b")); v != "new-refresh" {
		t.Fatal("重新授权后未保存新刷新令牌")
	}
	if err := m.ReplaceLogin(t.Context(), "b", nil, func(context.Context) error { return errors.New("保存失败") }); err == nil || m.cached["b"].AccessToken != "new" {
		t.Fatal("切换失败后应保留旧的访问令牌")
	}
	if err := m.ReplaceLogin(t.Context(), "b", nil, func(context.Context) error { return vault.Delete(macos.AccountRefreshTokenKey("b")) }); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.cached["b"]; ok || m.cached["a"].AccessToken != "a1" {
		t.Fatal("切换到密码时未单独清除该账户的访问令牌")
	}
}

type delayedTokenStore struct {
	*macos.MemorySecretStore
	saved, resume chan struct{}
}

func (s *delayedTokenStore) UpdateExisting(ctx context.Context, name, value string) error {
	if err := s.MemorySecretStore.UpdateExisting(ctx, name, value); err != nil {
		return err
	}
	close(s.saved)
	<-s.resume
	return nil
}

func TestPauseDuringGoogleRefresh(t *testing.T) {
	cfg := testGoogleClient(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"access_token":"late","refresh_token":"rotated","expires_in":3600}`)
	}))
	defer srv.Close()
	cfg.TokenURL = srv.URL
	vault := &delayedTokenStore{macos.NewMemorySecretStore(), make(chan struct{}), make(chan struct{})}
	if err := vault.Set(macos.AccountRefreshTokenKey("a"), "old"); err != nil {
		t.Fatal(err)
	}
	m := NewOAuthTokenManager(netx.NewDialer(), vault, MicrosoftOAuthConfig{})
	m.googleConfig = func() (OAuthConfig, error) { return cfg, nil }
	m.CacheAccessToken("b", OAuthTokenSet{AccessToken: "other", ExpiresAt: time.Now().Add(time.Hour)})
	done := make(chan error, 1)
	go func() {
		_, err := m.GmailAccessToken(t.Context(), "a", netx.Policy{Mode: netx.ModeDirect})
		done <- err
	}()
	select {
	case <-vault.saved:
	case err := <-done:
		t.Fatalf("未等到刷新令牌写入：%v", err)
	case <-time.After(5 * time.Second):
		close(vault.resume)
		t.Fatal("等待刷新令牌写入超时")
	}
	m.ClearMemoryToken("a")
	close(vault.resume)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("暂停未取消刷新：%v", err)
	}
	if _, ok := m.cached["a"]; ok || m.cached["b"].AccessToken != "other" {
		t.Fatal("暂停后迟到的刷新写回缓存，或误清了其他账户的缓存")
	}
}

func TestResumeDuringCanceledRefreshDoesNotReuseCancel(t *testing.T) {
	cfg := testGoogleClient(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			fmt.Fprint(w, `{"access_token":"stale","refresh_token":"rotated","expires_in":3600}`)
			return
		}
		if r.FormValue("refresh_token") != "rotated" {
			t.Errorf("恢复后的刷新未使用最新刷新令牌，got %q", r.FormValue("refresh_token"))
		}
		fmt.Fprint(w, `{"access_token":"fresh","expires_in":3600}`)
	}))
	defer srv.Close()
	cfg.TokenURL = srv.URL

	vault := &delayedTokenStore{macos.NewMemorySecretStore(), make(chan struct{}), make(chan struct{})}
	if err := vault.Set(macos.AccountRefreshTokenKey("a"), "old"); err != nil {
		t.Fatal(err)
	}
	m := NewOAuthTokenManager(netx.NewDialer(), vault, MicrosoftOAuthConfig{})
	m.googleConfig = func() (OAuthConfig, error) { return cfg, nil }

	firstErr := make(chan error, 1)
	go func() {
		_, err := m.GmailAccessToken(t.Context(), "a", netx.Policy{Mode: netx.ModeDirect})
		firstErr <- err
	}()
	select {
	case <-vault.saved:
	case err := <-firstErr:
		t.Fatalf("未等到旧刷新进入收尾：%v", err)
	case <-time.After(5 * time.Second):
		close(vault.resume)
		t.Fatal("等待旧刷新超时")
	}

	// 暂停账户取消旧刷新，在其释放 inflight 前立即恢复并发起新请求。
	m.ClearMemoryToken("a")
	type result struct {
		tok string
		err error
	}
	resumed := make(chan result, 1)
	go func() {
		tok, err := m.GmailAccessToken(t.Context(), "a", netx.Policy{Mode: netx.ModeDirect})
		resumed <- result{tok, err}
	}()
	// 确保新请求已观察到旧 inflight 后再放行旧请求退出。
	time.Sleep(20 * time.Millisecond)
	close(vault.resume)

	if err := <-firstErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("旧刷新应被取消，实际得到：%v", err)
	}
	got := <-resumed
	if got.err != nil || got.tok != "fresh" {
		t.Fatalf("快速恢复后不应继承旧取消结果：tok=%q err=%v", got.tok, got.err)
	}
	if calls.Load() != 2 {
		t.Fatalf("期望发起 2 次串行刷新，实际 %d 次", calls.Load())
	}
}

func TestReplaceLoginCommittedBeforeCancelSucceedsAndClearsCache(t *testing.T) {
	m := NewOAuthTokenManager(netx.NewDialer(), macos.NewMemorySecretStore(), MicrosoftOAuthConfig{})
	m.CacheAccessToken("b", OAuthTokenSet{AccessToken: "other", ExpiresAt: time.Now().Add(time.Hour)})

	// 场景 1：切到新 OAuth 令牌，事务已提交后上下文恰好取消。
	m.CacheAccessToken("a", OAuthTokenSet{AccessToken: "old-access", ExpiresAt: time.Now().Add(time.Hour)})
	ctx, cancel := context.WithCancel(t.Context())
	newTok := &OAuthTokenSet{AccessToken: "new-access", RefreshToken: "new-refresh", ExpiresAt: time.Now().Add(time.Hour)}
	if err := m.ReplaceLogin(ctx, "a", newTok, func(context.Context) error {
		cancel()
		return nil
	}); err != nil {
		t.Fatalf("事务已提交后不应被取消覆盖为失败：%v", err)
	}
	if _, ok := m.cached["a"]; ok {
		t.Fatal("上下文取消后不应发布新缓存，也不应保留旧缓存")
	}
	if m.cached["b"].AccessToken != "other" {
		t.Fatal("误清了其他账户的缓存")
	}

	// 场景 2：切回密码登录，事务已提交后账户恰好被暂停。
	m.CacheAccessToken("a", OAuthTokenSet{AccessToken: "old-access", ExpiresAt: time.Now().Add(time.Hour)})
	if err := m.ReplaceLogin(t.Context(), "a", nil, func(context.Context) error {
		m.ClearMemoryToken("a")
		return nil
	}); err != nil {
		t.Fatalf("切回密码已提交后不应被暂停覆盖为失败：%v", err)
	}
	if _, ok := m.cached["a"]; ok {
		t.Fatal("切回密码后旧缓存未清除")
	}
}

func TestOAuthTokenManagerRejectAccessToken(t *testing.T) {
	m := NewOAuthTokenManager(netx.NewDialer(), macos.NewMemorySecretStore(), MicrosoftOAuthConfig{})
	m.CacheAccessToken("acc-1", OAuthTokenSet{AccessToken: "tok-new", ExpiresAt: time.Now().Add(time.Hour)})

	// 不匹配的旧令牌不得误清已刷新的新令牌
	m.RejectAccessToken("acc-1", "tok-old")
	if got := m.cached["acc-1"].AccessToken; got != "tok-new" {
		t.Fatalf("mismatched RejectAccessToken cleared newer token: %q", got)
	}

	// 匹配时准确清除该账户缓存，不影响其他账户
	m.CacheAccessToken("acc-2", OAuthTokenSet{AccessToken: "tok-other", ExpiresAt: time.Now().Add(time.Hour)})
	m.RejectAccessToken("acc-1", "tok-new")
	if _, ok := m.cached["acc-1"]; ok {
		t.Fatal("matching RejectAccessToken should evict cached token")
	}
	if m.cached["acc-2"].AccessToken != "tok-other" {
		t.Fatal("RejectAccessToken affected another account")
	}
}
