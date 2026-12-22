package sync

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"mailo/internal/mail"
	"mailo/internal/store"
)

const (
	DefaultPollInterval = 3 * time.Minute
	DefaultIdleRenew    = 14 * time.Minute
	DefaultBaseBackoff  = 15 * time.Second
	DefaultMaxBackoff   = 3 * time.Minute
)

// SyncEvent notifies the UI of background sync progress, arrivals, removals, or offline status.
type SyncEvent struct {
	AccountID          string
	FolderName         string
	UIDValidity        uint32
	NewUIDs            []uint32
	RemovedUIDs        []uint32
	UnreadCount        int
	UnreadKnown        bool
	Offline            bool
	Err                error
	FoldersSynced      bool
	UIDValidityRebuilt bool
	DroppedPendingOps  int
}

// 手动和后台刷新都在目录及邮件同步成功后生成相同的界面事件。
func (res *FolderSyncResult) SyncEvent(accountID, folderName string) SyncEvent {
	return SyncEvent{
		AccountID:          accountID,
		FolderName:         folderName,
		UIDValidity:        res.UIDValidity,
		NewUIDs:            res.NewUIDs,
		RemovedUIDs:        res.RemovedUIDs,
		UnreadCount:        res.UnreadCount,
		UnreadKnown:        res.UnreadKnown,
		FoldersSynced:      true,
		UIDValidityRebuilt: res.UIDValidityRebuilt,
		DroppedPendingOps:  len(res.DroppedPendingOps),
	}
}

type accountWorker struct {
	cancel    context.CancelFunc
	done      chan struct{}
	refreshCh chan struct{}
}

// Scheduler runs at most one background sync loop per enabled account, preferring
// IMAP IDLE on INBOX and degrading automatically to 3-minute polling.
type Scheduler struct {
	engine *Engine
	db     *store.DB

	PollInterval time.Duration
	IdleRenew    time.Duration
	BaseBackoff  time.Duration
	MaxBackoff   time.Duration

	mu      sync.Mutex
	workers map[string]*accountWorker
	live    map[string]map[*accountWorker]struct{} // 所有未退出的任务，包括已取消的旧任务
	onEvent func(SyncEvent)
	stopped bool
}

// NewScheduler creates a background Scheduler over engine and db.
func NewScheduler(engine *Engine, db *store.DB, onEvent func(SyncEvent)) *Scheduler {
	return &Scheduler{
		engine:       engine,
		db:           db,
		PollInterval: DefaultPollInterval,
		IdleRenew:    DefaultIdleRenew,
		BaseBackoff:  DefaultBaseBackoff,
		MaxBackoff:   DefaultMaxBackoff,
		workers:      make(map[string]*accountWorker),
		live:         make(map[string]map[*accountWorker]struct{}),
		onEvent:      onEvent,
	}
}

// Reconcile synchronizes running worker goroutines with the current enabled accounts in SQLite.
// Paused or removed accounts are canceled immediately; enabled accounts get exactly one worker.
func (s *Scheduler) Reconcile() error {
	// 读取快照和更新任务表必须串行，避免旧快照覆盖刚恢复的账户。
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return nil
	}
	recs, err := s.db.ListAccounts()
	if err != nil {
		s.mu.Unlock()
		return err
	}

	enabled := make(map[string]store.AccountRecord, len(recs))
	for _, r := range recs {
		if r.Enabled && !s.engine.IsAccountBlocked(r.ID) {
			enabled[r.ID] = r
		}
	}

	var stopping []<-chan struct{}
	for id := range s.workers {
		if _, ok := enabled[id]; !ok {
			stopping = append(stopping, s.cancelAccountLocked(id))
		}
	}

	// Start workers for newly enabled accounts.
	for id, rec := range enabled {
		if _, exists := s.workers[id]; exists || s.engine.IsAccountBlocked(id) {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		w := &accountWorker{
			cancel:    cancel,
			done:      make(chan struct{}),
			refreshCh: make(chan struct{}, 1),
		}
		s.workers[id] = w
		if s.live[id] == nil {
			s.live[id] = make(map[*accountWorker]struct{})
		}
		s.live[id][w] = struct{}{}
		go s.runWorker(ctx, rec.ID, w)
	}
	s.mu.Unlock()

	for _, done := range stopping {
		<-done
	}
	return nil
}

