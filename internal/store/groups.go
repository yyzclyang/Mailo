package store

import (
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

var (
	ErrInvalidGroupName   = errors.New("分组名称不能为空")
	ErrGroupNameNewline   = errors.New("分组名称不能包含换行")
	ErrReservedGroupName  = errors.New("分组名称不能使用「未分组」")
	ErrDuplicateGroupName = errors.New("分组名称已存在")
	ErrGroupNotFound      = errors.New("所选分组不存在")
	ErrAccountNotFound    = errors.New("邮箱账户不存在")
	ErrTargetChanged      = errors.New("目标位置已变更，请重试")
)

// GroupCollapseTarget 区分主窗口侧栏与设置窗口各自的分组折叠状态。
type GroupCollapseTarget int

const (
	GroupCollapseSidebar GroupCollapseTarget = iota
	GroupCollapseSettings
)

// AccountGroupRecord 表示本地保存的一个邮箱分组。
type AccountGroupRecord struct {
	ID                string
	Name              string
	SortOrder         int
	SidebarCollapsed  bool
	SettingsCollapsed bool
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// NormalizeGroupName 统一去掉首尾空白并忽略大小写，用于分组重名校验。
func NormalizeGroupName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// ValidateGroupName 校验分组名：单行、非空、不得为「未分组」。
func ValidateGroupName(raw string) (string, string, error) {
	if strings.ContainsAny(raw, "\r\n") {
		return "", "", ErrGroupNameNewline
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", ErrInvalidGroupName
	}
	if trimmed == "未分组" {
		return "", "", ErrReservedGroupName
	}
	return trimmed, NormalizeGroupName(trimmed), nil
}

// ListAccountGroups 按排列顺序返回全部分组（包含空组）。
func (d *DB) ListAccountGroups() ([]AccountGroupRecord, error) {
	return listAccountGroups(d.sql)
}

func listAccountGroups(q accountQuerier) ([]AccountGroupRecord, error) {
	rows, err := q.Query(`
		SELECT id, name, sort_order, sidebar_collapsed, settings_collapsed, created_at, updated_at
		FROM account_groups
		ORDER BY sort_order ASC, created_at ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []AccountGroupRecord
	for rows.Next() {
		var g AccountGroupRecord
		var sidebarCol, settingsCol int
		var created, updated int64
		if err := rows.Scan(
			&g.ID, &g.Name, &g.SortOrder, &sidebarCol, &settingsCol, &created, &updated,
		); err != nil {
			return nil, err
		}
		g.SidebarCollapsed = sidebarCol != 0
		g.SettingsCollapsed = settingsCol != 0
		g.CreatedAt = time.Unix(created, 0)
		g.UpdatedAt = time.Unix(updated, 0)
		out = append(out, g)
	}
	return out, rows.Err()
}

// ListGroupsAndAccounts 在单个读取事务中返回一致的分组与账户列表快照。
func (d *DB) ListGroupsAndAccounts() ([]AccountGroupRecord, []AccountRecord, error) {
	tx, err := d.sql.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()

	groups, err := listAccountGroups(tx)
	if err != nil {
		return nil, nil, err
	}
	accounts, err := listAccounts(tx)
	if err != nil {
		return nil, nil, err
	}
	return groups, accounts, nil
}

// CreateAccountGroup 新建一个默认展开的邮箱分组。
func (d *DB) CreateAccountGroup(name string) (AccountGroupRecord, error) {
	return d.CreateAccountGroupWithID("", name)
}

// CreateAccountGroupWithID 允许调用方预分配稳定编号，以便在异步写队列中衔接后续操作。
func (d *DB) CreateAccountGroupWithID(id, name string) (AccountGroupRecord, error) {
	trimmed, normalized, err := ValidateGroupName(name)
	if err != nil {
		return AccountGroupRecord{}, err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		id = "grp-" + uuid.NewString()
	}

	tx, err := d.sql.Begin()
	if err != nil {
		return AccountGroupRecord{}, err
	}
	defer tx.Rollback()

	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM account_groups WHERE normalized_name = ?)`, normalized).Scan(&exists); err != nil {
		return AccountGroupRecord{}, err
	}
	if exists {
		return AccountGroupRecord{}, ErrDuplicateGroupName
	}

	var sortOrder int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(sort_order), -1) + 1 FROM account_groups`).Scan(&sortOrder); err != nil {
		return AccountGroupRecord{}, err
	}
	now := time.Now()
	_, err = tx.Exec(`
		INSERT INTO account_groups (
			id, name, normalized_name, sort_order, sidebar_collapsed, settings_collapsed, created_at, updated_at
		) VALUES (?, ?, ?, ?, 0, 0, ?, ?)
	`, id, trimmed, normalized, sortOrder, now.Unix(), now.Unix())
	if err != nil {
		return AccountGroupRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return AccountGroupRecord{}, err
	}
	return AccountGroupRecord{
		ID:                id,
		Name:              trimmed,
		SortOrder:         sortOrder,
		SidebarCollapsed:  false,
		SettingsCollapsed: false,
		CreatedAt:         now,
		UpdatedAt:         now,
	}, nil
}

// RenameAccountGroup 修改分组名称，保持固定编号、排列顺序和折叠状态不变。
func (d *DB) RenameAccountGroup(groupID, name string) (AccountGroupRecord, error) {
	trimmed, normalized, err := ValidateGroupName(name)
	if err != nil {
		return AccountGroupRecord{}, err
	}

	tx, err := d.sql.Begin()
	if err != nil {
		return AccountGroupRecord{}, err
	}
	defer tx.Rollback()

	var rec AccountGroupRecord
	var sidebarCol, settingsCol int
	var created, updated int64
	err = tx.QueryRow(`
		SELECT id, name, sort_order, sidebar_collapsed, settings_collapsed, created_at, updated_at
		FROM account_groups WHERE id = ?
	`, groupID).Scan(&rec.ID, &rec.Name, &rec.SortOrder, &sidebarCol, &settingsCol, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return AccountGroupRecord{}, ErrGroupNotFound
	}
	if err != nil {
		return AccountGroupRecord{}, err
	}
	rec.SidebarCollapsed = sidebarCol != 0
	rec.SettingsCollapsed = settingsCol != 0
	rec.CreatedAt = time.Unix(created, 0)
	rec.UpdatedAt = time.Unix(updated, 0)

	var duplicate bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM account_groups WHERE normalized_name = ? AND id != ?)`, normalized, groupID).Scan(&duplicate); err != nil {
		return AccountGroupRecord{}, err
	}
	if duplicate {
		return AccountGroupRecord{}, ErrDuplicateGroupName
	}

	now := time.Now()
	if _, err := tx.Exec(`
		UPDATE account_groups SET name = ?, normalized_name = ?, updated_at = ? WHERE id = ?
	`, trimmed, normalized, now.Unix(), groupID); err != nil {
		return AccountGroupRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return AccountGroupRecord{}, err
	}
	rec.Name = trimmed
	rec.UpdatedAt = now
	return rec, nil
}

