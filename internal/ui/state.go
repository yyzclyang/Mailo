package ui

import (
	"fmt"
	"strings"
	"time"

	"mailo/internal/render"
	"mailo/internal/sample"
	"mailo/internal/store"
	"mailo/internal/webview"
)

// AccountGroup 表示主窗口侧栏与设置窗口共用的本地邮箱分组。
type AccountGroup struct {
	ID                string
	Name              string
	SidebarCollapsed  bool
	SettingsCollapsed bool
}

// State holds all application UI state for the desktop prototype, separated from
// MyGo rendering calls so every state transition can be deterministically unit-tested.
type State struct {
	Groups              []*AccountGroup
	Accounts            []*sample.Account
	SelectedAccountID   string
	SelectedFolder      string
	SelectedEmailKey    string
	SelectedSearchEmail *sample.Email // 搜索命中尚未加载到内存分页窗口的邮件时作为兜底对象
	SearchQuery         string
	UnreadOnly          bool // Per-folder "全部 / 未读" segmented filter pill

	// Layout preferences (persisted in prefs.json).
	Prefs store.LayoutPrefs

	// 侧栏嵌套父文件夹的展开状态（默认折叠；key: accountID + "\x00" + folderName）。
	ExpandedFolders map[string]bool

	// Pending new emails held off the top while the user is scrolled down in history.
	PendingNew []*sample.Email

	// Reader state.
	BodyLoading         bool
	BodyLoadGen         uint64
	BodyShownGen        uint64
	BodyReadyGen        uint64 // 仅在正文真正成功加载展示时置为对应 gen，用于 OnFocus 重启自动已读
	BodyHTMLMode        bool
	BodyPlainText       string
	BodyHTML            string
	BodyInlines         map[string]webview.Resource
	BodyRemoteResources map[string]webview.Resource
	BodyBlockedRemote   int
	BodyRemoteURLs      []string
	BodyRemoteNotice    string
	BodyCodeReadyGen    uint64
	BodyCodeResult      render.VerificationCodeResult
	BodyCodeConflict    bool
	LightPaperBg        bool
	StatusBanner        string

	// Settings modal & prototype simulation counters.
	SettingsOpen bool
	simSeq       uint32
}

// NewPrototypeState initializes the Milestone 1 prototype state with sample accounts
// and restored layout preferences.
func NewPrototypeState(prefs store.LayoutPrefs) *State {
	prefs.Normalize()
	accounts := sample.BuildSampleAccounts()
	s := &State{
		Accounts: accounts,
		Prefs:    prefs,
	}
	if len(accounts) > 0 {
		s.SelectedAccountID = accounts[0].ID
		if f := accounts[0].FirstSelectableFolder(); f != nil {
			s.SelectedFolder = f.Name
		}
	}
	return s
}

// CurrentAccount returns the currently selected account, or nil.
func (s *State) CurrentAccount() *sample.Account {
	for _, a := range s.Accounts {
		if a.ID == s.SelectedAccountID {
			return a
		}
	}
	return nil
}

// CurrentFolder returns the currently selected folder under CurrentAccount, or nil.
func (s *State) CurrentFolder() *sample.Folder {
	acc := s.CurrentAccount()
	if acc == nil {
		return nil
	}
	for _, f := range acc.Folders {
		if f != nil && !f.NoSelect && f.Name == s.SelectedFolder {
			return f
		}
	}
	return acc.FirstSelectableFolder()
}

// VisibleEmails returns emails in the current folder filtered by SearchQuery and UnreadOnly.
func (s *State) VisibleEmails() []*sample.Email {
	f := s.CurrentFolder()
	if f == nil || f.NeedsRecheck {
		return nil
	}
	q := strings.TrimSpace(strings.ToLower(s.SearchQuery))
	if q == "" && !s.UnreadOnly {
		return append([]*sample.Email(nil), f.Emails...)
	}
	out := make([]*sample.Email, 0, len(f.Emails))
	for _, m := range f.Emails {
		if s.UnreadOnly && !m.Unread {
			continue
		}
		if q != "" && !matchEmail(m, q) {
			continue
		}
		out = append(out, m)
	}
	return out
}

