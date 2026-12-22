package ui

import (
	"errors"

	"github.com/google/uuid"
	"mailo/internal/sample"
	"mailo/internal/store"
)

// accountDragPayload 与 groupDragPayload 区分侧栏邮箱拖动、整组拖动与文件夹拖动。
type accountDragPayload struct {
	AccountID string
}

type groupDragPayload struct {
	GroupID string
}

type accountDropKind int

const (
	accountDropRelative accountDropKind = iota
	accountDropOnGroup
	accountDropUngroupZone
)

// AccountDropSpec 描述一次已校验的邮箱拖放落点。
type AccountDropSpec struct {
	Kind            accountDropKind
	SourceAccountID string
	TargetGroupID   string
	AnchorAccountID string
	InsertAfter     bool
}

// GroupDropSpec 描述一次已校验的整组拖放落点。
type GroupDropSpec struct {
	SourceGroupID string
	TargetGroupID string
	InsertAfter   bool
}

func accountDropSpecsEqual(a, b *AccountDropSpec) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func groupDropSpecsEqual(a, b *GroupDropSpec) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// ValidateAccountDropOnGroup 校验将邮箱拖到某个分组标题上的落点。
// 拖回原组标题视为无变化，不亮起也不落库。
func ValidateAccountDropOnGroup(groups []*AccountGroup, accounts []*sample.Account, srcAccountID, targetGroupID string) (AccountDropSpec, bool) {
	if srcAccountID == "" || targetGroupID == "" {
		return AccountDropSpec{}, false
	}
	if !hasUIGroupID(groups, targetGroupID) {
		return AccountDropSpec{}, false
	}
	var src *sample.Account
	for _, acc := range accounts {
		if acc != nil && acc.ID == srcAccountID {
			src = acc
			break
		}
	}
	if src == nil || src.GroupID == targetGroupID {
		return AccountDropSpec{}, false
	}
	return AccountDropSpec{
		Kind:            accountDropOnGroup,
		SourceAccountID: srcAccountID,
		TargetGroupID:   targetGroupID,
	}, true
}

// ValidateAccountDropUngroup 校验将已分组邮箱拖到最后一组下方「移出分组」区域的落点。
func ValidateAccountDropUngroup(groups []*AccountGroup, accounts []*sample.Account, srcAccountID string) (AccountDropSpec, bool) {
	if len(groups) == 0 || srcAccountID == "" {
		return AccountDropSpec{}, false
	}
	for _, acc := range accounts {
		if acc != nil && acc.ID == srcAccountID {
			if acc.GroupID == "" {
				return AccountDropSpec{}, false
			}
			return AccountDropSpec{
				Kind:            accountDropUngroupZone,
				SourceAccountID: srcAccountID,
				TargetGroupID:   "",
			}, true
		}
	}
	return AccountDropSpec{}, false
}