// ActiveWorkerCount returns the number of currently running per-account workers (useful for diagnostics/tests).
func (s *Scheduler) ActiveWorkerCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.workers)
}

// RefreshAccount coalesces and triggers an immediate sync on accountID if it is enabled.
func (s *Scheduler) RefreshAccount(accountID string) {
	s.mu.Lock()
	if s.engine.IsAccountBlocked(accountID) {
		s.mu.Unlock()
		return
	}
	w, ok := s.workers[accountID]
	s.mu.Unlock()
	if !ok {
		return
	}
	select {
	case w.refreshCh <- struct{}{}:
	default:
		// Already queued: coalesced!
	}
}

// RefreshAllEnabled 只唤醒已启用且未在移除中的账户。
func (s *Scheduler) RefreshAllEnabled() {
	s.mu.Lock()
	ws := make([]*accountWorker, 0, len(s.workers))
	for id, w := range s.workers {
		if s.engine.IsAccountBlocked(id) {
			continue
		}
		ws = append(ws, w)
	}
	s.mu.Unlock()

	for _, w := range ws {
		select {
		case w.refreshCh <- struct{}{}:
		default:
		}
	}
}

// NotifyWakeOrNetworkRecovery wakes all enabled workers after system wake or network restore.
// Manually paused accounts have no worker and are never contacted.
func (s *Scheduler) NotifyWakeOrNetworkRecovery() {
	s.RefreshAllEnabled()
}

// RestartAccount restarts a running worker cleanly (e.g. after proxy config changes),
// immediately tearing down any active sockets and tasks for accountID.
func (s *Scheduler) RestartAccount(accountID string) {
	s.StopAccount(accountID)
	if s.engine.IsAccountBlocked(accountID) {
		return
	}
	_ = s.Reconcile()
}

// StopAccount cancels and waits for an account's worker immediately (on pause or remove),
// also tearing down any in-flight tasks or open IMAP sessions for accountID.
func (s *Scheduler) StopAccount(accountID string) {
	s.mu.Lock()
	delete(s.workers, accountID)
	ws := make([]*accountWorker, 0, len(s.live[accountID]))
	for w := range s.live[accountID] {
		ws = append(ws, w)
	}
	s.mu.Unlock()

	for _, w := range ws {
		w.cancel()
	}
	if s.engine != nil {
		s.engine.CancelAccount(accountID)
	}
	for _, w := range ws {
		<-w.done
	}
}

// 暂停时立即移除旧任务，不让延迟执行的取消操作误停刚恢复的账户。
func (s *Scheduler) CancelAccount(accountID string) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cancelAccountLocked(accountID)
}

func (s *Scheduler) cancelAccountLocked(accountID string) <-chan struct{} {
	w, ok := s.workers[accountID]
	if ok {
		w.cancel()
		delete(s.workers, accountID)
	}
	s.engine.CancelAccount(accountID)
	if ok {
		return w.done
	}
	return nil
}

// FlushBeforeQuit 退出前限时提交已读更改，跳过暂停或正在移除的账户。
func (s *Scheduler) FlushBeforeQuit(timeout time.Duration) {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	recs, err := s.db.ListAccounts()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	var wg sync.WaitGroup
	for _, r := range recs {
		if !r.Enabled || s.engine.IsAccountBlocked(r.ID) {
			continue
		}
		wg.Add(1)
		go func(acc store.AccountRecord) {
			defer wg.Done()
			_, _ = s.engine.SyncPendingOps(ctx, acc)
		}(r)
	}
	wg.Wait()
}

// Stop shuts down all background workers and waits for them to exit cleanly.
func (s *Scheduler) Stop() {
	s.mu.Lock()
	s.stopped = true
	ws := make([]*accountWorker, 0, len(s.workers))
	clear(s.workers)
	for _, set := range s.live {
		for w := range set {
			ws = append(ws, w)
		}
	}
	s.mu.Unlock()

	for _, w := range ws {
		w.cancel()
	}
	s.engine.CancelAllAccounts()
	for _, w := range ws {
		<-w.done
	}
}

func (s *Scheduler) emit(ctx context.Context, ev SyncEvent) {
	if ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	fn := s.onEvent
	stopped := s.stopped
	s.mu.Unlock()
	if fn != nil && !stopped {
		fn(ev)
	}
}