func matchEmail(m *sample.Email, q string) bool {
	if strings.Contains(strings.ToLower(m.Subject), q) ||
		strings.Contains(strings.ToLower(m.FromName), q) ||
		strings.Contains(strings.ToLower(m.FromAddr), q) {
		return true
	}
	if m.BodyCached && strings.Contains(strings.ToLower(m.PlainText), q) {
		return true
	}
	return false
}

// SelectedEmail returns the currently selected email in the active folder (or PendingNew / search fallback), or nil.
func (s *State) SelectedEmail() *sample.Email {
	if s.SelectedEmailKey == "" {
		return nil
	}
	f := s.CurrentFolder()
	if f == nil {
		return nil
	}
	for _, m := range f.Emails {
		if m.Key.String() == s.SelectedEmailKey {
			return m
		}
	}
	for _, m := range s.PendingNew {
		if m.Key.String() == s.SelectedEmailKey {
			return m
		}
	}
	if m := s.SelectedSearchEmail; m != nil &&
		m.Key.AccountID == s.SelectedAccountID &&
		m.Key.FolderName == f.Name &&
		m.Key.String() == s.SelectedEmailKey {
		return m
	}
	return nil
}

// SelectedIndex returns the index of SelectedEmailKey within VisibleEmails, or -1.
func (s *State) SelectedIndex(emails []*sample.Email) int {
	if s.SelectedEmailKey == "" {
		return -1
	}
	for i, m := range emails {
		if m.Key.String() == s.SelectedEmailKey {
			return i
		}
	}
	return -1
}

// SelectAccount switches to an account's inbox, clearing selection, pending banner,
// and bumping BodyLoadGen to discard any in-flight body loads.
func (s *State) SelectAccount(accountID string) bool {
	for _, a := range s.Accounts {
		if a.ID == accountID {
			folder := ""
			if f := a.FirstSelectableFolder(); f != nil {
				folder = f.Name
			}
			if s.SelectedAccountID == accountID && s.SelectedFolder == folder {
				return false
			}
			s.SelectedAccountID = accountID
			s.SelectedFolder = folder
			s.clearSelectionAndPending()
			return true
		}
	}
	return false
}

// SelectAccountByIndex implements ⌘1..⌘9 account inbox switching (0-based index).
func (s *State) SelectAccountByIndex(idx int) bool {
	if idx < 0 || idx >= len(s.Accounts) {
		return false
	}
	return s.SelectAccount(s.Accounts[idx].ID)
}

// SelectFolder switches to a folder under accountID, clearing old selection and body.
func (s *State) SelectFolder(accountID, folderName string) bool {
	for _, a := range s.Accounts {
		if a.ID != accountID {
			continue
		}
		for _, f := range a.Folders {
			if f.Name == folderName && !f.NoSelect {
				if s.SelectedAccountID == accountID && s.SelectedFolder == folderName {
					return false
				}
				s.SelectedAccountID = accountID
				s.SelectedFolder = folderName
				s.clearSelectionAndPending()
				return true
			}
		}
	}
	return false
}

func (s *State) clearSelectionAndPending() {
	s.PendingNew = nil
	s.SearchQuery = ""
	s.UnreadOnly = false
	s.clearSelectedEmailOnly()
}

// clearSelectedEmailOnly clears the active email selection and bumps BodyLoadGen without
// altering SelectedFolder, search/filter state, or PendingNew.
func (s *State) clearSelectedEmailOnly() {
	s.SelectedEmailKey = ""
	s.SelectedSearchEmail = nil
	s.BodyLoading = false
	s.BodyLoadGen++
	s.BodyShownGen = 0
	s.BodyReadyGen = 0
	s.BodyHTMLMode = false
	s.BodyPlainText = ""
	s.BodyHTML = ""
	s.BodyInlines = nil
	s.BodyRemoteResources = nil
	s.BodyBlockedRemote = 0
	s.BodyRemoteURLs = nil
	s.BodyRemoteNotice = ""
	s.BodyCodeReadyGen = 0
	s.BodyCodeResult = render.VerificationCodeResult{}
	s.BodyCodeConflict = false
}

