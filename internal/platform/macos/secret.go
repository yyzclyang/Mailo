package macos

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
)

// ErrSecretNotFound is returned when no secret exists for the requested key.
var ErrSecretNotFound = errors.New("未找到凭据")

// ErrDuplicateSecret is returned when adding a keychain item that already exists.
var ErrDuplicateSecret = errors.New("钥匙串条目已存在")

func CredentialErrorMessage(err error) string {
	if errors.Is(err, ErrSecretNotFound) {
		return "未找到账户凭据，请重新添加账户"
	}
	return "读取本地凭据失败：" + err.Error()
}

// 统一凭据读写，隔离具体存储方式。
type SecretStore interface {
	Get(account string) (string, error)
	GetContext(ctx context.Context, account string) (string, error)
	Set(account, secret string) error
	UpdateExisting(ctx context.Context, account, secret string) error
	Delete(account string) error
}

// 凭据名称同时用于定位密文和校验其归属。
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

func (m *MemorySecretStore) GetContext(ctx context.Context, account string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return m.Get(account)
}

func (m *MemorySecretStore) Set(account, secret string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[account] = secret
	return nil
}

func (m *MemorySecretStore) UpdateExisting(ctx context.Context, account, secret string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, ok := m.data[account]; !ok {
		return ErrSecretNotFound
	}
	m.data[account] = secret
	return nil
}

func (m *MemorySecretStore) Delete(account string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, account)
	return nil
}
