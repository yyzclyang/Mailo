package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"mailo/internal/mail"
	"mailo/internal/render"
	"mailo/internal/sample"
	"mailo/internal/store"
	msync "mailo/internal/sync"
	"mailo/internal/webview"
)

// attachSyncEngine binds the sync engine, OAuth manager, background scheduler, and remote image fetcher.
func (a *PrototypeApp) initSyncComponents() {
	if a.oauthMgr == nil {
		a.oauthMgr = mail.NewOAuthTokenManager(a.dialer, a.secrets, mail.MicrosoftOAuthConfig{})
	}
	if a.db != nil && a.syncEngine == nil {
		a.syncEngine = msync.NewEngine(a.db, a.secrets, a.dialer)
		a.syncEngine.RejectOAuthToken = a.oauthMgr.RejectAccessToken
		a.syncEngine.OAuthTokenFunc = func(ctx context.Context, acc store.AccountRecord) (string, error) {
			pol, err := a.db.EffectivePolicy(ctx, acc, a.secrets)
			if err != nil {
				return "", err
			}
			if acc.Provider == "gmail" {
				return a.oauthMgr.GmailAccessToken(ctx, acc.ID, pol)
			}
			return a.oauthMgr.AccessToken(ctx, acc.ID, pol)
		}
		a.scheduler = msync.NewScheduler(a.syncEngine, a.db, a.handleBackgroundSyncEvent)
	}
	if a.imgFetcher == nil {
		a.imgFetcher = render.NewRemoteImageFetcher(a.dialer)
	}
}

func (a *PrototypeApp) accountContext(accountID string) context.Context {
	if a.syncEngine != nil {
		return a.syncEngine.AccountContext(accountID)
	}
	return context.Background()
}

func (a *PrototypeApp) startBackgroundScheduler() {
	if a.scheduler == nil || a.useSampleFallback {
		return
	}
	if err := a.scheduler.Reconcile(); err != nil {
		a.setToast("启动后台同步失败：" + err.Error())
	}
}

