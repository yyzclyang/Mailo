package ui

import (
	"slices"

	"mailo/internal/sample"
	"mailo/internal/store"
)

// folderDragPayload is the immutable value payload passed to MyGo Element.Drag / DragOver / Drop.
// 使用专用值类型携带账户 ID 与原始文件夹路径，避免切片索引或指针在异步刷新后失效。
type folderDragPayload struct {
	AccountID  string
	FolderName string
}

// FolderDropSpec describes a validated same-account, same-parent folder drop target and
// where its insertion indicator line should be rendered (always outside any subtree).
type FolderDropSpec struct {
	AccountID   string
	SourceName  string
	TargetName  string
	ParentKey   string
	InsertAfter bool
	LineRowName string // 指示线附着的展示行（insertBefore 为 target 自身，insertAfter 为 target 子树末行）
	LineAfter   bool   // true 画在 LineRowName 下方，false 画在上方
}

// CanDragFolder reports whether f is allowed to start a drag reorder.
// 收件箱固定首位不可拖动；普通 \Noselect 父节点允许整树拖动。
func CanDragFolder(f *sample.Folder) bool {
	if f == nil {
		return false
	}
	return !store.IsInboxFolder(f.Name, f.NoSelect)
}

func folderCollapseKey(accountID, folderName string) string {
	return accountID + "\x00" + folderName
}

// IsFolderCollapsed reports whether a nested parent folder is currently collapsed in the sidebar.
// 嵌套父文件夹默认折叠，仅显式展开后显示子文件夹。
func (s *State) IsFolderCollapsed(accountID, folderName string) bool {
	if s.ExpandedFolders == nil {
		return true
	}
	return !s.ExpandedFolders[folderCollapseKey(accountID, folderName)]
}

// ToggleFolderCollapsed flips the collapsed state of folderName under accountID and returns the new collapsed state.
func (s *State) ToggleFolderCollapsed(accountID, folderName string) bool {
	if s.ExpandedFolders == nil {
		s.ExpandedFolders = make(map[string]bool)
	}
	key := folderCollapseKey(accountID, folderName)
	if s.ExpandedFolders[key] {
		delete(s.ExpandedFolders, key)
		return true
	}
	s.ExpandedFolders[key] = true
	return false
}

// VisibleFolderEntry represents one sidebar folder row after applying parent collapse state.
type VisibleFolderEntry struct {
	Folder                *sample.Folder
	HasChildren           bool
	Collapsed             bool
	HasSelectedDescendant bool
	SubtreeEndName        string
}

// VisibleSidebarFolders filters out descendants of collapsed parent folders while preserving
// each visible node's HasChildren, Collapsed, HasSelectedDescendant, and full-subtree tail metadata.
func VisibleSidebarFolders(folders []*sample.Folder, selectedFolder string, isCollapsed func(name string) bool) []VisibleFolderEntry {
	if len(folders) == 0 {
		return nil
	}
	out := make([]VisibleFolderEntry, 0, len(folders))
	for i := 0; i < len(folders); {
		f := folders[i]
		if f == nil {
			i++
			continue
		}
		_, end := SubtreeRange(folders, i)
		hasChildren := end > i+1
		collapsed := hasChildren && isCollapsed != nil && isCollapsed(f.Name)
		hasSelDesc := false
		if collapsed && selectedFolder != "" {
			for k := i + 1; k < end; k++ {
				if folders[k] != nil && folders[k].Name == selectedFolder {
					hasSelDesc = true
					break
				}
			}
		}
		subtreeEnd := f.Name
		if end > i && folders[end-1] != nil {
			subtreeEnd = folders[end-1].Name
		}
		out = append(out, VisibleFolderEntry{
			Folder:                f,
			HasChildren:           hasChildren,
			Collapsed:             collapsed,
			HasSelectedDescendant: hasSelDesc,
			SubtreeEndName:        subtreeEnd,
		})
		if collapsed {
			i = end
		} else {
			i++
		}
	}
	return out
}

// SubtreeRange returns the half-open slice range [start, end) covering folders[idx]
// and all of its contiguous descendants in the pre-order folder slice.
func SubtreeRange(folders []*sample.Folder, idx int) (int, int) {
	if idx < 0 || idx >= len(folders) || folders[idx] == nil {
		return 0, 0
	}
	baseDepth := folders[idx].DisplayDepth
	end := idx + 1
	for end < len(folders) && folders[end] != nil && folders[end].DisplayDepth > baseDepth {
		end++
	}
	return idx, end
}

