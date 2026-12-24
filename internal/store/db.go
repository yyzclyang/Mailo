package store

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

// DB wraps the Mailo SQLite database and versioned schema migrations.
type DB struct {
	sql         *sql.DB
	path        string
	credentials *encryptedSecretStore
}

const schemaVersion = 3

const initialSchema = `
CREATE TABLE IF NOT EXISTS credentials (
	name TEXT PRIMARY KEY,
	ciphertext BLOB NOT NULL
);

CREATE TABLE IF NOT EXISTS credential_key (
	id INTEGER PRIMARY KEY CHECK(id = 1),
	digest BLOB NOT NULL
);

CREATE TABLE IF NOT EXISTS proxies (
	id TEXT PRIMARY KEY,
	scope TEXT NOT NULL CHECK(scope IN ('global', 'custom')),
	name TEXT NOT NULL,
	url TEXT NOT NULL,
	username TEXT NOT NULL DEFAULT '',
	allow_remote_images INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS accounts (
	id TEXT PRIMARY KEY,
	provider TEXT NOT NULL CHECK(provider IN ('gmail', 'outlook', 'qq', '163')),
	email TEXT NOT NULL,
	normalized_email TEXT NOT NULL,
	display_name TEXT NOT NULL DEFAULT '',
	sort_order INTEGER NOT NULL DEFAULT 0,
	enabled INTEGER NOT NULL DEFAULT 1,
	notify_badge INTEGER NOT NULL DEFAULT 1,
	network_mode TEXT NOT NULL CHECK(network_mode IN ('direct', 'global', 'custom', 'system')),
	custom_proxy_id TEXT REFERENCES proxies(id) ON DELETE SET NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	UNIQUE(provider, normalized_email)
);

CREATE TABLE IF NOT EXISTS folders (
	account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	display_name TEXT NOT NULL,
	special_use TEXT NOT NULL DEFAULT '',
	no_select INTEGER NOT NULL DEFAULT 0,
	delimiter TEXT,
	sort_order INTEGER,
	sort_parent TEXT NOT NULL DEFAULT '',
	missing INTEGER NOT NULL DEFAULT 0,
	needs_recheck INTEGER NOT NULL DEFAULT 0,
	uid_validity INTEGER NOT NULL DEFAULT 0,
	highest_modseq INTEGER NOT NULL DEFAULT 0,
	last_uid_next INTEGER NOT NULL DEFAULT 0,
	unread_count INTEGER NOT NULL DEFAULT 0,
	unread_known INTEGER NOT NULL DEFAULT 0,
	oldest_loaded_uid INTEGER NOT NULL DEFAULT 0,
	has_more INTEGER NOT NULL DEFAULT 0,
	synced_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (account_id, name)
);

CREATE TABLE IF NOT EXISTS messages (
	account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	folder_name TEXT NOT NULL,
	uid_validity INTEGER NOT NULL,
	uid INTEGER NOT NULL,
	from_name TEXT NOT NULL DEFAULT '',
	from_addr TEXT NOT NULL DEFAULT '',
	to_addr TEXT NOT NULL DEFAULT '',
	subject TEXT NOT NULL DEFAULT '',
	snippet TEXT NOT NULL DEFAULT '',
	received_at INTEGER NOT NULL DEFAULT 0,
	unread INTEGER NOT NULL DEFAULT 0,
	has_attachments INTEGER NOT NULL DEFAULT 0,
	body_cached INTEGER NOT NULL DEFAULT 0,
	body_plain TEXT NOT NULL DEFAULT '',
	body_html TEXT NOT NULL DEFAULT '',
	attachments_json TEXT NOT NULL DEFAULT '[]',
	last_accessed_at INTEGER NOT NULL DEFAULT 0,
	body_size_bytes INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (account_id, folder_name, uid_validity, uid)
);

CREATE INDEX IF NOT EXISTS idx_messages_folder_time
	ON messages(account_id, folder_name, received_at DESC, uid DESC);

CREATE INDEX IF NOT EXISTS idx_messages_lru
	ON messages(body_cached, last_accessed_at ASC);

CREATE TABLE IF NOT EXISTS inline_resources (
	account_id TEXT NOT NULL,
	folder_name TEXT NOT NULL,
	uid_validity INTEGER NOT NULL,
	uid INTEGER NOT NULL,
	cid TEXT NOT NULL,
	content_type TEXT NOT NULL DEFAULT 'application/octet-stream',
	data BLOB NOT NULL,
	size_bytes INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (account_id, folder_name, uid_validity, uid, cid),
	FOREIGN KEY (account_id, folder_name, uid_validity, uid)
		REFERENCES messages(account_id, folder_name, uid_validity, uid)
		ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS pending_ops (
	account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	folder_name TEXT NOT NULL,
	uid_validity INTEGER NOT NULL,
	uid INTEGER NOT NULL,
	target_seen INTEGER NOT NULL,
	op_version INTEGER NOT NULL DEFAULT 1,
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (account_id, folder_name, uid_validity, uid)
);

CREATE TABLE IF NOT EXISTS app_settings (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE VIRTUAL TABLE IF NOT EXISTS message_fts USING fts5(
	account_id UNINDEXED,
	folder_name UNINDEXED,
	uid_validity UNINDEXED,
	uid UNINDEXED,
	body_plain,
	tokenize='trigram'
);
`

