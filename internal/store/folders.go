package store

import (
	"database/sql"
	"sort"
	"strings"
	"time"
)

// IsInboxFolder reports whether name/noSelect represents the selectable INBOX.
// 仅完整 INBOX（忽略大小写）且可选时视为收件箱，不误匹配其他子路径。
func IsInboxFolder(name string, noSelect bool) bool {
	return !noSelect && strings.EqualFold(name, "INBOX")
}

// IsGmailVirtualRoot reports whether the folder is Gmail's top-level \Noselect virtual container.
// 仅限已确认的 Gmail 账户且不可选的顶层 [Gmail] / [Google Mail] 容器，避免误藏其他服务商同名可选目录。
func IsGmailVirtualRoot(provider, name string, noSelect bool) bool {
	if !noSelect || !strings.EqualFold(provider, "gmail") {
		return false
	}
	return strings.EqualFold(name, "[Gmail]") || strings.EqualFold(name, "[Google Mail]")
}

// EffectiveDelimiter returns the hierarchy delimiter used for display splitting.
// 旧库未记录分隔符（DelimiterKnown=false）时暂按 "/" 兼容；服务端明确返回 NIL 时为 ""（扁平无层级）。
func EffectiveDelimiter(f FolderRecord) string {
	if !f.DelimiterKnown {
		return "/"
	}
	return f.Delimiter
}

// LastSegment extracts the final display segment using the exact IMAP delimiter without path cleaning.
// 保留原始大小写和空格；无分隔符时整名展示。
func LastSegment(name, delim string) string {
	if delim == "" {
		return name
	}
	idx := strings.LastIndex(name, delim)
	if idx < 0 || idx+len(delim) >= len(name) {
		return name
	}
	return name[idx+len(delim):]
}

// DefaultFolderRank returns the semantic sort rank for default folder ordering.
func DefaultFolderRank(f FolderRecord) int {
	if IsInboxFolder(f.Name, f.NoSelect) {
		return 0
	}
	switch strings.ToLower(f.SpecialUse) {
	case "flagged":
		return 1
	case "important":
		return 2
	case "sent":
		return 3
	case "drafts":
		return 4
	case "all":
		return 5
	case "archive":
		return 6
	case "junk":
		return 7
	case "trash":
		return 8
	default:
		return 9
	}
}

func compareDefaultFolder(a, b FolderRecord) bool {
	ra, rb := DefaultFolderRank(a), DefaultFolderRank(b)
	if ra != rb {
		return ra < rb
	}
	la, lb := strings.ToLower(a.DisplayName), strings.ToLower(b.DisplayName)
	if la != lb {
		return la < lb
	}
	if a.DisplayName != b.DisplayName {
		return a.DisplayName < b.DisplayName
	}
	return a.Name < b.Name
}