func (a *PrototypeApp) handleBackgroundSyncEvent(ev msync.SyncEvent) {
	a.mu.Lock()
	if a.quitting || a.deletingAccounts[ev.AccountID] {
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()

	if ev.Offline {
		msg := "同步延迟"
		if errors.Is(ev.Err, mail.ErrReauthRequired) {
			msg = ev.Err.Error() + "（设置 → 邮箱账户）"
		} else if ev.Err != nil {
			msg = "同步延迟：" + ev.Err.Error()
		}
		a.setAccountConnError(ev.AccountID, msg)
		if ev.FoldersSynced {
			// LIST 已成功但后续邮件同步失败时仍需刷新侧栏目录树，避免已删除目录残留。
			a.loadCachedAccountView(ev.AccountID)
		}
		a.refreshTray()
		return
	}
	hadConnErr := a.setAccountConnError(ev.AccountID, "")

	if ev.UIDValidityRebuilt && ev.DroppedPendingOps > 0 {
		a.setToast(fmt.Sprintf("文件夹标识变更，已重建索引（%d 条旧已读操作未回放）", ev.DroppedPendingOps))
	}

	// Preserve anti-jump behavior when the user is browsing history in the updated folder.
	// 当 UIDVALIDITY 重建发生时必须绕开历史分支，清空旧缓冲并整库重载，防止沿用旧代 Emails。
	a.mu.Lock()
	isCurrent := a.state.SelectedAccountID == ev.AccountID && a.state.SelectedFolder == ev.FolderName
	atTop := a.listScrollSnapshotY <= 4
	if ev.UIDValidityRebuilt && isCurrent {
		a.state.PendingNew = nil
	}
	skipNoChangeReload := a.canSkipNoChangeAccountReloadLocked(ev, isCurrent, atTop)
	a.mu.Unlock()

	if skipNoChangeReload {
		if hadConnErr {
			a.refreshTray()
		}
		return
	}
	if !ev.UIDValidityRebuilt && isCurrent && !atTop && (len(ev.NewUIDs) > 0 || len(ev.RemovedUIDs) > 0 || ev.FlagsChanged) {
		a.applyHistorySafeFolderUpdate(ev)
		return
	}
	a.loadCachedAccountView(ev.AccountID)
}

// canSkipNoChangeAccountReloadLocked 仅当后台增量同步确认目录、增删、旗标、未读数与分页状态均无任何变化，
// 且不存在挂起排序/重载或待合并新邮件时，才允许跳过整账户全目录 SQLite 重载。
func (a *PrototypeApp) canSkipNoChangeAccountReloadLocked(ev msync.SyncEvent, isCurrent, atTop bool) bool {
	if ev.Offline || ev.FoldersSynced || ev.UIDValidityRebuilt || ev.FlagsChanged || len(ev.NewUIDs) > 0 || len(ev.RemovedUIDs) > 0 {
		return false
	}
	if ev.FolderName == "" || a.accountLoadActive[ev.AccountID] || a.folderReloadPending[ev.AccountID] {
		return false
	}
	if a.folderOrderInFlight[ev.AccountID] > 0 || a.folderOrderGen[ev.AccountID] != a.folderOrderPersistedGen[ev.AccountID] {
		return false
	}
	if isCurrent && atTop && len(a.state.PendingNew) > 0 {
		return false
	}
	for _, acc := range a.state.Accounts {
		if acc == nil || acc.ID != ev.AccountID {
			continue
		}
		for _, f := range acc.Folders {
			if f == nil || f.Name != ev.FolderName {
				continue
			}
			if f.NeedsRecheck {
				return false
			}
			if ev.UIDValidity > 0 && f.UIDValidity != ev.UIDValidity {
				return false
			}
			if f.HasMore != ev.HasMore {
				return false
			}
			if ev.UnreadKnown && (!f.UnreadKnown || f.UnreadCount != ev.UnreadCount) {
				return false
			}
			return true
		}
		return false
	}
	return false
}

func (a *PrototypeApp) applyHistorySafeFolderUpdate(ev msync.SyncEvent) {
	if a.db == nil {
		return
	}
	newSet := make(map[uint32]bool, len(ev.NewUIDs))
	for _, u := range ev.NewUIDs {
		newSet[u] = true
	}
	remSet := make(map[uint32]bool, len(ev.RemovedUIDs))
	for _, u := range ev.RemovedUIDs {
		remSet[u] = true
	}

	var latestFolders []store.FolderRecord
	var folderSnapGen uint64
	canUpdateFolders := false
	a.mu.Lock()
	if a.accountRefreshGen == nil {
		a.accountRefreshGen = make(map[string]uint64)
	}
	refreshSnapGen := a.accountRefreshGen[ev.AccountID]
	if ev.FoldersSynced {
		inFlight := a.folderOrderInFlight[ev.AccountID]
		folderSnapGen = a.folderOrderGen[ev.AccountID]
		persistedGen := a.folderOrderPersistedGen[ev.AccountID]
		if inFlight == 0 && folderSnapGen == persistedGen {
			canUpdateFolders = true
		} else {
			if a.folderReloadPending == nil {
				a.folderReloadPending = make(map[string]bool)
			}
			a.folderReloadPending[ev.AccountID] = true
		}
	}
	a.mu.Unlock()
	if canUpdateFolders {
		if fList, fErr := a.db.ListFolders(ev.AccountID); fErr == nil {
			latestFolders = fList
		}
	}

	var incoming []*sample.Email
	if len(ev.NewUIDs) > 0 {
		msgs, err := a.db.ListMessagesByUIDs(ev.AccountID, ev.FolderName, ev.UIDValidity, ev.NewUIDs)
		if err != nil {
			return
		}
		for _, m := range msgs {
			if !newSet[m.Identity.UID] {
				continue
			}
			if ev.UIDValidity > 0 && m.Identity.UIDValidity != ev.UIDValidity {
				continue
			}
			incoming = append(incoming, storeMessageToUI(m))
		}
	}
	var unreadByUID map[uint32]bool
	if ev.FlagsChanged {
		var uErr error
		unreadByUID, uErr = a.db.ListMessageUnreadStates(ev.AccountID, ev.FolderName, ev.UIDValidity)
		if uErr != nil {
			return
		}
	}
	if hook := a.onAfterHistoryDB; hook != nil {
		hook(ev.AccountID)
	}

	needAsyncFolderReload := false
	a.mu.Lock()
	if a.quitting || a.deletingAccounts[ev.AccountID] {
		a.mu.Unlock()
		return
	}
	// 查库后复核当前选中项：若用户已切到其他账户或目录，绝不误把本事件未读数写到当前选中目录，改走常规刷新。
	if a.state.SelectedAccountID != ev.AccountID || a.state.SelectedFolder != ev.FolderName {
		a.mu.Unlock()
		a.loadCachedAccountView(ev.AccountID)
		return
	}
	// 共享账户刷新代次校验：若查库期间同账户已完成完整重载或其他刷新，则本历史快照已过期，
	// 直接丢弃并触发异步合批重载，杜绝旧 latestFolders 复活已删目录或旧代次误改邮件。
	if a.accountRefreshGen[ev.AccountID] != refreshSnapGen {
		a.mu.Unlock()
		a.scheduleAccountReloadAsync(ev.AccountID)
		return
	}
	// 若事件携带的 UIDVALIDITY 与当前目录最新代次不一致，直接放弃裸 UID 增量合并并回退完整重载。
	if ev.UIDValidity > 0 {
		if curF := a.state.CurrentFolder(); curF != nil && curF.Name == ev.FolderName && curF.UIDValidity > 0 && curF.UIDValidity != ev.UIDValidity {
			a.mu.Unlock()
			a.scheduleAccountReloadAsync(ev.AccountID)
			return
		}
	}
	if a.accountLoadActive[ev.AccountID] {
		// 通知正在查库的并发重载在提交前基于最新库状态重读，避免旧快照覆盖本轮增量更新。
		a.accountLoadDirty[ev.AccountID] = true
	}
	if canUpdateFolders && latestFolders != nil {
		curInFlight := a.folderOrderInFlight[ev.AccountID]
		curGen := a.folderOrderGen[ev.AccountID]
		curPersisted := a.folderOrderPersistedGen[ev.AccountID]
		if curInFlight == 0 && curGen == folderSnapGen && curPersisted == folderSnapGen {
			for _, acc := range a.state.Accounts {
				if acc.ID != ev.AccountID {
					continue
				}
				oldByName := make(map[string]*sample.Folder, len(acc.Folders))
				for _, of := range acc.Folders {
					if of != nil {
						oldByName[of.Name] = of
					}
				}
				rebuilt := make([]*sample.Folder, 0, len(latestFolders))
				for _, lf := range latestFolders {
					var existingEmails []*sample.Email
					if !lf.NeedsRecheck {
						if prev, ok := oldByName[lf.Name]; ok {
							existingEmails = prev.Emails
						}
					}
					rebuilt = append(rebuilt, &sample.Folder{
						Name:                     lf.Name,
						DisplayName:              lf.DisplayName,
						SpecialUse:               lf.SpecialUse,
						UIDValidity:              lf.UIDValidity,
						NoSelect:                 lf.NoSelect,
						DisplayParent:            lf.DisplayParent,
						DisplayDepth:             lf.DisplayDepth,
						FlattenedFromVirtualRoot: lf.FlattenedFromVirtualRoot,
						DuplicateDisplayName:     lf.DuplicateDisplayName,
						NeedsRecheck:             lf.NeedsRecheck,
						UnreadCount:              lf.UnreadCount,
						UnreadKnown:              lf.UnreadKnown,
						HasMore:                  lf.HasMore,
						Emails:                   existingEmails,
					})
				}
				acc.Folders = rebuilt
				break
			}
		} else if curInFlight > 0 || curGen != curPersisted {
			// 仍有在途拖拽落库：交由最后一笔写盘结算后异步补刷。
			if a.folderReloadPending == nil {
				a.folderReloadPending = make(map[string]bool)
			}
			a.folderReloadPending[ev.AccountID] = true
		} else {
			// 查库期间拖拽已写完且队列排空：立刻安排一次异步重载，避免 folderReloadPending 无人消费。
			needAsyncFolderReload = true
		}
	}
	var targetFolder *sample.Folder
	for _, acc := range a.state.Accounts {
		if acc.ID != ev.AccountID {
			continue
		}
		for _, f := range acc.Folders {
			if f != nil && f.Name == ev.FolderName {
				targetFolder = f
				break
			}
		}
		break
	}
	// 若最新目录树显示当前目录 UIDVALIDITY 已变化，跳过裸 UID 合并并改走完整重载。
	if ev.UIDValidity > 0 && targetFolder != nil && targetFolder.UIDValidity > 0 && targetFolder.UIDValidity != ev.UIDValidity {
		a.accountRefreshGen[ev.AccountID]++
		a.listDataGen++
		a.mu.Unlock()
		a.scheduleAccountReloadAsync(ev.AccountID)
		a.refreshTray()
		a.invalidate()
		return
	}
	bodyGen := a.state.BodyLoadGen
	if len(ev.RemovedUIDs) > 0 {
		var keys []sample.MessageKey
		if targetFolder != nil {
			matchUIDVal := ev.UIDValidity
			if matchUIDVal == 0 {
				matchUIDVal = targetFolder.UIDValidity
			}
			for _, m := range a.state.PendingNew {
				if m.Key.AccountID == ev.AccountID && m.Key.FolderName == ev.FolderName && remSet[m.Key.UID] &&
					(matchUIDVal == 0 || m.Key.UIDValidity == matchUIDVal) {
					keys = append(keys, m.Key)
				}
			}
			for _, m := range targetFolder.Emails {
				if remSet[m.Key.UID] && (matchUIDVal == 0 || m.Key.UIDValidity == matchUIDVal) {
					keys = append(keys, m.Key)
				}
			}
		}
		if len(keys) > 0 {
			a.state.RemoveEmailsByKey(ev.AccountID, ev.FolderName, keys)
			a.clearVerificationCodeKeysLocked(keys)
		}
	}
	if len(incoming) > 0 {
		a.state.ReceiveNewEmails(ev.AccountID, ev.FolderName, incoming, false)
	}
	if len(unreadByUID) > 0 && targetFolder != nil {
		matchUIDVal := ev.UIDValidity
		if matchUIDVal == 0 {
			matchUIDVal = targetFolder.UIDValidity
		}
		for _, m := range targetFolder.Emails {
			if m != nil && (matchUIDVal == 0 || m.Key.UIDValidity == matchUIDVal) {
				if u, ok := unreadByUID[m.Key.UID]; ok {
					m.Unread = u
				}
			}
		}
		for _, m := range a.state.PendingNew {
			if m != nil && m.Key.AccountID == ev.AccountID && m.Key.FolderName == ev.FolderName &&
				(matchUIDVal == 0 || m.Key.UIDValidity == matchUIDVal) {
				if u, ok := unreadByUID[m.Key.UID]; ok {
					m.Unread = u
				}
			}
		}
	}
	if targetFolder != nil {
		targetFolder.HasMore = ev.HasMore
		if ev.UnreadKnown {
			targetFolder.UnreadCount = ev.UnreadCount
			targetFolder.UnreadKnown = true
		}
	}
	folderReset, emailReset := a.state.EnsureValidSelection(ev.AccountID)
	if folderReset {
		a.pendingListScrollReset = true
	}
	if folderReset || emailReset || a.state.BodyLoadGen != bodyGen {
		a.cancelDwellLocked()
		a.cancelRemoteImageFetchLocked()
		a.queueReaderClearLocked(a.state.BodyLoadGen)
	}
	a.accountRefreshGen[ev.AccountID]++
	a.listDataGen++
	a.mu.Unlock()

	if needAsyncFolderReload {
		a.scheduleAccountReloadAsync(ev.AccountID)
	}
	a.refreshTray()
	a.invalidate()
}

func (a *PrototypeApp) cancelRemoteImageFetchLocked() {
	if a.remoteImgCancel != nil {
		a.remoteImgCancel()
		a.remoteImgCancel = nil
	}
	a.remoteImgGen++
	a.remoteImgLoading = false
}

// loadCachedAccountView populates an account's sidebar folders and visible folder messages from SQLite.
// 同账户重载严格串行合批：同一时刻每账户最多仅有一个在途读库任务，并发到达的重载合并等待最新一轮，
// 既保证 UI 帧永不阻塞于磁盘 I/O，也杜绝并发双读旧快照覆盖新快照和固定重试次数耗尽丢刷。
func (a *PrototypeApp) loadCachedAccountView(accountID string) {
	if a.db == nil || a.useSampleFallback {
		return
	}

	a.mu.Lock()
	if a.quitting || a.deletingAccounts[accountID] {
		a.mu.Unlock()
		return
	}
	if a.accountLoadActive == nil {
		a.accountLoadActive = make(map[string]bool)
		a.accountLoadDirty = make(map[string]bool)
		a.accountLoadDone = make(map[string]chan struct{})
	}
	if a.accountLoadActive[accountID] {
		a.accountLoadDirty[accountID] = true
		done := a.accountLoadDone[accountID]
		a.mu.Unlock()
		if done != nil {
			<-done
		}
		return
	}
	done := make(chan struct{})
	a.accountLoadActive[accountID] = true
	a.accountLoadDirty[accountID] = false
	a.accountLoadDone[accountID] = done
	startHook := a.onAccountReloadStart
	a.mu.Unlock()

	if startHook != nil {
		startHook(accountID)
	}

	releaseLoadLocked := func() {
		if a.accountLoadDone[accountID] == done {
			delete(a.accountLoadActive, accountID)
			delete(a.accountLoadDirty, accountID)
			delete(a.accountLoadDone, accountID)
			close(done)
		}
	}

	// 仅作 panic 兜底；所有常规返回路径均在同一把 a.mu 内原子决定重读或释放所有权，消除解锁间隙丢补刷窗口。
	defer func() {
		a.mu.Lock()
		releaseLoadLocked()
		a.mu.Unlock()
	}()

	type loadedFolder struct {
		rec  store.FolderRecord
		msgs []store.MessageRecord
	}

	for {
		a.mu.Lock()
		if a.quitting || a.deletingAccounts[accountID] {
			releaseLoadLocked()
			a.mu.Unlock()
			return
		}
		a.accountLoadDirty[accountID] = false
		inFlight := a.folderOrderInFlight[accountID]
		snapGen := a.folderOrderGen[accountID]
		persistedGen := a.folderOrderPersistedGen[accountID]
		if inFlight > 0 || snapGen != persistedGen {
			// 存在尚未落盘的本地拖拽排序：在同一临界区内登记补刷并释放所有权，避免落库完成间隙丢失补刷。
			if a.folderReloadPending == nil {
				a.folderReloadPending = make(map[string]bool)
			}
			a.folderReloadPending[accountID] = true
			releaseLoadLocked()
			a.mu.Unlock()
			return
		}
		a.mu.Unlock()

		folders, err := a.db.ListFolders(accountID)
		if err != nil {
			a.mu.Lock()
			if a.accountLoadDirty[accountID] && !a.quitting && !a.deletingAccounts[accountID] {
				a.mu.Unlock()
				continue
			}
			releaseLoadLocked()
			a.mu.Unlock()
			return
		}

		loaded := make([]loadedFolder, 0, len(folders))
		for _, f := range folders {
			// 待核验目录（如从 missing / NoSelect 恢复的同名目录）在核对 UIDVALIDITY 前隔离旧邮件缓存。
			if f.NeedsRecheck {
				loaded = append(loaded, loadedFolder{rec: f})
				continue
			}
			msgs, mErr := a.db.ListMessages(accountID, f.Name, 0)
			if mErr != nil {
				continue
			}
			loaded = append(loaded, loadedFolder{rec: f, msgs: msgs})
		}
		if hook := a.onAfterLoadFoldersDB; hook != nil {
			hook(accountID)
		}

		a.mu.Lock()
		if a.quitting || a.deletingAccounts[accountID] {
			releaseLoadLocked()
			a.mu.Unlock()
			return
		}
		curInFlight := a.folderOrderInFlight[accountID]
		curGen := a.folderOrderGen[accountID]
		curPersisted := a.folderOrderPersistedGen[accountID]
		if curInFlight > 0 || curGen != curPersisted {
			// 仍有在途写入：在同一把锁内登记补刷并释放所有权，交由最后一笔写盘结算后异步补刷。
			if a.folderReloadPending == nil {
				a.folderReloadPending = make(map[string]bool)
			}
			a.folderReloadPending[accountID] = true
			releaseLoadLocked()
			a.mu.Unlock()
			return
		}
		if curGen != snapGen || curPersisted != snapGen || a.accountLoadDirty[accountID] {
			// 读库期间发生了已排空的拖拽落库或更新的并发重载请求：跳过旧快照，立刻基于最新状态重读。
			a.mu.Unlock()
			continue
		}

		var acc *sample.Account
		for _, item := range a.state.Accounts {
			if item.ID == accountID {
				acc = item
				break
			}
		}
		if acc == nil {
			releaseLoadLocked()
			a.mu.Unlock()
			return
		}

		prevEmails := make(map[string]*sample.Email)
		for _, oldFolder := range acc.Folders {
			for _, oldEmail := range oldFolder.Emails {
				if oldEmail.BodyCached {
					prevEmails[oldEmail.Key.String()] = oldEmail
				}
			}
		}

		uiFolders := make([]*sample.Folder, 0, len(loaded))
		for _, lf := range loaded {
			f := lf.rec
			uiEmails := make([]*sample.Email, 0, len(lf.msgs))
			for _, m := range lf.msgs {
				em := storeMessageToUI(m)
				// Preserve already-loaded in-memory body/HTML/inline resources across header refreshes
				// so switching Dark/Light theme never re-renders blank HTML.
				if em.BodyCached {
					if prev, ok := prevEmails[em.Key.String()]; ok {
						if em.PlainText == "" {
							em.PlainText = prev.PlainText
						}
						if em.HTML == "" {
							em.HTML = prev.HTML
						}
						if len(em.InlineResources) == 0 && len(prev.InlineResources) > 0 {
							em.InlineResources = prev.InlineResources
						}
					}
				}
				uiEmails = append(uiEmails, em)
			}
			uiFolders = append(uiFolders, &sample.Folder{
				Name:                     f.Name,
				DisplayName:              f.DisplayName,
				SpecialUse:               f.SpecialUse,
				UIDValidity:              f.UIDValidity,
				NoSelect:                 f.NoSelect,
				DisplayParent:            f.DisplayParent,
				DisplayDepth:             f.DisplayDepth,
				FlattenedFromVirtualRoot: f.FlattenedFromVirtualRoot,
				DuplicateDisplayName:     f.DuplicateDisplayName,
				NeedsRecheck:             f.NeedsRecheck,
				UnreadCount:              f.UnreadCount,
				UnreadKnown:              f.UnreadKnown,
				HasMore:                  f.HasMore,
				Emails:                   uiEmails,
			})
		}
		acc.Folders = uiFolders
		if a.state.SelectedAccountID == accountID {
			for _, f := range acc.Folders {
				if f != nil && !f.NoSelect && f.Name == a.state.SelectedFolder {
					browsingHistory := a.listScrollSnapshotY > 4
					f.Emails = a.state.ReconcilePendingNewForFolder(accountID, f.Name, f.UIDValidity, f.Emails, browsingHistory)
					break
				}
			}
		}
		a.pruneInvalidAccountVerificationCodeStateLocked(accountID)
		folderReset, emailReset := a.state.EnsureValidSelection(accountID)
		if folderReset {
			a.pendingListScrollReset = true
		}
		if folderReset || emailReset {
			// 滚动/选择重置与 WebView 清屏均交由界面线程执行，并撤销旧代次的远图任务与已读计时。
			a.cancelDwellLocked()
			a.cancelRemoteImageFetchLocked()
			a.queueReaderClearLocked(a.state.BodyLoadGen)
		}
		if a.accountRefreshGen == nil {
			a.accountRefreshGen = make(map[string]uint64)
		}
		a.accountRefreshGen[accountID]++
		a.listDataGen++
		a.mu.Unlock()

		a.refreshTray()
		a.invalidate()

		// 释放所有权前再次检查提交窗口内是否又收到新请求，避免丢失任何一次补刷。
		a.mu.Lock()
		if a.accountLoadDirty[accountID] && !a.quitting && !a.deletingAccounts[accountID] {
			a.mu.Unlock()
			continue
		}
		releaseLoadLocked()
		a.mu.Unlock()
		return
	}
}

// syncAccountManual runs SyncFolders + SyncFolder on the currently selected (or INBOX) folder.
// 供切换文件夹等普通浏览路径复用，不主动解除后台认证等待。
func (a *PrototypeApp) syncAccountManual(accountID, folderName string) {
	a.syncAccountManualWithOptions(accountID, folderName, false)
}

func (a *PrototypeApp) syncAccountManualWithOptions(accountID, folderName string, resumeWaitingScheduler bool) {
	if a.db == nil || a.useSampleFallback || a.syncEngine == nil {
		return
	}
	syncKey := folderPaginationKey(accountID, folderName)
	a.mu.Lock()
	if a.quitting || a.deletingAccounts[accountID] {
		a.mu.Unlock()
		return
	}
	if a.manualFolderSyncing == nil {
		a.manualFolderSyncing = make(map[string]bool)
	}
	if a.manualFolderResume == nil {
		a.manualFolderResume = make(map[string]bool)
	}
	if a.manualFolderSyncing[syncKey] {
		// 复用正在执行的同目录同步，记住明确手动刷新过的意图，避免重叠点击丢失恢复后台请求。
		if resumeWaitingScheduler {
			a.manualFolderResume[syncKey] = true
		}
		a.mu.Unlock()
		return
	}
	a.manualFolderSyncing[syncKey] = true
	a.manualFolderResume[syncKey] = resumeWaitingScheduler
	a.mu.Unlock()

	var finishOnce sync.Once
	finishSync := func(succeeded bool) {
		finishOnce.Do(func() {
			a.mu.Lock()
			shouldResume := a.manualFolderResume[syncKey]
			delete(a.manualFolderSyncing, syncKey)
			delete(a.manualFolderResume, syncKey)
			canResume := succeeded && shouldResume && !a.quitting && !a.deletingAccounts[accountID] && a.scheduler != nil
			a.mu.Unlock()
			if canResume {
				a.scheduler.ResumeWaitingAccount(accountID)
			}
		})
	}

	recs, err := a.db.ListAccounts()
	if err != nil {
		finishSync(false)
		return
	}
	var accRec *store.AccountRecord
	for i := range recs {
		if recs[i].ID == accountID {
			accRec = &recs[i]
			break
		}
	}
	if accRec == nil || !accRec.Enabled {
		finishSync(false)
		return
	}

	parent := a.accountContext(accountID)
	go func(rec store.AccountRecord, folder string) {
		defer finishSync(false)
		ctx, cancel := context.WithTimeout(parent, 30*time.Second)
		defer cancel()

		syncedFolders, err := a.syncEngine.SyncFolders(ctx, rec)
		if parent.Err() != nil {
			return
		}
		if err != nil {
			a.setAccountConnError(rec.ID, err.Error())
			a.setToast("同步文件夹失败：" + err.Error())
			return
		}
		targetFolder := resolveSelectableTargetFolder(syncedFolders, folder)
		if targetFolder == "" {
			a.setAccountConnError(rec.ID, "")
			a.loadCachedAccountView(rec.ID)
			finishSync(true)
			return
		}
		res, err := a.syncEngine.SyncFolder(ctx, rec, targetFolder, msync.DefaultPageSize)
		if parent.Err() != nil {
			return
		}
		if err != nil {
			a.setAccountConnError(rec.ID, err.Error())
			a.setToast("同步邮件失败：" + err.Error())
			// LIST 已成功但邮件同步失败时仍刷新侧栏目录树，避免已消失目录残留。
			a.loadCachedAccountView(rec.ID)
			return
		}
		a.handleBackgroundSyncEvent(res.SyncEvent(rec.ID, targetFolder))
		finishSync(true)
	}(*accRec, folderName)
}

func resolveSelectableTargetFolder(folders []store.FolderRecord, preferred string) string {
	if preferred != "" {
		for _, f := range folders {
			if !f.Missing && !f.NoSelect && f.Name == preferred {
				return f.Name
			}
		}
	}
	for _, f := range folders {
		if !f.Missing && store.IsInboxFolder(f.Name, f.NoSelect) {
			return f.Name
		}
	}
	for _, f := range folders {
		if !f.Missing && !f.NoSelect {
			return f.Name
		}
	}
	return ""
}

func folderPaginationKey(accountID, folderName string) string {
	return accountID + "\x00" + folderName
}

// loadOlderPageCurrent fetches the next page of older emails in the current folder.
// Returns true if a new fetch was started; guarantees at most one in-flight request at a time
// and keeps the loading lock held until the updated folder list is loaded into memory.
func (a *PrototypeApp) loadOlderPageCurrent() bool {
	if a.db == nil || a.useSampleFallback || a.syncEngine == nil {
		return false
	}
	a.mu.Lock()
	acc := a.state.CurrentAccount()
	folder := a.state.CurrentFolder()
	if acc == nil || folder == nil || !acc.Enabled || a.deletingAccounts[acc.ID] || !folder.HasMore {
		a.mu.Unlock()
		return false
	}
	accountID, folderName := acc.ID, folder.Name
	key := folderPaginationKey(accountID, folderName)
	if a.olderLoadingKey != "" {
		a.mu.Unlock()
		return false
	}
	a.olderLoadingGen++
	reqGen := a.olderLoadingGen
	a.olderLoadingKey = key
	if a.olderErrorKey == key {
		a.olderErrorKey = ""
		a.olderErrorMsg = ""
	}
	a.mu.Unlock()
	a.invalidate()

	parent := a.accountContext(accountID)
	go func(accID, fName, fKey string, gen uint64) {
		isCurrentReqLocked := func() bool {
			return a.olderLoadingKey == fKey && a.olderLoadingGen == gen
		}
		accountExistsLocked := func() bool {
			for _, item := range a.state.Accounts {
				if item != nil && item.ID == accID {
					return true
				}
			}
			return false
		}
		finishCanceled := func() {
			a.mu.Lock()
			if !isCurrentReqLocked() {
				a.mu.Unlock()
				return
			}
			a.olderLoadingKey = ""
			a.mu.Unlock()
			a.invalidate()
		}
		finishErr := func(err error) {
			msg := ""
			if err != nil {
				msg = err.Error()
			}
			a.mu.Lock()
			// 统一确认 key 与 gen 仍为当前请求，过期请求不改状态也不弹提示，避免干扰同邮箱重试。
			if !isCurrentReqLocked() {
				a.mu.Unlock()
				return
			}
			a.olderLoadingKey = ""
			canceled := parent.Err() != nil ||
				errors.Is(err, context.Canceled) ||
				errors.Is(err, msync.ErrAccountUnavailable) ||
				a.quitting ||
				a.deletingAccounts[accID] ||
				a.syncEngine.IsAccountBlocked(accID)
			if canceled {
				a.mu.Unlock()
				a.invalidate()
				return
			}
			// 仅当仍停留在同一账户与目录时写入分页错误条，避免旧回调污染新账户分页状态。
			if curF := a.state.CurrentFolder(); curF != nil && a.state.SelectedAccountID == accID && curF.Name == fName {
				a.olderErrorKey = fKey
				a.olderErrorMsg = msg
			}
			shouldToast := !a.quitting && accountExistsLocked()
			a.mu.Unlock()
			if shouldToast && msg != "" {
				a.setToast("加载历史邮件失败：" + msg)
			} else {
				a.invalidate()
			}
		}

		if parent.Err() != nil {
			finishCanceled()
			return
		}
		recs, err := a.db.ListAccounts()
		if err != nil {
			finishErr(err)
			return
		}
		var target *store.AccountRecord
		for i := range recs {
			if recs[i].ID == accID {
				target = &recs[i]
				break
			}
		}
		if target == nil || !target.Enabled {
			finishCanceled()
			return
		}

		ctx, cancel := context.WithTimeout(parent, 30*time.Second)
		defer cancel()
		_, hasMore, err := a.syncEngine.LoadOlderPage(ctx, *target, fName, msync.DefaultPageSize)
		if err != nil {
			finishErr(err)
			return
		}
		a.mu.Lock()
		if !isCurrentReqLocked() {
			a.mu.Unlock()
			return
		}
		if parent.Err() != nil || a.quitting || a.deletingAccounts[accID] || a.syncEngine.IsAccountBlocked(accID) {
			a.olderLoadingKey = ""
			a.mu.Unlock()
			a.invalidate()
			return
		}
		a.mu.Unlock()

		// Reload cached emails BEFORE releasing olderLoadingKey, and latch current MaxY
		// so the immediately following frame (before layout expands MaxY) cannot re-trigger.
		a.loadCachedAccountView(target.ID)

		a.mu.Lock()
		// 统一确认 key 与 gen 仍有效且未主动取消后再提交分页状态并释放标志，避免过期请求覆盖重试。
		if !isCurrentReqLocked() {
			a.mu.Unlock()
			return
		}
		canceled := parent.Err() != nil ||
			a.quitting ||
			a.deletingAccounts[target.ID] ||
			a.syncEngine.IsAccountBlocked(target.ID)
		if !canceled {
			if f := a.state.CurrentFolder(); f != nil && a.state.SelectedAccountID == target.ID && f.Name == fName {
				f.HasMore = hasMore
				a.olderSettledMaxY = a.listScrollSnapshotMaxY
				a.olderWaitScrollGrow = true
			}
		}
		a.olderLoadingKey = ""
		a.mu.Unlock()
		a.invalidate()
	}(accountID, folderName, key, reqGen)

	return true
}

// loadRealBodyAsync loads an email body from SQLite cache or IMAP BODY.PEEK[] and updates the reader.
func (a *PrototypeApp) loadRealBodyAsync(m *sample.Email, gen uint64) {
	if a.db == nil || a.syncEngine == nil {
		return
	}
	a.mu.Lock()
	quitting := a.quitting
	deleting := a.deletingAccounts[m.Key.AccountID]
	accEnabled := false
	if curAcc := a.state.CurrentAccount(); curAcc != nil && curAcc.ID == m.Key.AccountID {
		accEnabled = curAcc.Enabled
	}
	if (quitting || deleting) && !m.BodyCached {
		if a.state.CanCommitBody(gen, m.Key) {
			a.state.BodyLoading = false
			a.state.BodyHTMLMode = false
			a.state.BodyPlainText = ""
			if deleting {
				a.recordDeleteInterruptedBodyLocked(m.Key.AccountID, m.Key, gen, accEnabled)
			}
		}
		a.mu.Unlock()
		a.invalidate()
		return
	}
	a.mu.Unlock()

	key := m.Key
	a.mu.Lock()
	fallbackSubject := m.Subject
	a.mu.Unlock()
	id := store.MessageIdentity{
		AccountID:   key.AccountID,
		FolderName:  key.FolderName,
		UIDValidity: key.UIDValidity,
		UID:         key.UID,
	}

	parent := a.accountContext(key.AccountID)
	go func() {
		// 将 SQLite 查询移至后台，失败或账户不存在时按代次复位 BodyLoading 避免永远卡在加载态。
		accRec, err := a.db.GetAccount(key.AccountID)
		if err != nil || accRec == nil {
			a.mu.Lock()
			if a.state.CanCommitBody(gen, key) {
				a.state.BodyLoading = false
				a.state.BodyHTMLMode = false
				a.state.BodyCodeReadyGen = 0
				a.state.BodyCodeResult = render.VerificationCodeResult{}
				a.state.BodyCodeConflict = false
				if err != nil && !a.deletingAccounts[key.AccountID] {
					a.state.BodyPlainText = "读取账户信息失败：" + err.Error()
				}
			}
			a.mu.Unlock()
			a.invalidate()
			return
		}
		rec := *accRec
		ctx, cancel := context.WithTimeout(parent, 30*time.Second)
		defer cancel()

		bodyRec, inlines, err := a.syncEngine.FetchBody(ctx, rec, id)
		if err != nil {
			a.mu.Lock()
			if !a.state.CanCommitBody(gen, key) {
				a.mu.Unlock()
				return
			}
			a.state.BodyLoading = false
			a.state.BodyHTMLMode = false
			a.state.BodyCodeReadyGen = 0
			a.state.BodyCodeResult = render.VerificationCodeResult{}
			a.state.BodyCodeConflict = false
			// 移除期间被取消的未缓存正文不写入报错文本，登记原邮件身份与代次供失败后精确恢复。
			canceledByDelete := a.deletingAccounts[rec.ID] &&
				(parent.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, msync.ErrAccountUnavailable))
			if canceledByDelete {
				a.state.BodyPlainText = ""
				a.recordDeleteInterruptedBodyLocked(rec.ID, key, gen, rec.Enabled)
			} else {
				a.state.BodyPlainText = err.Error()
			}
			a.mu.Unlock()
			a.invalidate()
			return
		}

		// 在锁外基于实际展示内容识别验证码（HTML 走实际 HTML，纯文本走纯文本）。
		useHTML := strings.TrimSpace(bodyRec.BodyHTML) != ""
		subjForCode := bodyRec.Subject
		if subjForCode == "" {
			subjForCode = fallbackSubject
		}
		codeRes, codeConflict := computeEmailBodyVerificationCode(subjForCode, useHTML, bodyRec.BodyHTML, bodyRec.BodyPlain)

		a.mu.Lock()
		if !a.state.CanCommitBody(gen, key) {
			a.mu.Unlock()
			return
		}

		// 重新定位当前权威邮件对象（避免搜索结果或后台重载后将附件/正文写回游离对象导致附件栏丢失）。
		target := a.state.SelectedEmail()
		if target == nil || target.Key != key {
			target = m
		}
		applyBodyToEmail := func(em *sample.Email) {
			if em == nil {
				return
			}
			em.BodyCached = true
			em.PlainText = bodyRec.BodyPlain
			em.HTML = bodyRec.BodyHTML
			if bodyRec.Snippet != "" {
				em.Snippet = bodyRec.Snippet
			}
			em.InlineResources = make(map[string]webview.Resource, len(inlines))
			for _, r := range inlines {
				em.InlineResources[r.CID] = webview.Resource{ContentType: r.ContentType, Data: r.Data}
			}
			em.Attachments = make([]sample.Attachment, 0, len(bodyRec.Attachments))
			for _, att := range bodyRec.Attachments {
				em.Attachments = append(em.Attachments, sample.Attachment{
					ID:          att.ID,
					Filename:    att.Filename,
					ContentType: att.ContentType,
					Size:        att.Size,
				})
			}
			em.HasAttachments = len(em.Attachments) > 0
		}
		applyBodyToEmail(target)
		if target != m {
			applyBodyToEmail(m)
		}

		a.state.BodyLoading = false
		a.state.BodyHTMLMode = useHTML
		a.state.BodyCodeResult = codeRes
		a.state.BodyCodeConflict = codeConflict
		active := a.windowActive && !a.settings.AddOpen
		enabled := rec.Enabled && !a.deletingAccounts[rec.ID]
		isUnread := target.Unread
		if useHTML {
			a.state.BodyPlainText = target.PlainText
			a.state.BodyHTML = target.HTML
			a.state.BodyInlines = target.InlineResources
			recCopy := rec
			a.queueReaderShowLocked(pendingReaderAction{
				kind:         readerActionShow,
				gen:          gen,
				key:          key,
				rawHTML:      target.HTML,
				inlines:      target.InlineResources,
				updateRemote: true,
				startDwell:   enabled && isUnread,
				dwellAccount: &recCopy,
			})
		} else {
			a.state.BodyPlainText = target.PlainText
			a.state.BodyReadyGen = gen
			a.state.BodyCodeReadyGen = gen
			if codeConflict {
				a.markVerificationCodeConflictLocked(key)
			}
			if enabled && active && isUnread {
				recCopy := rec
				a.startDwellMarkReadLocked(&recCopy, target, gen)
			}
		}
		a.mu.Unlock()

		a.invalidate()
	}()
}