// ValidateFolderDrop validates dragging srcName onto targetName (before or after) against the
// current folder slice of acc. Both drag preview and drop commit share this exact validator.
func ValidateFolderDrop(acc *sample.Account, srcName, targetName string, insertAfter bool) (FolderDropSpec, bool) {
	if acc == nil || srcName == "" || targetName == "" || srcName == targetName {
		return FolderDropSpec{}, false
	}
	folders := acc.Folders
	srcIdx, targetIdx := -1, -1
	for i, f := range folders {
		if f == nil {
			continue
		}
		if f.Name == srcName {
			srcIdx = i
		}
		if f.Name == targetName {
			targetIdx = i
		}
	}
	if srcIdx < 0 || targetIdx < 0 {
		return FolderDropSpec{}, false
	}
	src := folders[srcIdx]
	target := folders[targetIdx]
	if !CanDragFolder(src) {
		return FolderDropSpec{}, false
	}
	// 限制在同一展示父级内拖动。
	if src.DisplayParent != target.DisplayParent {
		return FolderDropSpec{}, false
	}
	// 收件箱固定首位，不允许任何文件夹插入其前。
	if store.IsInboxFolder(target.Name, target.NoSelect) && !insertAfter {
		return FolderDropSpec{}, false
	}
	srcStart, srcEnd := SubtreeRange(folders, srcIdx)
	if targetIdx >= srcStart && targetIdx < srcEnd {
		return FolderDropSpec{}, false
	}

	parentKey := src.DisplayParent
	curSiblings := directSiblingNames(folders, parentKey)
	newSiblings := computeReorderedSiblings(curSiblings, srcName, targetName, insertAfter)
	// 原位无效拖放：不显示插入线，也不触发自定义排序写入。
	if slices.Equal(curSiblings, newSiblings) {
		return FolderDropSpec{}, false
	}

	_, targetEnd := SubtreeRange(folders, targetIdx)
	lineRow := target.Name
	if insertAfter && targetEnd > targetIdx {
		lineRow = folders[targetEnd-1].Name
	}

	return FolderDropSpec{
		AccountID:   acc.ID,
		SourceName:  srcName,
		TargetName:  targetName,
		ParentKey:   parentKey,
		InsertAfter: insertAfter,
		LineRowName: lineRow,
		LineAfter:   insertAfter,
	}, true
}

func directSiblingNames(folders []*sample.Folder, parentKey string) []string {
	var out []string
	for _, f := range folders {
		if f != nil && f.DisplayParent == parentKey {
			out = append(out, f.Name)
		}
	}
	return out
}

func computeReorderedSiblings(siblings []string, srcName, targetName string, insertAfter bool) []string {
	without := make([]string, 0, len(siblings))
	for _, name := range siblings {
		if name != srcName {
			without = append(without, name)
		}
	}
	out := make([]string, 0, len(siblings))
	inserted := false
	for _, name := range without {
		if name == targetName && !insertAfter {
			out = append(out, srcName)
			inserted = true
		}
		out = append(out, name)
		if name == targetName && insertAfter {
			out = append(out, srcName)
			inserted = true
		}
	}
	if !inserted {
		out = append(out, srcName)
	}
	return out
}

// ReorderFolder moves srcName's entire subtree before or after targetName's subtree within the
// same account and same display parent. Does not alter selected folder, selected email, or dwell timer.
func (s *State) ReorderFolder(accountID, srcName, targetName string, insertAfter bool) (string, []string, bool) {
	var acc *sample.Account
	for _, a := range s.Accounts {
		if a.ID == accountID {
			acc = a
			break
		}
	}
	spec, ok := ValidateFolderDrop(acc, srcName, targetName, insertAfter)
	if !ok {
		return "", nil, false
	}

	folders := acc.Folders
	srcIdx := -1
	for i, f := range folders {
		if f != nil && f.Name == srcName {
			srcIdx = i
			break
		}
	}
	srcStart, srcEnd := SubtreeRange(folders, srcIdx)
	moving := append([]*sample.Folder(nil), folders[srcStart:srcEnd]...)

	remaining := make([]*sample.Folder, 0, len(folders)-len(moving))
	remaining = append(remaining, folders[:srcStart]...)
	remaining = append(remaining, folders[srcEnd:]...)

	targetIdx := -1
	for i, f := range remaining {
		if f != nil && f.Name == targetName {
			targetIdx = i
			break
		}
	}
	if targetIdx < 0 {
		return "", nil, false
	}
	insertAt := targetIdx
	if insertAfter {
		_, targetEnd := SubtreeRange(remaining, targetIdx)
		insertAt = targetEnd
	}

	updated := make([]*sample.Folder, 0, len(folders))
	updated = append(updated, remaining[:insertAt]...)
	updated = append(updated, moving...)
	updated = append(updated, remaining[insertAt:]...)
	acc.Folders = updated

	return spec.ParentKey, directSiblingNames(acc.Folders, spec.ParentKey), true
}