// OpenDB opens (or creates) <dir>/mailo.db with 0600 permissions, WAL mode,
// foreign keys enabled, and applies all pending schema migrations.
func OpenDB(dir string) (*DB, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create db dir: %w", err)
	}
	dbPath := filepath.Join(dir, "mailo.db")

	// Pre-create with 0600 permissions if missing so sensitive mail metadata never has wide perms.
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		f, err := os.OpenFile(dbPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("create db file: %w", err)
		}
		_ = f.Close()
	}

	absDBPath, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("resolve db path: %w", err)
	}
	dsn := (&url.URL{
		Scheme:   "file",
		Path:     absDBPath,
		RawQuery: "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)",
	}).String()
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	raw.SetMaxOpenConns(1)

	var fkEnabled int
	if err := raw.QueryRow(`PRAGMA foreign_keys`).Scan(&fkEnabled); err != nil || fkEnabled != 1 {
		_ = raw.Close()
		return nil, fmt.Errorf("enable sqlite foreign_keys failed (enabled=%d, err=%v)", fkEnabled, err)
	}

	db := &DB{sql: raw, path: dbPath}
	if err := db.migrate(); err != nil {
		_ = raw.Close()
		return nil, err
	}
	if err := db.ensureAuxiliaryIndexes(); err != nil {
		_ = raw.Close()
		return nil, err
	}
	_ = os.Chmod(dbPath, 0o600)
	return db, nil
}

// ensureAuxiliaryIndexes 补充覆盖部分索引以优化缓存统计和 LRU 淘汰，不影响 schemaVersion。
func (d *DB) ensureAuxiliaryIndexes() error {
	for _, stmt := range []string{
		`CREATE INDEX IF NOT EXISTS idx_messages_lru_covering ON messages(last_accessed_at ASC, received_at ASC, body_size_bytes) WHERE body_cached = 1`,
		`CREATE INDEX IF NOT EXISTS idx_messages_cached_account ON messages(account_id, body_size_bytes) WHERE body_cached = 1`,
	} {
		if _, err := d.sql.Exec(stmt); err != nil {
			return fmt.Errorf("create auxiliary index: %w", err)
		}
	}
	return nil
}

// Close closes the underlying SQLite connection.
func (d *DB) Close() error {
	if d == nil || d.sql == nil {
		return nil
	}
	return d.sql.Close()
}

// Path returns the SQLite database file path.
func (d *DB) Path() string {
	if d == nil {
		return ""
	}
	return d.path
}

// SQL exposes the underlying *sql.DB for internal store queries.
func (d *DB) SQL() *sql.DB {
	return d.sql
}

