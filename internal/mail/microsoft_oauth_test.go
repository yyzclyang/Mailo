package mail

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mailo/internal/netx"
	"mailo/internal/platform/macos"
)

func TestMicrosoftDeviceCodeCoalescedRefreshAndInvalidGrantIsolation(t *testing.T) {
	var pollAttempts atomic.Int32
	var refreshCalls atomic.Int32
	var failRefresh atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.URL.Path {
		case "/devicecode":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "dev-code-123",
				"user_code":        "ABCD-1234",
				"verification_uri": "https://microsoft.com/devicelogin",
				"expires_in":       60,
				"interval":         1,
			})
		case "/token":
			grant := r.Form.Get("grant_type")
			if grant == "urn:ietf:params:oauth:grant-type:device_code" {
				if pollAttempts.Add(1) == 1 {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]string{"error": "authorization_pending"})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "initial-access-token",
					"refresh_token": "refresh-token-v1",
					"expires_in":    1, // immediately near expiry to test refresh
				})
				return
			}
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
		ClientID:      "test-public-client-id",
		DeviceCodeURL: srv.URL + "/devicecode",
		TokenURL:      srv.URL + "/token",
	}
	dialer := netx.NewDialer()
	policy := netx.Policy{Mode: netx.ModeDirect}

	// 1. Device code challenge + poll (pending -> issued).
	ch, err := StartDeviceCodeFlow(context.Background(), dialer, policy, cfg)
	if err != nil {
		if strings.Contains(err.Error(), "operation not permitted") {
			t.Skip("sandbox blocks local TCP connect; run outside sandbox for full OAuth test")
		}
		t.Fatalf("StartDeviceCodeFlow: %v", err)
	}
	if ch.UserCode != "ABCD-1234" {
		t.Fatalf("unexpected user code: %+v", ch)
	}
	ch.Interval = 0 // speed up test poll
	tok, err := PollDeviceCodeToken(context.Background(), dialer, policy, cfg, ch)
	if err != nil {
		t.Fatalf("PollDeviceCodeToken: %v", err)
	}
	if tok.AccessToken != "initial-access-token" || tok.RefreshToken != "refresh-token-v1" {
		t.Fatalf("unexpected token set: %+v", tok)
	}

	// 2. Concurrent requests hitting expired access token must coalesce into ONE refresh call!
	secrets := macos.NewMemorySecretStore()
	mgr := NewOAuthTokenManager(dialer, secrets, cfg)
	if err := mgr.SetInitialTokens("acc-ms", *tok); err != nil {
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

	// 3. Revoked refresh token returns ErrReauthRequired for that account only.
	failRefresh.Store(true)
	mgr.ClearMemoryToken("acc-ms")
	_, err = mgr.AccessToken(context.Background(), "acc-ms", policy)
	if !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("expected ErrReauthRequired on invalid_grant, got %v", err)
	}
}

func TestOAuthTokenManagerPerAccountClientID(t *testing.T) {
	var seenClientID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		seenClientID = r.FormValue("client_id")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "tok-for-" + seenClientID,
			"refresh_token": "rot-" + seenClientID,
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	secrets := macos.NewMemorySecretStore()
	_ = secrets.Set(macos.AccountRefreshTokenKey("acc-1"), "ref-1")
	_ = secrets.Set(macos.AccountRefreshTokenKey("acc-2"), "ref-2")

	// Empty default ClientID simulates app restart without MAILO_MS_CLIENT_ID env var.
	mgr := NewOAuthTokenManager(netx.NewDialer(), secrets, MicrosoftOAuthConfig{
		TokenURL: srv.URL,
	})
	policy := netx.Policy{Mode: netx.ModeDirect}

	tok1, err := mgr.AccessTokenForClient(context.Background(), "acc-1", policy, "client-A")
	if err != nil {
		if strings.Contains(err.Error(), "operation not permitted") {
			t.Skip("sandbox blocks local TCP connect")
		}
		t.Fatalf("AccessTokenForClient acc-1: %v", err)
	}
	if tok1 != "tok-for-client-A" {
		t.Fatalf("unexpected tok1: %q", tok1)
	}

	tok2, err := mgr.AccessTokenForClient(context.Background(), "acc-2", policy, "client-B")
	if err != nil {
		t.Fatalf("AccessTokenForClient acc-2: %v", err)
	}
	if tok2 != "tok-for-client-B" {
		t.Fatalf("unexpected tok2: %q", tok2)
	}

	// acc-1's cached token must still be intact (never clobbered by adding acc-2).
	tok1Again, err := mgr.AccessTokenForClient(context.Background(), "acc-1", policy, "client-A")
	if err != nil || tok1Again != "tok-for-client-A" {
		t.Fatalf("expected acc-1 cached token preserved, got %q err=%v", tok1Again, err)
	}
}