// BeginSelectEmail sets the selected email and returns a fresh generation token so
// delayed async responses can be verified before rendering.
func (s *State) BeginSelectEmail(m *sample.Email) uint64 {
	s.BodyLoadGen++
	s.BodyShownGen = 0
	s.BodyReadyGen = 0
	s.BodyBlockedRemote = 0
	s.BodyRemoteURLs = nil
	s.BodyRemoteNotice = ""
	s.BodyCodeReadyGen = 0
	s.BodyCodeResult = render.VerificationCodeResult{}
	s.BodyCodeConflict = false
	s.BodyHTMLMode = false
	s.BodyPlainText = ""
	s.BodyHTML = ""
	s.BodyInlines = nil
	s.BodyRemoteResources = nil
	if m == nil {
		s.SelectedEmailKey = ""
		s.SelectedSearchEmail = nil
		s.BodyLoading = false
		return s.BodyLoadGen
	}
	s.SelectedEmailKey = m.Key.String()
	s.SelectedSearchEmail = m
	s.BodyLoading = true
	return s.BodyLoadGen
}

// CanCommitBody reports whether an async body load still matches the active account,
// folder, email, and generation.
func (s *State) CanCommitBody(gen uint64, key sample.MessageKey) bool {
	return s.BodyLoadGen == gen &&
		s.SelectedAccountID == key.AccountID &&
		s.SelectedFolder == key.FolderName &&
		s.SelectedEmailKey == key.String()
}

// ToggleSelectedRead flips the read/unread state of the selected email (⌘⇧U).
// Disabled when the current account is manually paused.
func (s *State) ToggleSelectedRead() bool {
	acc := s.CurrentAccount()
	if acc == nil || !acc.Enabled {
		return false
	}
	m := s.SelectedEmail()
	if m == nil {
		return false
	}
	m.Unread = !m.Unread
	delta := -1
	if m.Unread {
		delta = 1
	}
	s.adjustFolderUnread(acc, s.CurrentFolder(), delta)
	return true
}

// MarkReadIfEnabled marks an email as read only when its account is enabled.
func (s *State) MarkReadIfEnabled(m *sample.Email) bool {
	acc := s.accountByID(m.Key.AccountID)
	if acc == nil || !acc.Enabled || !m.Unread {
		return false
	}
	m.Unread = false
	for _, f := range acc.Folders {
		if f.Name == m.Key.FolderName {
			s.adjustFolderUnread(acc, f, -1)
			break
		}
	}
	return true
}

// GroupByID 按分组编号查找分组，不存在时返回 nil。
func (s *State) GroupByID(groupID string) *AccountGroup {
	for _, g := range s.Groups {
		if g != nil && g.ID == groupID {
			return g
		}
	}
	return nil
}

// GroupSidebarUnread 合计分组内所有已启用、有收件箱且未读数已知的邮箱收件箱未读总数。
// 不受 NotifyBadge 影响；连接出错时沿用最近一次已知的未读数；零封返回 0。
func (s *State) GroupSidebarUnread(groupID string) int {
	total := 0
	for _, a := range s.Accounts {
		if a == nil || a.GroupID != groupID || !a.Enabled {
			continue
		}
		if inbox := a.Inbox(); inbox != nil && inbox.UnreadKnown && inbox.UnreadCount > 0 {
			total += inbox.UnreadCount
		}
	}
	return total
}

// GroupHasActiveAccount 判断当前选中的邮箱是否属于指定分组。
func (s *State) GroupHasActiveAccount(groupID string) bool {
	if groupID == "" || s.SelectedAccountID == "" {
		return false
	}
	for _, a := range s.Accounts {
		if a != nil && a.ID == s.SelectedAccountID {
			return a.GroupID == groupID
		}
	}
	return false
}