// 只有仍在任务表中的这一代任务可以移除自己。
func (s *Scheduler) removeWorkerLocked(id string, w *accountWorker) {
	if s.workers[id] == w {
		delete(s.workers, id)
	}
}

func (s *Scheduler) runWorker(ctx context.Context, accountID string, w *accountWorker) {
	defer func() {
		w.cancel()
		s.mu.Lock()
		s.removeWorkerLocked(accountID, w)
		if set := s.live[accountID]; set != nil {
			delete(set, w)
			if len(set) == 0 {
				delete(s.live, accountID)
			}
		}
		s.mu.Unlock()
		close(w.done)
	}()

	backoff := s.BaseBackoff
	if backoff <= 0 {
		backoff = DefaultBaseBackoff
	}
	maxBackoff := s.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = DefaultMaxBackoff
	}
	pollInterval := s.PollInterval
	if pollInterval <= 0 {
		pollInterval = DefaultPollInterval
	}

	failures := 0
	for {
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		if s.stopped || s.engine.IsAccountBlocked(accountID) {
			s.removeWorkerLocked(accountID, w)
			s.mu.Unlock()
			return
		}
		current, err := s.db.GetAccount(accountID)
		if err == nil && (current == nil || !current.Enabled) {
			s.removeWorkerLocked(accountID, w)
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		if err != nil {
			s.emit(ctx, SyncEvent{AccountID: accountID, Offline: true, Err: err})
			if !waitOrRefresh(ctx, backoff, w.refreshCh) {
				return
			}
			continue
		}
		acc := *current

		// Sync folders + INBOX (including flushing pending ops).
		syncCtx, syncCancel := context.WithTimeout(ctx, 30*time.Second)
		syncedFolders, folderErr := s.engine.SyncFolders(syncCtx, acc)
		var res *FolderSyncResult
		var syncErr error
		inboxName := ""
		if folderErr == nil {
			for _, f := range syncedFolders {
				if !f.Missing && store.IsInboxFolder(f.Name, f.NoSelect) {
					inboxName = f.Name
					break
				}
			}
			if inboxName != "" {
				res, syncErr = s.engine.SyncFolder(syncCtx, acc, inboxName, DefaultPageSize)
			}
		} else {
			syncErr = folderErr
		}
		syncCancel()

		if ctx.Err() != nil {
			return
		}

		if syncErr != nil {
			failures++
			s.emit(ctx, SyncEvent{
				AccountID:     accountID,
				FolderName:    inboxName,
				Offline:       true,
				Err:           syncErr,
				FoldersSynced: folderErr == nil,
			})
			if errors.Is(syncErr, mail.ErrReauthRequired) {
				select {
				case <-ctx.Done():
					return
				case <-w.refreshCh:
					continue
				}
			}
			wait := backoff
			for i := 1; i < failures && wait < maxBackoff; i++ {
				wait *= 2
			}
			if wait > maxBackoff {
				wait = maxBackoff
			}
			if !waitOrRefresh(ctx, wait, w.refreshCh) {
				return
			}
			continue
		}

		failures = 0
		if inboxName == "" || res == nil {
			// 账户缺少可选 INBOX 时不强行 SELECT 导致反复离线退避，先刷新目录树再按轮询周期等待。
			s.emit(ctx, SyncEvent{
				AccountID:     accountID,
				FoldersSynced: true,
			})
			if !waitOrRefresh(ctx, pollInterval, w.refreshCh) {
				return
			}
			continue
		}
		s.emit(ctx, res.SyncEvent(accountID, inboxName))

		// Wait via IMAP IDLE when supported, else fall back cleanly to polling interval.
		if !s.waitWithIdleOrPoll(ctx, acc, res.NumMessages, res.UIDNext, w.refreshCh, pollInterval) {
			return
		}
	}
}

