package sync

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"mailo/internal/mail"
	"mailo/internal/netx"
	"mailo/internal/store"
)

const (
	DefaultPollInterval     = 3 * time.Minute
	DefaultIdleRenew        = 14 * time.Minute
	DefaultBaseBackoff      = 15 * time.Second
	DefaultMaxBackoff       = 3 * time.Minute
	maxConsecutiveAuthFails = 3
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

	reconcileMu sync.Mutex
	mu          sync.Mutex
	stateEpoch  uint64 // CancelAccount / StopAccount 递增，防止 Reconcile 持旧 DB 快照复活刚暂停的账户
	workers     map[string]*accountWorker
	live        map[string]map[*accountWorker]struct{} // 所有未退出的任务，包括已取消的旧任务
	onEvent     func(SyncEvent)
	stopped     bool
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
	// 使用 reconcileMu 串行化快照读取与变更，并配合 stateEpoch CAS 消除与并发 CancelAccount/StopAccount 的 TOCTOU。
	s.reconcileMu.Lock()
	defer s.reconcileMu.Unlock()

	for {
		s.mu.Lock()
		if s.stopped {
			s.mu.Unlock()
			return nil
		}
		snapEpoch := s.stateEpoch
		s.mu.Unlock()

		recs, err := s.db.ListAccounts()
		if err != nil {
			return err
		}

		enabled := make(map[string]store.AccountRecord, len(recs))
		for _, r := range recs {
			if r.Enabled && !s.engine.IsAccountBlocked(r.ID) {
				enabled[r.ID] = r
			}
		}

		var stopCancels []context.CancelFunc
		var detachedSessions []*mail.Session
		var stopping []<-chan struct{}

		s.mu.Lock()
		if s.stopped {
			s.mu.Unlock()
			return nil
		}
		// 读 DB 期间发生过 CancelAccount/StopAccount，重新读取最新状态避免复活刚暂停的账户。
		if s.stateEpoch != snapEpoch {
			s.mu.Unlock()
			continue
		}
		for id, w := range s.workers {
			if _, ok := enabled[id]; !ok {
				delete(s.workers, id)
				stopCancels = append(stopCancels, w.cancel)
				stopping = append(stopping, w.done)
				if c, sess := s.engine.detachAccountSessions(id); c != nil || len(sess) > 0 {
					if c != nil {
						stopCancels = append(stopCancels, c)
					}
					detachedSessions = append(detachedSessions, sess...)
				}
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

		for _, cancel := range stopCancels {
			cancel()
		}
		for _, sess := range detachedSessions {
			_ = sess.Close()
		}
		for _, done := range stopping {
			<-done
		}
		return nil
	}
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
	s.stateEpoch++
	delete(s.workers, accountID)
	ws := make([]*accountWorker, 0, len(s.live[accountID]))
	for w := range s.live[accountID] {
		ws = append(ws, w)
	}
	var engCancel context.CancelFunc
	var activeSess []*mail.Session
	if s.engine != nil {
		engCancel, activeSess = s.engine.detachAccountSessions(accountID)
	}
	s.mu.Unlock()

	for _, w := range ws {
		w.cancel()
	}
	if engCancel != nil {
		engCancel()
	}
	for _, sess := range activeSess {
		_ = sess.Close()
	}
	for _, w := range ws {
		<-w.done
	}
}

// 暂停时在锁内同步摘除旧任务与会话引用，再于锁外关闭网络连接，避免阻塞全局锁或迟到误杀刚恢复的新会话。
func (s *Scheduler) CancelAccount(accountID string) <-chan struct{} {
	s.mu.Lock()
	s.stateEpoch++
	w, ok := s.workers[accountID]
	if ok {
		delete(s.workers, accountID)
	}
	var engCancel context.CancelFunc
	var activeSess []*mail.Session
	if s.engine != nil {
		engCancel, activeSess = s.engine.detachAccountSessions(accountID)
	}
	s.mu.Unlock()

	if ok {
		w.cancel()
	}
	if engCancel != nil {
		engCancel()
	}
	for _, sess := range activeSess {
		_ = sess.Close()
	}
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
	// 等待所有在途 Reconcile 退出（此时 s.stopped=true 且无 worker，不会死锁），避免退出后仍触碰 DB 或引擎。
	s.reconcileMu.Lock()
	s.reconcileMu.Unlock()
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
	authFailures := 0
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
		s.mu.Unlock()

		// 避免在持 s.mu 期间访问 SQLite，防止主线程 CancelAccount 等轻量操作受磁盘锁牵连。
		current, err := s.db.GetAccount(accountID)
		if err == nil && (current == nil || !current.Enabled) {
			s.mu.Lock()
			s.removeWorkerLocked(accountID, w)
			s.mu.Unlock()
			return
		}
		if err != nil {
			s.emit(ctx, SyncEvent{AccountID: accountID, Offline: true, Err: err})
			if !waitOrRefresh(ctx, backoff, w.refreshCh) {
				return
			}
			continue
		}
		acc := *current

		// 分别给予 SyncFolders 和 SyncFolder 独立超时，避免慢代理下前者挤占后者。
		folderCtx, folderCancel := context.WithTimeout(ctx, 30*time.Second)
		syncedFolders, folderErr := s.engine.SyncFolders(folderCtx, acc)
		folderCancel()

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
				syncCtx, syncCancel := context.WithTimeout(ctx, 30*time.Second)
				res, syncErr = s.engine.SyncFolder(syncCtx, acc, inboxName, DefaultPageSize)
				syncCancel()
			}
		} else {
			syncErr = folderErr
		}

		if ctx.Err() != nil {
			return
		}

		if syncErr != nil {
			failures++
			var stage *netx.StageError
			if errors.As(syncErr, &stage) && stage.Stage == netx.StageAuth {
				authFailures++
			} else {
				authFailures = 0
			}
			s.emit(ctx, SyncEvent{
				AccountID:     accountID,
				FolderName:    inboxName,
				Offline:       true,
				Err:           syncErr,
				FoldersSynced: folderErr == nil,
			})
			// 授权永久失效时停止自动重试，等待用户重新授权；连续密码认证失败则拉长至 15 分钟低频退避（可手动立即重试）。
			if errors.Is(syncErr, mail.ErrReauthRequired) {
				select {
				case <-ctx.Done():
					return
				case <-w.refreshCh:
					authFailures = 0
					continue
				}
			}
			var wait time.Duration
			if authFailures >= maxConsecutiveAuthFails {
				wait = 15 * time.Minute
			} else {
				wait = backoff
				for i := 1; i < failures && wait < maxBackoff; i++ {
					wait *= 2
				}
				if wait > maxBackoff {
					wait = maxBackoff
				}
			}
			if !waitOrRefresh(ctx, wait, w.refreshCh) {
				return
			}
			continue
		}

		failures = 0
		authFailures = 0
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
		if !s.waitWithIdleOrPoll(ctx, acc, inboxName, res.NumMessages, res.UIDNext, w.refreshCh, pollInterval) {
			return
		}
	}
}