// ArrangeFolders builds the visible sidebar hierarchy and deterministic sibling order
// for an account's folders.
func ArrangeFolders(provider string, raw []FolderRecord) []FolderRecord {
	if len(raw) == 0 {
		return nil
	}

	virtualRoots := make(map[string]string)
	visible := make([]FolderRecord, 0, len(raw))
	for _, f := range raw {
		if f.Missing {
			continue
		}
		if IsGmailVirtualRoot(provider, f.Name, f.NoSelect) {
			virtualRoots[f.Name] = EffectiveDelimiter(f)
			continue
		}
		f.DisplayParent = ""
		f.DisplayDepth = 0
		f.FlattenedFromVirtualRoot = false
		f.DuplicateDisplayName = false
		visible = append(visible, f)
	}
	if len(visible) == 0 {
		return nil
	}

	visibleIdx := make(map[string]int, len(visible))
	for i, f := range visible {
		visibleIdx[f.Name] = i
	}

	// 计算每个可见节点的展示父级：剥离 Gmail 虚拟容器前缀，缺失中间父级时挂到最近可见祖先。
	for i := range visible {
		f := &visible[i]
		delim := EffectiveDelimiter(*f)
		if delim == "" {
			continue
		}

		matchedVirtualRoot := ""
		for vrName, vrDelim := range virtualRoots {
			if vrDelim == "" {
				continue
			}
			prefix := vrName + vrDelim
			if strings.HasPrefix(f.Name, prefix) {
				matchedVirtualRoot = vrName
				f.FlattenedFromVirtualRoot = true
				break
			}
		}

		cur := f.Name
		for {
			idx := strings.LastIndex(cur, delim)
			if idx <= 0 {
				break
			}
			cand := cur[:idx]
			if matchedVirtualRoot != "" && cand == matchedVirtualRoot {
				f.DisplayParent = ""
				break
			}
			if _, ok := visibleIdx[cand]; ok && cand != f.Name {
				f.DisplayParent = cand
				break
			}
			cur = cand
		}
	}

	childrenByParent := make(map[string][]int)
	for i, f := range visible {
		childrenByParent[f.DisplayParent] = append(childrenByParent[f.DisplayParent], i)
	}

	// 隐藏没有任何可选后代的空 \Noselect 占位节点（如 QQ / Foxmail 空的「其他文件夹」），
	// 原始记录仍保留在数据库中，日后同步到可选子项时自动恢复展示。
	keepMemo := make([]int8, len(visible)) // 0=未计算, 1=保留, -1=剪除
	var shouldKeep func(idx int) bool
	shouldKeep = func(idx int) bool {
		if keepMemo[idx] != 0 {
			return keepMemo[idx] > 0
		}
		keepMemo[idx] = -1
		if !visible[idx].NoSelect {
			keepMemo[idx] = 1
			return true
		}
		for _, childIdx := range childrenByParent[visible[idx].Name] {
			if shouldKeep(childIdx) {
				keepMemo[idx] = 1
				return true
			}
		}
		return false
	}
	for parentKey, indices := range childrenByParent {
		filtered := indices[:0]
		for _, idx := range indices {
			if shouldKeep(idx) {
				filtered = append(filtered, idx)
			}
		}
		childrenByParent[parentKey] = filtered
	}

	// 同级排序与同级重名检测。
	for parentKey, indices := range childrenByParent {
		nameCount := make(map[string]int, len(indices))
		hasCustom := false
		for _, idx := range indices {
			f := visible[idx]
			nameCount[f.DisplayName]++
			if !IsInboxFolder(f.Name, f.NoSelect) && f.HasSortOrder && f.SortParent == parentKey {
				hasCustom = true
			}
		}
		for _, idx := range indices {
			if nameCount[visible[idx].DisplayName] > 1 {
				visible[idx].DuplicateDisplayName = true
			}
		}

		sort.SliceStable(indices, func(i, j int) bool {
			a, b := visible[indices[i]], visible[indices[j]]
			aInbox := IsInboxFolder(a.Name, a.NoSelect)
			bInbox := IsInboxFolder(b.Name, b.NoSelect)
			if aInbox != bInbox {
				return aInbox
			}
			if !hasCustom {
				return compareDefaultFolder(a, b)
			}
			aCustom := a.HasSortOrder && a.SortParent == parentKey
			bCustom := b.HasSortOrder && b.SortParent == parentKey
			if aCustom != bCustom {
				return aCustom
			}
			if aCustom && bCustom {
				if a.SortOrder != b.SortOrder {
					return a.SortOrder < b.SortOrder
				}
				return a.Name < b.Name
			}
			return compareDefaultFolder(a, b)
		})
		childrenByParent[parentKey] = indices
	}

	// 前序遍历生成扁平有序展示列表并填充 DisplayDepth。
	out := make([]FolderRecord, 0, len(visible))
	visited := make([]bool, len(visible))
	var walk func(parentKey string, depth int)
	walk = func(parentKey string, depth int) {
		for _, idx := range childrenByParent[parentKey] {
			if visited[idx] {
				continue
			}
			visited[idx] = true
			f := visible[idx]
			f.DisplayDepth = depth
			out = append(out, f)
			walk(f.Name, depth+1)
		}
	}
	walk("", 0)
	// 兜底：若有不可达且应保留的节点，仍按顶层追加，禁止静默丢目录。
	for i, seen := range visited {
		if !seen && shouldKeep(i) {
			f := visible[i]
			f.DisplayParent = ""
			f.DisplayDepth = 0
			out = append(out, f)
		}
	}
	return out
}

