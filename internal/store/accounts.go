package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"mailo/internal/netx"
	"mailo/internal/platform/macos"
)

const GlobalProxyID = "global"

// ErrDuplicateAccount is returned when an account with the same provider and
// normalized email already exists.
var ErrDuplicateAccount = errors.New("该邮箱账户已存在")

// ProxyRecord represents a persisted proxy configuration (password lives only in Keychain).
type ProxyRecord struct {
	ID                string
	Scope             string // "global" | "custom"
	Name              string
	URL               string
	Username          string
	AllowRemoteImages bool
	UpdatedAt         time.Time
}

// AccountRecord represents a persisted mail account in SQLite (credentials live only in Keychain).
type AccountRecord struct {
	ID              string
	Provider        string
	Email           string
	NormalizedEmail string
	DisplayName     string
	SortOrder       int
	Enabled         bool
	NotifyBadge     bool
	NetworkMode     netx.NetworkMode
	CustomProxyID   string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// Label returns the display name if set, otherwise the full email address (design 0003).
func (a AccountRecord) Label() string {
	if strings.TrimSpace(a.DisplayName) != "" {
		return strings.TrimSpace(a.DisplayName)
	}
	return a.Email
}

// NormalizeEmail normalizes an email address for uniqueness checks.
func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// GetGlobalProxy returns the configured global proxy, or nil if none is saved yet.
func (d *DB) GetGlobalProxy() (*ProxyRecord, error) {
	return d.GetProxy(GlobalProxyID)
}

// GetProxy loads a proxy record by ID, returning (nil, nil) if not found.
func (d *DB) GetProxy(id string) (*ProxyRecord, error) {
	if id == "" {
		return nil, nil
	}
	var rec ProxyRecord
	var allowInt int
	var updated int64
	err := d.sql.QueryRow(`
		SELECT id, scope, name, url, username, allow_remote_images, updated_at
		FROM proxies WHERE id = ?
	`, id).Scan(&rec.ID, &rec.Scope, &rec.Name, &rec.URL, &rec.Username, &allowInt, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rec.AllowRemoteImages = allowInt != 0
	rec.UpdatedAt = time.Unix(updated, 0)
	return &rec, nil
}

func normalizedProxyEndpoint(rawURL string) string {
	if s, h, p, err := netx.ParseProxyURL(rawURL); err == nil {
		return fmt.Sprintf("%s://%s:%d", strings.ToLower(string(s)), strings.ToLower(h), p)
	}
	return strings.ToLower(strings.TrimSpace(rawURL))
}

// SaveProxy inserts or updates a proxy record and stores its optional password in secrets.
// Per design 0003, changing the proxy URL automatically resets AllowRemoteImages to false.
func (d *DB) SaveProxy(rec ProxyRecord, password string, updatePassword bool, secrets macos.SecretStore) (ProxyRecord, bool, error) {
	rec.Name = strings.TrimSpace(rec.Name)
	rec.URL = strings.TrimSpace(rec.URL)
	rec.Username = strings.TrimSpace(rec.Username)
	if rec.Name == "" {
		return rec, false, errors.New("代理名称不能为空")
	}
	if _, _, _, err := netx.ParseProxyURL(rec.URL); err != nil {
		return rec, false, err
	}
	if rec.Scope == "" {
		if rec.ID == GlobalProxyID {
			rec.Scope = "global"
		} else {
			rec.Scope = "custom"
		}
	}
	if rec.ID == "" {
		if rec.Scope == "global" {
			rec.ID = GlobalProxyID
		} else {
			rec.ID = "proxy-" + uuid.NewString()
		}
	}

	existing, err := d.GetProxy(rec.ID)
	if err != nil {
		return rec, false, err
	}
	normNew := normalizedProxyEndpoint(rec.URL)
	normOld := ""
	if existing != nil {
		normOld = normalizedProxyEndpoint(existing.URL)
	}
	urlChanged := existing != nil && normOld != normNew
	if urlChanged {
		// Design 0003: changing proxy address automatically resets remote-image permission.
		rec.AllowRemoteImages = false
	}

	// Update Keychain BEFORE committing DB changes so Keychain failures never leave DB/secret diverged,
	// and isolate credentials by proxy endpoint so changing URL with blank password never sends old credentials.
	newKey := macos.ProxyEndpointPasswordKey(rec.ID, normNew)
	legacyKey := macos.ProxyPasswordKey(rec.ID)
	wroteNewKey := false
	if secrets != nil {
		if urlChanged {
			if updatePassword && password != "" {
				if err := secrets.Set(newKey, password); err != nil {
					return rec, urlChanged, fmt.Errorf("保存新代理密码失败: %w", err)
				}
				wroteNewKey = true
			} else {
				if err := secrets.Delete(newKey); err != nil && !errors.Is(err, macos.ErrSecretNotFound) {
					return rec, urlChanged, fmt.Errorf("清理代理密码失败: %w", err)
				}
			}
			// Remove old endpoint & legacy keys so legacy fallback can never leak old credentials to the new host.
			oldKey := macos.ProxyEndpointPasswordKey(rec.ID, normOld)
			if oldKey != newKey {
				if err := secrets.Delete(oldKey); err != nil && !errors.Is(err, macos.ErrSecretNotFound) {
					return rec, urlChanged, fmt.Errorf("清理旧代理密码失败: %w", err)
				}
			}
			if err := secrets.Delete(legacyKey); err != nil && !errors.Is(err, macos.ErrSecretNotFound) {
				return rec, urlChanged, fmt.Errorf("清理旧代理密码失败: %w", err)
			}
		} else if updatePassword {
			if password == "" {
				if err := secrets.Delete(newKey); err != nil && !errors.Is(err, macos.ErrSecretNotFound) {
					return rec, urlChanged, fmt.Errorf("删除代理密码失败: %w", err)
				}
				if err := secrets.Delete(legacyKey); err != nil && !errors.Is(err, macos.ErrSecretNotFound) {
					return rec, urlChanged, fmt.Errorf("删除代理密码失败: %w", err)
				}
			} else {
				if err := secrets.Set(newKey, password); err != nil {
					return rec, urlChanged, fmt.Errorf("保存代理密码失败: %w", err)
				}
				wroteNewKey = true
				if err := secrets.Delete(legacyKey); err != nil && !errors.Is(err, macos.ErrSecretNotFound) {
					return rec, urlChanged, fmt.Errorf("清理旧代理密码失败: %w", err)
				}
			}
		}
	}

	now := time.Now()
	rec.UpdatedAt = now
	allowInt := 0
	if rec.AllowRemoteImages {
		allowInt = 1
	}

	_, err = d.sql.Exec(`
		INSERT INTO proxies (id, scope, name, url, username, allow_remote_images, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			url = excluded.url,
			username = excluded.username,
			allow_remote_images = excluded.allow_remote_images,
			updated_at = excluded.updated_at
	`, rec.ID, rec.Scope, rec.Name, rec.URL, rec.Username, allowInt, now.Unix())
	if err != nil {
		if wroteNewKey && secrets != nil && urlChanged {
			_ = secrets.Delete(newKey)
		}
		return rec, false, err
	}

	return rec, urlChanged, nil
}

// SetProxyRemoteImages updates the explicit remote-image permission flag for a proxy.
func (d *DB) SetProxyRemoteImages(proxyID string, allow bool) error {
	v := 0
	if allow {
		v = 1
	}
	_, err := d.sql.Exec(`UPDATE proxies SET allow_remote_images = ?, updated_at = ? WHERE id = ?`, v, time.Now().Unix(), proxyID)
	return err
}

// DeleteGlobalProxy deletes the global proxy record and its Keychain password.
func (d *DB) DeleteGlobalProxy(secrets macos.SecretStore) error {
	existing, err := d.GetProxy(GlobalProxyID)
	if err != nil {
		return err
	}
	if secrets != nil {
		if existing != nil {
			norm := normalizedProxyEndpoint(existing.URL)
			if err := secrets.Delete(macos.ProxyEndpointPasswordKey(GlobalProxyID, norm)); err != nil && !errors.Is(err, macos.ErrSecretNotFound) {
				return fmt.Errorf("删除全局代理密码失败: %w", err)
			}
		}
		if err := secrets.Delete(macos.ProxyPasswordKey(GlobalProxyID)); err != nil && !errors.Is(err, macos.ErrSecretNotFound) {
			return fmt.Errorf("删除全局代理密码失败: %w", err)
		}
	}
	if _, err := d.sql.Exec(`DELETE FROM proxies WHERE id = ?`, GlobalProxyID); err != nil {
		return err
	}
	return nil
}

// LoadProxyConfig resolves a ProxyRecord into a dial-ready netx.ProxyConfig (reading password from Keychain).
func (d *DB) LoadProxyConfig(proxyID string, secrets macos.SecretStore) (*netx.ProxyConfig, error) {
	rec, err := d.GetProxy(proxyID)
	if err != nil || rec == nil {
		return nil, err
	}
	scheme, host, port, err := netx.ParseProxyURL(rec.URL)
	if err != nil {
		return nil, err
	}
	norm := normalizedProxyEndpoint(rec.URL)
	var pw string
	if secrets != nil {
		v, err := secrets.Get(macos.ProxyEndpointPasswordKey(rec.ID, norm))
		if err == nil {
			pw = v
		} else if errors.Is(err, macos.ErrSecretNotFound) {
			// Fallback to legacy key only for records persisted before endpoint-scoped keys.
			if legacy, lErr := secrets.Get(macos.ProxyPasswordKey(rec.ID)); lErr == nil {
				pw = legacy
			} else if !errors.Is(lErr, macos.ErrSecretNotFound) {
				return nil, fmt.Errorf("读取代理密码失败: %w", lErr)
			}
		} else {
			return nil, fmt.Errorf("读取代理密码失败: %w", err)
		}
	}
	return &netx.ProxyConfig{
		ID:                rec.ID,
		Name:              rec.Name,
		RawURL:            rec.URL,
		Scheme:            scheme,
		Host:              host,
		Port:              port,
		Username:          rec.Username,
		Password:          pw,
		AllowRemoteImages: rec.AllowRemoteImages,
	}, nil
}

// EffectivePolicy resolves an account's current netx.Policy (including proxy credentials from Keychain).
func (d *DB) EffectivePolicy(acc AccountRecord, secrets macos.SecretStore) (netx.Policy, error) {
	pol := netx.Policy{Mode: acc.NetworkMode}
	switch acc.NetworkMode {
	case netx.ModeDirect, netx.ModeSystem:
		return pol, nil
	case netx.ModeGlobal:
		cfg, err := d.LoadProxyConfig(GlobalProxyID, secrets)
		if err != nil {
			return pol, err
		}
		pol.Proxy = cfg
		return pol, nil
	case netx.ModeCustom:
		cfg, err := d.LoadProxyConfig(acc.CustomProxyID, secrets)
		if err != nil {
			return pol, err
		}
		pol.Proxy = cfg
		return pol, nil
	default:
		return pol, fmt.Errorf("unknown network mode: %q", acc.NetworkMode)
	}
}

// ListAccounts returns all saved accounts ordered by sort_order, created_at.
func (d *DB) ListAccounts() ([]AccountRecord, error) {
	rows, err := d.sql.Query(`
		SELECT id, provider, email, normalized_email, display_name, sort_order,
		       enabled, notify_badge, network_mode, COALESCE(custom_proxy_id, ''),
		       created_at, updated_at
		FROM accounts
		ORDER BY sort_order ASC, created_at ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []AccountRecord
	for rows.Next() {
		var a AccountRecord
		var enabled, notify int
		var mode string
		var created, updated int64
		if err := rows.Scan(
			&a.ID, &a.Provider, &a.Email, &a.NormalizedEmail, &a.DisplayName,
			&a.SortOrder, &enabled, &notify, &mode, &a.CustomProxyID,
			&created, &updated,
		); err != nil {
			return nil, err
		}
		a.Enabled = enabled != 0
		a.NotifyBadge = notify != 0
		a.NetworkMode = netx.NetworkMode(mode)
		a.CreatedAt = time.Unix(created, 0)
		a.UpdatedAt = time.Unix(updated, 0)
		out = append(out, a)
	}
	return out, rows.Err()
}

// GetAccount loads a single account record by ID, returning (nil, nil) if absent.
func (d *DB) GetAccount(accountID string) (*AccountRecord, error) {
	var a AccountRecord
	var enabled, notify int
	var mode string
	var created, updated int64
	err := d.sql.QueryRow(`
		SELECT id, provider, email, normalized_email, display_name, sort_order,
		       enabled, notify_badge, network_mode, COALESCE(custom_proxy_id, ''),
		       created_at, updated_at
		FROM accounts WHERE id = ?
	`, accountID).Scan(
		&a.ID, &a.Provider, &a.Email, &a.NormalizedEmail, &a.DisplayName,
		&a.SortOrder, &enabled, &notify, &mode, &a.CustomProxyID,
		&created, &updated,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a.Enabled = enabled != 0
	a.NotifyBadge = notify != 0
	a.NetworkMode = netx.NetworkMode(mode)
	a.CreatedAt = time.Unix(created, 0)
	a.UpdatedAt = time.Unix(updated, 0)
	return &a, nil
}

// FindDuplicateAccount checks if provider + normalized email already exists.
func (d *DB) FindDuplicateAccount(provider, email string) (string, bool, error) {
	var id string
	err := d.sql.QueryRow(`
		SELECT id FROM accounts WHERE provider = ? AND normalized_email = ?
	`, strings.ToLower(strings.TrimSpace(provider)), NormalizeEmail(email)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return id, true, nil
}

// AddAccount inserts a new unique account and stores its secret (auth code / app password)
// in macOS Keychain. If a duplicate exists, returns the existing ID and ErrDuplicateAccount.
func (d *DB) AddAccount(acc AccountRecord, secret string, secrets macos.SecretStore) (AccountRecord, string, error) {
	acc.Provider = strings.ToLower(strings.TrimSpace(acc.Provider))
	acc.Email = strings.TrimSpace(acc.Email)
	acc.NormalizedEmail = NormalizeEmail(acc.Email)
	acc.DisplayName = strings.TrimSpace(acc.DisplayName)

	if acc.Email == "" {
		return acc, "", errors.New("邮箱地址不能为空")
	}

	if existingID, dup, err := d.FindDuplicateAccount(acc.Provider, acc.Email); err != nil {
		return acc, "", err
	} else if dup {
		return acc, existingID, ErrDuplicateAccount
	}

	if acc.ID == "" {
		acc.ID = "acc-" + uuid.NewString()
	}

	var maxOrder int
	_ = d.sql.QueryRow(`SELECT COALESCE(MAX(sort_order), -1) FROM accounts`).Scan(&maxOrder)
	acc.SortOrder = maxOrder + 1

	now := time.Now()
	acc.CreatedAt = now
	acc.UpdatedAt = now
	enabledInt, notifyInt := 0, 0
	if acc.Enabled {
		enabledInt = 1
	}
	if acc.NotifyBadge {
		notifyInt = 1
	}
	var customProxy any
	if acc.CustomProxyID != "" {
		customProxy = acc.CustomProxyID
	}

	// Write secret to Keychain first; if DB insert fails, clean up orphan credential immediately.
	if secret != "" && secrets != nil {
		if err := secrets.Set(macos.AccountPasswordKey(acc.ID), secret); err != nil {
			return acc, "", fmt.Errorf("save account credential: %w", err)
		}
	}

	_, err := d.sql.Exec(`
		INSERT INTO accounts (
			id, provider, email, normalized_email, display_name, sort_order,
			enabled, notify_badge, network_mode, custom_proxy_id, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, acc.ID, acc.Provider, acc.Email, acc.NormalizedEmail, acc.DisplayName, acc.SortOrder,
		enabledInt, notifyInt, string(acc.NetworkMode), customProxy, now.Unix(), now.Unix())
	if err != nil {
		if secret != "" && secrets != nil {
			_ = secrets.Delete(macos.AccountPasswordKey(acc.ID))
		}
		return acc, "", err
	}
	return acc, "", nil
}

// RenameAccount updates DisplayName; clearing it restores the full email address.
func (d *DB) RenameAccount(accountID, displayName string) error {
	_, err := d.sql.Exec(`UPDATE accounts SET display_name = ?, updated_at = ? WHERE id = ?`,
		strings.TrimSpace(displayName), time.Now().Unix(), accountID)
	return err
}

// SetAccountEnabled persists manual pause/resume state across restarts.
func (d *DB) SetAccountEnabled(accountID string, enabled bool) error {
	v := 0
	if enabled {
		v = 1
	}
	_, err := d.sql.Exec(`UPDATE accounts SET enabled = ?, updated_at = ? WHERE id = ?`, v, time.Now().Unix(), accountID)
	return err
}

// SetAccountNotifyBadge updates whether the account participates in the menu bar unread sum.
func (d *DB) SetAccountNotifyBadge(accountID string, notify bool) error {
	v := 0
	if notify {
		v = 1
	}
	_, err := d.sql.Exec(`UPDATE accounts SET notify_badge = ?, updated_at = ? WHERE id = ?`, v, time.Now().Unix(), accountID)
	return err
}

// SetAccountNetworkMode updates an account's network mode and optional custom proxy ID.
func (d *DB) SetAccountNetworkMode(accountID string, mode netx.NetworkMode, customProxyID string) error {
	var cp any
	if customProxyID != "" {
		cp = customProxyID
	}
	_, err := d.sql.Exec(`UPDATE accounts SET network_mode = ?, custom_proxy_id = ?, updated_at = ? WHERE id = ?`,
		string(mode), cp, time.Now().Unix(), accountID)
	return err
}

// UpdateAccountNetwork switches an existing account's network mode, saving or cleaning up
// its exclusive custom proxy and Keychain credentials atomically with respect to the proxy lifecycle.
func (d *DB) UpdateAccountNetwork(
	accountID string,
	mode netx.NetworkMode,
	customProxy *ProxyRecord,
	customPass string,
	updatePass bool,
	secrets macos.SecretStore,
) (*AccountRecord, bool, error) {
	acc, err := d.GetAccount(accountID)
	if err != nil {
		return nil, false, err
	}
	if acc == nil {
		return nil, false, errors.New("账户不存在")
	}

	switch mode {
	case netx.ModeDirect, netx.ModeGlobal, netx.ModeCustom, netx.ModeSystem:
	default:
		return nil, false, fmt.Errorf("不支持的网络模式: %q", mode)
	}

	if mode == netx.ModeGlobal {
		gp, err := d.GetGlobalProxy()
		if err != nil {
			return nil, false, err
		}
		if gp == nil {
			return nil, false, errors.New("尚未配置全局代理，请先在「网络」中配置")
		}
	}

	oldCustomID := acc.CustomProxyID
	newCustomID := ""
	urlChanged := false

	if mode == netx.ModeCustom {
		if customProxy == nil {
			return nil, false, errors.New("请填写自定义代理配置")
		}
		rec := *customProxy
		rec.Scope = "custom"
		if strings.TrimSpace(rec.Name) == "" {
			rec.Name = "自定义代理"
		}
		if oldCustomID != "" && oldCustomID != GlobalProxyID {
			rec.ID = oldCustomID
		}
		saved, changed, err := d.SaveProxy(rec, customPass, updatePass, secrets)
		if err != nil {
			return nil, false, err
		}
		newCustomID = saved.ID
		urlChanged = changed
	}

	if err := d.SetAccountNetworkMode(accountID, mode, newCustomID); err != nil {
		return nil, false, err
	}

	// If switching away from an exclusive custom proxy, clean up its proxy record and Keychain secret.
	if mode != netx.ModeCustom && oldCustomID != "" && oldCustomID != GlobalProxyID {
		oldProxy, _ := d.GetProxy(oldCustomID)
		if secrets != nil {
			if oldProxy != nil {
				norm := normalizedProxyEndpoint(oldProxy.URL)
				_ = secrets.Delete(macos.ProxyEndpointPasswordKey(oldCustomID, norm))
			}
			_ = secrets.Delete(macos.ProxyPasswordKey(oldCustomID))
		}
		_, _ = d.sql.Exec(`DELETE FROM proxies WHERE id = ? AND scope = 'custom'`, oldCustomID)
	}

	updated, err := d.GetAccount(accountID)
	return updated, urlChanged, err
}

// SaveAccountOrder persists the exact sidebar ordering of accounts.
func (d *DB) SaveAccountOrder(orderedIDs []string) error {
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	for idx, id := range orderedIDs {
		if _, err := tx.Exec(`UPDATE accounts SET sort_order = ?, updated_at = ? WHERE id = ?`, idx, now, id); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// DeleteUnusedCustomProxy 回收添加账户失败时创建的独立代理及其凭据。
func (d *DB) DeleteUnusedCustomProxy(id string, secrets macos.SecretStore) error {
	var raw string
	err := d.sql.QueryRow(`DELETE FROM proxies WHERE id = ? AND scope = 'custom'
		AND NOT EXISTS (SELECT 1 FROM accounts WHERE custom_proxy_id = ?) RETURNING url`, id, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || secrets == nil {
		return err
	}
	err = secrets.Delete(macos.ProxyEndpointPasswordKey(id, normalizedProxyEndpoint(raw)))
	if errors.Is(err, macos.ErrSecretNotFound) {
		return nil
	}
	return err
}

// DeleteAccount removes an account record, its dedicated custom proxy (if any),
// and its exclusive Keychain secrets while preserving the shared global proxy.
func (d *DB) DeleteAccount(accountID string, secrets macos.SecretStore) error {
	var customProxyID sql.NullString
	err := d.sql.QueryRow(`SELECT custom_proxy_id FROM accounts WHERE id = ?`, accountID).Scan(&customProxyID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	var customProxy *ProxyRecord
	if customProxyID.Valid && customProxyID.String != "" && customProxyID.String != GlobalProxyID {
		customProxy, err = d.GetProxy(customProxyID.String)
		if err != nil {
			return err
		}
	}

	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM accounts WHERE id = ?`, accountID); err != nil {
		_ = tx.Rollback()
		return err
	}
	if customProxyID.Valid && customProxyID.String != "" && customProxyID.String != GlobalProxyID {
		if _, err := tx.Exec(`DELETE FROM proxies WHERE id = ? AND scope = 'custom'`, customProxyID.String); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_ = d.DeleteAccountFTS(accountID)

	if secrets != nil {
		var secretErrs []error
		if err := secrets.Delete(macos.AccountPasswordKey(accountID)); err != nil && !errors.Is(err, macos.ErrSecretNotFound) {
			secretErrs = append(secretErrs, err)
		}
		if err := secrets.Delete(macos.AccountRefreshTokenKey(accountID)); err != nil && !errors.Is(err, macos.ErrSecretNotFound) {
			secretErrs = append(secretErrs, err)
		}
		if customProxyID.Valid && customProxyID.String != "" && customProxyID.String != GlobalProxyID {
			if customProxy != nil {
				norm := normalizedProxyEndpoint(customProxy.URL)
				if err := secrets.Delete(macos.ProxyEndpointPasswordKey(customProxyID.String, norm)); err != nil && !errors.Is(err, macos.ErrSecretNotFound) {
					secretErrs = append(secretErrs, err)
				}
			}
			if err := secrets.Delete(macos.ProxyPasswordKey(customProxyID.String)); err != nil && !errors.Is(err, macos.ErrSecretNotFound) {
				secretErrs = append(secretErrs, err)
			}
		}
		if len(secretErrs) > 0 {
			return fmt.Errorf("清理账户钥匙串凭据失败: %w", errors.Join(secretErrs...))
		}
	}
	return nil
}