// waitWithIdleOrPoll prefers IMAP IDLE on inboxName; if the server lacks IDLE or drops,
// closes the session immediately and degrades to waiting up to pollInterval (waking early on refreshCh).
func (s *Scheduler) waitWithIdleOrPoll(ctx context.Context, acc store.AccountRecord, inboxName string, lastNumMessages uint32, lastUIDNext imap.UID, refreshCh <-chan struct{}, pollInterval time.Duration) bool {
	if inboxName == "" {
		inboxName = "INBOX"
	}
	notifyCh := make(chan struct{}, 1)
	signalNotify := func() {
		select {
		case notifyCh <- struct{}{}:
		default:
		}
	}
	var fetchDebounceMu sync.Mutex
	var fetchDebounceTimer *time.Timer
	stopFetchDebounce := func() {
		fetchDebounceMu.Lock()
		if fetchDebounceTimer != nil {
			fetchDebounceTimer.Stop()
			fetchDebounceTimer = nil
		}
		fetchDebounceMu.Unlock()
	}
	defer stopFetchDebounce()

	var baseOpts *mail.ConnectOptions
	if s.engine.ConnectOptionsFunc != nil {
		baseOpts = s.engine.ConnectOptionsFunc(acc)
	}
	idleOpts := &mail.ConnectOptions{
		ClientOpts: &imapclient.Options{
			UnilateralDataHandler: &imapclient.UnilateralDataHandler{
				Mailbox: func(*imapclient.UnilateralDataMailbox) { signalNotify() },
				Expunge: func(uint32) { signalNotify() },
				Fetch: func(msg *imapclient.FetchMessageData) {
					// 必须排空单边 FETCH 流避免阻塞 imapclient 读循环；
					// 若距离本机最近 STORE 不足 2s，合并为 2.5s 后的防抖对账（既防连续阅读建连风暴，又不误吞他端并发变更）。
					_, _ = msg.Collect()
					if !s.engine.recentLocalStore(acc.ID, 2*time.Second) {
						signalNotify()
						return
					}
					fetchDebounceMu.Lock()
					if fetchDebounceTimer == nil {
						fetchDebounceTimer = time.AfterFunc(2500*time.Millisecond, func() {
							fetchDebounceMu.Lock()
							fetchDebounceTimer = nil
							fetchDebounceMu.Unlock()
							signalNotify()
						})
					}
					fetchDebounceMu.Unlock()
				},
			},
		},
	}
	if baseOpts != nil {
		idleOpts.HostOverride = baseOpts.HostOverride
		idleOpts.PortOverride = baseOpts.PortOverride
		idleOpts.TLSConfig = baseOpts.TLSConfig
	}

	accountID := acc.ID
	gen := s.engine.accountCancelGen(accountID)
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
	// 用统一准备期超时覆盖建连、认证、IMAP ID、SELECT 与进入 IDLE，进入 IDLE 后才停止计时器。
	prepCtx, prepCancel := context.WithCancel(ctx)
	defer prepCancel()
	prepTimer := time.AfterFunc(25*time.Second, prepCancel)

	sess, err := mail.DialIMAP(prepCtx, s.engine.dialer, policy, spec, idleOpts)
	if err != nil {
		prepTimer.Stop()
		if ctx.Err() != nil || s.engine.IsAccountBlocked(acc.ID) {
			return false
		}
		return waitOrRefresh(ctx, pollInterval, refreshCh)
	}
	if !s.engine.registerSession(acc.ID, gen, sess) {
		prepTimer.Stop()
		_ = sess.Close()
		return false
	}
	if _, err := s.engine.authenticateSession(prepCtx, acc, sess); err != nil {
		prepTimer.Stop()
		_ = sess.Close()
		if ctx.Err() != nil || s.engine.IsAccountBlocked(acc.ID) {
			return false
		}
		if errors.Is(err, mail.ErrReauthRequired) {
			// 立刻返回让主循环上报重新授权，避免静默等待 3 分钟。
			return true
		}
		return waitOrRefresh(ctx, pollInterval, refreshCh)
	}
	if spec.RequiresIMAPID || sess.Client.Caps().Has(imap.CapID) {
		_ = sess.SendIMAPID()
	}

	if !sess.Client.Caps().Has(imap.CapIdle) {
		prepTimer.Stop()
		_ = sess.Close()
		// Server doesn't advertise IDLE: release connection immediately before polling sleep.
		return waitOrRefresh(ctx, pollInterval, refreshCh)
	}
	mbox, err := sess.Client.Select(inboxName, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		prepTimer.Stop()
		_ = sess.Close()
		if ctx.Err() != nil || s.engine.IsAccountBlocked(acc.ID) {
			return false
		}
		return waitOrRefresh(ctx, pollInterval, refreshCh)
	}
	// If messages arrived or were expunged in the window between SyncFolder and IDLE SELECT,
	// sync immediately instead of sleeping in IDLE!
	if mbox.NumMessages != lastNumMessages || (lastUIDNext > 0 && mbox.UIDNext > 0 && mbox.UIDNext != lastUIDNext) {
		prepTimer.Stop()
		_ = sess.Close()
		return true
	}

	idleCmd, err := sess.Client.Idle()
	if err != nil || !prepTimer.Stop() || prepCtx.Err() != nil {
		prepTimer.Stop()
		if idleCmd != nil {
			_ = idleCmd.Close()
		}
		_ = sess.Close()
		if ctx.Err() != nil || s.engine.IsAccountBlocked(acc.ID) {
			return false
		}
		return waitOrRefresh(ctx, pollInterval, refreshCh)
	}
	defer sess.Close()

	renew := s.IdleRenew
	if renew <= 0 {
		renew = DefaultIdleRenew
	}
	timer := time.NewTimer(renew)
	defer timer.Stop()

	closeIdleSafely := func() {
		// 退出 IDLE 前设置短超时，防止休眠唤醒后的半开 TCP 连接永久阻塞在等待服务端 DONE OK。
		_ = sess.SetDeadline(time.Now().Add(2 * time.Second))
		_ = idleCmd.Close()
	}

	select {
	case <-ctx.Done():
		closeIdleSafely()
		return false
	case <-notifyCh:
		closeIdleSafely()
		return true
	case <-refreshCh:
		closeIdleSafely()
		return true
	case <-timer.C:
		closeIdleSafely()
		return true
	case <-sess.Client.Closed():
		// 长连接意外断开后立即释放会话，短退避重连对账而不盲睡整个 pollInterval。
		_ = sess.Close()
		reconnectWait := min(10*time.Second, pollInterval)
		return waitOrRefresh(ctx, reconnectWait, refreshCh)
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
