package store

import (
	"database/sql"
	"encoding/json"
	"errors"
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
	UIDValidity     uint32
	UnreadCount     int
	UnreadKnown     bool
	OldestLoadedUID uint32
	HasMore         bool
	HighestModSeq   uint64
	LastUIDNext     uint32
	SyncedAt        time.Time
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
// sync cursors when not overwritten.
func (d *DB) UpsertFolders(accountID string, folders []FolderRecord) error {
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	for _, f := range folders {
		noSel := 0
		if f.NoSelect {
			noSel = 1
		}
		unreadKnown := 0
		if f.UnreadKnown {
			unreadKnown = 1
		}
		hasMore := 0
		if f.HasMore {
			hasMore = 1
		}
		_, err := tx.Exec(`
			INSERT INTO folders (
				account_id, name, display_name, special_use, no_select,
				uid_validity, unread_count, unread_known, oldest_loaded_uid, has_more, synced_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(account_id, name) DO UPDATE SET
				display_name = excluded.display_name,
				special_use = excluded.special_use,
				no_select = excluded.no_select,
				uid_validity = CASE WHEN folders.uid_validity = 0 AND excluded.uid_validity > 0 THEN excluded.uid_validity ELSE folders.uid_validity END,
				unread_count = CASE WHEN excluded.unread_known = 1 THEN excluded.unread_count ELSE folders.unread_count END,
				unread_known = CASE WHEN excluded.unread_known = 1 THEN 1 ELSE folders.unread_known END,
				oldest_loaded_uid = CASE WHEN excluded.oldest_loaded_uid > 0 THEN excluded.oldest_loaded_uid ELSE folders.oldest_loaded_uid END,
				has_more = CASE WHEN excluded.synced_at > 0 THEN excluded.has_more ELSE folders.has_more END,
				synced_at = CASE WHEN excluded.synced_at > 0 THEN excluded.synced_at ELSE folders.synced_at END
		`, accountID, f.Name, f.DisplayName, f.SpecialUse, noSel,
			f.UIDValidity, f.UnreadCount, unreadKnown, f.OldestLoadedUID, hasMore, f.SyncedAt.Unix())
		if err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return nil
}

// ListFolders returns all synced folders for accountID.
func (d *DB) ListFolders(accountID string) ([]FolderRecord, error) {
	rows, err := d.sql.Query(`
		SELECT account_id, name, display_name, special_use, no_select,
		       uid_validity, unread_count, unread_known, oldest_loaded_uid, has_more,
		       highest_modseq, last_uid_next, synced_at
		FROM folders
		WHERE account_id = ?
		ORDER BY
			CASE WHEN UPPER(name) = 'INBOX' THEN 0 ELSE 1 END,
			name ASC
	`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []FolderRecord
	for rows.Next() {
		var f FolderRecord
		var noSel, unreadKnown, hasMore int
		var uidVal, oldest, lastUIDNext uint32
		var highestModSeq uint64
		var synced int64
		if err := rows.Scan(
			&f.AccountID, &f.Name, &f.DisplayName, &f.SpecialUse, &noSel,
			&uidVal, &f.UnreadCount, &unreadKnown, &oldest, &hasMore,
			&highestModSeq, &lastUIDNext, &synced,
		); err != nil {
			return nil, err
		}
		f.NoSelect = noSel != 0
		f.UIDValidity = uidVal
		f.UnreadKnown = unreadKnown != 0
		f.OldestLoadedUID = oldest
		f.HasMore = hasMore != 0
		f.HighestModSeq = highestModSeq
		f.LastUIDNext = lastUIDNext
		if synced > 0 {
			f.SyncedAt = time.Unix(synced, 0)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// GetFolder loads a single folder record, returning (nil, nil) if absent.
func (d *DB) GetFolder(accountID, folderName string) (*FolderRecord, error) {
	var f FolderRecord
	var noSel, unreadKnown, hasMore int
	var uidVal, oldest, lastUIDNext uint32
	var highestModSeq uint64
	var synced int64
	err := d.sql.QueryRow(`
		SELECT account_id, name, display_name, special_use, no_select,
		       uid_validity, unread_count, unread_known, oldest_loaded_uid, has_more,
		       highest_modseq, last_uid_next, synced_at
		FROM folders WHERE account_id = ? AND name = ?
	`, accountID, folderName).Scan(
		&f.AccountID, &f.Name, &f.DisplayName, &f.SpecialUse, &noSel,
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

// HandleUIDValidityChange checks whether folder's UIDVALIDITY changed inside a single transaction.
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
		SET uid_validity = ?, oldest_loaded_uid = 0, has_more = 0, highest_modseq = 0, last_uid_next = 0, synced_at = ?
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
	for _, m := range msgs {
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

		// Preserve local unread state if an unsynced pending_op exists for this exact identity.
		var hasPending int
		_ = tx.QueryRow(`
			SELECT COUNT(1) FROM pending_ops
			WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
		`, m.Identity.AccountID, m.Identity.FolderName, m.Identity.UIDValidity, m.Identity.UID).Scan(&hasPending)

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
				unread = CASE WHEN ? > 0 THEN messages.unread ELSE excluded.unread END,
				has_attachments = excluded.has_attachments,
				attachments_json = CASE WHEN messages.body_cached = 1 THEN messages.attachments_json ELSE excluded.attachments_json END
		`, m.Identity.AccountID, m.Identity.FolderName, m.Identity.UIDValidity, m.Identity.UID,
			m.FromName, m.FromAddr, m.ToAddr, m.Subject, m.Snippet,
			m.ReceivedAt.Unix(), unreadInt, hasAttInt, attJSON, hasPending)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return nil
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
	_, err = tx.Exec(`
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
		_ = tx.Rollback()
		return err
	}

	if _, err := tx.Exec(`
		DELETE FROM inline_resources
		WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
	`, id.AccountID, id.FolderName, id.UIDValidity, id.UID); err != nil {
		_ = tx.Rollback()
		return err
	}

	for _, res := range inlines {
		if res.CID == "" || len(res.Data) == 0 {
			continue
		}
		_, err := tx.Exec(`
			INSERT INTO inline_resources (account_id, folder_name, uid_validity, uid, cid, content_type, data, size_bytes)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		`, id.AccountID, id.FolderName, id.UIDValidity, id.UID, res.CID, res.ContentType, res.Data, len(res.Data))
		if err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_ = d.UpsertMessageFTS(id, plain)
	_, _ = d.EnforceCacheLimit(d.GetCacheLimitBytes())
	return nil
}

// LoadMessageBody returns the cached message (including body and inline cid: resources) and touches last_accessed_at.
func (d *DB) LoadMessageBody(id MessageIdentity) (*MessageRecord, []InlineResourceRecord, error) {
	var m MessageRecord
	var recv, accessed int64
	var unread, hasAtt, cached int
	var attJSON string
	err := d.sql.QueryRow(`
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

	_, _ = d.sql.Exec(`
		UPDATE messages SET last_accessed_at = ?
		WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
	`, time.Now().Unix(), id.AccountID, id.FolderName, id.UIDValidity, id.UID)

	rows, err := d.sql.Query(`
		SELECT cid, content_type, data
		FROM inline_resources
		WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
	`, id.AccountID, id.FolderName, id.UIDValidity, id.UID)
	if err != nil {
		return &m, nil, err
	}
	defer rows.Close()

	var inlines []InlineResourceRecord
	for rows.Next() {
		var r InlineResourceRecord
		if err := rows.Scan(&r.CID, &r.ContentType, &r.Data); err != nil {
			return &m, nil, err
		}
		inlines = append(inlines, r)
	}
	return &m, inlines, rows.Err()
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
	rows, err := d.sql.Query(`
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
			rows.Close()
			return nil, err
		}
		if !presentUIDs[uid] {
			toDelete = append(toDelete, uid)
		}
	}
	rows.Close()
	if len(toDelete) == 0 {
		return nil, nil
	}

	tx, err := d.sql.Begin()
	if err != nil {
		return nil, err
	}
	for _, uid := range toDelete {
		if _, err := tx.Exec(`
			DELETE FROM messages
			WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
		`, accountID, folderName, uidValidity, uid); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
		if _, err := tx.Exec(`
			DELETE FROM pending_ops
			WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ?
		`, accountID, folderName, uidValidity, uid); err != nil {
			_ = tx.Rollback()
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
	res, err := tx.Exec(`
		DELETE FROM pending_ops
		WHERE account_id = ? AND folder_name = ? AND uid_validity = ? AND uid = ? AND op_version = ?
	`, id.AccountID, id.FolderName, id.UIDValidity, id.UID, opVersion)
	if err != nil {
		_ = tx.Rollback()
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		_ = tx.Rollback()
		return false, err
	}
	if n == 0 {
		_ = tx.Rollback()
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
		_ = tx.Rollback()
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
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