func scanFolderRows(rows *sql.Rows) ([]FolderRecord, error) {
	var out []FolderRecord
	for rows.Next() {
		var f FolderRecord
		var noSel, unreadKnown, hasMore, missing, needsRecheck int
		var uidVal, oldest, lastUIDNext uint32
		var highestModSeq uint64
		var synced int64
		var delim sql.NullString
		var sortOrder sql.NullInt64
		if err := rows.Scan(
			&f.AccountID, &f.Name, &f.DisplayName, &f.SpecialUse, &noSel,
			&delim, &sortOrder, &f.SortParent, &missing, &needsRecheck,
			&uidVal, &f.UnreadCount, &unreadKnown, &oldest, &hasMore,
			&highestModSeq, &lastUIDNext, &synced,
		); err != nil {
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
		out = append(out, f)
	}
	return out, rows.Err()
}

func queryAccountProviderTx(tx *sql.Tx, accountID string) (string, error) {
	var provider string
	err := tx.QueryRow(`SELECT provider FROM accounts WHERE id = ?`, accountID).Scan(&provider)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return provider, err
}

func queryAccountProviderDB(db *sql.DB, accountID string) (string, error) {
	var provider string
	err := db.QueryRow(`SELECT provider FROM accounts WHERE id = ?`, accountID).Scan(&provider)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return provider, err
}

// ReconcileFolders updates folder metadata inside a single transaction without losing sync cursors,
// custom sibling sort order, cached messages, or pending flag operations.
// When completeList is true (full successful IMAP LIST), folders absent from the server are marked
// missing=1 and hidden rather than cascade-deleted, and newly added/reappeared folders in already
// customized sibling groups are stably appended to the end of their sibling group.
func (d *DB) ReconcileFolders(accountID, provider string, folders []FolderRecord, completeList bool) error {
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if provider == "" {
		p, err := queryAccountProviderTx(tx, accountID)
		if err != nil {
			return err
		}
		provider = p
	}

	seen := make(map[string]bool, len(folders))
	for _, f := range folders {
		seen[f.Name] = true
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
		var delimVal any
		if f.DelimiterKnown {
			delimVal = f.Delimiter
		}
		var syncedAt int64
		if !f.SyncedAt.IsZero() {
			syncedAt = f.SyncedAt.Unix()
		}
		_, err := tx.Exec(`
			INSERT INTO folders (
				account_id, name, display_name, special_use, no_select, delimiter, missing, needs_recheck,
				uid_validity, unread_count, unread_known, oldest_loaded_uid, has_more, synced_at
			) VALUES (?, ?, ?, ?, ?, ?, 0, 0, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(account_id, name) DO UPDATE SET
				display_name = excluded.display_name,
				special_use = excluded.special_use,
				no_select = excluded.no_select,
				delimiter = CASE WHEN excluded.delimiter IS NOT NULL THEN excluded.delimiter ELSE folders.delimiter END,
				missing = 0,
				needs_recheck = CASE WHEN folders.missing = 1 OR (folders.no_select = 1 AND excluded.no_select = 0) THEN 1 ELSE folders.needs_recheck END,
				uid_validity = CASE WHEN folders.uid_validity = 0 AND excluded.uid_validity > 0 THEN excluded.uid_validity ELSE folders.uid_validity END,
				unread_count = CASE WHEN excluded.unread_known = 1 THEN excluded.unread_count ELSE folders.unread_count END,
				unread_known = CASE WHEN excluded.unread_known = 1 THEN 1 ELSE folders.unread_known END,
				oldest_loaded_uid = CASE WHEN excluded.oldest_loaded_uid > 0 THEN excluded.oldest_loaded_uid ELSE folders.oldest_loaded_uid END,
				has_more = CASE WHEN excluded.synced_at > 0 THEN excluded.has_more ELSE folders.has_more END,
				synced_at = CASE WHEN excluded.synced_at > 0 THEN excluded.synced_at ELSE folders.synced_at END
		`, accountID, f.Name, f.DisplayName, f.SpecialUse, noSel, delimVal,
			f.UIDValidity, f.UnreadCount, unreadKnown, f.OldestLoadedUID, hasMore, syncedAt)
		if err != nil {
			return err
		}
	}

	// 仅在完整成功的 LIST 后标记服务端已删除/改名的旧目录为隐藏，不级联删除邮件与待提交操作。
	// 同时清空其本地排序序号，确保同级清空时回归默认、目录日后重现时按新项追加到末尾。
	if completeList {
		rows, err := tx.Query(`SELECT name FROM folders WHERE account_id = ? AND missing = 0`, accountID)
		if err != nil {
			return err
		}
		var vanished []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				_ = rows.Close()
				return err
			}
			if !seen[name] {
				vanished = append(vanished, name)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		for _, name := range vanished {
			if _, err := tx.Exec(`
				UPDATE folders
				SET missing = 1, sort_order = NULL, sort_parent = ''
				WHERE account_id = ? AND name = ?
			`, accountID, name); err != nil {
				return err
			}
		}
	}

	// 单连接事务内读出当前全部可见目录（先关游标再写），清理父级变化及被剪枝空 NoSelect 造成的失效序号，
	// 并将已定制同级中新发现/重现的目录稳定排序后持久化追加到末尾。
	rows, err := tx.Query(`
		SELECT account_id, name, display_name, special_use, no_select,
		       delimiter, sort_order, sort_parent, missing, needs_recheck,
		       uid_validity, unread_count, unread_known, oldest_loaded_uid, has_more,
		       highest_modseq, last_uid_next, synced_at
		FROM folders
		WHERE account_id = ? AND missing = 0
	`, accountID)
	if err != nil {
		return err
	}
	cur, err := scanFolderRows(rows)
	_ = rows.Close()
	if err != nil {
		return err
	}

	arranged := ArrangeFolders(provider, cur)
	arrangedSet := make(map[string]bool, len(arranged))
	for _, f := range arranged {
		arrangedSet[f.Name] = true
	}
	// 被剪枝的空 \Noselect 占位节点或虚拟根清除旧序号，避免隐藏期间重排后再恢复时撞号。
	for _, f := range cur {
		if !arrangedSet[f.Name] && f.HasSortOrder {
			if _, err := tx.Exec(`
				UPDATE folders SET sort_order = NULL, sort_parent = ''
				WHERE account_id = ? AND name = ?
			`, accountID, f.Name); err != nil {
				return err
			}
		}
	}

	groupCustomMax := make(map[string]int)
	groupHasCustom := make(map[string]bool)
	for _, f := range arranged {
		if f.HasSortOrder && f.SortParent != f.DisplayParent {
			if _, err := tx.Exec(`
				UPDATE folders SET sort_order = NULL, sort_parent = ''
				WHERE account_id = ? AND name = ?
			`, accountID, f.Name); err != nil {
				return err
			}
			continue
		}
		if !IsInboxFolder(f.Name, f.NoSelect) && f.HasSortOrder && f.SortParent == f.DisplayParent {
			if !groupHasCustom[f.DisplayParent] || f.SortOrder > groupCustomMax[f.DisplayParent] {
				groupCustomMax[f.DisplayParent] = f.SortOrder
			}
			groupHasCustom[f.DisplayParent] = true
		}
	}

	for _, f := range arranged {
		if IsInboxFolder(f.Name, f.NoSelect) {
			continue
		}
		if !groupHasCustom[f.DisplayParent] {
			continue
		}
		if f.HasSortOrder && f.SortParent == f.DisplayParent {
			continue
		}
		nextOrder := groupCustomMax[f.DisplayParent] + 1
		groupCustomMax[f.DisplayParent] = nextOrder
		if _, err := tx.Exec(`
			UPDATE folders SET sort_order = ?, sort_parent = ?
			WHERE account_id = ? AND name = ?
		`, nextOrder, f.DisplayParent, accountID, f.Name); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// SaveFolderOrder persists a customized sibling order for parentKey inside a single transaction.
// 事务内按当前树复核同级成员（拒绝已迁出父级或消失的旧快照名称，并自动补齐期间新增的同级成员后连续编号），
// 只更新排序列（sort_order / sort_parent），绝不覆盖同步游标、UIDVALIDITY 或未读状态。
func (d *DB) SaveFolderOrder(accountID, parentKey string, orderedNames []string) error {
	if len(orderedNames) == 0 {
		return nil
	}
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	provider, err := queryAccountProviderTx(tx, accountID)
	if err != nil {
		return err
	}
	rows, err := tx.Query(`
		SELECT account_id, name, display_name, special_use, no_select,
		       delimiter, sort_order, sort_parent, missing, needs_recheck,
		       uid_validity, unread_count, unread_known, oldest_loaded_uid, has_more,
		       highest_modseq, last_uid_next, synced_at
		FROM folders
		WHERE account_id = ? AND missing = 0
	`, accountID)
	if err != nil {
		return err
	}
	cur, err := scanFolderRows(rows)
	_ = rows.Close()
	if err != nil {
		return err
	}

	arranged := ArrangeFolders(provider, cur)
	actualSiblings := make([]FolderRecord, 0)
	actualSet := make(map[string]FolderRecord)
	for _, f := range arranged {
		if f.DisplayParent == parentKey {
			actualSiblings = append(actualSiblings, f)
			actualSet[f.Name] = f
		}
	}
	if len(actualSiblings) == 0 {
		return tx.Commit()
	}

	normalized := make([]string, 0, len(actualSiblings))
	seen := make(map[string]bool, len(actualSiblings))
	// 顶层组内可选 INBOX 永远固定在第 0 位。
	if parentKey == "" {
		for _, f := range actualSiblings {
			if IsInboxFolder(f.Name, f.NoSelect) && !seen[f.Name] {
				seen[f.Name] = true
				normalized = append(normalized, f.Name)
			}
		}
	}
	// 先按调用方排好的同级顺序放入当前仍属于该父级的成员。
	for _, name := range orderedNames {
		if name == "" || seen[name] {
			continue
		}
		if _, ok := actualSet[name]; !ok {
			continue
		}
		seen[name] = true
		normalized = append(normalized, name)
	}
	// 补齐并发同步期间该父级下新出现的成员，按当前树顺序追加到末尾。
	for _, f := range actualSiblings {
		if !seen[f.Name] {
			seen[f.Name] = true
			normalized = append(normalized, f.Name)
		}
	}

	for idx, name := range normalized {
		if _, err := tx.Exec(`
			UPDATE folders
			SET sort_order = ?, sort_parent = ?
			WHERE account_id = ? AND name = ? AND missing = 0
		`, idx, parentKey, accountID, name); err != nil {
			return err
		}
	}
	return tx.Commit()
}