func (a *PrototypeApp) dwellDelay() time.Duration {
	if a.dwellDuration > 0 {
		return a.dwellDuration
	}
	return 500 * time.Millisecond
}

// enqueueAcceptedSeenLocked 在持有 a.mu 时按界面接受顺序登记已读更改，
// 由唯一后台队列串行落盘，杜绝自动已读与手动切换倒序写库，也不阻塞主线程。
func (a *PrototypeApp) enqueueAcceptedSeenLocked(id store.MessageIdentity, targetSeen bool) {
	if a.useSampleFallback || a.syncEngine == nil || a.db == nil {
		return
	}
	a.seenSaveQueue = append(a.seenSaveQueue, seenSaveJob{
		id:         id,
		targetSeen: targetSeen,
	})
	if !a.seenSaveRunning {
		a.seenSaveRunning = true
		a.seenSaveIdle = make(chan struct{})
		go a.drainSeenSaveQueue()
	}
}

// waitSeenSaves 在退出前等待所有已登记的本地已读保存完成，确保 FlushBeforeQuit 能读到最新待同步队列。
func (a *PrototypeApp) waitSeenSaves() {
	a.mu.Lock()
	ch := a.seenSaveIdle
	a.mu.Unlock()
	if ch != nil {
		<-ch
	}
}