// CanonicalizeAccounts 按分组顺序依次排入组内邮箱，再排未分组邮箱，维持唯一的邮箱总顺序。
func (s *State) CanonicalizeAccounts() {
	validGroups := make(map[string]bool, len(s.Groups))
	for _, g := range s.Groups {
		if g != nil {
			validGroups[g.ID] = true
		}
	}
	byGroup := make(map[string][]*sample.Account, len(s.Groups)+1)
	for _, acc := range s.Accounts {
		if acc == nil {
			continue
		}
		gid := acc.GroupID
		if gid != "" && !validGroups[gid] {
			gid = ""
			acc.GroupID = ""
		}
		byGroup[gid] = append(byGroup[gid], acc)
	}
	ordered := make([]*sample.Account, 0, len(s.Accounts))
	for _, g := range s.Groups {
		if g == nil {
			continue
		}
		ordered = append(ordered, byGroup[g.ID]...)
	}
	ordered = append(ordered, byGroup[""]...)
	s.Accounts = ordered
}

// CreateGroup 在内存状态中追加新分组（默认展开），并校验名称合法性与重名。
func (s *State) CreateGroup(id, rawName string) (*AccountGroup, error) {
	trimmed, normalized, err := store.ValidateGroupName(rawName)
	if err != nil {
		return nil, err
	}
	for _, g := range s.Groups {
		if g != nil && store.NormalizeGroupName(g.Name) == normalized {
			return nil, store.ErrDuplicateGroupName
		}
	}
	grp := &AccountGroup{
		ID:                id,
		Name:              trimmed,
		SidebarCollapsed:  false,
		SettingsCollapsed: false,
	}
	s.Groups = append(s.Groups, grp)
	return grp, nil
}

// RenameGroup 修改内存中的分组名称，不改变分组编号、排列顺序和折叠状态。
func (s *State) RenameGroup(groupID, rawName string) (bool, error) {
	trimmed, normalized, err := store.ValidateGroupName(rawName)
	if err != nil {
		return false, err
	}
	var target *AccountGroup
	for _, g := range s.Groups {
		if g == nil {
			continue
		}
		if g.ID == groupID {
			target = g
			continue
		}
		if store.NormalizeGroupName(g.Name) == normalized {
			return false, store.ErrDuplicateGroupName
		}
	}
	if target == nil {
		return false, store.ErrGroupNotFound
	}
	if target.Name == trimmed {
		return false, nil
	}
	target.Name = trimmed
	return true, nil
}

// SetGroupCollapsed 仅更新侧栏或设置窗口中对应分组的折叠状态。
func (s *State) SetGroupCollapsed(groupID string, target store.GroupCollapseTarget, collapsed bool) bool {
	g := s.GroupByID(groupID)
	if g == nil {
		return false
	}
	if target == store.GroupCollapseSettings {
		if g.SettingsCollapsed == collapsed {
			return false
		}
		g.SettingsCollapsed = collapsed
		return true
	}
	if g.SidebarCollapsed == collapsed {
		return false
	}
	g.SidebarCollapsed = collapsed
	return true
}

