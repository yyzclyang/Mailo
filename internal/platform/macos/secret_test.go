package macos

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestMemorySecretStoreAndKeyHelpers(t *testing.T) {
	store := NewMemorySecretStore()

	if _, err := store.Get("missing"); !errors.Is(err, ErrSecretNotFound) {
		t.Fatalf("expected ErrSecretNotFound, got %v", err)
	}
	if err := store.UpdateExisting(context.Background(), "missing", "v1"); !errors.Is(err, ErrSecretNotFound) {
		t.Fatalf("expected ErrSecretNotFound on UpdateExisting, got %v", err)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := store.GetContext(canceled, "k"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from GetContext, got %v", err)
	}

	if err := store.Set("k", "v1"); err != nil {
		t.Fatalf("Set failed: %v", err)
	}
	if err := store.UpdateExisting(canceled, "k", "v2"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from UpdateExisting, got %v", err)
	}
	if got, err := store.GetContext(context.Background(), "k"); err != nil || got != "v1" {
		t.Fatalf("GetContext got %q err=%v", got, err)
	}
	if err := store.UpdateExisting(context.Background(), "k", "v2"); err != nil {
		t.Fatalf("UpdateExisting failed: %v", err)
	}
	if got, err := store.Get("k"); err != nil || got != "v2" {
		t.Fatalf("Get after update got %q err=%v", got, err)
	}
	if err := store.Delete("k"); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if _, err := store.Get("k"); !errors.Is(err, ErrSecretNotFound) {
		t.Fatalf("expected ErrSecretNotFound after delete, got %v", err)
	}

	if msg := CredentialErrorMessage(ErrSecretNotFound); !strings.Contains(msg, "未找到账户凭据") {
		t.Fatalf("unexpected not-found message: %q", msg)
	}
	if msg := CredentialErrorMessage(errors.New("denied")); !strings.Contains(msg, "denied") {
		t.Fatalf("unexpected generic error message: %q", msg)
	}

	if got := AccountPasswordKey("a1"); got != "account:a1:password" {
		t.Fatalf("unexpected AccountPasswordKey: %q", got)
	}
	if got := AccountRefreshTokenKey("a1"); got != "account:a1:refresh_token" {
		t.Fatalf("unexpected AccountRefreshTokenKey: %q", got)
	}
	if got := ProxyPasswordKey("p1"); got != "proxy:p1:password" {
		t.Fatalf("unexpected ProxyPasswordKey: %q", got)
	}

	// ProxyEndpointPasswordKey 对大小写/空白归一化，但不同端点必须产生不同键以防凭据串用
	k1 := ProxyEndpointPasswordKey("p1", "  HTTP://Proxy.Example.com:8080 ")
	k2 := ProxyEndpointPasswordKey("p1", "http://proxy.example.com:8080")
	k3 := ProxyEndpointPasswordKey("p1", "http://evil.example.com:8080")
	if k1 != k2 {
		t.Fatalf("expected normalized endpoint keys to match: %q vs %q", k1, k2)
	}
	if k1 == k3 {
		t.Fatalf("expected different endpoints to yield different keys: %q", k1)
	}
}
