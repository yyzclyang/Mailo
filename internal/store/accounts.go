package store

import (
	"context"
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

// 代理配置与密码分开存储。
type ProxyRecord struct {
	ID                string
	Scope             string // "global" | "custom"
	Name              string
	URL               string
	Username          string
	AllowRemoteImages bool
	UpdatedAt         time.Time
}

// 账户记录不包含登录凭据。
type AccountRecord struct {
	ID              string
	GroupID         string
	Provider        string
	UsesOAuth       bool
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
	return getProxy(d.sql, id)
}

func getProxy(q accountReader, id string) (*ProxyRecord, error) {
	if id == "" {
		return nil, nil
	}
	var rec ProxyRecord
	var allowInt int
	var updated int64
	err := q.QueryRow(`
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

type proxyChange struct {
	record ProxyRecord
	key    string
	update bool
	write  credentialWrite
}

func (d *DB) prepareProxy(ctx context.Context, rec ProxyRecord, password string, update bool, secrets macos.SecretStore) (proxyChange, error) {
	rec.Name = strings.TrimSpace(rec.Name)
	rec.URL = strings.TrimSpace(rec.URL)
	rec.Username = strings.TrimSpace(rec.Username)
	if rec.Name == "" {
		return proxyChange{}, errors.New("代理名称不能为空")
	}
	if _, _, _, err := netx.ParseProxyURL(rec.URL); err != nil {
		return proxyChange{}, err
	}
	if rec.ID == GlobalProxyID || rec.Scope == "global" {
		rec.ID, rec.Scope = GlobalProxyID, "global"
	} else {
		rec.Scope = "custom"
		if rec.ID == "" {
			rec.ID = "proxy-" + uuid.NewString()
		}
	}
	p := proxyChange{record: rec, key: proxyKey(rec.ID, rec.URL), update: update}
	if (d.credentials != nil || secrets != nil) && update && password != "" {
		write, err := d.prepareCredential(ctx, p.key, password)
		if err != nil {
			return p, fmt.Errorf("保存代理密码失败：%w", err)
		}
		p.write = write
	}
	return p, nil
}

func proxyKey(id, raw string) string {
	return macos.ProxyEndpointPasswordKey(id, normalizedProxyEndpoint(raw))
}

func (p *proxyChange) apply(tx *accountTx) (bool, error) {
	rec := &p.record
	var oldURL string
	err := tx.QueryRow(`SELECT url FROM proxies WHERE id = ?`, rec.ID).Scan(&oldURL)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	oldKey := proxyKey(rec.ID, oldURL)
	changed := err == nil && oldKey != p.key
	if changed {
		rec.AllowRemoteImages = false
		if err := tx.deleteCredential(oldKey); err != nil {
			return false, err
		}
	}
	rec.UpdatedAt = time.Now()
	_, err = tx.Exec(`
		INSERT INTO proxies (id, scope, name, url, username, allow_remote_images, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name, url = excluded.url, username = excluded.username,
			allow_remote_images = excluded.allow_remote_images, updated_at = excluded.updated_at
	`, rec.ID, rec.Scope, rec.Name, rec.URL, rec.Username, rec.AllowRemoteImages, rec.UpdatedAt.Unix())
	if err != nil {
		return false, err
	}
	if p.write != nil {
		err = p.write(tx)
	} else if changed || p.update {
		err = tx.deleteCredential(p.key)
	}
	return changed, err
}

func (d *DB) SaveProxy(rec ProxyRecord, password string, updatePassword bool, secrets macos.SecretStore) (ProxyRecord, bool, error) {
	p, err := d.prepareProxy(context.Background(), rec, password, updatePassword, secrets)
	if err != nil {
		return rec, false, err
	}
	var changed bool
	err = d.accountTransaction(secrets, func(tx *accountTx) error {
		var err error
		changed, err = p.apply(tx)
		return err
	})
	return p.record, changed, err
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

func (tx *accountTx) deleteProxy(id string) error {
	var raw string
	err := tx.QueryRow(`DELETE FROM proxies WHERE id = ? AND
		(id = ? OR (scope = 'custom' AND NOT EXISTS (SELECT 1 FROM accounts WHERE custom_proxy_id = ?)))
		RETURNING url`, id, GlobalProxyID, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return tx.deleteCredential(proxyKey(id, raw))
}

func (d *DB) DeleteGlobalProxy(secrets macos.SecretStore) error {
	return d.accountTransaction(secrets, func(tx *accountTx) error {
		return tx.deleteProxy(GlobalProxyID)
	})
}

// 代理配置和密文必须来自同一快照，等待钥匙串授权前先释放数据库连接。
func (d *DB) proxySnapshot(ctx context.Context, id string) (*ProxyRecord, []byte, error) {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	rec, err := getProxy(tx, id)
	if err != nil || rec == nil || d.credentials == nil {
		return rec, nil, err
	}
	data, err := readCiphertext(ctx, tx, proxyKey(id, rec.URL))
	if errors.Is(err, macos.ErrSecretNotFound) {
		return rec, nil, nil
	}
	return rec, data, err
}

func (d *DB) LoadProxyConfig(proxyID string, secrets macos.SecretStore) (*netx.ProxyConfig, error) {
	return d.LoadProxyConfigContext(context.Background(), proxyID, secrets)
}

func (d *DB) LoadProxyConfigContext(ctx context.Context, proxyID string, secrets macos.SecretStore) (*netx.ProxyConfig, error) {
	rec, data, err := d.proxySnapshot(ctx, proxyID)
	if err != nil || rec == nil {
		return nil, err
	}
	scheme, host, port, err := netx.ParseProxyURL(rec.URL)
	if err != nil {
		return nil, err
	}
	var pw string
	key := proxyKey(rec.ID, rec.URL)
	if d.credentials != nil {
		if data != nil {
			pw, err = d.credentials.decrypt(ctx, key, data)
		}
	} else if secrets != nil {
		pw, err = secrets.GetContext(ctx, key)
		if errors.Is(err, macos.ErrSecretNotFound) {
			pw, err = "", nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("读取代理密码失败：%w", err)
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

// 根据账户设置解析网络策略及代理凭据。
func (d *DB) EffectivePolicy(ctx context.Context, acc AccountRecord, secrets macos.SecretStore) (netx.Policy, error) {
	pol := netx.Policy{Mode: acc.NetworkMode}
	switch acc.NetworkMode {
	case netx.ModeDirect, netx.ModeSystem:
		return pol, nil
	case netx.ModeGlobal:
		cfg, err := d.LoadProxyConfigContext(ctx, GlobalProxyID, secrets)
		if err != nil {
			return pol, err
		}
		pol.Proxy = cfg
		return pol, nil
	case netx.ModeCustom:
		cfg, err := d.LoadProxyConfigContext(ctx, acc.CustomProxyID, secrets)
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
	return listAccounts(d.sql)
}

func listAccounts(q accountQuerier) ([]AccountRecord, error) {
	rows, err := q.Query(`
		SELECT id, COALESCE(group_id, ''), provider, uses_oauth, email, normalized_email, display_name, sort_order,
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
			&a.ID, &a.GroupID, &a.Provider, &a.UsesOAuth, &a.Email, &a.NormalizedEmail, &a.DisplayName,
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
	return getAccount(d.sql, accountID)
}

type accountReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryRow(string, ...any) *sql.Row
}

type accountQuerier interface {
	accountReader
	Query(string, ...any) (*sql.Rows, error)
}

func getAccount(q accountReader, accountID string) (*AccountRecord, error) {
	var a AccountRecord
	var enabled, notify int
	var mode string
	var created, updated int64
	err := q.QueryRow(`
		SELECT id, COALESCE(group_id, ''), provider, uses_oauth, email, normalized_email, display_name, sort_order,
		       enabled, notify_badge, network_mode, COALESCE(custom_proxy_id, ''),
		       created_at, updated_at
		FROM accounts WHERE id = ?
	`, accountID).Scan(
		&a.ID, &a.GroupID, &a.Provider, &a.UsesOAuth, &a.Email, &a.NormalizedEmail, &a.DisplayName,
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
	return findDuplicateAccount(d.sql, provider, email)
}

func findDuplicateAccount(q accountReader, provider, email string) (string, bool, error) {
	var id string
	err := q.QueryRow(`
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

// 添加账户并保存凭据，重复时返回已有账户编号。
func (d *DB) AddAccount(acc AccountRecord, secret string, secrets macos.SecretStore) (AccountRecord, string, error) {
	return d.AddAccountWithProxy(context.Background(), acc, secret, nil, secrets)
}

// 账户、登录凭据和可选的专属代理必须同时落盘。
func (d *DB) AddAccountWithProxy(ctx context.Context, acc AccountRecord, secret string, proxy *netx.ProxyConfig, secrets macos.SecretStore) (AccountRecord, string, error) {
	acc.GroupID = strings.TrimSpace(acc.GroupID)
	acc.Provider = strings.ToLower(strings.TrimSpace(acc.Provider))
	acc.UsesOAuth = acc.Provider == "outlook" || (acc.Provider == "gmail" && acc.UsesOAuth)
	acc.Email = strings.TrimSpace(acc.Email)
	acc.NormalizedEmail = NormalizeEmail(acc.Email)
	acc.DisplayName = strings.TrimSpace(acc.DisplayName)
	if acc.Email == "" {
		return acc, "", errors.New("邮箱地址不能为空")
	}
	if acc.ID == "" {
		acc.ID = "acc-" + uuid.NewString()
	}
	var p proxyChange
	var write credentialWrite
	var err error
	if proxy != nil {
		p, err = d.prepareProxy(ctx, ProxyRecord{Name: proxy.Name, URL: proxy.RawURL, Username: proxy.Username}, proxy.Password, true, secrets)
		if err != nil {
			return acc, "", err
		}
		acc.CustomProxyID = p.record.ID
	}
	if secret != "" && (d.credentials != nil || secrets != nil) {
		write, err = d.prepareCredential(ctx, loginCredentialKey(acc.ID, acc.UsesOAuth), secret)
		if err != nil {
			return acc, "", fmt.Errorf("保存账户凭据失败：%w", err)
		}
	}

	if err := ctx.Err(); err != nil {
		return acc, "", err
	}
	var duplicate string
	err = d.accountTransaction(secrets, func(tx *accountTx) error {
		id, dup, err := findDuplicateAccount(tx, acc.Provider, acc.Email)
		if err != nil {
			return err
		}
		if dup {
			duplicate = id
			return ErrDuplicateAccount
		}
		if acc.GroupID != "" {
			var exists bool
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM account_groups WHERE id = ?)`, acc.GroupID).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return ErrGroupNotFound
			}
		}
		groups, err := listAccountGroups(tx)
		if err != nil {
			return err
		}
		existingAccounts, err := listAccounts(tx)
		if err != nil {
			return err
		}
		if proxy != nil {
			if _, err := p.apply(tx); err != nil {
				return err
			}
		}
		acc.CreatedAt = time.Now()
		acc.UpdatedAt = acc.CreatedAt
		acc.SortOrder = len(existingAccounts)
		_, err = tx.Exec(`INSERT INTO accounts (
			id, group_id, provider, uses_oauth, email, normalized_email, display_name, sort_order,
			enabled, notify_badge, network_mode, custom_proxy_id, created_at, updated_at
		) VALUES (?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?)`,
			acc.ID, acc.GroupID, acc.Provider, acc.UsesOAuth, acc.Email, acc.NormalizedEmail, acc.DisplayName, acc.SortOrder,
			acc.Enabled, acc.NotifyBadge, string(acc.NetworkMode), acc.CustomProxyID, acc.CreatedAt.Unix(), acc.UpdatedAt.Unix())
		if err != nil {
			return err
		}
		// 将新账户追加到目标分组（或未分组）末尾，并顺延后续邮箱的总序号。
		ordered := canonicalAccountOrder(groups, append(existingAccounts, acc))
		if err := persistAccountOrderTx(tx.Tx, ordered, acc.UpdatedAt.Unix()); err != nil {
			return err
		}
		for i, item := range ordered {
			if item.ID == acc.ID {
				acc.SortOrder = i
				break
			}
		}
		if write == nil {
			return nil
		}
		return write(tx)
	})
	return acc, duplicate, err
}