func (d *DB) migrate() error {
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var version int
	if err := tx.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("读取数据库版本失败：%w", err)
	}
	switch version {
	case schemaVersion:
		return nil
	case 0:
		if err := upgradeDevelopmentDB(tx); err != nil {
			return fmt.Errorf("整理开发版数据库失败：%w", err)
		}
		if _, err := tx.Exec(initialSchema); err != nil {
			return fmt.Errorf("初始化数据库失败：%w", err)
		}
		fallthrough
	case 1:
		// 旧版 Gmail 使用应用专用密码，微软账户始终使用浏览器授权。
		var hasUsesOAuth bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('accounts') WHERE name = 'uses_oauth')`).Scan(&hasUsesOAuth); err != nil {
			return fmt.Errorf("检查账户认证方式列失败：%w", err)
		}
		if !hasUsesOAuth {
			if _, err := tx.Exec(`ALTER TABLE accounts ADD COLUMN uses_oauth INTEGER NOT NULL DEFAULT 0;
				UPDATE accounts SET uses_oauth = 1 WHERE provider = 'outlook'`); err != nil {
				return fmt.Errorf("升级账户认证方式失败：%w", err)
			}
		}
		fallthrough
	case 2:
		if err := upgradeToV3(tx); err != nil {
			return err
		}
	default:
		return fmt.Errorf("不支持数据库版本 %d，当前支持版本 %d", version, schemaVersion)
	}
	if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
		return fmt.Errorf("记录数据库版本失败：%w", err)
	}
	return tx.Commit()
}

// upgradeToV3 创建本地邮箱分组表并为账户补充可为空的分组外键列。
func upgradeToV3(tx *sql.Tx) error {
	if _, err := tx.Exec(`
		CREATE TABLE IF NOT EXISTS account_groups (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			normalized_name TEXT NOT NULL UNIQUE,
			sort_order INTEGER NOT NULL DEFAULT 0,
			sidebar_collapsed INTEGER NOT NULL DEFAULT 0,
			settings_collapsed INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)
	`); err != nil {
		return fmt.Errorf("创建邮箱分组表失败：%w", err)
	}
	var hasGroupID bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('accounts') WHERE name = 'group_id')`).Scan(&hasGroupID); err != nil {
		return fmt.Errorf("检查账户分组列失败：%w", err)
	}
	if !hasGroupID {
		if _, err := tx.Exec(`ALTER TABLE accounts ADD COLUMN group_id TEXT REFERENCES account_groups(id) ON DELETE SET NULL`); err != nil {
			return fmt.Errorf("升级账户分组列失败：%w", err)
		}
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_accounts_group_order ON accounts(group_id, sort_order, created_at)`); err != nil {
		return fmt.Errorf("创建账户分组索引失败：%w", err)
	}
	return nil
}

// 首版发布前的数据库使用独立迁移表，仅对已有表补列，其余表由首版建库脚本创建。
func upgradeDevelopmentDB(tx *sql.Tx) error {
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'schema_migrations')`).Scan(&exists); err != nil || !exists {
		return err
	}
	var version int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version); err != nil {
		return err
	}
	if version < 0 || version > 8 {
		return fmt.Errorf("未知的开发版数据库版本 %d", version)
	}
	if version >= 5 {
		if _, err := tx.Exec(`ALTER TABLE accounts DROP COLUMN oauth_client_id`); err != nil {
			return err
		}
	}
	if version >= 2 {
		for _, step := range []struct {
			version int
			sql     string
		}{
			{4, `ALTER TABLE pending_ops ADD COLUMN op_version INTEGER NOT NULL DEFAULT 1`},
			{6, `ALTER TABLE folders ADD COLUMN highest_modseq INTEGER NOT NULL DEFAULT 0;
			     ALTER TABLE folders ADD COLUMN last_uid_next INTEGER NOT NULL DEFAULT 0`},
			{7, `ALTER TABLE folders ADD COLUMN delimiter TEXT;
			     ALTER TABLE folders ADD COLUMN sort_order INTEGER;
			     ALTER TABLE folders ADD COLUMN sort_parent TEXT NOT NULL DEFAULT '';
			     ALTER TABLE folders ADD COLUMN missing INTEGER NOT NULL DEFAULT 0`},
			{8, `ALTER TABLE folders ADD COLUMN needs_recheck INTEGER NOT NULL DEFAULT 0`},
		} {
			if version < step.version {
				if _, err := tx.Exec(step.sql); err != nil {
					return err
				}
			}
		}
	}
	_, err := tx.Exec(`DROP TABLE schema_migrations`)
	return err
}