// waitWithIdleOrPoll prefers IMAP IDLE on INBOX; if the server lacks IDLE or drops,
// degrades to waiting up to pollInterval (waking early on coalesced refreshCh).
func (s *Scheduler) waitWithIdleOrPoll(ctx context.Context, acc store.AccountRecord, lastNumMessages uint32, lastUIDNext imap.UID, refreshCh <-chan struct{}, pollInterval time.Duration) bool {
	notifyCh := make(chan struct{}, 1)
	signalNotify := func() {
		select {
		case notifyCh <- struct{}{}:
		default:
		}
	}

	var baseOpts *mail.ConnectOptions
	if s.engine.ConnectOptionsFunc != nil {
		baseOpts = s.engine.ConnectOptionsFunc(acc)
	}
	idleOpts := &mail.ConnectOptions{
		ClientOpts: &imapclient.Options{
			UnilateralDataHandler: &imapclient.UnilateralDataHandler{
				Mailbox: func(*imapclient.UnilateralDataMailbox) { signalNotify() },
				Expunge: func(uint32) { signalNotify() },
			},
		},
	}
	if baseOpts != nil {
		idleOpts.HostOverride = baseOpts.HostOverride
		idleOpts.PortOverride = baseOpts.PortOverride
		idleOpts.TLSConfig = baseOpts.TLSConfig
	}

	accountID := acc.ID
	acc, err := s.engine.enabledAccount(ctx, accountID)
	if err != nil {
		if ctx.Err() != nil || s.engine.IsAccountBlocked(accountID) {
			return false
		}
		return waitOrRefresh(ctx, pollInterval, refreshCh)
	}
	spec, err := mail.ProviderByID(acc.Provider)
	if err != nil {
		return waitOrRefresh(ctx, pollInterval, refreshCh)
	}
	policy, err := s.db.EffectivePolicy(ctx, acc, s.engine.secrets)
	if err != nil {
		if ctx.Err() != nil || s.engine.IsAccountBlocked(acc.ID) {
			return false
		}
		return waitOrRefresh(ctx, pollInterval, refreshCh)
	}

	if ctx.Err() != nil || s.engine.IsAccountBlocked(acc.ID) {
		return false
	}
	// 仅限制建连时间，建立后由账户上下文控制会话生命周期。
	dialCtx, dialCancel := context.WithCancel(ctx)
	defer dialCancel()
	dialTimer := time.AfterFunc(15*time.Second, dialCancel)
	sess, err := mail.DialIMAP(dialCtx, s.engine.dialer, policy, spec, idleOpts)
	dialTimer.Stop()
	if err != nil {
		if ctx.Err() != nil || s.engine.IsAccountBlocked(acc.ID) {
			return false
		}
		return waitOrRefresh(ctx, pollInterval, refreshCh)
	}
	defer sess.Close()
	if !s.engine.registerSession(acc.ID, sess) {
		return false
	}
	if err := s.engine.authenticateSession(dialCtx, acc, sess); err != nil {
		_ = sess.Close()
		if ctx.Err() != nil || s.engine.IsAccountBlocked(acc.ID) {
			return false
		}
		return waitOrRefresh(ctx, pollInterval, refreshCh)
	}
	if spec.RequiresIMAPID || sess.Client.Caps().Has(imap.CapID) {
		_ = sess.SendIMAPID()
	}

	if !sess.Client.Caps().Has(imap.CapIdle) {
		// Server doesn't advertise IDLE: gracefully degrade to polling interval.
		return waitOrRefresh(ctx, pollInterval, refreshCh)
	}
	mbox, err := sess.Client.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return waitOrRefresh(ctx, pollInterval, refreshCh)
	}
	// If messages arrived or were expunged in the window between SyncFolder and IDLE SELECT,
	// sync immediately instead of sleeping in IDLE!
	if mbox.NumMessages != lastNumMessages || (lastUIDNext > 0 && mbox.UIDNext > 0 && mbox.UIDNext != lastUIDNext) {
		return true
	}

	idleCmd, err := sess.Client.Idle()
	if err != nil {
		return waitOrRefresh(ctx, pollInterval, refreshCh)
	}

	renew := s.IdleRenew
	if renew <= 0 {
		renew = DefaultIdleRenew
	}
	timer := time.NewTimer(renew)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		_ = idleCmd.Close()
		return false
	case <-notifyCh:
		_ = idleCmd.Close()
		return true
	case <-refreshCh:
		_ = idleCmd.Close()
		return true
	case <-timer.C:
		_ = idleCmd.Close()
		return true
	case <-sess.Client.Closed():
		// Long connection dropped: fall back briefly to poll interval (or immediate refresh).
		return waitOrRefresh(ctx, pollInterval, refreshCh)
	}
}

func waitOrRefresh(ctx context.Context, d time.Duration, refreshCh <-chan struct{}) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-refreshCh:
		return true
	case <-timer.C:
		return true
	}
}