// EnsureValidSelectedFolder verifies that if accountID is currently active, its SelectedFolder
// still points to a visible selectable folder; otherwise falls back to INBOX / first selectable folder.
func (s *State) EnsureValidSelectedFolder(accountID string) bool {
	folderReset, _ := s.EnsureValidSelection(accountID)
	return folderReset
}

// EnsureValidSelection verifies both folder selectability and full MessageKey presence for
// the currently selected email after a cache reload:
//   - If SelectedFolder vanished or became NoSelect, falls back to INBOX / first selectable folder
//     and clears all selection/pending state (folderReset=true, emailReset=true).
//   - If SelectedFolder remains selectable but entered NeedsRecheck or SelectedEmailKey no longer
//     matches any email in the rebuilt folder by full MessageKey (including UIDValidity), clears
//     only the email selection and bumps BodyLoadGen (folderReset=false, emailReset=true).
func (s *State) EnsureValidSelection(accountID string) (folderReset bool, emailReset bool) {
	if s.SelectedAccountID != accountID {
		return false, false
	}
	var acc *sample.Account
	for _, a := range s.Accounts {
		if a.ID == accountID {
			acc = a
			break
		}
	}
	if acc == nil {
		return false, false
	}
	var curFolder *sample.Folder
	for _, f := range acc.Folders {
		if f != nil && !f.NoSelect && f.Name == s.SelectedFolder {
			curFolder = f
			break
		}
	}
	if curFolder == nil {
		nextFolder := ""
		if fallback := acc.FirstSelectableFolder(); fallback != nil {
			nextFolder = fallback.Name
		}
		if s.SelectedFolder == nextFolder && s.SelectedEmailKey == "" {
			return false, false
		}
		s.SelectedFolder = nextFolder
		s.clearSelectionAndPending()
		return true, true
	}
	if s.SelectedEmailKey == "" {
		return false, false
	}
	if !curFolder.NeedsRecheck {
		for _, m := range curFolder.Emails {
			if m != nil && m.Key.String() == s.SelectedEmailKey {
				return false, false
			}
		}
	}
	s.clearSelectedEmailOnly()
	return false, true
}

type folderOrderSaveJob struct {
	accountID    string
	parentKey    string
	orderedNames []string
	gen          uint64
}

// reorderFolder applies a validated same-parent folder drag in memory without disturbing
// email selection or dwell read timers, then enqueues serialized SQLite persistence.
func (a *PrototypeApp) reorderFolder(accountID, srcName, targetName string, insertAfter bool) bool {
	a.mu.Lock()
	if a.quitting || a.deletingAccounts[accountID] {
		a.mu.Unlock()
		return false
	}
	parentKey, siblingOrder, moved := a.state.ReorderFolder(accountID, srcName, targetName, insertAfter)
	if !moved {
		a.mu.Unlock()
		return false
	}
	if a.folderOrderGen == nil {
		a.folderOrderGen = make(map[string]uint64)
	}
	if a.folderOrderInFlight == nil {
		a.folderOrderInFlight = make(map[string]int)
	}
	a.folderOrderGen[accountID]++
	gen := a.folderOrderGen[accountID]
	a.listDataGen++
	useSample := a.useSampleFallback
	hasDB := a.db != nil || a.saveFolderOrderFn != nil
	willPersist := !useSample && hasDB
	if willPersist {
		a.folderOrderInFlight[accountID]++
	} else {
		if a.folderOrderPersistedGen == nil {
			a.folderOrderPersistedGen = make(map[string]uint64)
		}
		a.folderOrderPersistedGen[accountID] = gen
	}
	a.mu.Unlock()

	a.invalidate()
	if willPersist {
		a.enqueueFolderOrderSave(folderOrderSaveJob{
			accountID:    accountID,
			parentKey:    parentKey,
			orderedNames: append([]string(nil), siblingOrder...),
			gen:          gen,
		})
	}
	return true
}