// SetAccountGroupCollapsed 仅更新对应窗口（侧栏或设置）的分组折叠状态。
func (d *DB) SetAccountGroupCollapsed(groupID string, target GroupCollapseTarget, collapsed bool) error {
	v := 0
	if collapsed {
		v = 1
	}
	col := "sidebar_collapsed"
	if target == GroupCollapseSettings {
		col = "settings_collapsed"
	}
	res, err := d.sql.Exec(`UPDATE account_groups SET `+col+` = ?, updated_at = ? WHERE id = ?`, v, time.Now().Unix(), groupID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrGroupNotFound
	}
	return nil
}

// DeleteAccountGroup 删除分组并保留其内所有邮箱与邮件数据；
// 被删分组中的邮箱按原顺序追加到已有未分组邮箱之后，并整理剩余分组和全部邮箱序号。
func (d *DB) DeleteAccountGroup(groupID string) error {
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	groups, err := listAccountGroups(tx)
	if err != nil {
		return err
	}
	accounts, err := listAccounts(tx)
	if err != nil {
		return err
	}

	remainingGroups := make([]AccountGroupRecord, 0, len(groups))
	found := false
	for _, g := range groups {
		if g.ID == groupID {
			found = true
			continue
		}
		remainingGroups = append(remainingGroups, g)
	}
	if !found {
		return ErrGroupNotFound
	}

	// 删除外键记录前先区分「原未分组邮箱」与「被删分组中的邮箱」。
	byGroup := make(map[string][]AccountRecord, len(remainingGroups))
	var existingUngrouped []AccountRecord
	var deletedGroupAccounts []AccountRecord
	for _, acc := range accounts {
		switch acc.GroupID {
		case groupID:
			acc.GroupID = ""
			deletedGroupAccounts = append(deletedGroupAccounts, acc)
		case "":
			existingUngrouped = append(existingUngrouped, acc)
		default:
			byGroup[acc.GroupID] = append(byGroup[acc.GroupID], acc)
		}
	}

	if _, err := tx.Exec(`DELETE FROM account_groups WHERE id = ?`, groupID); err != nil {
		return err
	}

	now := time.Now().Unix()
	for i, g := range remainingGroups {
		if g.SortOrder != i {
			if _, err := tx.Exec(`UPDATE account_groups SET sort_order = ?, updated_at = ? WHERE id = ?`, i, now, g.ID); err != nil {
				return err
			}
		}
	}

	ordered := make([]AccountRecord, 0, len(accounts))
	for _, g := range remainingGroups {
		ordered = append(ordered, byGroup[g.ID]...)
	}
	ordered = append(ordered, existingUngrouped...)
	ordered = append(ordered, deletedGroupAccounts...)

	if err := persistAccountOrderTx(tx, ordered, now); err != nil {
		return err
	}
	return tx.Commit()
}