// drainSeenSaveQueue 严格按界面接受顺序串行持久化已读更改到 SQLite；
// 本地保存完成后异步触发联网同步，不阻塞后续本地保存，退出态不启动新联网。
func (a *PrototypeApp) drainSeenSaveQueue() {
	for {
		a.mu.Lock()
		if len(a.seenSaveQueue) == 0 {
			a.seenSaveRunning = false
			if a.seenSaveIdle != nil {
				close(a.seenSaveIdle)
				a.seenSaveIdle = nil
			}
			a.mu.Unlock()
			return
		}
		job := a.seenSaveQueue[0]
		a.seenSaveQueue = a.seenSaveQueue[1:]
		a.mu.Unlock()

		if err := a.syncEngine.QueueAcceptedSeen(job.id, job.targetSeen); err != nil {
			if !errors.Is(err, msync.ErrAccountRemoved) {
				a.mu.Lock()
				quitting := a.quitting
				a.mu.Unlock()
				if !quitting {
					a.setToast("保存已读状态失败：" + err.Error())
					go a.loadCachedAccountView(job.id.AccountID)
				}
			}
			continue
		}

		a.mu.Lock()
		skipNet := a.quitting || a.deletingAccounts[job.id.AccountID]
		a.mu.Unlock()
		if skipNet {
			continue
		}

		rec, err := a.db.GetAccount(job.id.AccountID)
		if err != nil || rec == nil || !rec.Enabled {
			continue
		}
		// 查库返回后在同一 a.mu 临界区内复核退出/移除态并取得上下文，
		// 确保不会在 CancelAllAccounts/MarkAccountBlocked 之后新建未取消上下文。
		a.mu.Lock()
		if a.quitting || a.deletingAccounts[rec.ID] {
			a.mu.Unlock()
			continue
		}
		parent := a.accountContext(rec.ID)
		a.mu.Unlock()
		go func(r store.AccountRecord) {
			ctx, cancel := context.WithTimeout(parent, 15*time.Second)
			defer cancel()
			if _, err := a.syncEngine.SyncPendingOps(ctx, r); err != nil &&
				ctx.Err() == nil &&
				!errors.Is(err, context.Canceled) &&
				!errors.Is(err, msync.ErrAccountUnavailable) {
				a.setToast("已读状态将在联网后重试同步：" + err.Error())
			}
			a.loadCachedAccountView(r.ID)
		}(*rec)
	}
}