// ValidateAccountDropRelative 校验将邮箱拖到另一邮箱之前或之后（组内换序或跨组插入）。
func ValidateAccountDropRelative(groups []*AccountGroup, accounts []*sample.Account, srcAccountID, targetGroupID, anchorAccountID string, insertAfter bool) (AccountDropSpec, bool) {
	if srcAccountID == "" || anchorAccountID == "" || srcAccountID == anchorAccountID {
		return AccountDropSpec{}, false
	}
	if targetGroupID != "" && !hasUIGroupID(groups, targetGroupID) {
		return AccountDropSpec{}, false
	}
	var src, anchor *sample.Account
	for _, acc := range accounts {
		if acc == nil {
			continue
		}
		if acc.ID == srcAccountID {
			src = acc
		}
		if acc.ID == anchorAccountID {
			anchor = acc
		}
	}
	if src == nil || anchor == nil || anchor.GroupID != targetGroupID {
		return AccountDropSpec{}, false
	}

	byGroup := make(map[string][]*sample.Account, len(groups)+1)
	for _, acc := range accounts {
		if acc == nil || acc.ID == srcAccountID {
			continue
		}
		gid := acc.GroupID
		if gid != "" && !hasUIGroupID(groups, gid) {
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
		return AccountDropSpec{}, false
	}
	byGroup[targetGroupID] = rebuilt

	ordered := make([]*sample.Account, 0, len(accounts))
	for _, g := range groups {
		if g != nil {
			ordered = append(ordered, byGroup[g.ID]...)
		}
	}
	ordered = append(ordered, byGroup[""]...)

	changed := len(ordered) != len(accounts)
	if !changed {
		for i, acc := range ordered {
			gid := acc.GroupID
			if acc.ID == srcAccountID {
				gid = targetGroupID
			}
			if acc.ID != accounts[i].ID || gid != accounts[i].GroupID {
				changed = true
				break
			}
		}
	}
	if !changed {
		return AccountDropSpec{}, false
	}
	return AccountDropSpec{
		Kind:            accountDropRelative,
		SourceAccountID: srcAccountID,
		TargetGroupID:   targetGroupID,
		AnchorAccountID: anchorAccountID,
		InsertAfter:     insertAfter,
	}, true
}

// ValidateGroupDrop 校验整组拖放到另一分组之前或之后（只能在分组之间排序）。
func ValidateGroupDrop(groups []*AccountGroup, srcGroupID, targetGroupID string, insertAfter bool) (GroupDropSpec, bool) {
	if srcGroupID == "" || targetGroupID == "" || srcGroupID == targetGroupID {
		return GroupDropSpec{}, false
	}
	var src *AccountGroup
	foundTarget := false
	for _, g := range groups {
		if g == nil {
			continue
		}
		if g.ID == srcGroupID {
			src = g
		}
		if g.ID == targetGroupID {
			foundTarget = true
		}
	}
	if src == nil || !foundTarget {
		return GroupDropSpec{}, false
	}
	reordered := make([]*AccountGroup, 0, len(groups))
	for _, g := range groups {
		if g == nil || g.ID == srcGroupID {
			continue
		}
		if g.ID == targetGroupID && !insertAfter {
			reordered = append(reordered, src)
		}
		reordered = append(reordered, g)
		if g.ID == targetGroupID && insertAfter {
			reordered = append(reordered, src)
		}
	}
	same := len(reordered) == len(groups)
	if same {
		for i := range reordered {
			if reordered[i].ID != groups[i].ID {
				same = false
				break
			}
		}
	}
	if same {
		return GroupDropSpec{}, false
	}
	return GroupDropSpec{
		SourceGroupID: srcGroupID,
		TargetGroupID: targetGroupID,
		InsertAfter:   insertAfter,
	}, true
}

func hasUIGroupID(groups []*AccountGroup, id string) bool {
	for _, g := range groups {
		if g != nil && g.ID == id {
			return true
		}
	}
	return false
}

type accountGroupSaveJob struct {
	errPrefix    string
	refreshMenus bool
	run          func() error
}

func (a *PrototypeApp) enqueueAccountGroupSave(job accountGroupSaveJob) {
	a.accountGroupMu.Lock()
	if a.accountGroupStopped {
		a.accountGroupMu.Unlock()
		return
	}
	a.accountGroupQueue = append(a.accountGroupQueue, job)
	if !a.accountGroupSaving {
		a.accountGroupSaving = true
		a.accountGroupIdle = make(chan struct{})
		go a.drainAccountGroupQueue()
	}
	a.accountGroupMu.Unlock()
}

// drainAccountGroupQueue 严格按操作顺序串行执行纯 SQLite 写入。
// 绝不在此协程内同步等待主线程或直接调用 installAppMenu / ReloadAccountsFromDB，避免退出互等死锁。
func (a *PrototypeApp) drainAccountGroupQueue() {
	for {
		a.accountGroupMu.Lock()
		if len(a.accountGroupQueue) == 0 {
			a.accountGroupSaving = false
			if a.accountGroupIdle != nil {
				close(a.accountGroupIdle)
				a.accountGroupIdle = nil
			}
			a.accountGroupMu.Unlock()
			return
		}
		job := a.accountGroupQueue[0]
		a.accountGroupQueue = a.accountGroupQueue[1:]
		a.accountGroupMu.Unlock()

		var err error
		if job.run != nil {
			err = job.run()
		}

		a.mu.Lock()
		quitting := a.quitting
		if err != nil {
			a.accountGroupReloadNeeded = true
			a.accountDropPreview = nil
			a.groupDropPreview = nil
		} else if job.refreshMenus {
			a.accountGroupMenuDirty = true
		}
		if a.accountGroupInFlight > 0 {
			a.accountGroupInFlight--
		}
		shouldReload := false
		shouldNotify := false
		shouldRefreshMenus := false
		if a.accountGroupInFlight == 0 {
			shouldRefreshMenus = a.accountGroupMenuDirty
			a.accountGroupMenuDirty = false
			if a.accountGroupReloadNeeded {
				if !quitting && !a.accountGroupReloadScheduled {
					a.accountGroupReloadScheduled = true
					shouldReload = true
				}
			} else if !quitting {
				shouldNotify = true
			}
		}
		a.mu.Unlock()

		if err != nil && !quitting {
			prefix := job.errPrefix
			if prefix == "" {
				prefix = "保存分组更改失败"
			}
			a.setToast(prefix + "：" + err.Error())
		}

		if shouldReload {
			a.scheduleAccountsReloadOnMain()
		} else if shouldNotify {
			if shouldRefreshMenus {
				a.refreshTray()
				a.scheduleAppMenuRefresh()
			}
			a.invalidate()
		}
	}
}

// scheduleAccountsReloadOnMain 将合并后的列表重载投递到主线程执行，避免后台与设置页界面状态并发访问。
func (a *PrototypeApp) scheduleAccountsReloadOnMain() {
	if a.postMainAsync(func() {
		a.mu.Lock()
		a.accountGroupReloadScheduled = false
		a.mu.Unlock()
		a.ReloadAccountsFromDB()
	}) {
		return
	}

	// 无图形窗口（如单测环境）且未处于退出态时，在当前协程完成回读恢复。
	a.mu.Lock()
	a.accountGroupReloadScheduled = false
	quitting := a.quitting
	a.mu.Unlock()
	if !quitting {
		a.ReloadAccountsFromDB()
	}
}

func (a *PrototypeApp) waitAccountGroupSaves() {
	a.accountGroupMu.Lock()
	a.accountGroupStopped = true
	ch := a.accountGroupIdle
	a.accountGroupMu.Unlock()
	if ch != nil {
		<-ch
	}
}

// createAccountGroup 在侧栏新建默认展开的分组，校验名称后乐观更新并异步落盘。
func (a *PrototypeApp) createAccountGroup(rawName string) error {
	a.mu.Lock()
	if a.quitting {
		a.mu.Unlock()
		return errors.New("应用正在退出")
	}
	id := "grp-" + uuid.NewString()
	grp, err := a.state.CreateGroup(id, rawName)
	if err != nil {
		a.mu.Unlock()
		return err
	}
	a.accountGroupGen++
	willPersist := !a.useSampleFallback && a.db != nil
	if willPersist {
		a.accountGroupInFlight++
	}
	name := grp.Name
	a.mu.Unlock()

	a.invalidate()
	if willPersist {
		a.enqueueAccountGroupSave(accountGroupSaveJob{
			errPrefix:    "新建分组失败",
			refreshMenus: false,
			run: func() error {
				_, err := a.db.CreateAccountGroupWithID(id, name)
				return err
			},
		})
	}
	return nil
}

// renameAccountGroup 重命名分组；名称未变化时直接结束编辑且不写库。
func (a *PrototypeApp) renameAccountGroup(groupID, rawName string) error {
	a.mu.Lock()
	if a.quitting {
		a.mu.Unlock()
		return errors.New("应用正在退出")
	}
	changed, err := a.state.RenameGroup(groupID, rawName)
	if err != nil {
		a.mu.Unlock()
		return err
	}
	if !changed {
		a.mu.Unlock()
		return nil
	}
	name := a.state.GroupByID(groupID).Name
	a.accountGroupGen++
	willPersist := !a.useSampleFallback && a.db != nil
	if willPersist {
		a.accountGroupInFlight++
	}
	a.mu.Unlock()

	a.refreshTray()
	a.invalidate()
	if willPersist {
		a.enqueueAccountGroupSave(accountGroupSaveJob{
			errPrefix:    "重命名分组失败",
			refreshMenus: true,
			run: func() error {
				_, err := a.db.RenameAccountGroup(groupID, name)
				return err
			},
		})
	}
	return nil
}

// deleteAccountGroup 删除分组并保留组内邮箱、缓存和凭据，不触发任何账户移除或同步重启。
func (a *PrototypeApp) deleteAccountGroup(groupID string) bool {
	a.mu.Lock()
	if a.quitting {
		a.mu.Unlock()
		return false
	}
	if !a.state.DeleteGroup(groupID) {
		a.mu.Unlock()
		return false
	}
	if a.sidebarEdit.kind == sidebarEditRenameGroup && a.sidebarEdit.targetID == groupID {
		a.sidebarEdit = sidebarEditState{}
	}
	a.accountGroupGen++
	willPersist := !a.useSampleFallback && a.db != nil
	if willPersist {
		a.accountGroupInFlight++
	}
	a.mu.Unlock()

	a.refreshTray()
	a.scheduleAppMenuRefresh()
	a.invalidate()
	if willPersist {
		a.enqueueAccountGroupSave(accountGroupSaveJob{
			errPrefix:    "删除分组失败",
			refreshMenus: true,
			run: func() error {
				return a.db.DeleteAccountGroup(groupID)
			},
		})
	}
	return true
}

// toggleGroupCollapse 仅切换对应窗口（侧栏或设置）的分组折叠状态，互不影响。
func (a *PrototypeApp) toggleGroupCollapse(groupID string, target store.GroupCollapseTarget) bool {
	a.mu.Lock()
	if a.quitting {
		a.mu.Unlock()
		return false
	}
	g := a.state.GroupByID(groupID)
	if g == nil {
		a.mu.Unlock()
		return false
	}
	nextCollapsed := !g.SidebarCollapsed
	if target == store.GroupCollapseSettings {
		nextCollapsed = !g.SettingsCollapsed
	}
	if !a.state.SetGroupCollapsed(groupID, target, nextCollapsed) {
		a.mu.Unlock()
		return false
	}
	if target == store.GroupCollapseSettings && nextCollapsed {
		a.pruneSettingsAccountDetailLocked()
	}
	a.accountGroupGen++
	willPersist := !a.useSampleFallback && a.db != nil
	if willPersist {
		a.accountGroupInFlight++
	}
	a.mu.Unlock()

	a.invalidate()
	if willPersist {
		a.enqueueAccountGroupSave(accountGroupSaveJob{
			errPrefix:    "保存分组折叠状态失败",
			refreshMenus: false,
			run: func() error {
				return a.db.SetAccountGroupCollapsed(groupID, target, nextCollapsed)
			},
		})
	}
	return true
}

// moveAccountToGroup 将邮箱移入目标分组末尾（空字符串表示移出分组）；原组不变。
func (a *PrototypeApp) moveAccountToGroup(accountID, targetGroupID string) bool {
	a.mu.Lock()
	if a.quitting || a.deletingAccounts[accountID] {
		a.mu.Unlock()
		return false
	}
	if !a.state.MoveAccountToGroup(accountID, targetGroupID) {
		a.mu.Unlock()
		return false
	}
	a.pruneSettingsAccountDetailLocked()
	a.accountGroupGen++
	willPersist := !a.useSampleFallback && a.db != nil
	if willPersist {
		a.accountGroupInFlight++
	}
	a.mu.Unlock()

	a.refreshTray()
	a.scheduleAppMenuRefresh()
	a.invalidate()
	if willPersist {
		a.enqueueAccountGroupSave(accountGroupSaveJob{
			errPrefix:    "移动邮箱分组失败",
			refreshMenus: true,
			run: func() error {
				return a.db.MoveAccountToGroup(accountID, targetGroupID)
			},
		})
	}
	return true
}

// moveAccountRelative 将邮箱移动到目标锚点邮箱之前/之后，同步更新分组归属与总顺序。
func (a *PrototypeApp) moveAccountRelative(accountID, targetGroupID, anchorAccountID string, insertAfter bool) bool {
	a.mu.Lock()
	if a.quitting || a.deletingAccounts[accountID] || a.deletingAccounts[anchorAccountID] {
		a.mu.Unlock()
		return false
	}
	if !a.state.MoveAccountRelative(accountID, targetGroupID, anchorAccountID, insertAfter) {
		a.mu.Unlock()
		return false
	}
	a.pruneSettingsAccountDetailLocked()
	a.accountGroupGen++
	willPersist := !a.useSampleFallback && a.db != nil
	if willPersist {
		a.accountGroupInFlight++
	}
	a.mu.Unlock()

	a.refreshTray()
	a.scheduleAppMenuRefresh()
	a.invalidate()
	if willPersist {
		a.enqueueAccountGroupSave(accountGroupSaveJob{
			errPrefix:    "调整邮箱顺序失败",
			refreshMenus: true,
			run: func() error {
				return a.db.MoveAccountRelative(accountID, targetGroupID, anchorAccountID, insertAfter)
			},
		})
	}
	return true
}

// reorderAccountGroup 在分组之间整组换位，同步重排全部邮箱总顺序。
func (a *PrototypeApp) reorderAccountGroup(groupID, anchorGroupID string, insertAfter bool) bool {
	a.mu.Lock()
	if a.quitting {
		a.mu.Unlock()
		return false
	}
	if !a.state.ReorderGroup(groupID, anchorGroupID, insertAfter) {
		a.mu.Unlock()
		return false
	}
	a.accountGroupGen++
	willPersist := !a.useSampleFallback && a.db != nil
	if willPersist {
		a.accountGroupInFlight++
	}
	a.mu.Unlock()

	a.refreshTray()
	a.scheduleAppMenuRefresh()
	a.invalidate()
	if willPersist {
		a.enqueueAccountGroupSave(accountGroupSaveJob{
			errPrefix:    "调整分组顺序失败",
			refreshMenus: true,
			run: func() error {
				return a.db.ReorderAccountGroup(groupID, anchorGroupID, insertAfter)
			},
		})
	}
	return true
}

func (a *PrototypeApp) beginCreateGroup() {
	a.mu.Lock()
	a.folderDropPreview = nil
	a.accountDropPreview = nil
	a.groupDropPreview = nil
	a.sidebarEdit = sidebarEditState{
		kind:      sidebarEditCreateGroup,
		needFocus: true,
	}
	a.mu.Unlock()
	a.invalidate()
}

func (a *PrototypeApp) beginRenameGroup(groupID, currentName string) {
	a.mu.Lock()
	a.folderDropPreview = nil
	a.accountDropPreview = nil
	a.groupDropPreview = nil
	a.sidebarEdit = sidebarEditState{
		kind:      sidebarEditRenameGroup,
		targetID:  groupID,
		draft:     currentName,
		origName:  currentName,
		needFocus: true,
	}
	a.mu.Unlock()
	a.invalidate()
}

func (a *PrototypeApp) beginRenameSidebarAccount(accountID, currentDisplayName string) {
	a.mu.Lock()
	if a.quitting || a.deletingAccounts[accountID] {
		a.mu.Unlock()
		return
	}
	a.folderDropPreview = nil
	a.accountDropPreview = nil
	a.groupDropPreview = nil
	a.sidebarEdit = sidebarEditState{
		kind:      sidebarEditRenameAccount,
		targetID:  accountID,
		draft:     currentDisplayName,
		origName:  currentDisplayName,
		needFocus: true,
	}
	a.mu.Unlock()
	a.invalidate()
}

func (a *PrototypeApp) cancelSidebarEdit() {
	a.mu.Lock()
	a.sidebarEdit = sidebarEditState{}
	a.mu.Unlock()
	a.invalidate()
}

func (a *PrototypeApp) commitSidebarEdit() {
	a.mu.Lock()
	ed := a.sidebarEdit
	a.mu.Unlock()

	switch ed.kind {
	case sidebarEditCreateGroup:
		if err := a.createAccountGroup(ed.draft); err != nil {
			a.mu.Lock()
			if a.sidebarEdit.kind == sidebarEditCreateGroup {
				a.sidebarEdit.errMsg = err.Error()
				a.sidebarEdit.needFocus = true
			}
			a.mu.Unlock()
			a.invalidate()
			return
		}
		a.cancelSidebarEdit()
	case sidebarEditRenameGroup:
		if err := a.renameAccountGroup(ed.targetID, ed.draft); err != nil {
			a.mu.Lock()
			if a.sidebarEdit.kind == sidebarEditRenameGroup && a.sidebarEdit.targetID == ed.targetID {
				a.sidebarEdit.errMsg = err.Error()
				a.sidebarEdit.needFocus = true
			}
			a.mu.Unlock()
			a.invalidate()
			return
		}
		a.cancelSidebarEdit()
	case sidebarEditRenameAccount:
		if err := a.renameAccount(ed.targetID, ed.draft); err != nil {
			a.setToast("重命名账户失败：" + err.Error())
			a.mu.Lock()
			if a.sidebarEdit.kind == sidebarEditRenameAccount && a.sidebarEdit.targetID == ed.targetID {
				a.sidebarEdit.errMsg = "重命名失败：" + err.Error()
				a.sidebarEdit.needFocus = true
			}
			a.mu.Unlock()
			a.invalidate()
			return
		}
		a.cancelSidebarEdit()
	}
}