func (a *PrototypeApp) enqueueFolderOrderSave(job folderOrderSaveJob) {
	a.folderOrderMu.Lock()
	if a.folderOrderStopped {
		a.folderOrderMu.Unlock()
		a.mu.Lock()
		if a.folderOrderInFlight[job.accountID] > 0 {
			a.folderOrderInFlight[job.accountID]--
		}
		a.mu.Unlock()
		return
	}
	a.folderOrderQueue = append(a.folderOrderQueue, job)
	if !a.folderOrderSaving {
		a.folderOrderSaving = true
		a.folderOrderIdle = make(chan struct{})
		go a.drainFolderOrderQueue()
	}
	a.folderOrderMu.Unlock()
}

func (a *PrototypeApp) drainFolderOrderQueue() {
	for {
		a.folderOrderMu.Lock()
		if len(a.folderOrderQueue) == 0 {
			a.folderOrderSaving = false
			if a.folderOrderIdle != nil {
				close(a.folderOrderIdle)
				a.folderOrderIdle = nil
			}
			a.folderOrderMu.Unlock()
			return
		}
		job := a.folderOrderQueue[0]
		a.folderOrderQueue = a.folderOrderQueue[1:]
		a.folderOrderMu.Unlock()

		var err error
		if a.saveFolderOrderFn != nil {
			err = a.saveFolderOrderFn(job.accountID, job.parentKey, job.orderedNames)
		} else if a.db != nil {
			err = a.db.SaveFolderOrder(job.accountID, job.parentKey, job.orderedNames)
		}

		if err != nil {
			a.setToast("保存文件夹排序失败：" + err.Error())
		}

		// 在同一把锁内扣减在途计数并检查是否需要补刷：
		// - 任何失败（即使非最新代次、如跨父组连拖首组失败）都标记待回读，防止被后续组代次掩盖；
		// - 仅当该账户最后一笔在途写入结算完成后才触发一次权威回读，避免中间旧状态覆盖内存新顺序。
		a.mu.Lock()
		if a.folderOrderPersistedGen == nil {
			a.folderOrderPersistedGen = make(map[string]uint64)
		}
		if a.folderReloadPending == nil {
			a.folderReloadPending = make(map[string]bool)
		}
		if err == nil && job.gen > a.folderOrderPersistedGen[job.accountID] {
			a.folderOrderPersistedGen[job.accountID] = job.gen
		}
		if err != nil {
			a.folderReloadPending[job.accountID] = true
		}
		if a.folderOrderInFlight[job.accountID] > 0 {
			a.folderOrderInFlight[job.accountID]--
		}
		shouldReload := false
		if a.folderOrderInFlight[job.accountID] == 0 {
			// 所有在途写操作已结算：对齐已结算基线（保证失败回读可通过前置检查），若非退出态且待补刷则异步重读权威库状态。
			a.folderOrderPersistedGen[job.accountID] = a.folderOrderGen[job.accountID]
			if a.folderReloadPending[job.accountID] {
				delete(a.folderReloadPending, job.accountID)
				if !a.quitting {
					shouldReload = true
				}
			}
		}
		a.mu.Unlock()

		// 补刷脱离持久化队列异步执行，确保 OnBeforeQuit 等待 waitFolderOrderSaves() 只等纯 SQLite 落库，绝不与主线程互等死锁。
		if shouldReload {
			a.scheduleAccountReloadAsync(job.accountID)
		}
	}
}

func (a *PrototypeApp) scheduleAccountReloadAsync(accountID string) {
	a.folderReloadWG.Add(1)
	go func(accID string) {
		defer a.folderReloadWG.Done()
		a.loadCachedAccountView(accID)
	}(accountID)
}

func (a *PrototypeApp) waitFolderOrderSaves() {
	a.folderOrderMu.Lock()
	ch := a.folderOrderIdle
	a.folderOrderMu.Unlock()
	if ch != nil {
		<-ch
	}
}

// stopFolderOrderSaves 仅在应用退出阶段调用，停止接收新的目录排序写入并等待队列清空。
func (a *PrototypeApp) stopFolderOrderSaves() {
	a.folderOrderMu.Lock()
	a.folderOrderStopped = true
	ch := a.folderOrderIdle
	a.folderOrderMu.Unlock()
	if ch != nil {
		<-ch
	}
}

func (a *PrototypeApp) waitFolderOrderReloads() {
	a.folderReloadWG.Wait()
}