// startDwellMarkReadLocked schedules the foreground read dwell timer while holding a.mu.
// rec == nil indicates sample mode (local state only, no IMAP SetSeen).
func (a *PrototypeApp) startDwellMarkReadLocked(rec *store.AccountRecord, m *sample.Email, gen uint64) {
	if m == nil || !a.state.CanCommitBody(gen, m.Key) {
		return
	}
	if a.dwellTimer != nil {
		a.dwellTimer.Stop()
		a.dwellTimer = nil
	}
	a.dwellGen++
	dwellGen := a.dwellGen
	hasRealAcc := rec != nil
	a.dwellTimer = time.AfterFunc(a.dwellDelay(), func() {
		a.mu.Lock()
		ok := !a.quitting && !a.settings.AddOpen && !a.deletingAccounts[m.Key.AccountID] && a.dwellGen == dwellGen && a.windowActive && a.state.CanCommitBody(gen, m.Key)
		if !ok {
			a.mu.Unlock()
			return
		}
		current := a.state.SelectedEmail()
		marked := current != nil && a.state.MarkReadIfEnabled(current)
		if marked {
			a.listDataGen++
			if hasRealAcc {
				a.enqueueAcceptedSeenLocked(store.MessageIdentity{
					AccountID:   m.Key.AccountID,
					FolderName:  m.Key.FolderName,
					UIDValidity: m.Key.UIDValidity,
					UID:         m.Key.UID,
				}, true)
			}
		}
		a.mu.Unlock()
		if !marked {
			return
		}
		a.refreshTray()
		a.invalidate()
	})
}