// MoveAccountToGroup 将邮箱移入指定分组末尾（targetGroupID 为空表示移出到未分组末尾）。
// 若目标与当前归属相同，则保持原位置不变。
func (d *DB) MoveAccountToGroup(accountID, targetGroupID string) error {
	targetGroupID = strings.TrimSpace(targetGroupID)

	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	groups, err := listAccountGroups(tx)
	if err != nil {
		return err
	}
	accounts, err := listAccounts(tx)
	if err != nil {
		return err
	}

	var src *AccountRecord
	for i := range accounts {
		if accounts[i].ID == accountID {
			src = &accounts[i]
			break
		}
	}
	if src == nil {
		return ErrAccountNotFound
	}
	if targetGroupID != "" && !hasGroupID(groups, targetGroupID) {
		return ErrGroupNotFound
	}
	if src.GroupID == targetGroupID {
		return nil
	}

	moving := *src
	moving.GroupID = targetGroupID
	others := make([]AccountRecord, 0, len(accounts)-1)
	for _, acc := range accounts {
		if acc.ID != accountID {
			others = append(others, acc)
		}
	}
	ordered := canonicalAccountOrder(groups, append(others, moving))
	if err := persistAccountOrderTx(tx, ordered, time.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// MoveAccountRelative 将邮箱移动到指定锚点邮箱之前或之后，并同步更新目标归属与全部邮箱总顺序。
func (d *DB) MoveAccountRelative(accountID, targetGroupID, anchorAccountID string, insertAfter bool) error {
	targetGroupID = strings.TrimSpace(targetGroupID)

	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	groups, err := listAccountGroups(tx)
	if err != nil {
		return err
	}
	accounts, err := listAccounts(tx)
	if err != nil {
		return err
	}

	var src *AccountRecord
	var anchor *AccountRecord
	for i := range accounts {
		if accounts[i].ID == accountID {
			src = &accounts[i]
		}
		if accounts[i].ID == anchorAccountID {
			anchor = &accounts[i]
		}
	}
	if src == nil || anchor == nil {
		return ErrAccountNotFound
	}
	if targetGroupID != "" && !hasGroupID(groups, targetGroupID) {
		return ErrGroupNotFound
	}
	if anchor.GroupID != targetGroupID {
		return ErrTargetChanged
	}
	if accountID == anchorAccountID {
		return nil
	}

	byGroup := make(map[string][]AccountRecord, len(groups)+1)
	for _, acc := range accounts {
		if acc.ID == accountID {
			continue
		}
		gid := acc.GroupID
		if gid != "" && !hasGroupID(groups, gid) {
			gid = ""
		}
		byGroup[gid] = append(byGroup[gid], acc)
	}

	moving := *src
	moving.GroupID = targetGroupID
	bucket := byGroup[targetGroupID]
	rebuiltBucket := make([]AccountRecord, 0, len(bucket)+1)
	inserted := false
	for _, acc := range bucket {
		if acc.ID == anchorAccountID && !insertAfter {
			rebuiltBucket = append(rebuiltBucket, moving)
			inserted = true
		}
		rebuiltBucket = append(rebuiltBucket, acc)
		if acc.ID == anchorAccountID && insertAfter {
			rebuiltBucket = append(rebuiltBucket, moving)
			inserted = true
		}
	}
	if !inserted {
		return ErrTargetChanged
	}
	byGroup[targetGroupID] = rebuiltBucket

	ordered := make([]AccountRecord, 0, len(accounts))
	for _, g := range groups {
		ordered = append(ordered, byGroup[g.ID]...)
	}
	ordered = append(ordered, byGroup[""]...)

	if accountSequenceEqual(accounts, ordered) {
		return nil
	}
	if err := persistAccountOrderTx(tx, ordered, time.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// ReorderAccountGroup 在分组之间整组换位，并按新的分组顺序同步重排全部邮箱的总顺序。
func (d *DB) ReorderAccountGroup(groupID, anchorGroupID string, insertAfter bool) error {
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	groups, err := listAccountGroups(tx)
	if err != nil {
		return err
	}
	accounts, err := listAccounts(tx)
	if err != nil {
		return err
	}

	var moving AccountGroupRecord
	foundSrc, foundAnchor := false, false
	for _, g := range groups {
		if g.ID == groupID {
			moving = g
			foundSrc = true
		}
		if g.ID == anchorGroupID {
			foundAnchor = true
		}
	}
	if !foundSrc || !foundAnchor {
		return ErrGroupNotFound
	}
	if groupID == anchorGroupID {
		return nil
	}

	reorderedGroups := make([]AccountGroupRecord, 0, len(groups))
	for _, g := range groups {
		if g.ID == groupID {
			continue
		}
		if g.ID == anchorGroupID && !insertAfter {
			reorderedGroups = append(reorderedGroups, moving)
		}
		reorderedGroups = append(reorderedGroups, g)
		if g.ID == anchorGroupID && insertAfter {
			reorderedGroups = append(reorderedGroups, moving)
		}
	}

	sameGroups := len(reorderedGroups) == len(groups)
	if sameGroups {
		for i := range groups {
			if groups[i].ID != reorderedGroups[i].ID {
				sameGroups = false
				break
			}
		}
	}
	if sameGroups {
		return nil
	}

	now := time.Now().Unix()
	for i, g := range reorderedGroups {
		if _, err := tx.Exec(`UPDATE account_groups SET sort_order = ?, updated_at = ? WHERE id = ?`, i, now, g.ID); err != nil {
			return err
		}
	}
	orderedAccounts := canonicalAccountOrder(reorderedGroups, accounts)
	if err := persistAccountOrderTx(tx, orderedAccounts, now); err != nil {
		return err
	}
	return tx.Commit()
}

func hasGroupID(groups []AccountGroupRecord, id string) bool {
	for _, g := range groups {
		if g.ID == id {
			return true
		}
	}
	return false
}

// canonicalAccountOrder 按分组排列顺序依次排入各组内邮箱，最后排未分组邮箱。
func canonicalAccountOrder(groups []AccountGroupRecord, accounts []AccountRecord) []AccountRecord {
	validGroups := make(map[string]bool, len(groups))
	for _, g := range groups {
		validGroups[g.ID] = true
	}
	byGroup := make(map[string][]AccountRecord, len(groups)+1)
	for _, acc := range accounts {
		gid := acc.GroupID
		if gid != "" && !validGroups[gid] {
			gid = ""
			acc.GroupID = ""
		}
		byGroup[gid] = append(byGroup[gid], acc)
	}
	out := make([]AccountRecord, 0, len(accounts))
	for _, g := range groups {
		out = append(out, byGroup[g.ID]...)
	}
	out = append(out, byGroup[""]...)
	return out
}

func accountSequenceEqual(a, b []AccountRecord) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].GroupID != b[i].GroupID {
			return false
		}
	}
	return true
}

func persistAccountOrderTx(tx *sql.Tx, ordered []AccountRecord, now int64) error {
	for idx, acc := range ordered {
		if _, err := tx.Exec(`
			UPDATE accounts SET group_id = NULLIF(?, ''), sort_order = ?, updated_at = ? WHERE id = ?
		`, acc.GroupID, idx, now, acc.ID); err != nil {
			return err
		}
	}
	return nil
}
