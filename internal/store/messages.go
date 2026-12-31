package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"
)

// MessageIdentity uniquely identifies an email in IMAP without relying on sequence numbers.
type MessageIdentity struct {
	AccountID   string
	FolderName  string
	UIDValidity uint32
	UID         uint32
}

// FolderRecord represents a synced mailbox folder in SQLite.
type FolderRecord struct {
	AccountID       string
	Name            string
	DisplayName     string
	SpecialUse      string
	NoSelect        bool
	Delimiter       string
	DelimiterKnown  bool
	SortOrder       int
	HasSortOrder    bool
	SortParent      string
	Missing         bool
	NeedsRecheck    bool
	UIDValidity     uint32
	UnreadCount     int
	UnreadKnown     bool
	OldestLoadedUID uint32
	HasMore         bool
	HighestModSeq   uint64
	LastUIDNext     uint32
	SyncedAt        time.Time

	// 展示层派生字段，由 ArrangeFolders / ListFolders 填充。
	DisplayParent            string
	DisplayDepth             int
	FlattenedFromVirtualRoot bool
	DuplicateDisplayName     bool
}

// AttachmentMeta stores attachment descriptors in messages.attachments_json (bytes downloaded on demand).
type AttachmentMeta struct {
	ID          string `json:"id"`
	PartID      string `json:"part_id,omitempty"`
	Encoding    string `json:"encoding,omitempty"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
}

// InlineResourceRecord stores one cid: inline resource tied to its owning message.
type InlineResourceRecord struct {
	CID         string
	ContentType string
	Data        []byte
}

// MessageRecord represents a cached email header and optional cached body.
type MessageRecord struct {
	Identity       MessageIdentity
	FromName       string
	FromAddr       string
	ToAddr         string
	Subject        string
	Snippet        string
	ReceivedAt     time.Time
	Unread         bool
	HasAttachments bool
	BodyCached     bool
	BodyPlain      string
	BodyHTML       string
	Attachments    []AttachmentMeta
	LastAccessedAt time.Time
	BodySizeBytes  int64
}

// ErrUIDValidityMismatch indicates a folder's persisted UIDVALIDITY differs from the caller's generation.
var ErrUIDValidityMismatch = errors.New("folder uid_validity mismatch")

// PendingFlagOp represents one persisted offline/pending \Seen flag intent per message.
type PendingFlagOp struct {
	Identity   MessageIdentity
	TargetSeen bool
	OpVersion  int64
	UpdatedAt  time.Time
}

// UpsertFolders replaces/updates folder metadata for accountID while keeping existing
// sync cursors and custom sibling order when not overwritten.
func (d *DB) UpsertFolders(accountID string, folders []FolderRecord) error {
	return d.ReconcileFolders(accountID, "", folders, false)
}

// ListFolders returns all visible synced folders for accountID in deterministic sidebar tree order.
func (d *DB) ListFolders(accountID string) ([]FolderRecord, error) {
	provider, err := queryAccountProviderDB(d.sql, accountID)
	if err != nil {
		return nil, err
	}
	rows, err := d.sql.Query(`
		SELECT account_id, name, display_name, special_use, no_select,
		       delimiter, sort_order, sort_parent, missing, needs_recheck,
		       uid_validity, unread_count, unread_known, oldest_loaded_uid, has_more,
		       highest_modseq, last_uid_next, synced_at
		FROM folders
		WHERE account_id = ? AND missing = 0
	`, accountID)
	if err != nil {
		return nil, err
	}
	raw, scanErr := scanFolderRows(rows)
	_ = rows.Close()
	if scanErr != nil {
		return nil, scanErr
	}
	return ArrangeFolders(provider, raw), nil
}

// GetFolder loads a single folder record, returning (nil, nil) if absent.
func (d *DB) GetFolder(accountID, folderName string) (*FolderRecord, error) {
	var f FolderRecord
	var noSel, unreadKnown, hasMore, missing, needsRecheck int
	var uidVal, oldest, lastUIDNext uint32
	var highestModSeq uint64
	var synced int64
	var delim sql.NullString
	var sortOrder sql.NullInt64
	err := d.sql.QueryRow(`
		SELECT account_id, name, display_name, special_use, no_select,
		       delimiter, sort_order, sort_parent, missing, needs_recheck,
		       uid_validity, unread_count, unread_known, oldest_loaded_uid, has_more,
		       highest_modseq, last_uid_next, synced_at
		FROM folders WHERE account_id = ? AND name = ?
	`, accountID, folderName).Scan(
		&f.AccountID, &f.Name, &f.DisplayName, &f.SpecialUse, &noSel,
		&delim, &sortOrder, &f.SortParent, &missing, &needsRecheck,
		&uidVal, &f.UnreadCount, &unreadKnown, &oldest, &hasMore,
		&highestModSeq, &lastUIDNext, &synced,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	f.NoSelect = noSel != 0
	f.DelimiterKnown = delim.Valid
	if delim.Valid {
		f.Delimiter = delim.String
	}
	f.HasSortOrder = sortOrder.Valid
	if sortOrder.Valid {
		f.SortOrder = int(sortOrder.Int64)
	}
	f.Missing = missing != 0
	f.NeedsRecheck = needsRecheck != 0
	f.UIDValidity = uidVal
	f.UnreadKnown = unreadKnown != 0
	f.OldestLoadedUID = oldest
	f.HasMore = hasMore != 0
	f.HighestModSeq = highestModSeq
	f.LastUIDNext = lastUIDNext
	if synced > 0 {
		f.SyncedAt = time.Unix(synced, 0)
	}
	return &f, nil
}

// UpdateFolderIncrementalState records the folder's latest CONDSTORE HIGHESTMODSEQ and UIDNEXT
// for subsequent incremental refreshes without altering unrelated sync state.
func (d *DB) UpdateFolderIncrementalState(accountID, folderName string, uidValidity uint32, highestModSeq uint64, lastUIDNext uint32) error {
	_, err := d.sql.Exec(`
		UPDATE folders
		SET highest_modseq = ?, last_uid_next = ?
		WHERE account_id = ? AND name = ? AND (uid_validity = 0 OR uid_validity = ?)
	`, highestModSeq, lastUIDNext, accountID, folderName, uidValidity)
	return err
}

// UpdateFolderSyncState updates UIDVALIDITY (only when previously unset), unread count,
// pagination cursor, and sync timestamp. It refuses to silently overwrite an existing non-zero
// UIDVALIDITY with a different generation.
func (d *DB) UpdateFolderSyncState(accountID, folderName string, uidValidity uint32, unreadCount int, unreadKnown bool, oldestUID uint32, hasMore bool) error {
	uk, hm := 0, 0
	if unreadKnown {
		uk = 1
	}
	if hasMore {
		hm = 1
	}
	res, err := d.sql.Exec(`
		UPDATE folders
		SET uid_validity = CASE WHEN uid_validity = 0 AND ? > 0 THEN ? ELSE uid_validity END,
		    unread_count = CASE WHEN ? = 1 THEN ? ELSE unread_count END,
		    unread_known = CASE WHEN ? = 1 THEN 1 ELSE unread_known END,
		    oldest_loaded_uid = ?,
		    has_more = ?,
		    needs_recheck = 0,
		    synced_at = ?
		WHERE account_id = ? AND name = ? AND (uid_validity = 0 OR uid_validity = ?)
	`, uidValidity, uidValidity, uk, unreadCount, uk, oldestUID, hm, time.Now().Unix(), accountID, folderName, uidValidity)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		var cur uint32
		if qErr := d.sql.QueryRow(`SELECT uid_validity FROM folders WHERE account_id = ? AND name = ?`, accountID, folderName).Scan(&cur); qErr == nil && cur != 0 && cur != uidValidity {
			return ErrUIDValidityMismatch
		}
	}
	return nil
}

// UpdateFolderUnreadCount 仅更新目录未读计数，不修改分页游标或 needs_recheck 状态。
func (d *DB) UpdateFolderUnreadCount(accountID, folderName string, uidValidity uint32, unreadCount int) error {
	_, err := d.sql.Exec(`
		UPDATE folders
		SET unread_count = ?, unread_known = 1
		WHERE account_id = ? AND name = ? AND needs_recheck = 0 AND (uid_validity = 0 OR uid_validity = ?)
	`, unreadCount, accountID, folderName, uidValidity)
	return err
}

// If previously 0, it initializes uid_validity to newUIDValidity without rebuilding.
// If it changed from a non-zero value, it atomically drops stale messages/inline resources/pending_ops/FTS
// for that folder, resets the pagination cursor, and returns the dropped pending ops so the caller can notify the user.
func (d *DB) HandleUIDValidityChange(accountID, folderName string, newUIDValidity uint32) ([]PendingFlagOp, bool, error) {
	if newUIDValidity == 0 {
		return nil, false, nil
	}
	tx, err := d.sql.Begin()
	if err != nil {
		return nil, false, err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	var curUIDValidity uint32
	err = tx.QueryRow(`SELECT uid_validity FROM folders WHERE account_id = ? AND name = ?`, accountID, folderName).Scan(&curUIDValidity)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if curUIDValidity == newUIDValidity {
		return nil, false, nil
	}
	if curUIDValidity == 0 {
		if _, err := tx.Exec(`UPDATE folders SET uid_validity = ? WHERE account_id = ? AND name = ?`, newUIDValidity, accountID, folderName); err != nil {
			return nil, false, err
		}
		if err := tx.Commit(); err != nil {
			return nil, false, err
		}
		tx = nil
		return nil, false, nil
	}

	rows, err := tx.Query(`
		SELECT account_id, folder_name, uid_validity, uid, target_seen, op_version, updated_at
		FROM pending_ops
		WHERE account_id = ? AND folder_name = ?
		ORDER BY updated_at ASC
	`, accountID, folderName)
	if err != nil {
		return nil, false, err
	}
	dropped, scanErr := scanPendingOps(rows)
	rows.Close()
	if scanErr != nil {
		return nil, false, scanErr
	}

	if _, err := tx.Exec(`DELETE FROM messages WHERE account_id = ? AND folder_name = ?`, accountID, folderName); err != nil {
		return nil, false, err
	}
	if _, err := tx.Exec(`DELETE FROM pending_ops WHERE account_id = ? AND folder_name = ?`, accountID, folderName); err != nil {
		return nil, false, err
	}
	if _, err := tx.Exec(`DELETE FROM message_fts WHERE account_id = ? AND folder_name = ?`, accountID, folderName); err != nil {
		return nil, false, err
	}
	if _, err := tx.Exec(`
		UPDATE folders
		SET uid_validity = ?, unread_count = 0, unread_known = 0, oldest_loaded_uid = 0, has_more = 0, highest_modseq = 0, last_uid_next = 0, synced_at = ?
		WHERE account_id = ? AND name = ?
	`, newUIDValidity, time.Now().Unix(), accountID, folderName); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	tx = nil
	return dropped, true, nil
}

// UpsertMessageHeaders saves fetched message headers while preserving any cached body,
// snippet, and local unread state whenever a pending_op still exists for that message.
func (d *DB) UpsertMessageHeaders(msgs []MessageRecord) error {
	if len(msgs) == 0 {
		return nil
	}
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	checkedFolder := make(map[string]uint32)
	for _, m := range msgs {
		// 同一目录在写前核对 folders.uid_validity，防止并发重建后旧代数据回插污染。
		fkey := m.Identity.AccountID + "\x00" + m.Identity.FolderName
		curUV, ok := checkedFolder[fkey]
		if !ok {
			var uv uint32
			qErr := tx.QueryRow(`SELECT uid_validity FROM folders WHERE account_id = ? AND name = ?`,
				m.Identity.AccountID, m.Identity.FolderName).Scan(&uv)
			if qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
				return qErr
			}
			curUV = uv
			checkedFolder[fkey] = curUV
		}
		if curUV != 0 && m.Identity.UIDValidity != 0 && curUV != m.Identity.UIDValidity {
			return ErrUIDValidityMismatch
		}

		unreadInt := 0
		if m.Unread {
			unreadInt = 1
		}
		hasAttInt := 0
		if m.HasAttachments {
			hasAttInt = 1
		}
		attJSON := "[]"
		if len(m.Attachments) > 0 {
			if b, err := json.Marshal(m.Attachments); err == nil {
				attJSON = string(b)
			}
		}

		_, err := tx.Exec(`
			INSERT INTO messages (
				account_id, folder_name, uid_validity, uid,
				from_name, from_addr, to_addr, subject, snippet,
				received_at, unread, has_attachments, attachments_json
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(account_id, folder_name, uid_validity, uid) DO UPDATE SET
				from_name = excluded.from_name,
				from_addr = excluded.from_addr,
				to_addr = excluded.to_addr,
				subject = excluded.subject,
				snippet = CASE WHEN messages.snippet != '' THEN messages.snippet ELSE excluded.snippet END,
				received_at = excluded.received_at,
				unread = CASE WHEN EXISTS(
					SELECT 1 FROM pending_ops p
					WHERE p.account_id = excluded.account_id
					  AND p.folder_name = excluded.folder_name
					  AND p.uid_validity = excluded.uid_validity
					  AND p.uid = excluded.uid
				) THEN messages.unread ELSE excluded.unread END,
				has_attachments = excluded.has_attachments,
				attachments_json = CASE WHEN messages.body_cached = 1 THEN messages.attachments_json ELSE excluded.attachments_json END
		`, m.Identity.AccountID, m.Identity.FolderName, m.Identity.UIDValidity, m.Identity.UID,
			m.FromName, m.FromAddr, m.ToAddr, m.Subject, m.Snippet,
			m.ReceivedAt.Unix(), unreadInt, hasAttInt, attJSON)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SaveMessageBody caches parsed body text, HTML, snippet, attachments metadata, and cid: resources.
func (d *DB) SaveMessageBody(id MessageIdentity, plain, html, snippet string, attachments []AttachmentMeta, inlines []InlineResourceRecord) error {
	now := time.Now().Unix()
	attJSON := "[]"
	if len(attachments) > 0 {
		if b, err := json.Marshal(attachments); err == nil {
			attJSON = string(b)
		}
	}
	hasAtt := 0
	if len(attachments) > 0 {
		hasAtt = 1
	}

	// Include plain-text FTS footprint estimate in body_size_bytes alongside plain + html + inlines.
	var totalSize int64 = int64(len(plain)*2 + len(html))
	for _, r := range inlines {
		totalSize += int64(len(r.Data))
	}

	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(`
		UPDATE messages
		SET body_cached = 1,
		    body_plain = ?,
		    body_html = ?,
		    snippet = CASE WHEN ? != '' THEN ? ELSE snippet END,
		    has_attachments = CASE WHEN ? = 1 THEN 1 ELSE has_attachments END,
		    attachments_json = ?,
		    last_accessed_at = ?,
		    body_size_bytes = ?
		WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
	`, plain, html, snippet, snippet, hasAtt, attJSON, now, totalSize,
		id.AccountID, id.FolderName, id.UIDValidity, id.UID)
	if err != nil {
		return err
	}
	// 若邮件已被移除或所属账户已被删除，绝不继续写入 inline_resources 或 message_fts 孤儿数据。
	if affected, err := res.RowsAffected(); err != nil {
		return err
	} else if affected == 0 {
		return nil
	}

	if _, err := tx.Exec(`
		DELETE FROM inline_resources
		WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
	`, id.AccountID, id.FolderName, id.UIDValidity, id.UID); err != nil {
		return err
	}

	for _, res := range inlines {
		if res.CID == "" || len(res.Data) == 0 {
			continue
		}
		_, err := tx.Exec(`
			INSERT OR REPLACE INTO inline_resources (account_id, folder_name, uid_validity, uid, cid, content_type, data, size_bytes)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		`, id.AccountID, id.FolderName, id.UIDValidity, id.UID, res.CID, res.ContentType, res.Data, len(res.Data))
		if err != nil {
			return err
		}
	}
	if err := upsertMessageFTSTx(tx, id, plain); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_, _ = d.EnforceCacheLimit(d.GetCacheLimitBytes())
	return nil
}

// LoadMessageBody returns the cached message (including body and inline cid: resources) and touches last_accessed_at.
func (d *DB) LoadMessageBody(id MessageIdentity) (*MessageRecord, []InlineResourceRecord, error) {
	tx, err := d.sql.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var m MessageRecord
	var recv, accessed int64
	var unread, hasAtt, cached int
	var attJSON string
	err = tx.QueryRow(`
		SELECT account_id, folder_name, uid_validity, uid,
		       from_name, from_addr, to_addr, subject, snippet,
		       received_at, unread, has_attachments, body_cached,
		       body_plain, body_html, attachments_json, last_accessed_at, body_size_bytes
		FROM messages
		WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
	`, id.AccountID, id.FolderName, id.UIDValidity, id.UID).Scan(
		&m.Identity.AccountID, &m.Identity.FolderName, &m.Identity.UIDValidity, &m.Identity.UID,
		&m.FromName, &m.FromAddr, &m.ToAddr, &m.Subject, &m.Snippet,
		&recv, &unread, &hasAtt, &cached,
		&m.BodyPlain, &m.BodyHTML, &attJSON, &accessed, &m.BodySizeBytes,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	m.ReceivedAt = time.Unix(recv, 0)
	m.Unread = unread != 0
	m.HasAttachments = hasAtt != 0
	m.BodyCached = cached != 0
	if accessed > 0 {
		m.LastAccessedAt = time.Unix(accessed, 0)
	}
	_ = json.Unmarshal([]byte(attJSON), &m.Attachments)

	if !m.BodyCached {
		return &m, nil, nil
	}

	if _, err := tx.Exec(`
		UPDATE messages SET last_accessed_at = ?
		WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ? AND body_cached = 1
	`, time.Now().Unix(), id.AccountID, id.FolderName, id.UIDValidity, id.UID); err != nil {
		return nil, nil, err
	}

	rows, err := tx.Query(`
		SELECT cid, content_type, data
		FROM inline_resources
		WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
	`, id.AccountID, id.FolderName, id.UIDValidity, id.UID)
	if err != nil {
		return nil, nil, err
	}

	var inlines []InlineResourceRecord
	for rows.Next() {
		var r InlineResourceRecord
		if err := rows.Scan(&r.CID, &r.ContentType, &r.Data); err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		inlines = append(inlines, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, err
	}
	_ = rows.Close()

	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return &m, inlines, nil
}

// ListMessageUIDs 仅查询指定目录与 UIDVALIDITY 下本地已缓存的 UID 集合，避免同步比对读取全字段。
func (d *DB) ListMessageUIDs(accountID, folderName string, uidValidity uint32) (map[uint32]struct{}, error) {
	rows, err := d.sql.Query(`
		SELECT uid FROM messages
		WHERE account_id = ? AND folder_name = ? AND uid_validity = ?
	`, accountID, folderName, uidValidity)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[uint32]struct{})
	for rows.Next() {
		var uid uint32
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		out[uid] = struct{}{}
	}
	return out, rows.Err()
}

// ListMessageUnreadStates 仅查询指定目录与 UIDVALIDITY 的邮件未读标志，供历史滚动增量同步轻量更新已读状态。
func (d *DB) ListMessageUnreadStates(accountID, folderName string, uidValidity uint32) (map[uint32]bool, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if uidValidity > 0 {
		rows, err = d.sql.Query(`
			SELECT uid, unread FROM messages
			WHERE account_id = ? AND folder_name = ? AND uid_validity = ?
		`, accountID, folderName, uidValidity)
	} else {
		rows, err = d.sql.Query(`
			SELECT uid, unread FROM messages
			WHERE account_id = ? AND folder_name = ?
		`, accountID, folderName)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[uint32]bool)
	for rows.Next() {
		var uid uint32
		var unread int
		if err := rows.Scan(&uid, &unread); err != nil {
			return nil, err
		}
		out[uid] = unread != 0
	}
	return out, rows.Err()
}

// ListMessagesByUIDs 按 UID 列表精确读取指定目录的已缓存邮件头（保持按收到时间与 UID 倒序）。
func (d *DB) ListMessagesByUIDs(accountID, folderName string, uidValidity uint32, uids []uint32) ([]MessageRecord, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	uniq := make([]uint32, 0, len(uids))
	seen := make(map[uint32]struct{}, len(uids))
	for _, u := range uids {
		if _, ok := seen[u]; ok {
			continue
		}
		seen[u] = struct{}{}
		uniq = append(uniq, u)
	}

	const batchSize = 200
	var out []MessageRecord
	for start := 0; start < len(uniq); start += batchSize {
		end := min(len(uniq), start+batchSize)
		chunk := uniq[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		var (
			query string
			args  []any
		)
		if uidValidity > 0 {
			query = `
				SELECT account_id, folder_name, uid_validity, uid,
				       from_name, from_addr, to_addr, subject, snippet,
				       received_at, unread, has_attachments, body_cached, attachments_json
				FROM messages
				WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid IN (` + placeholders + `)
				ORDER BY received_at DESC, uid DESC
			`
			args = make([]any, 0, 3+len(chunk))
			args = append(args, accountID, folderName, uidValidity)
		} else {
			query = `
				SELECT account_id, folder_name, uid_validity, uid,
				       from_name, from_addr, to_addr, subject, snippet,
				       received_at, unread, has_attachments, body_cached, attachments_json
				FROM messages
				WHERE account_id = ? AND folder_name = ? AND uid IN (` + placeholders + `)
				ORDER BY received_at DESC, uid DESC
			`
			args = make([]any, 0, 2+len(chunk))
			args = append(args, accountID, folderName)
		}
		for _, u := range chunk {
			args = append(args, u)
		}

		rows, err := d.sql.Query(query, args...)
		if err != nil {
			return nil, err
		}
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
				_ = rows.Close()
				return nil, err
			}
			m.ReceivedAt = time.Unix(recv, 0)
			m.Unread = unread != 0
			m.HasAttachments = hasAtt != 0
			m.BodyCached = cached != 0
			_ = json.Unmarshal([]byte(attJSON), &m.Attachments)
			out = append(out, m)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	if len(uniq) > batchSize && len(out) > 1 {
		sort.Slice(out, func(i, j int) bool {
			if !out[i].ReceivedAt.Equal(out[j].ReceivedAt) {
				return out[i].ReceivedAt.After(out[j].ReceivedAt)
			}
			return out[i].Identity.UID > out[j].Identity.UID
		})
	}
	return out, nil
}

// ListMessages returns cached message headers in folder ordered newest-first.
// When limit <= 0, all cached messages in the folder are returned without an artificial ceiling.
func (d *DB) ListMessages(accountID, folderName string, limit int) ([]MessageRecord, error) {
	var rows *sql.Rows
	var err error
	if limit > 0 {
		rows, err = d.sql.Query(`
			SELECT account_id, folder_name, uid_validity, uid,
			       from_name, from_addr, to_addr, subject, snippet,
			       received_at, unread, has_attachments, body_cached, attachments_json
			FROM messages
			WHERE account_id = ? AND folder_name = ?
			ORDER BY received_at DESC, uid DESC
			LIMIT ?
		`, accountID, folderName, limit)
	} else {
		rows, err = d.sql.Query(`
			SELECT account_id, folder_name, uid_validity, uid,
			       from_name, from_addr, to_addr, subject, snippet,
			       received_at, unread, has_attachments, body_cached, attachments_json
			FROM messages
			WHERE account_id = ? AND folder_name = ?
			ORDER BY received_at DESC, uid DESC
		`, accountID, folderName)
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

// RemoveMissingUIDsInRange removes cached messages in [minUID, maxUID] that are no longer present in presentUIDs.
func (d *DB) RemoveMissingUIDsInRange(accountID, folderName string, uidValidity, minUID, maxUID uint32, presentUIDs map[uint32]bool) ([]uint32, error) {
	tx, err := d.sql.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(`
		SELECT uid FROM messages
		WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid >= ? AND uid <= ?
	`, accountID, folderName, uidValidity, minUID, maxUID)
	if err != nil {
		return nil, err
	}
	var toDelete []uint32
	for rows.Next() {
		var uid uint32
		if err := rows.Scan(&uid); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if !presentUIDs[uid] {
			toDelete = append(toDelete, uid)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if len(toDelete) == 0 {
		return nil, nil
	}

	for _, uid := range toDelete {
		if _, err := tx.Exec(`
			DELETE FROM messages
			WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
		`, accountID, folderName, uidValidity, uid); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`
			DELETE FROM pending_ops
			WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
		`, accountID, folderName, uidValidity, uid); err != nil {
			return nil, err
		}
		// FTS5 虚拟表无外键级联，必须同事务清理已删邮件的明文索引。
		if _, err := tx.Exec(`
			DELETE FROM message_fts
			WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
		`, accountID, folderName, uidValidity, uid); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return toDelete, nil
}

// QueuePendingFlagOp persists the latest local read/unread intent and updates local message unread state
// (adjusting folder unread count by at most 1 if the local flag actually flipped).
func (d *DB) QueuePendingFlagOp(id MessageIdentity, targetSeen bool) (bool, error) {
	tx, err := d.sql.Begin()
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	var curUnread int
	err = tx.QueryRow(`
		SELECT unread FROM messages
		WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
	`, id.AccountID, id.FolderName, id.UIDValidity, id.UID).Scan(&curUnread)
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return false, nil
	}
	if err != nil {
		_ = tx.Rollback()
		return false, err
	}

	newUnread := 1
	if targetSeen {
		newUnread = 0
	}
	changed := curUnread != newUnread

	seenInt := 0
	if targetSeen {
		seenInt = 1
	}
	if _, err := tx.Exec(`
		INSERT INTO pending_ops (account_id, folder_name, uid_validity, uid, target_seen, op_version, updated_at)
		VALUES (?, ?, ?, ?, ?, 1, ?)
		ON CONFLICT(account_id, folder_name, uid_validity, uid) DO UPDATE SET
			target_seen = excluded.target_seen,
			op_version = pending_ops.op_version + 1,
			updated_at = excluded.updated_at
	`, id.AccountID, id.FolderName, id.UIDValidity, id.UID, seenInt, time.Now().Unix()); err != nil {
		_ = tx.Rollback()
		return false, err
	}

	if changed {
		if _, err := tx.Exec(`
			UPDATE messages SET unread = ?
			WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
		`, newUnread, id.AccountID, id.FolderName, id.UIDValidity, id.UID); err != nil {
			_ = tx.Rollback()
			return false, err
		}
		delta := 1
		if targetSeen {
			delta = -1
		}
		if _, err := tx.Exec(`
			UPDATE folders
			SET unread_count = MAX(0, unread_count + ?)
			WHERE account_id = ? AND name = ? AND unread_known = 1
		`, delta, id.AccountID, id.FolderName); err != nil {
			_ = tx.Rollback()
			return false, err
		}
	}

	if err := tx.Commit(); err != nil {
		return false, err
	}
	return changed, nil
}

// ListPendingFlagOps returns all pending flag operations for accountID ordered oldest-first.
func (d *DB) ListPendingFlagOps(accountID string) ([]PendingFlagOp, error) {
	rows, err := d.sql.Query(`
		SELECT account_id, folder_name, uid_validity, uid, target_seen, op_version, updated_at
		FROM pending_ops
		WHERE account_id = ?
		ORDER BY updated_at ASC
	`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPendingOps(rows)
}

// ListPendingFlagOpsByFolder returns pending flag ops for a single folder.
func (d *DB) ListPendingFlagOpsByFolder(accountID, folderName string) ([]PendingFlagOp, error) {
	rows, err := d.sql.Query(`
		SELECT account_id, folder_name, uid_validity, uid, target_seen, op_version, updated_at
		FROM pending_ops
		WHERE account_id = ? AND folder_name = ?
		ORDER BY updated_at ASC
	`, accountID, folderName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPendingOps(rows)
}

func scanPendingOps(rows *sql.Rows) ([]PendingFlagOp, error) {
	var out []PendingFlagOp
	for rows.Next() {
		var op PendingFlagOp
		var seenInt int
		var updated int64
		if err := rows.Scan(
			&op.Identity.AccountID, &op.Identity.FolderName, &op.Identity.UIDValidity, &op.Identity.UID,
			&seenInt, &op.OpVersion, &updated,
		); err != nil {
			return nil, err
		}
		op.TargetSeen = seenInt != 0
		op.UpdatedAt = time.Unix(updated, 0)
		out = append(out, op)
	}
	return out, rows.Err()
}

// RemovePendingFlagOp deletes a pending flag operation unconditionally (used in cleanup/tests).
func (d *DB) RemovePendingFlagOp(id MessageIdentity) error {
	_, err := d.sql.Exec(`
		DELETE FROM pending_ops
		WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
	`, id.AccountID, id.FolderName, id.UIDValidity, id.UID)
	return err
}

// RemovePendingFlagOpVersion deletes a pending flag operation only if its op_version still matches.
// Returns true if the row was deleted, false if a newer local intent has already superseded it.
func (d *DB) RemovePendingFlagOpVersion(id MessageIdentity, opVersion int64) (bool, error) {
	res, err := d.sql.Exec(`
		DELETE FROM pending_ops
		WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ? AND op_version = ?
	`, id.AccountID, id.FolderName, id.UIDValidity, id.UID, opVersion)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ConfirmPendingFlagOp atomically removes a synced pending op ONLY when its op_version matches,
// and updates messages.unread to match targetSeen. If a newer user toggle incremented op_version
// while the network request was in flight, it leaves both pending_ops and messages.unread untouched
// and returns (false, nil).
func (d *DB) ConfirmPendingFlagOp(id MessageIdentity, opVersion int64, targetSeen bool) (bool, error) {
	tx, err := d.sql.Begin()
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(`
		DELETE FROM pending_ops
		WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ? AND op_version = ?
	`, id.AccountID, id.FolderName, id.UIDValidity, id.UID, opVersion)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		return false, nil
	}
	unreadInt := 1
	if targetSeen {
		unreadInt = 0
	}
	if _, err := tx.Exec(`
		UPDATE messages SET unread = ?
		WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
	`, unreadInt, id.AccountID, id.FolderName, id.UIDValidity, id.UID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// UpdateMessagesUnreadFromServer 事务批量应用服务端已读状态，跳过仍存在本地 pending_ops 的邮件，
// 并返回实际发生未读状态变化的邮件条数。
func (d *DB) UpdateMessagesUnreadFromServer(updates map[MessageIdentity]bool) (int, error) {
	if len(updates) == 0 {
		return 0, nil
	}
	tx, err := d.sql.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	changed := 0
	for id, unread := range updates {
		u := 0
		if unread {
			u = 1
		}
		res, err := tx.Exec(`
			UPDATE messages SET unread = ?
			WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
			  AND unread != ?
			  AND NOT EXISTS (
				SELECT 1 FROM pending_ops
				WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
			  )
		`, u,
			id.AccountID, id.FolderName, id.UIDValidity, id.UID, u,
			id.AccountID, id.FolderName, id.UIDValidity, id.UID)
		if err != nil {
			return 0, err
		}
		if n, rErr := res.RowsAffected(); rErr == nil && n > 0 {
			changed += int(n)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return changed, nil
}

// UpdateMessageUnreadFromServer applies server's authoritative unread state only when no pending op exists.
func (d *DB) UpdateMessageUnreadFromServer(id MessageIdentity, unread bool) error {
	u := 0
	if unread {
		u = 1
	}
	_, err := d.sql.Exec(`
		UPDATE messages SET unread = ?
		WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
		  AND NOT EXISTS (
			SELECT 1 FROM pending_ops
			WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
		  )
	`, u,
		id.AccountID, id.FolderName, id.UIDValidity, id.UID,
		id.AccountID, id.FolderName, id.UIDValidity, id.UID)
	return err
}