func loginCredentialKey(id string, oauth bool) string {
	if oauth {
		return macos.AccountRefreshTokenKey(id)
	}
	return macos.AccountPasswordKey(id)
}

// 只替换验证通过的登录方式和凭据，旧密文损坏时也能原地修复。
func (d *DB) ReplaceAccountLogin(ctx context.Context, acc AccountRecord, oauth bool, secret string, secrets macos.SecretStore) error {
	if acc.Provider != "gmail" && !(acc.Provider == "outlook" && oauth) {
		return errors.New("此账户不支持该登录方式")
	}
	if secret == "" || (d.credentials == nil && secrets == nil) {
		return errors.New("缺少登录凭据")
	}
	write, err := d.prepareCredential(ctx, loginCredentialKey(acc.ID, oauth), secret)
	if err != nil {
		return err
	}
	return d.accountTransactionContext(ctx, secrets, func(tx *accountTx) error {
		res, err := tx.ExecContext(ctx, `UPDATE accounts SET uses_oauth = ?, updated_at = ?
			WHERE id = ? AND provider = ? AND email = ? AND enabled = 1 AND uses_oauth = ?`,
			oauth, time.Now().Unix(), acc.ID, acc.Provider, acc.Email, acc.UsesOAuth)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("账户已暂停、移除或登录方式已变更，请重新打开设置")
		}
		if err := write(tx); err != nil {
			return err
		}
		if oauth != acc.UsesOAuth {
			return tx.deleteCredential(loginCredentialKey(acc.ID, acc.UsesOAuth))
		}
		return nil
	})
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

