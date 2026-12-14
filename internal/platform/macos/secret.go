package macos

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
)

// ErrSecretNotFound is returned when no secret exists for the requested key.
var ErrSecretNotFound = errors.New("secret not found")

// SecretStore abstracts credential storage (macOS Keychain in production, in-memory in tests).
type SecretStore interface {
	Get(account string) (string, error)
	Set(account, secret string) error
	Delete(account string) error
}

// Key helpers for namespacing secrets cleanly inside Keychain.
func AccountPasswordKey(accountID string) string {
	return "account:" + accountID + ":password"
}

func AccountRefreshTokenKey(accountID string) string {
	return "account:" + accountID + ":refresh_token"
}

func ProxyPasswordKey(proxyID string) string {
	return "proxy:" + proxyID + ":password"
}

// ProxyEndpointPasswordKey binds a proxy password to both proxyID and normalized endpoint URL
// so changing a proxy's host/port/scheme can never leak the previous proxy's password.
func ProxyEndpointPasswordKey(proxyID, rawURL string) string {
	norm := strings.ToLower(strings.TrimSpace(rawURL))
	sum := sha256.Sum256([]byte(norm))
	return "proxy:" + proxyID + ":" + hex.EncodeToString(sum[:8]) + ":password"
}

// MemorySecretStore is an in-memory SecretStore used by unit tests.
type MemorySecretStore struct {
	mu   sync.RWMutex
	data map[string]string
}

func NewMemorySecretStore() *MemorySecretStore {
	return &MemorySecretStore{data: make(map[string]string)}
}

func (m *MemorySecretStore) Get(account string) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	v, ok := m.data[account]
	if !ok {
		return "", ErrSecretNotFound
	}
	return v, nil
}

func (m *MemorySecretStore) Set(account, secret string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[account] = secret
	return nil
}

func (m *MemorySecretStore) Delete(account string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, account)
	return nil
}