// loadRemoteImagesForCurrent fetches authorized remote images for the currently displayed email
// strictly following the account's network policy.
func (a *PrototypeApp) loadRemoteImagesForCurrent() {
	if a.db == nil || a.imgFetcher == nil {
		a.setToast("样例模式下不发起外部图片请求")
		return
	}

	a.mu.Lock()
	a.cancelRemoteImageFetchLocked()
	acc := a.state.CurrentAccount()
	m := a.state.SelectedEmail()
	urls := append([]string(nil), a.state.BodyRemoteURLs...)
	bodyGen := a.state.BodyLoadGen
	if acc == nil || !acc.Enabled || a.deletingAccounts[acc.ID] || m == nil || len(urls) == 0 {
		a.mu.Unlock()
		return
	}
	rawHTML := a.state.BodyHTML
	inlines := a.state.BodyInlines
	if rawHTML == "" && m != nil {
		rawHTML = m.HTML
	}
	if len(inlines) == 0 && m != nil {
		inlines = m.InlineResources
	}
	accID := acc.ID
	targetKey := m.Key
	ctx, cancel := context.WithTimeout(a.accountContext(accID), render.DefaultRemoteImagesBatchTimeout)
	a.remoteImgCancel = cancel
	a.remoteImgLoading = true
	imgGen := a.remoteImgGen
	a.mu.Unlock()

	resetLoading := func() {
		a.mu.Lock()
		if a.remoteImgGen == imgGen {
			a.remoteImgLoading = false
			a.remoteImgCancel = nil
		}
		a.mu.Unlock()
		a.invalidate()
	}

	go func() {
		defer cancel()
		defer resetLoading()
		accRec, err := a.db.GetAccount(accID)
		if err != nil || accRec == nil || !accRec.Enabled {
			return
		}
		policy, err := a.db.EffectivePolicy(ctx, *accRec, a.secrets)
		if err != nil {
			if ctx.Err() == nil {
				a.setToast("读取网络策略失败：" + err.Error())
			}
			return
		}

		// 强制限制单封邮件远程图片批量拉取的数量与累计内存上限，避免恶意超多大图耗尽内存。
		maxCount := render.DefaultMaxRemoteImagesPerEmail
		if len(urls) > maxCount {
			urls = urls[:maxCount]
		}
		fetched := make(map[string]webview.Resource, len(urls))
		var totalBytes int64
		var firstErr error
		for _, u := range urls {
			if ctx.Err() != nil {
				return
			}
			img, err := a.imgFetcher.Fetch(ctx, policy, u)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if totalBytes+int64(len(img.Data)) > render.DefaultMaxRemoteImagesTotalSize {
				if firstErr == nil {
					firstErr = errors.New("远程图片总大小超过单封邮件安全上限，已停止继续加载")
				}
				break
			}
			totalBytes += int64(len(img.Data))
			fetched[u] = webview.Resource{
				ContentType: img.ContentType,
				Data:        img.Data,
			}
		}

		a.mu.Lock()
		if a.remoteImgGen != imgGen || !a.state.CanCommitBody(bodyGen, targetKey) {
			a.mu.Unlock()
			return
		}
		if len(fetched) > 0 {
			a.state.BodyRemoteResources = fetched
			a.queueReaderShowLocked(pendingReaderAction{
				kind:          readerActionShow,
				gen:           bodyGen,
				key:           targetKey,
				rawHTML:       rawHTML,
				inlines:       inlines,
				remotes:       fetched,
				updateBlocked: true,
			})
		}
		a.mu.Unlock()

		if len(fetched) > 0 {
			a.invalidate()
		}
		if firstErr != nil {
			a.setToast("部分或全部远程图片未加载：" + firstErr.Error())
		}
	}()
}

