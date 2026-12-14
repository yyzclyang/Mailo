package macos

import (
	"errors"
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