// DeleteGroup 删除分组并保留组内邮箱，将被删分组的邮箱按原顺序追加到已有未分组邮箱之后。
func (s *State) DeleteGroup(groupID string) bool {
	remaining := make([]*AccountGroup, 0, len(s.Groups))
	found := false
	for _, g := range s.Groups {
		if g == nil {
			continue
		}
		if g.ID == groupID {
			found = true
			continue
		}
		remaining = append(remaining, g)
	}
	if !found {
		return false
	}
	s.Groups = remaining

	byGroup := make(map[string][]*sample.Account, len(remaining))
	var existingUngrouped []*sample.Account
	var deletedGroupAccounts []*sample.Account
	for _, acc := range s.Accounts {
		if acc == nil {
			continue
		}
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
	ordered := make([]*sample.Account, 0, len(s.Accounts))
	for _, g := range remaining {
		ordered = append(ordered, byGroup[g.ID]...)
	}
	ordered = append(ordered, existingUngrouped...)
	ordered = append(ordered, deletedGroupAccounts...)
	s.Accounts = ordered
	return true
}

// MoveAccountToGroup 将邮箱移入目标分组末尾（空字符串表示未分组）；选回原组保持原位不变。
func (s *State) MoveAccountToGroup(accountID, targetGroupID string) bool {
	if targetGroupID != "" && s.GroupByID(targetGroupID) == nil {
		return false
	}
	var src *sample.Account
	for _, acc := range s.Accounts {
		if acc != nil && acc.ID == accountID {
			src = acc
			break
		}
	}
	if src == nil || src.GroupID == targetGroupID {
		return false
	}
	src.GroupID = targetGroupID
	others := make([]*sample.Account, 0, len(s.Accounts))
	for _, acc := range s.Accounts {
		if acc != nil && acc.ID != accountID {
			others = append(others, acc)
		}
	}
	s.Accounts = append(others, src)
	s.CanonicalizeAccounts()
	return true
}

// MoveAccountRelative 将邮箱移动到同组或跨组锚点邮箱之前/之后，保持唯一总顺序。
func (s *State) MoveAccountRelative(accountID, targetGroupID, anchorAccountID string, insertAfter bool) bool {
	if accountID == "" || anchorAccountID == "" || accountID == anchorAccountID {
		return false
	}
	if targetGroupID != "" && s.GroupByID(targetGroupID) == nil {
		return false
	}
	var src, anchor *sample.Account
	for _, acc := range s.Accounts {
		if acc == nil {
			continue
		}
		if acc.ID == accountID {
			src = acc
		}
		if acc.ID == anchorAccountID {
			anchor = acc
		}
	}
	if src == nil || anchor == nil || anchor.GroupID != targetGroupID {
		return false
	}

	prevIDs := make([]string, len(s.Accounts))
	prevGroups := make([]string, len(s.Accounts))
	for i, acc := range s.Accounts {
		if acc != nil {
			prevIDs[i] = acc.ID
			prevGroups[i] = acc.GroupID
		}
	}

	byGroup := make(map[string][]*sample.Account, len(s.Groups)+1)
	for _, acc := range s.Accounts {
		if acc == nil || acc.ID == accountID {
			continue
		}
		gid := acc.GroupID
		if gid != "" && s.GroupByID(gid) == nil {
			gid = ""
		}
		byGroup[gid] = append(byGroup[gid], acc)
	}
	bucket := byGroup[targetGroupID]
	rebuilt := make([]*sample.Account, 0, len(bucket)+1)
	inserted := false
	for _, acc := range bucket {
		if acc.ID == anchorAccountID && !insertAfter {
			rebuilt = append(rebuilt, src)
			inserted = true
		}
		rebuilt = append(rebuilt, acc)
		if acc.ID == anchorAccountID && insertAfter {
			rebuilt = append(rebuilt, src)
			inserted = true
		}
	}
	if !inserted {
		return false
	}
	byGroup[targetGroupID] = rebuilt

	ordered := make([]*sample.Account, 0, len(s.Accounts))
	for _, g := range s.Groups {
		if g != nil {
			ordered = append(ordered, byGroup[g.ID]...)
		}
	}
	ordered = append(ordered, byGroup[""]...)

	changed := len(ordered) != len(prevIDs)
	if !changed {
		for i, acc := range ordered {
			gid := acc.GroupID
			if acc.ID == accountID {
				gid = targetGroupID
			}
			if acc.ID != prevIDs[i] || gid != prevGroups[i] {
				changed = true
				break
			}
		}
	}
	if !changed {
		return false
	}
	src.GroupID = targetGroupID
	s.Accounts = ordered
	return true
}

// ReorderGroup 在分组之间整组换位，并按新的分组顺序重排全部邮箱总顺序。
func (s *State) ReorderGroup(groupID, anchorGroupID string, insertAfter bool) bool {
	if groupID == "" || anchorGroupID == "" || groupID == anchorGroupID {
		return false
	}
	var src *AccountGroup
	foundAnchor := false
	for _, g := range s.Groups {
		if g == nil {
			continue
		}
		if g.ID == groupID {
			src = g
		}
		if g.ID == anchorGroupID {
			foundAnchor = true
		}
	}
	if src == nil || !foundAnchor {
		return false
	}
	reordered := make([]*AccountGroup, 0, len(s.Groups))
	for _, g := range s.Groups {
		if g == nil || g.ID == groupID {
			continue
		}
		if g.ID == anchorGroupID && !insertAfter {
			reordered = append(reordered, src)
		}
		reordered = append(reordered, g)
		if g.ID == anchorGroupID && insertAfter {
			reordered = append(reordered, src)
		}
	}
	same := len(reordered) == len(s.Groups)
	if same {
		for i := range reordered {
			if reordered[i].ID != s.Groups[i].ID {
				same = false
				break
			}
		}
	}
	if same {
		return false
	}
	s.Groups = reordered
	s.CanonicalizeAccounts()
	return true
}

// MenuBarUnreadTotal sums inbox unread counts across enabled accounts with NotifyBadge on.
func (s *State) MenuBarUnreadTotal() int {
	total := 0
	for _, a := range s.Accounts {
		if !a.Enabled || !a.NotifyBadge {
			continue
		}
		if inbox := a.Inbox(); inbox != nil {
			total += inbox.UnreadCount
		}
	}
	return total
}

// ReorderAccount moves the account at fromIdx to before toIdx.
func (s *State) ReorderAccount(fromIdx, toIdx int) bool {
	n := len(s.Accounts)
	if fromIdx < 0 || fromIdx >= n || toIdx < 0 || toIdx > n || fromIdx == toIdx || fromIdx+1 == toIdx {
		return false
	}
	acc := s.Accounts[fromIdx]
	without := make([]*sample.Account, 0, n-1)
	without = append(without, s.Accounts[:fromIdx]...)
	without = append(without, s.Accounts[fromIdx+1:]...)
	if toIdx > fromIdx {
		toIdx--
	}
	out := make([]*sample.Account, 0, n)
	out = append(out, without[:toIdx]...)
	out = append(out, acc)
	out = append(out, without[toIdx:]...)
	s.Accounts = out
	return true
}

// ReceiveNewEmails applies newly arrived emails to the current folder.
// When atTop is true, emails are inserted directly at the top while keeping selection;
// when atTop is false (browsing history), emails are buffered in PendingNew and unread
// counts update immediately without shifting the list.
func (s *State) ReceiveNewEmails(accountID, folderName string, incoming []*sample.Email, atTop bool) {
	acc := s.accountByID(accountID)
	if acc == nil || !acc.Enabled {
		return
	}
	var target *sample.Folder
	for _, f := range acc.Folders {
		if f.Name == folderName {
			target = f
			break
		}
	}
	if target == nil || len(incoming) == 0 {
		return
	}

	isCurrent := s.SelectedAccountID == accountID && s.SelectedFolder == folderName
	// 按 MessageKey 去重，避免历史浏览态下重叠同步事件重复推入 PendingNew 或重复叠加未读数。
	existingKeys := make(map[string]bool, len(target.Emails)+len(s.PendingNew))
	for _, m := range target.Emails {
		existingKeys[m.Key.String()] = true
	}
	if isCurrent {
		for _, m := range s.PendingNew {
			existingKeys[m.Key.String()] = true
		}
	}
	deduped := make([]*sample.Email, 0, len(incoming))
	for _, m := range incoming {
		k := m.Key.String()
		if existingKeys[k] {
			continue
		}
		existingKeys[k] = true
		deduped = append(deduped, m)
	}
	if len(deduped) == 0 {
		return
	}

	if isCurrent && !atTop {
		s.PendingNew = append(deduped, s.PendingNew...)
	} else {
		target.Emails = append(deduped, target.Emails...)
	}
	addedUnread := 0
	for _, m := range deduped {
		if m.Unread {
			addedUnread++
		}
	}
	s.adjustFolderUnread(acc, target, addedUnread)
}

// RemoveEmailsByKey removes emails from both the folder list and PendingNew (if buffered),
// updating unread counts and clearing selection if the removed email was selected.
func (s *State) RemoveEmailsByKey(accountID, folderName string, keys []sample.MessageKey) int {
	removeSet := make(map[string]bool, len(keys))
	for _, k := range keys {
		removeSet[k.String()] = true
	}

	removed := 0
	acc := s.accountByID(accountID)
	if acc == nil {
		return 0
	}
	var target *sample.Folder
	for _, f := range acc.Folders {
		if f.Name == folderName {
			target = f
			break
		}
	}
	if target == nil {
		return 0
	}

	removedUnread := 0
	if s.SelectedAccountID == accountID && s.SelectedFolder == folderName && len(s.PendingNew) > 0 {
		keptPending := make([]*sample.Email, 0, len(s.PendingNew))
		for _, m := range s.PendingNew {
			if removeSet[m.Key.String()] {
				removed++
				if m.Unread {
					removedUnread++
				}
				if s.SelectedEmailKey == m.Key.String() {
					s.clearSelectedEmailOnly()
				}
				continue
			}
			keptPending = append(keptPending, m)
		}
		s.PendingNew = keptPending
	}

	// 分配新切片避免原地 [:0] 覆写正在被 UI 线程读取的底层数组。
	kept := make([]*sample.Email, 0, len(target.Emails))
	for _, m := range target.Emails {
		if removeSet[m.Key.String()] {
			removed++
			if m.Unread {
				removedUnread++
			}
			if s.SelectedEmailKey == m.Key.String() {
				s.clearSelectedEmailOnly()
			}
			continue
		}
		kept = append(kept, m)
	}
	target.Emails = kept
	s.adjustFolderUnread(acc, target, -removedUnread)
	return removed
}

// FlushPendingNew inserts all buffered pending emails at the top of the current folder,
// deduplicating by full MessageKey, and clears the pending banner.
func (s *State) FlushPendingNew() int {
	if len(s.PendingNew) == 0 {
		return 0
	}
	f := s.CurrentFolder()
	if f == nil {
		s.PendingNew = nil
		return 0
	}
	existing := make(map[string]bool, len(f.Emails))
	for _, m := range f.Emails {
		if m != nil {
			existing[m.Key.String()] = true
		}
	}
	unique := make([]*sample.Email, 0, len(s.PendingNew))
	seen := make(map[string]bool, len(s.PendingNew))
	for _, m := range s.PendingNew {
		if m == nil {
			continue
		}
		if m.Key.AccountID != s.SelectedAccountID || m.Key.FolderName != f.Name {
			continue
		}
		if f.UIDValidity > 0 && m.Key.UIDValidity != f.UIDValidity {
			continue
		}
		k := m.Key.String()
		if existing[k] || seen[k] {
			continue
		}
		seen[k] = true
		unique = append(unique, m)
	}
	s.PendingNew = nil
	if len(unique) == 0 {
		return 0
	}
	f.Emails = append(unique, f.Emails...)
	return len(unique)
}

// ReconcilePendingNewForFolder reconciles buffered PendingNew arrivals against the authoritative
// DB snapshot dbEmails and folderUIDValidity during a full cache reload:
//   - When NOT browsing history (at top), clears PendingNew and returns dbEmails directly.
//   - When browsing history (scrolled down), drops PendingNew entries that no longer exist in DB
//     (preventing deleted-mail resurrection on FlushPendingNew) or belong to a different folder /
//     UIDVALIDITY generation, refreshes surviving PendingNew entries from dbEmails, and excludes
//     those surviving PendingNew keys from the returned visible slice so the list never jumps.
func (s *State) ReconcilePendingNewForFolder(accountID, folderName string, folderUIDValidity uint32, dbEmails []*sample.Email, browsingHistory bool) []*sample.Email {
	if len(s.PendingNew) == 0 || s.SelectedAccountID != accountID || s.SelectedFolder != folderName {
		return dbEmails
	}
	if !browsingHistory {
		s.PendingNew = nil
		return dbEmails
	}
	dbByKey := make(map[string]*sample.Email, len(dbEmails))
	for _, m := range dbEmails {
		if m != nil {
			dbByKey[m.Key.String()] = m
		}
	}
	kept := make([]*sample.Email, 0, len(s.PendingNew))
	pendingKeys := make(map[string]bool, len(s.PendingNew))
	for _, m := range s.PendingNew {
		if m == nil {
			continue
		}
		if m.Key.AccountID != accountID || m.Key.FolderName != folderName {
			continue
		}
		if folderUIDValidity > 0 && m.Key.UIDValidity != folderUIDValidity {
			continue
		}
		k := m.Key.String()
		if pendingKeys[k] {
			continue
		}
		// 权威库中已不存在的条目（已被删除/移走或目录处于待核验隔离态）必须剔除，防止回顶时复活。
		latest, existsInDB := dbByKey[k]
		if !existsInDB {
			continue
		}
		pendingKeys[k] = true
		kept = append(kept, latest)
	}
	s.PendingNew = kept
	if len(pendingKeys) == 0 {
		return dbEmails
	}
	visible := make([]*sample.Email, 0, len(dbEmails))
	for _, m := range dbEmails {
		if m != nil && pendingKeys[m.Key.String()] {
			continue
		}
		visible = append(visible, m)
	}
	return visible
}

// SimulateIncomingFive adds 5 fresh unread emails to the current folder (for Milestone 1 testing).
func (s *State) SimulateIncomingFive(atTop bool) []*sample.Email {
	acc := s.CurrentAccount()
	f := s.CurrentFolder()
	if acc == nil || f == nil || !acc.Enabled {
		return nil
	}
	now := time.Now()
	batch := make([]*sample.Email, 0, 5)
	for i := 5; i >= 1; i-- {
		s.simSeq++
		uid := uint32(50000 + s.simSeq)
		batch = append(batch, &sample.Email{
			Key:        sample.MessageKey{AccountID: acc.ID, FolderName: f.Name, UIDValidity: 1, UID: uid},
			FromName:   fmt.Sprintf("模拟来信 #%d", s.simSeq),
			FromAddr:   fmt.Sprintf("new%d@example.com", s.simSeq),
			To:         acc.Email,
			Subject:    fmt.Sprintf("新邮件到达 #%d（防跳动验证）", s.simSeq),
			Snippet:    "此邮件用于验证浏览历史列表时新邮件提示、移出扣减及点击回顶行为。",
			ReceivedAt: now.Add(-time.Duration(i) * time.Second),
			Unread:     true,
			BodyCached: true,
			PlainText:  fmt.Sprintf("这是第 #%d 封模拟新邮件的正文。", s.simSeq),
		})
	}
	s.ReceiveNewEmails(acc.ID, f.Name, batch, atTop)
	return batch
}

// SimulateRemoveTwoPending removes up to 2 emails from PendingNew (or top of folder)
// to verify the "新增 5 封，再移走其中 2 封 -> 提示变为 3 封" acceptance scenario.
func (s *State) SimulateRemoveTwoPending() int {
	acc := s.CurrentAccount()
	f := s.CurrentFolder()
	if acc == nil || f == nil {
		return 0
	}
	var keys []sample.MessageKey
	for i := 0; i < len(s.PendingNew) && len(keys) < 2; i++ {
		keys = append(keys, s.PendingNew[i].Key)
	}
	if len(keys) == 0 {
		for i := 0; i < len(f.Emails) && len(keys) < 2; i++ {
			keys = append(keys, f.Emails[i].Key)
		}
	}
	if len(keys) == 0 {
		return 0
	}
	return s.RemoveEmailsByKey(acc.ID, f.Name, keys)
}

func (s *State) accountByID(id string) *sample.Account {
	for _, a := range s.Accounts {
		if a.ID == id {
			return a
		}
	}
	return nil
}

// adjustFolderUnread updates a folder's unread count by delta when its authoritative server total
// is known, preventing partial loaded pages from overwriting full server unread totals.
func (s *State) adjustFolderUnread(acc *sample.Account, f *sample.Folder, delta int) {
	if acc == nil || f == nil {
		return
	}
	if f.UnreadKnown {
		next := f.UnreadCount + delta
		if next < 0 {
			next = 0
		}
		f.UnreadCount = next
		return
	}
	n := 0
	for _, m := range f.Emails {
		if m.Unread {
			n++
		}
	}
	if s.SelectedAccountID == acc.ID && s.SelectedFolder == f.Name {
		for _, m := range s.PendingNew {
			if m.Unread {
				n++
			}
		}
	}
	f.UnreadCount = n
}
