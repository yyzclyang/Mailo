package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultCacheLimitBytes int64 = 1024 * 1024 * 1024 // 1 GB
	settingCacheLimitKey         = "cache_limit_bytes"
)

// AccountCacheStat reports body/inline/index disk usage for one account.
type AccountCacheStat struct {
	AccountID  string
	Email      string
	Enabled    bool
	Bytes      int64
	CachedMsgs int
}

// CacheSummary reports total and per-account body cache usage.
type CacheSummary struct {
	LimitBytes int64
	TotalBytes int64
	Accounts   []AccountCacheStat
}

// GetCacheLimitBytes returns the configured shared body cache capacity limit (default 1 GB).
func (d *DB) GetCacheLimitBytes() int64 {
	var raw string
	err := d.sql.QueryRow(`SELECT value FROM app_settings WHERE key = ?`, settingCacheLimitKey).Scan(&raw)
	if err != nil {
		return DefaultCacheLimitBytes
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return DefaultCacheLimitBytes
	}
	return v
}

// SetCacheLimitBytes persists a new shared cache capacity limit and enforces LRU eviction.
func (d *DB) SetCacheLimitBytes(limitBytes int64) (int, error) {
	if limitBytes <= 0 {
		return 0, errors.New("缓存上限必须大于 0")
	}
	_, err := d.sql.Exec(`
		INSERT INTO app_settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, settingCacheLimitKey, strconv.FormatInt(limitBytes, 10))
	if err != nil {
		return 0, err
	}
	return d.EnforceCacheLimit(limitBytes)
}

// UpsertMessageFTS updates the FTS5 plain-text index for a cached message (no HTML tags/styles).
func (d *DB) UpsertMessageFTS(id MessageIdentity, bodyPlain string) error {
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := upsertMessageFTSTx(tx, id, bodyPlain); err != nil {
		return err
	}
	return tx.Commit()
}

func upsertMessageFTSTx(tx *sql.Tx, id MessageIdentity, bodyPlain string) error {
	if _, err := tx.Exec(`
		DELETE FROM message_fts
		WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
	`, id.AccountID, id.FolderName, id.UIDValidity, id.UID); err != nil {
		return err
	}
	if strings.TrimSpace(bodyPlain) != "" {
		if _, err := tx.Exec(`
			INSERT INTO message_fts (account_id, folder_name, uid_validity, uid, body_plain)
			VALUES (?, ?, ?, ?, ?)
		`, id.AccountID, id.FolderName, id.UIDValidity, id.UID, bodyPlain); err != nil {
			return err
		}
	}
	return nil
}

func deleteAccountFTS(tx *sql.Tx, accountID string) error {
	_, err := tx.Exec(`DELETE FROM message_fts WHERE account_id = ?`, accountID)
	return err
}

// DeleteFolderFTS cleans up all FTS rows belonging to a folder (e.g. on UIDVALIDITY change).
func (d *DB) DeleteFolderFTS(accountID, folderName string) error {
	_, err := d.sql.Exec(`DELETE FROM message_fts WHERE account_id = ? AND folder_name = ?`, accountID, folderName)
	return err
}

// SearchFolderMessages searches cached messages strictly within (accountID, folderName)
// across subject, sender, and plain-text body (excluding HTML tags/styles).
// Uses FTS5 trigram for >= 3-rune queries and LIKE fallback for 1-2 rune Chinese queries.
func (d *DB) SearchFolderMessages(accountID, folderName, query string, limit int) ([]MessageRecord, error) {
	// 隔离已消失、不可选或待核对 UIDVALIDITY 的目录，避免旧邮件缓存通过本地搜索透出。
	if folderRec, err := d.GetFolder(accountID, folderName); err != nil {
		return nil, err
	} else if folderRec != nil && (folderRec.Missing || folderRec.NoSelect || folderRec.NeedsRecheck) {
		return nil, nil
	}

	q := strings.TrimSpace(strings.ReplaceAll(query, "\x00", ""))
	if q == "" {
		return d.ListMessages(accountID, folderName, limit)
	}
	if limit <= 0 {
		limit = 200
	}

	likePattern := "%" + escapeLike(strings.ToLower(q)) + "%"
	runeCount := len([]rune(q))

	var rows *sql.Rows
	var err error
	if runeCount >= 3 {
		ftsQuery := `"` + strings.ReplaceAll(q, `"`, `""`) + `"`
		// 通过 MATERIALIZED CTE 仅执行一次 FTS5 MATCH，避免 OR EXISTS 关联子查询对每行邮件重复扫描。
		rows, err = d.sql.Query(`
			WITH fts_hits AS MATERIALIZED (
				SELECT uid_validity, uid FROM message_fts
				WHERE body_plain MATCH ?
				  AND account_id = ?
				  AND folder_name = ?
			)
			SELECT m.account_id, m.folder_name, m.uid_validity, m.uid,
			       m.from_name, m.from_addr, m.to_addr, m.subject, m.snippet,
			       m.received_at, m.unread, m.has_attachments, m.body_cached, m.attachments_json
			FROM messages m
			WHERE m.account_id = ? AND m.folder_name = ?
			  AND (
				LOWER(m.subject) LIKE ? ESCAPE '\'
				OR LOWER(m.from_name) LIKE ? ESCAPE '\'
				OR LOWER(m.from_addr) LIKE ? ESCAPE '\'
				OR EXISTS (
					SELECT 1 FROM fts_hits h
					WHERE h.uid_validity = m.uid_validity
					  AND h.uid = m.uid
				)
			  )
			ORDER BY m.received_at DESC, m.uid DESC
			LIMIT ?
		`, ftsQuery, accountID, folderName, accountID, folderName, likePattern, likePattern, likePattern, limit)
	} else {
		// 1-2 rune Chinese/ASCII query: trigram FTS5 cannot index <3 chars, so scan cached body_plain directly.
		rows, err = d.sql.Query(`
			SELECT account_id, folder_name, uid_validity, uid,
			       from_name, from_addr, to_addr, subject, snippet,
			       received_at, unread, has_attachments, body_cached, attachments_json
			FROM messages
			WHERE account_id = ? AND folder_name = ?
			  AND (
				LOWER(subject) LIKE ? ESCAPE '\'
				OR LOWER(from_name) LIKE ? ESCAPE '\'
				OR LOWER(from_addr) LIKE ? ESCAPE '\'
				OR (body_cached = 1 AND LOWER(body_plain) LIKE ? ESCAPE '\')
			  )
			ORDER BY received_at DESC, uid DESC
			LIMIT ?
		`, accountID, folderName, likePattern, likePattern, likePattern, likePattern, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []MessageRecord
	for rows.Next() {
		var m MessageRecord
		var recv int64
		var unread, hasAtt, cached int
		var attJSON string
		if err := rows.Scan(
			&m.Identity.AccountID, &m.Identity.FolderName, &m.Identity.UIDValidity, &m.Identity.UID,
			&m.FromName, &m.FromAddr, &m.ToAddr, &m.Subject, &m.Snippet,
			&recv, &unread, &hasAtt, &cached, &attJSON,
		); err != nil {
			return nil, err
		}
		m.ReceivedAt = time.Unix(recv, 0)
		m.Unread = unread != 0
		m.HasAttachments = hasAtt != 0
		m.BodyCached = cached != 0
		_ = json.Unmarshal([]byte(attJSON), &m.Attachments)
		out = append(out, m)
	}
	return out, rows.Err()
}

// GetCacheSummary computes total and per-account cached body + inline + index usage.
func (d *DB) GetCacheSummary() (CacheSummary, error) {
	summary := CacheSummary{
		LimitBytes: d.GetCacheLimitBytes(),
	}
	rows, err := d.sql.Query(`
		SELECT a.id, a.email, a.enabled,
		       COALESCE(SUM(m.body_size_bytes), 0),
		       COUNT(m.account_id)
		FROM accounts a
		LEFT JOIN messages m ON m.account_id = a.id AND m.body_cached = 1
		GROUP BY a.id, a.email, a.enabled
		ORDER BY a.sort_order ASC, a.created_at ASC
	`)
	if err != nil {
		return summary, err
	}
	defer rows.Close()

	for rows.Next() {
		var st AccountCacheStat
		var en int
		if err := rows.Scan(&st.AccountID, &st.Email, &en, &st.Bytes, &st.CachedMsgs); err != nil {
			return summary, err
		}
		st.Enabled = en != 0
		summary.TotalBytes += st.Bytes
		summary.Accounts = append(summary.Accounts, st)
	}
	return summary, rows.Err()
}

// PausedAccountsWithCachedBodies lists paused accounts that currently hold cached bodies,
// so manual "Clear All Cache" can confirm impact with the user (design 0004).
func (d *DB) PausedAccountsWithCachedBodies() ([]AccountCacheStat, error) {
	sum, err := d.GetCacheSummary()
	if err != nil {
		return nil, err
	}
	var out []AccountCacheStat
	for _, st := range sum.Accounts {
		if !st.Enabled && st.CachedMsgs > 0 {
			out = append(out, st)
		}
	}
	return out, nil
}

// EnforceCacheLimit evicts least-recently-accessed cached bodies (plus inline resources
// and FTS index rows) across all accounts until total usage <= limitBytes.
// Preserves headers, short snippets, unread flags, pending_ops, and user-saved attachments.
func (d *DB) EnforceCacheLimit(limitBytes int64) (int, error) {
	if limitBytes <= 0 {
		limitBytes = d.GetCacheLimitBytes()
	}

	tx, err := d.sql.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var total int64
	if err := tx.QueryRow(`SELECT COALESCE(SUM(body_size_bytes), 0) FROM messages WHERE body_cached = 1`).Scan(&total); err != nil {
		return 0, err
	}
	if total <= limitBytes {
		return 0, nil
	}

	rows, err := tx.Query(`
		SELECT account_id, folder_name, uid_validity, uid, body_size_bytes
		FROM messages
		WHERE body_cached = 1
		ORDER BY last_accessed_at ASC, received_at ASC
	`)
	if err != nil {
		return 0, err
	}
	var victims []MessageIdentity
	for rows.Next() && total > limitBytes {
		var id MessageIdentity
		var sz int64
		if err := rows.Scan(&id.AccountID, &id.FolderName, &id.UIDValidity, &id.UID, &sz); err != nil {
			_ = rows.Close()
			return 0, err
		}
		victims = append(victims, id)
		total -= sz
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()

	if len(victims) == 0 {
		return 0, nil
	}
	if err := clearBodiesByIDsTx(tx, victims); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(victims), nil
}

// ClearAccountBodyCache removes cached bodies, inline resources, and body search index
// for accountID while keeping headers, short snippets, unread flags, and pending_ops.
func (d *DB) ClearAccountBodyCache(accountID string) error {
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM inline_resources WHERE account_id = ?`, accountID); err != nil {
		return err
	}
	if err := deleteAccountFTS(tx, accountID); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		UPDATE messages
		SET body_cached = 0, body_plain = '', body_html = '', body_size_bytes = 0, last_accessed_at = 0
		WHERE account_id = ?
	`, accountID); err != nil {
		return err
	}
	return tx.Commit()
}

// ClearAllBodyCaches clears cached bodies, inline resources, and body search index across all accounts.
func (d *DB) ClearAllBodyCaches() error {
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM inline_resources`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM message_fts`); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		UPDATE messages
		SET body_cached = 0, body_plain = '', body_html = '', body_size_bytes = 0, last_accessed_at = 0
	`); err != nil {
		return err
	}
	return tx.Commit()
}

func clearBodiesByIDsTx(tx *sql.Tx, ids []MessageIdentity) error {
	for _, id := range ids {
		if _, err := tx.Exec(`
			DELETE FROM inline_resources
			WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
		`, id.AccountID, id.FolderName, id.UIDValidity, id.UID); err != nil {
			return err
		}
		if _, err := tx.Exec(`
			DELETE FROM message_fts
			WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
		`, id.AccountID, id.FolderName, id.UIDValidity, id.UID); err != nil {
			return err
		}
		if _, err := tx.Exec(`
			UPDATE messages
			SET body_cached = 0, body_plain = '', body_html = '', body_size_bytes = 0, last_accessed_at = 0
			WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
		`, id.AccountID, id.FolderName, id.UIDValidity, id.UID); err != nil {
			return err
		}
	}
	return nil
}

func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}