func (a *PrototypeApp) saveRealAttachment(m *sample.Email, att sample.Attachment) {
	if a.useSampleFallback || a.syncEngine == nil || a.db == nil {
		a.saveAttachment(att)
		return
	}
	a.mu.Lock()
	deleting := a.quitting || a.deletingAccounts[m.Key.AccountID]
	a.mu.Unlock()
	if deleting {
		a.setToast("账户正在移除中，无法下载附件")
		return
	}
	recs, err := a.db.ListAccounts()
	if err != nil {
		return
	}
	var accRec *store.AccountRecord
	for i := range recs {
		if recs[i].ID == m.Key.AccountID {
			accRec = &recs[i]
			break
		}
	}
	if accRec == nil || !accRec.Enabled {
		a.setToast("账户已暂停，无法下载附件")
		return
	}

	safeName := render.SanitizeFilename(att.Filename)
	home, _ := os.UserHomeDir()
	defaultPath := safeName
	if home != "" {
		defaultPath = filepath.Join(home, "Downloads", safeName)
	}
	parent := a.accountContext(accRec.ID)
	go func(rec store.AccountRecord) {
		dst, err := mygo.Dialog.Save(mygo.SaveDialogOptions{
			Parent:      a.win,
			Title:       "保存附件",
			DefaultPath: defaultPath,
			ButtonLabel: "保存",
		})
		if err != nil || dst == "" || parent.Err() != nil {
			return
		}
		a.mu.Lock()
		canceledBeforeFetch := a.quitting || a.deletingAccounts[rec.ID]
		a.mu.Unlock()
		if canceledBeforeFetch || a.syncEngine.IsAccountBlocked(rec.ID) {
			return
		}
		ctx, cancel := context.WithTimeout(parent, 60*time.Second)
		defer cancel()
		_, data, err := a.syncEngine.FetchAttachment(ctx, rec, store.MessageIdentity{
			AccountID:   m.Key.AccountID,
			FolderName:  m.Key.FolderName,
			UIDValidity: m.Key.UIDValidity,
			UID:         m.Key.UID,
		}, att.ID)
		if err != nil {
			a.mu.Lock()
			quittingOrDeleting := a.quitting || a.deletingAccounts[rec.ID]
			a.mu.Unlock()
			// 因移除、暂停、换代理或退出主动取消时静默结束，仅保留超时和网络等真实错误提示。
			if parent.Err() != nil ||
				errors.Is(err, context.Canceled) ||
				errors.Is(err, msync.ErrAccountUnavailable) ||
				quittingOrDeleting ||
				a.syncEngine.IsAccountBlocked(rec.ID) {
				return
			}
			a.setToast("下载附件失败：" + err.Error())
			return
		}
		a.mu.Lock()
		canceledBeforeWrite := a.quitting || a.deletingAccounts[rec.ID]
		a.mu.Unlock()
		if parent.Err() != nil || canceledBeforeWrite || a.syncEngine.IsAccountBlocked(rec.ID) {
			return
		}
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			a.setToast("写入附件失败：" + err.Error())
			return
		}
		a.setToast("已保存附件：" + filepath.Base(dst))
	}(*accRec)
}