// 预先加密时使用的代理编号必须与事务中的账户记录一致。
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
	oldID := acc.CustomProxyID
	var p proxyChange
	var newID string
	switch mode {
	case netx.ModeDirect, netx.ModeGlobal, netx.ModeSystem:
	case netx.ModeCustom:
		if customProxy == nil {
			return nil, false, errors.New("请填写自定义代理配置")
		}
		rec := *customProxy
		rec.ID, rec.Scope = "", "custom"
		if oldID != GlobalProxyID {
			rec.ID = oldID
		}
		if strings.TrimSpace(rec.Name) == "" {
			rec.Name = "自定义代理"
		}
		p, err = d.prepareProxy(context.Background(), rec, customPass, updatePass, secrets)
		if err != nil {
			return nil, false, err
		}
		newID = p.record.ID
	default:
		return nil, false, fmt.Errorf("不支持的网络模式：%q", mode)
	}
	var changed bool
	err = d.accountTransaction(secrets, func(tx *accountTx) error {
		if mode == netx.ModeGlobal {
			var exists bool
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM proxies WHERE id = ?)`, GlobalProxyID).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return errors.New("尚未配置全局代理，请先在「网络」中配置")
			}
		}
		if mode == netx.ModeCustom {
			var err error
			changed, err = p.apply(tx)
			if err != nil {
				return err
			}
		}
		res, err := tx.Exec(`UPDATE accounts SET network_mode = ?, custom_proxy_id = NULLIF(?, ''), updated_at = ?
			WHERE id = ? AND COALESCE(custom_proxy_id, '') = ?`, string(mode), newID, time.Now().Unix(), accountID, oldID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return errors.New("账户或代理已变更，请重新打开设置")
		}
		if newID == "" && oldID != "" && oldID != GlobalProxyID {
			if err := tx.deleteProxy(oldID); err != nil {
				return err
			}
		}
		acc, err = getAccount(tx, accountID)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	return acc, changed, nil
}

// SaveAccountOrder persists the exact sidebar ordering of accounts.
func (d *DB) SaveAccountOrder(orderedIDs []string) error {
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().Unix()
	for idx, id := range orderedIDs {
		if _, err := tx.Exec(`UPDATE accounts SET sort_order = ?, updated_at = ? WHERE id = ?`, idx, now, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// 账户的级联清理、全文索引和凭据共用同一事务，删除密文无需解锁。
func (d *DB) DeleteAccount(accountID string, secrets macos.SecretStore) error {
	return d.accountTransaction(secrets, func(tx *accountTx) error {
		var id sql.NullString
		err := tx.QueryRow(`DELETE FROM accounts WHERE id = ? RETURNING custom_proxy_id`, accountID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := deleteAccountFTS(tx.Tx, accountID); err != nil {
			return err
		}
		if id.Valid && id.String != "" && id.String != GlobalProxyID {
			if err := tx.deleteProxy(id.String); err != nil {
				return err
			}
		}
		if err := tx.deleteCredential(macos.AccountPasswordKey(accountID)); err != nil {
			return err
		}
		return tx.deleteCredential(macos.AccountRefreshTokenKey(accountID))
	})
}
