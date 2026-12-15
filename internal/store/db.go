package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

// DB wraps the Mailo SQLite database and versioned schema migrations.
type DB struct {
	sql  *sql.DB
	path string
}

type migration struct {
	version int
	name    string
	sql     string
}

var migrations = []migration{
	{
		version: 1,
		name:    "accounts_and_proxies",
		sql: `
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
`,
	},
	{
		version: 2,
		name:    "folders_messages_inline_and_pending_ops",
		sql: `
CREATE TABLE IF NOT EXISTS folders (
	account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	display_name TEXT NOT NULL,
	special_use TEXT NOT NULL DEFAULT '',
	no_select INTEGER NOT NULL DEFAULT 0,
	uid_validity INTEGER NOT NULL DEFAULT 0,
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
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (account_id, folder_name, uid_validity, uid)
);
`,
	},
	{
		version: 3,
		name:    "fts5_search_and_cache_settings",
		sql: `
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
`,
	},
	{
		version: 4,
		name:    "pending_ops_versioning",
		sql: `
ALTER TABLE pending_ops ADD COLUMN op_version INTEGER NOT NULL DEFAULT 1;
`,
	},
	{
		version: 5,
		name:    "account_oauth_client_id",
		sql: `
ALTER TABLE accounts ADD COLUMN oauth_client_id TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version: 6,
		name:    "folder_incremental_sync",
		sql: `
ALTER TABLE folders ADD COLUMN highest_modseq INTEGER NOT NULL DEFAULT 0;
ALTER TABLE folders ADD COLUMN last_uid_next INTEGER NOT NULL DEFAULT 0;
`,
	},
	{
		version: 7,
		name:    "folder_hierarchy_and_sort",
		sql: `
ALTER TABLE folders ADD COLUMN delimiter TEXT;
ALTER TABLE folders ADD COLUMN sort_order INTEGER;
ALTER TABLE folders ADD COLUMN sort_parent TEXT NOT NULL DEFAULT '';
ALTER TABLE folders ADD COLUMN missing INTEGER NOT NULL DEFAULT 0;
`,
	},
	{
		version: 8,
		name:    "folder_recheck_flag",
		sql: `
ALTER TABLE folders ADD COLUMN needs_recheck INTEGER NOT NULL DEFAULT 0;
`,
	},
}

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

	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)", dbPath)
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	raw.SetMaxOpenConns(1)

	db := &DB{sql: raw, path: dbPath}
	if err := db.migrate(); err != nil {
		_ = raw.Close()
		return nil, err
	}
	_ = os.Chmod(dbPath, 0o600)
	return db, nil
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
	if _, err := d.sql.Exec(`
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			applied_at INTEGER NOT NULL DEFAULT (unixepoch())
		);
	`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	for _, m := range migrations {
		var exists int
		err := d.sql.QueryRow(`SELECT COUNT(1) FROM schema_migrations WHERE version = ?`, m.version).Scan(&exists)
		if err != nil {
			return fmt.Errorf("check migration %d: %w", m.version, err)
		}
		if exists > 0 {
			continue
		}
		tx, err := d.sql.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(m.sql); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply migration %d (%s): %w", m.version, m.name, err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations (version, name) VALUES (?, ?)`, m.version, m.name); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration %d: %w", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %d: %w", m.version, err)
		}
	}
	return nil
}