func (a *PrototypeApp) setAccountConnError(accountID, msg string) bool {
	changed := false
	a.mu.Lock()
	for _, acc := range a.state.Accounts {
		if acc.ID == accountID {
			if acc.ConnError != msg {
				acc.ConnError = msg
				changed = true
			}
			break
		}
	}
	a.mu.Unlock()
	if changed {
		a.invalidate()
	}
	return changed
}

func storeMessageToUI(m store.MessageRecord) *sample.Email {
	atts := make([]sample.Attachment, 0, len(m.Attachments))
	for _, a := range m.Attachments {
		atts = append(atts, sample.Attachment{
			ID:          a.ID,
			Filename:    a.Filename,
			ContentType: a.ContentType,
			Size:        a.Size,
		})
	}
	return &sample.Email{
		Key: sample.MessageKey{
			AccountID:   m.Identity.AccountID,
			FolderName:  m.Identity.FolderName,
			UIDValidity: m.Identity.UIDValidity,
			UID:         m.Identity.UID,
		},
		FromName:       m.FromName,
		FromAddr:       m.FromAddr,
		To:             m.ToAddr,
		Subject:        m.Subject,
		Snippet:        m.Snippet,
		ReceivedAt:     m.ReceivedAt,
		Unread:         m.Unread,
		HasAttachments: m.HasAttachments,
		Attachments:    atts,
		BodyCached:     m.BodyCached,
		PlainText:      m.BodyPlain,
		HTML:           m.BodyHTML,
	}
}
