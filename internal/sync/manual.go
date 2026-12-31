package sync

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	"mailo/internal/mail"
	"mailo/internal/netx"
	"mailo/internal/platform/macos"
	"mailo/internal/render"
	"mailo/internal/store"
)

const DefaultPageSize = 20

// FolderSyncResult summarizes what changed during a folder sync or refresh.
type FolderSyncResult struct {
	UIDValidity        uint32
	NumMessages        uint32
	UIDNext            imap.UID
	UIDValidityRebuilt bool
	DroppedPendingOps  []store.PendingFlagOp
	NewUIDs            []uint32
	RemovedUIDs        []uint32
	UnreadCount        int
	UnreadKnown        bool
	HasMore            bool
	FlagsChanged       bool
}

type accountCancelEntry struct {
	ctx    context.Context
	cancel context.CancelFunc
}

var canceledAccountCtx = func() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}()

// ErrAccountUnavailable 表示账户当前已暂停、正在移除或已删除，禁止新操作或联网。
var ErrAccountUnavailable = errors.New("账户已暂停或移除")

// ErrAccountRemoved 表示账户已从本地数据库移除，不再写入或重建记录。
var ErrAccountRemoved = errors.New("账户已移除")

// ErrFolderInvalid 表示本地记录的目标目录已失效或不可打开，需重新核对目录树。
var ErrFolderInvalid = errors.New("文件夹状态异常")

type folderSelectError struct {
	folder string
	err    error
}

func (e *folderSelectError) Error() string {
	return fmt.Sprintf("SELECT %s: %v", e.folder, e.err)
}

func (e *folderSelectError) Unwrap() error {
	return e.err
}

// ctxLock 是可响应上下文取消的互斥信号量，避免退出或超时仍卡在阻塞锁上。
type ctxLock chan struct{}

func newCtxLock() ctxLock {
	ch := make(chan struct{}, 1)
	ch <- struct{}{}
	return ch
}

func (l ctxLock) acquire(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-l:
		if err := ctx.Err(); err != nil {
			l <- struct{}{}
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l ctxLock) release() {
	l <- struct{}{}
}

// Engine executes IMAP folder listing, pagination, body/attachment loading, and
// bidirectional \Seen flag synchronization for real accounts.
type Engine struct {
	db      *store.DB
	secrets macos.SecretStore
	dialer  *netx.Dialer

	// Optional hook for tests to override IMAP host/port/TLS config per account.
	ConnectOptionsFunc func(acc store.AccountRecord) *mail.ConnectOptions
	// 浏览器授权账户只用访问令牌登录。
	OAuthTokenFunc   func(ctx context.Context, acc store.AccountRecord) (string, error)
	RejectOAuthToken func(accountID, token string)

	accMu           sync.Mutex
	locks           map[string]ctxLock                    // per-account serialization for flag ops
	folderLocks     map[string]ctxLock                    // per-account serialization for LIST / folder reconcile
	syncLocks       map[string]ctxLock                    // per-(account,folder) serialization for SyncFolder / LoadOlderPage
	accCtxs         map[string]accountCancelEntry         // per-account cancellable root contexts
	sessions        map[string]map[*mail.Session]struct{} // active IMAP sessions per account
	blocked         map[string]bool                       // 正在移除中的账户屏蔽表，禁止新建上下文、会话与联网任务
	cancelGen       map[string]uint64                     // 每次取消/重置会话递增，防止建连中的旧代理会话漏关
	globalCancelGen uint64                                // CancelAllAccounts 递增，拦住无 accCtxs/sessions 的建连中会话
	inFlight        map[string]int                        // 按账户统计所有在途任务数（含手动任务）
	inFlightDone    map[string]chan struct{}              // 账户在途任务归零通知通道
	lastStoreAt     map[string]time.Time                  // 记录本机最近一次 STORE 时间，抑制 IDLE 单边 FETCH 回声风暴
}

type cancelToken struct {
	acc    uint64
	global uint64
}

// NewEngine creates a sync Engine backed by db, secrets, and dialer.
func NewEngine(db *store.DB, secrets macos.SecretStore, dialer *netx.Dialer) *Engine {
	return &Engine{
		db:           db,
		secrets:      secrets,
		dialer:       dialer,
		locks:        make(map[string]ctxLock),
		folderLocks:  make(map[string]ctxLock),
		syncLocks:    make(map[string]ctxLock),
		accCtxs:      make(map[string]accountCancelEntry),
		sessions:     make(map[string]map[*mail.Session]struct{}),
		blocked:      make(map[string]bool),
		cancelGen:    make(map[string]uint64),
		inFlight:     make(map[string]int),
		inFlightDone: make(map[string]chan struct{}),
	}
}

func (e *Engine) accountLock(accountID string) ctxLock {
	e.accMu.Lock()
	defer e.accMu.Unlock()
	if e.locks == nil {
		e.locks = make(map[string]ctxLock)
	}
	l, ok := e.locks[accountID]
	if !ok {
		l = newCtxLock()
		e.locks[accountID] = l
	}
	return l
}

func (e *Engine) folderLock(accountID string) ctxLock {
	e.accMu.Lock()
	defer e.accMu.Unlock()
	if e.folderLocks == nil {
		e.folderLocks = make(map[string]ctxLock)
	}
	l, ok := e.folderLocks[accountID]
	if !ok {
		l = newCtxLock()
		e.folderLocks[accountID] = l
	}
	return l
}

func (e *Engine) syncFolderLock(accountID, folderName string) ctxLock {
	key := accountID + "\x00" + folderName
	e.accMu.Lock()
	defer e.accMu.Unlock()
	if e.syncLocks == nil {
		e.syncLocks = make(map[string]ctxLock)
	}
	l, ok := e.syncLocks[key]
	if !ok {
		l = newCtxLock()
		e.syncLocks[key] = l
	}
	return l
}

func (e *Engine) beginAccountOp(accountID string) (func(), error) {
	if accountID == "" {
		return func() {}, nil
	}
	e.accMu.Lock()
	if e.blocked[accountID] {
		e.accMu.Unlock()
		return nil, ErrAccountUnavailable
	}
	if e.inFlight == nil {
		e.inFlight = make(map[string]int)
	}
	if e.inFlightDone == nil {
		e.inFlightDone = make(map[string]chan struct{})
	}
	if e.inFlight[accountID] == 0 {
		e.inFlightDone[accountID] = make(chan struct{})
	}
	e.inFlight[accountID]++
	e.accMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			e.accMu.Lock()
			e.inFlight[accountID]--
			if e.inFlight[accountID] <= 0 {
				delete(e.inFlight, accountID)
				if ch, ok := e.inFlightDone[accountID]; ok {
					close(ch)
					delete(e.inFlightDone, accountID)
				}
			}
			e.accMu.Unlock()
		})
	}, nil
}

// WaitAccount 等待指定账户的全部在途同步、分页与正文/附件下载任务退出，供移除账户删库前调用。
func (e *Engine) WaitAccount(accountID string) {
	if accountID == "" {
		return
	}
	for {
		e.accMu.Lock()
		ch := e.inFlightDone[accountID]
		e.accMu.Unlock()
		if ch == nil {
			return
		}
		<-ch
	}
}

// CleanupAccount 在账户确认移除后清理内存中的锁和计数表项。
func (e *Engine) CleanupAccount(accountID string) {
	if accountID == "" {
		return
	}
	e.accMu.Lock()
	delete(e.locks, accountID)
	delete(e.folderLocks, accountID)
	prefix := accountID + "\x00"
	for k := range e.syncLocks {
		if strings.HasPrefix(k, prefix) {
			delete(e.syncLocks, k)
		}
	}
	delete(e.cancelGen, accountID)
	delete(e.lastStoreAt, accountID)
	e.accMu.Unlock()
}

func (e *Engine) accountCancelGen(accountID string) cancelToken {
	e.accMu.Lock()
	tok := cancelToken{acc: e.cancelGen[accountID], global: e.globalCancelGen}
	e.accMu.Unlock()
	return tok
}

func (e *Engine) recordLocalStore(accountID string) {
	e.accMu.Lock()
	if e.lastStoreAt == nil {
		e.lastStoreAt = make(map[string]time.Time)
	}
	e.lastStoreAt[accountID] = time.Now()
	e.accMu.Unlock()
}

func (e *Engine) recentLocalStore(accountID string, within time.Duration) bool {
	e.accMu.Lock()
	ts := e.lastStoreAt[accountID]
	e.accMu.Unlock()
	return !ts.IsZero() && time.Since(ts) < within
}

func (e *Engine) guardSelectableFolder(accountID, folderName string) error {
	rec, err := e.db.GetFolder(accountID, folderName)
	if err != nil {
		return fmt.Errorf("查询文件夹状态失败: %w", err)
	}
	if rec == nil {
		return nil
	}
	if rec.Missing {
		return fmt.Errorf("%w: 文件夹「%s」已在服务器移除", ErrFolderInvalid, rec.DisplayName)
	}
	if rec.NoSelect {
		return fmt.Errorf("%w: 文件夹「%s」不可打开", ErrFolderInvalid, rec.DisplayName)
	}
	return nil
}

// guardFolderVerified rejects missing, non-selectable, AND NeedsRecheck folders so stale
// cached bodies, attachments, or pagination cannot bypass UIDVALIDITY re-verification.
func (e *Engine) guardFolderVerified(accountID, folderName string) error {
	rec, err := e.db.GetFolder(accountID, folderName)
	if err != nil {
		return fmt.Errorf("查询文件夹状态失败: %w", err)
	}
	if rec == nil {
		return nil
	}
	if rec.Missing {
		return fmt.Errorf("%w: 文件夹「%s」已在服务器移除", ErrFolderInvalid, rec.DisplayName)
	}
	if rec.NoSelect {
		return fmt.Errorf("%w: 文件夹「%s」不可打开", ErrFolderInvalid, rec.DisplayName)
	}
	if rec.NeedsRecheck {
		return fmt.Errorf("文件夹「%s」正在等待重新核对，请先刷新", rec.DisplayName)
	}
	return nil
}

// MarkAccountBlocked 仅在内存中标记账户进入移除屏蔽态并取消现有根上下文，不执行网络关闭，避免阻塞调用方主线程。
func (e *Engine) MarkAccountBlocked(accountID string) {
	if accountID == "" {
		return
	}
	e.accMu.Lock()
	if e.blocked == nil {
		e.blocked = make(map[string]bool)
	}
	if e.cancelGen == nil {
		e.cancelGen = make(map[string]uint64)
	}
	e.blocked[accountID] = true
	e.cancelGen[accountID]++
	var cancel context.CancelFunc
	if entry, ok := e.accCtxs[accountID]; ok {
		cancel = entry.cancel
		delete(e.accCtxs, accountID)
	}
	e.accMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// UnblockAccount 解除指定账户的移除屏蔽态（删库失败恢复同步或删库完成清理表项时调用）。
func (e *Engine) UnblockAccount(accountID string) {
	if accountID == "" {
		return
	}
	e.accMu.Lock()
	delete(e.blocked, accountID)
	e.accMu.Unlock()
}

// IsAccountBlocked 判断账户当前是否处于移除屏蔽态。
func (e *Engine) IsAccountBlocked(accountID string) bool {
	if accountID == "" {
		return false
	}
	e.accMu.Lock()
	blocked := e.blocked[accountID]
	e.accMu.Unlock()
	return blocked
}

// AccountContext returns the current cancellable root context for accountID.
// Calling CancelAccount(accountID) cancels this context and closes all active sessions for the account.
func (e *Engine) AccountContext(accountID string) context.Context {
	e.accMu.Lock()
	defer e.accMu.Unlock()
	if e.blocked[accountID] {
		return canceledAccountCtx
	}
	if entry, ok := e.accCtxs[accountID]; ok {
		return entry.ctx
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.accCtxs[accountID] = accountCancelEntry{ctx: ctx, cancel: cancel}
	return ctx
}

// detachAccountSessions 仅在内存中递增代次并摘除该账户现有上下文与会话，不执行阻塞关闭，
// 供 Scheduler 在持有 s.mu 期间原子摘除后于锁外关闭连接，防止迟到误杀刚恢复的新会话。
func (e *Engine) detachAccountSessions(accountID string) (context.CancelFunc, []*mail.Session) {
	e.accMu.Lock()
	if e.cancelGen == nil {
		e.cancelGen = make(map[string]uint64)
	}
	e.cancelGen[accountID]++
	var cancel context.CancelFunc
	if entry, ok := e.accCtxs[accountID]; ok {
		cancel = entry.cancel
		delete(e.accCtxs, accountID)
	}
	var active []*mail.Session
	if set, ok := e.sessions[accountID]; ok {
		active = make([]*mail.Session, 0, len(set))
		for s := range set {
			active = append(active, s)
		}
		delete(e.sessions, accountID)
	}
	e.accMu.Unlock()
	return cancel, active
}

// CancelAccount immediately cancels all in-flight tasks derived from AccountContext(accountID)
// and force-closes every active IMAP session belonging to accountID.
func (e *Engine) CancelAccount(accountID string) {
	cancel, active := e.detachAccountSessions(accountID)
	if cancel != nil {
		cancel()
	}
	for _, s := range active {
		_ = s.Close()
	}
}

// CancelAllAccounts cancels all per-account contexts and closes all active sessions.
func (e *Engine) CancelAllAccounts() {
	e.accMu.Lock()
	if e.cancelGen == nil {
		e.cancelGen = make(map[string]uint64)
	}
	e.globalCancelGen++
	cancels := make([]context.CancelFunc, 0, len(e.accCtxs))
	for id, entry := range e.accCtxs {
		e.cancelGen[id]++
		cancels = append(cancels, entry.cancel)
		delete(e.accCtxs, id)
	}
	var active []*mail.Session
	for id, set := range e.sessions {
		e.cancelGen[id]++
		for s := range set {
			active = append(active, s)
		}
		delete(e.sessions, id)
	}
	e.accMu.Unlock()

	for _, c := range cancels {
		c()
	}
	for _, s := range active {
		_ = s.Close()
	}
}

func (e *Engine) registerSession(accountID string, gen cancelToken, sess *mail.Session) bool {
	e.accMu.Lock()
	if e.blocked[accountID] || e.cancelGen[accountID] != gen.acc || e.globalCancelGen != gen.global {
		e.accMu.Unlock()
		return false
	}
	set := e.sessions[accountID]
	if set == nil {
		set = make(map[*mail.Session]struct{})
		e.sessions[accountID] = set
	}
	set[sess] = struct{}{}
	e.accMu.Unlock()

	sess.AddCleanup(func() {
		e.accMu.Lock()
		if cur, ok := e.sessions[accountID]; ok {
			delete(cur, sess)
			if len(cur) == 0 {
				delete(e.sessions, accountID)
			}
		}
		e.accMu.Unlock()
	})
	return true
}

// 排队的任务可能持有暂停或移除前的快照，联网前以当前屏蔽状态、账户状态和网络设置为准。
func (e *Engine) enabledAccount(ctx context.Context, id string) (store.AccountRecord, error) {
	if err := ctx.Err(); err != nil {
		return store.AccountRecord{}, err
	}
	if e.IsAccountBlocked(id) {
		return store.AccountRecord{}, ErrAccountUnavailable
	}
	acc, err := e.db.GetAccount(id)
	if err != nil {
		return store.AccountRecord{}, err
	}
	if acc == nil || !acc.Enabled || e.IsAccountBlocked(id) {
		return store.AccountRecord{}, ErrAccountUnavailable
	}
	return *acc, ctx.Err()
}

func (e *Engine) OpenSession(ctx context.Context, acc store.AccountRecord) (*mail.Session, error) {
	if !acc.Enabled {
		return nil, errors.New("账户已暂停")
	}
	for attempt := 0; attempt < 2; attempt++ {
		gen := e.accountCancelGen(acc.ID)
		curAcc, err := e.enabledAccount(ctx, acc.ID)
		if err != nil {
			return nil, err
		}
		spec, err := mail.ProviderByID(curAcc.Provider)
		if err != nil {
			return nil, err
		}
		policy, err := e.db.EffectivePolicy(ctx, curAcc, e.secrets)
		if err != nil {
			return nil, err
		}
		var opts *mail.ConnectOptions
		if e.ConnectOptionsFunc != nil {
			opts = e.ConnectOptionsFunc(curAcc)
		}

		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if e.IsAccountBlocked(curAcc.ID) {
			return nil, ErrAccountUnavailable
		}
		sess, err := mail.DialIMAP(ctx, e.dialer, policy, spec, opts)
		if err != nil {
			return nil, err
		}
		if !e.registerSession(curAcc.ID, gen, sess) {
			_ = sess.Close()
			return nil, ErrAccountUnavailable
		}
		if err := ctx.Err(); err != nil {
			_ = sess.Close()
			return nil, err
		}

		rejectedToken, err := e.authenticateSession(ctx, curAcc, sess)
		if err != nil {
			_ = sess.Close()
			// 仅当本次确实淘汰了已缓存的 OAuth 令牌且非永久失权时，自动刷新重试 1 次。
			if attempt == 0 && rejectedToken && ctx.Err() == nil && !errors.Is(err, mail.ErrReauthRequired) {
				continue
			}
			return nil, err
		}

		if spec.RequiresIMAPID || sess.Client.Caps().Has(imap.CapID) {
			if err := sess.SendIMAPID(); err != nil && spec.RequiresIMAPID {
				_ = sess.Close()
				return nil, &netx.StageError{Stage: netx.StageMailbox, Message: "163 客户端身份声明失败", Err: err}
			}
		}
		return sess, nil
	}
	return nil, ErrAccountUnavailable
}

// 手动同步和后台常驻连接都要在等待凭据后重新检查取消状态。
// 返回 rejectedCachedToken 表示是否已调用 RejectOAuthToken 清除了被服务端拒收的缓存令牌。
func (e *Engine) authenticateSession(ctx context.Context, acc store.AccountRecord, sess *mail.Session) (bool, error) {
	if acc.UsesOAuth || acc.Provider == "outlook" {
		if e.OAuthTokenFunc == nil {
			return false, &netx.StageError{Stage: netx.StageConfig, Message: "未配置邮箱授权服务"}
		}
		token, err := e.OAuthTokenFunc(ctx, acc)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if err != nil {
			return false, err
		}
		err = mail.AuthenticateXOAUTH2(sess.Client, acc.Email, token)
		var stage *netx.StageError
		if errors.As(err, &stage) && stage.Stage == netx.StageAuth && e.RejectOAuthToken != nil {
			e.RejectOAuthToken(acc.ID, token)
			return true, err
		}
		return false, err
	}
	pw, err := e.secrets.GetContext(ctx, macos.AccountPasswordKey(acc.ID))
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil {
		return false, &netx.StageError{Stage: netx.StageAuth, Message: macos.CredentialErrorMessage(err), Err: err}
	}
	if err := sess.Client.Login(acc.Email, pw).Wait(); err != nil {
		return false, &netx.StageError{
			Stage:   netx.StageAuth,
			Message: netx.ScrubSecrets("邮箱登录失败: "+err.Error(), pw),
			Err:     err,
		}
	}
	return false, nil
}

// SyncFolders fetches the account's folder list (preserving hierarchy and delimiter state)
// and INBOX unread count, then reconciles visible folders without discarding custom sort order.
func (e *Engine) SyncFolders(ctx context.Context, acc store.AccountRecord) ([]store.FolderRecord, error) {
	doneOp, err := e.beginAccountOp(acc.ID)
	if err != nil {
		return nil, err
	}
	defer doneOp()

	// 按账户串行化 LIST 与落库，防止手动刷新与后台调度并发导致旧快照晚提交覆盖新目录。
	fl := e.folderLock(acc.ID)
	if err := fl.acquire(ctx); err != nil {
		return nil, err
	}
	defer fl.release()

	sess, err := e.OpenSession(ctx, acc)
	if err != nil {
		return nil, err
	}
	defer sess.Close()

	var listData []*imap.ListData
	if sess.Client.Caps().Has(imap.CapSpecialUse) {
		// 仅使用 ReturnSpecialUse，绝不使用会过滤普通文件夹的 SelectSpecialUse；仅在协议拒绝时回退普通 LIST。
		listData, err = sess.Client.List("", "*", &imap.ListOptions{ReturnSpecialUse: true}).Collect()
		if err != nil && ctx.Err() == nil {
			var imapErr *imap.Error
			if errors.As(err, &imapErr) {
				listData, err = sess.Client.List("", "*", nil).Collect()
			}
		}
	} else {
		listData, err = sess.Client.List("", "*", nil).Collect()
	}
	if err != nil {
		return nil, fmt.Errorf("LIST folders: %w", err)
	}

	folders := buildFolderRecords(acc.ID, acc.Provider, listData)

	// 仅在服务端存在可选 INBOX 时查询其权威未读总数。
	inboxIdx := -1
	for i := range folders {
		if store.IsInboxFolder(folders[i].Name, folders[i].NoSelect) {
			inboxIdx = i
			break
		}
	}
	if inboxIdx >= 0 {
		if st, err := sess.Client.Status(folders[inboxIdx].Name, &imap.StatusOptions{NumUnseen: true, UIDValidity: true}).Wait(); err == nil && st != nil {
			if st.NumUnseen != nil {
				folders[inboxIdx].UnreadCount = int(*st.NumUnseen)
				folders[inboxIdx].UnreadKnown = true
			}
			if st.UIDValidity > 0 {
				folders[inboxIdx].UIDValidity = st.UIDValidity
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e.IsAccountBlocked(acc.ID) {
		return nil, ErrAccountUnavailable
	}
	if err := e.db.ReconcileFolders(acc.ID, acc.Provider, folders, true); err != nil {
		return nil, err
	}
	return e.db.ListFolders(acc.ID)
}

// SyncFolder performs initial load (newest pageSize messages) or incremental refresh on folderName:
// checks UIDVALIDITY first, submits remaining pending ops, reconciles new/removed/flag changes, and updates unread count.
func (e *Engine) SyncFolder(ctx context.Context, acc store.AccountRecord, folderName string, pageSize int) (*FolderSyncResult, error) {
	doneOp, err := e.beginAccountOp(acc.ID)
	if err != nil {
		return nil, err
	}
	defer doneOp()

	// 同目录串行化 SyncFolder 与 LoadOlderPage，避免游标回退与 UIDVALIDITY 跨代污染。
	sl := e.syncFolderLock(acc.ID, folderName)
	if err := sl.acquire(ctx); err != nil {
		return nil, err
	}
	defer sl.release()

	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}
	if err := e.guardSelectableFolder(acc.ID, folderName); err != nil {
		return nil, err
	}

	sess, err := e.OpenSession(ctx, acc)
	if err != nil {
		return nil, err
	}
	defer sess.Close()

	hasCondStore := sess.Client.Caps().Has(imap.CapCondStore)
	mbox, err := sess.Client.Select(folderName, &imap.SelectOptions{
		ReadOnly:  true,
		CondStore: hasCondStore,
	}).Wait()
	if err != nil {
		return nil, &folderSelectError{folder: folderName, err: err}
	}

	res := &FolderSyncResult{
		UIDValidity: mbox.UIDValidity,
		NumMessages: mbox.NumMessages,
		UIDNext:     mbox.UIDNext,
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e.IsAccountBlocked(acc.ID) {
		return nil, ErrAccountUnavailable
	}

	// Handle UIDVALIDITY change BEFORE flushing pending ops so stale ops are atomically dropped and reported.
	dropped, rebuilt, err := e.db.HandleUIDValidityChange(acc.ID, folderName, mbox.UIDValidity)
	if err != nil {
		return nil, err
	}
	res.UIDValidityRebuilt = rebuilt
	res.DroppedPendingOps = dropped

	// Flush remaining pending local flag ops before reading server flags so we never overwrite local intent.
	flushedPending := false
	if pending, pErr := e.db.ListPendingFlagOps(acc.ID); pErr == nil && len(pending) > 0 {
		flushedPending = true
		if _, syncPendingErr := e.SyncPendingOps(ctx, acc); syncPendingErr != nil {
			if ctx.Err() != nil || errors.Is(syncPendingErr, ErrAccountUnavailable) {
				return nil, syncPendingErr
			}
		}
	}

	// Fetch authoritative unread count for the folder (especially INBOX).
	unreadCount := 0
	unreadKnown := false
	if st, err := sess.Client.Status(folderName, &imap.StatusOptions{NumUnseen: true}).Wait(); err == nil && st != nil && st.NumUnseen != nil {
		unreadCount = int(*st.NumUnseen)
		unreadKnown = true
	}
	res.UnreadCount = unreadCount
	res.UnreadKnown = unreadKnown

	folderRec, _ := e.db.GetFolder(acc.ID, folderName)
	var oldestLoaded uint32
	if folderRec != nil && !rebuilt {
		oldestLoaded = folderRec.OldestLoadedUID
	}

	// Incremental UID window search: when we already have a loaded window (oldestLoaded > 0),
	// query ONLY UIDs >= oldestLoaded instead of UID SEARCH ALL over the entire mailbox.
	var windowUIDs []imap.UID
	usedWindowSearch := false
	var minAllUID uint32

	if mbox.NumMessages == 0 {
		if folderRec != nil && folderRec.OldestLoadedUID > 0 {
			removed, _ := e.db.RemoveMissingUIDsInRange(acc.ID, folderName, mbox.UIDValidity, 1, ^uint32(0), map[uint32]bool{})
			res.RemovedUIDs = removed
		}
		_ = e.db.UpdateFolderSyncState(acc.ID, folderName, mbox.UIDValidity, unreadCount, unreadKnown, 0, false)
		_ = e.db.UpdateFolderIncrementalState(acc.ID, folderName, mbox.UIDValidity, mbox.HighestModSeq, uint32(mbox.UIDNext))
		return res, nil
	}

	if oldestLoaded > 0 {
		var winRange imap.UIDSet
		winRange.AddRange(imap.UID(oldestLoaded), 0) // <oldestLoaded>:*
		winSearch, err := sess.Client.UIDSearch(&imap.SearchCriteria{UID: []imap.UIDSet{winRange}}, nil).Wait()
		if err == nil {
			uids := winSearch.AllUIDs()
			sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })
			for _, u := range uids {
				if uint32(u) >= oldestLoaded {
					windowUIDs = append(windowUIDs, u)
				}
			}
			// If window still covers at least pageSize (or all messages in mailbox), avoid full UID SEARCH ALL.
			if len(windowUIDs) >= pageSize || uint32(len(windowUIDs)) >= mbox.NumMessages {
				usedWindowSearch = true
			}
		}
	}

	if !usedWindowSearch {
		searchData, err := sess.Client.UIDSearch(&imap.SearchCriteria{}, nil).Wait()
		if err != nil {
			return nil, fmt.Errorf("UID SEARCH ALL: %w", err)
		}
		allUIDs := searchData.AllUIDs()
		sort.Slice(allUIDs, func(i, j int) bool { return allUIDs[i] < allUIDs[j] })
		if len(allUIDs) == 0 {
			if folderRec != nil && folderRec.OldestLoadedUID > 0 {
				removed, _ := e.db.RemoveMissingUIDsInRange(acc.ID, folderName, mbox.UIDValidity, 1, ^uint32(0), map[uint32]bool{})
				res.RemovedUIDs = removed
			}
			_ = e.db.UpdateFolderSyncState(acc.ID, folderName, mbox.UIDValidity, unreadCount, unreadKnown, 0, false)
			_ = e.db.UpdateFolderIncrementalState(acc.ID, folderName, mbox.UIDValidity, mbox.HighestModSeq, uint32(mbox.UIDNext))
			return res, nil
		}
		minAllUID = uint32(allUIDs[0])
		windowUIDs = nil
		if oldestLoaded == 0 {
			start := max(0, len(allUIDs)-pageSize)
			windowUIDs = allUIDs[start:]
		} else {
			for _, u := range allUIDs {
				if uint32(u) >= oldestLoaded {
					windowUIDs = append(windowUIDs, u)
				}
			}
			if len(windowUIDs) < pageSize {
				start := max(0, len(allUIDs)-pageSize)
				windowUIDs = allUIDs[start:]
			}
		}
	}

	existingByUID, err := e.db.ListMessageUIDs(acc.ID, folderName, mbox.UIDValidity)
	if err != nil {
		return nil, err
	}

	if len(windowUIDs) == 0 {
		if oldestLoaded > 0 || len(existingByUID) > 0 {
			removed, _ := e.db.RemoveMissingUIDsInRange(acc.ID, folderName, mbox.UIDValidity, oldestLoaded, ^uint32(0), map[uint32]bool{})
			res.RemovedUIDs = removed
		}
		hasMore := mbox.NumMessages > 0
		_ = e.db.UpdateFolderSyncState(acc.ID, folderName, mbox.UIDValidity, unreadCount, unreadKnown, oldestLoaded, hasMore)
		_ = e.db.UpdateFolderIncrementalState(acc.ID, folderName, mbox.UIDValidity, mbox.HighestModSeq, uint32(mbox.UIDNext))
		return res, nil
	}

	presentMap := make(map[uint32]bool, len(windowUIDs))
	var newUIDs []imap.UID
	var existingWindowUIDs []imap.UID
	for _, u := range windowUIDs {
		uid := uint32(u)
		presentMap[uid] = true
		if _, ok := existingByUID[uid]; ok {
			existingWindowUIDs = append(existingWindowUIDs, u)
		} else {
			newUIDs = append(newUIDs, u)
			// 已有缓存窗口时，向下回补的更老邮件（uid < oldestLoaded）不计入 NewUIDs，避免误触发“有新邮件”提示。
			if oldestLoaded == 0 || uid >= oldestLoaded {
				res.NewUIDs = append(res.NewUIDs, uid)
			}
		}
	}

	minWindowUID := uint32(windowUIDs[0])

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e.IsAccountBlocked(acc.ID) {
		return nil, ErrAccountUnavailable
	}

	// Remove cached messages in the loaded window that were moved/deleted on server.
	if oldestLoaded > 0 || len(existingByUID) > 0 {
		minRange := minWindowUID
		if oldestLoaded > 0 && oldestLoaded < minRange {
			minRange = oldestLoaded
		}
		removed, err := e.db.RemoveMissingUIDsInRange(acc.ID, folderName, mbox.UIDValidity, minRange, ^uint32(0), presentMap)
		if err != nil {
			return nil, err
		}
		res.RemovedUIDs = removed
	}

	// Fetch full headers (Envelope + Flags + InternalDate + BodyStructure) in chunks to avoid IMAP command line limits.
	if len(newUIDs) > 0 {
		const headerChunkSize = 80
		for i := 0; i < len(newUIDs); i += headerChunkSize {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if e.IsAccountBlocked(acc.ID) {
				return nil, ErrAccountUnavailable
			}
			end := min(len(newUIDs), i+headerChunkSize)
			fetched, err := fetchHeaders(sess, acc.ID, folderName, mbox.UIDValidity, newUIDs[i:end])
			if err != nil {
				return nil, err
			}
			if err := e.db.UpsertMessageHeaders(fetched); err != nil {
				return nil, err
			}
		}
	}

	// Reconcile server \Seen flags across all existing cached messages in the loaded window.
	// Use CONDSTORE HIGHESTMODSEQ / CHANGEDSINCE when supported to skip unchanged flags.
	if len(existingWindowUIDs) > 0 {
		skipFlags := false
		var changedSince uint64
		if !flushedPending && hasCondStore && !rebuilt && folderRec != nil && folderRec.HighestModSeq > 0 && mbox.HighestModSeq > 0 {
			if mbox.HighestModSeq == folderRec.HighestModSeq {
				skipFlags = true
			} else if mbox.HighestModSeq > folderRec.HighestModSeq {
				changedSince = folderRec.HighestModSeq
			}
		}
		if !skipFlags {
			const chunkSize = 200
			for i := 0; i < len(existingWindowUIDs); i += chunkSize {
				end := min(len(existingWindowUIDs), i+chunkSize)
				nChanged, err := e.reconcileWindowFlags(sess, acc.ID, folderName, mbox.UIDValidity, existingWindowUIDs[i:end], changedSince)
				if err != nil {
					return nil, err
				}
				if nChanged > 0 {
					res.FlagsChanged = true
				}
			}
		}
	}

	newOldest := minWindowUID
	if oldestLoaded > 0 && oldestLoaded < newOldest {
		newOldest = oldestLoaded
	}
	var hasMore bool
	if usedWindowSearch {
		maxWindowUID := uint32(windowUIDs[len(windowUIDs)-1])
		// 当窗口条数 >= 过期 NumMessages 且仍有更小 UID 可能存在时，主动核查 1:<newOldest-1> 防误判 hasMore=false。
		arrivedDuringSync := mbox.UIDNext > 0 && maxWindowUID >= uint32(mbox.UIDNext)
		if uint32(len(windowUIDs)) >= mbox.NumMessages && newOldest > 1 && (mbox.UIDNext == 0 || arrivedDuringSync) {
			var olderRange imap.UIDSet
			olderRange.AddRange(1, imap.UID(newOldest-1))
			if olderSearch, sErr := sess.Client.UIDSearch(&imap.SearchCriteria{UID: []imap.UIDSet{olderRange}}, nil).Wait(); sErr == nil {
				for _, u := range olderSearch.AllUIDs() {
					if uint32(u) < newOldest {
						hasMore = true
						break
					}
				}
			} else if folderRec != nil {
				hasMore = folderRec.HasMore
			}
		} else {
			hasMore = uint32(len(windowUIDs)) < mbox.NumMessages
		}
	} else {
		hasMore = minAllUID < newOldest
	}
	res.HasMore = hasMore

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e.IsAccountBlocked(acc.ID) {
		return nil, ErrAccountUnavailable
	}
	if err := e.db.UpdateFolderSyncState(acc.ID, folderName, mbox.UIDValidity, unreadCount, unreadKnown, newOldest, hasMore); err != nil {
		return nil, err
	}
	_ = e.db.UpdateFolderIncrementalState(acc.ID, folderName, mbox.UIDValidity, mbox.HighestModSeq, uint32(mbox.UIDNext))
	return res, nil
}

// LoadOlderPage loads the next pageSize messages strictly older than the folder's oldest_loaded_uid.
func (e *Engine) LoadOlderPage(ctx context.Context, acc store.AccountRecord, folderName string, pageSize int) (int, bool, error) {
	doneOp, err := e.beginAccountOp(acc.ID)
	if err != nil {
		return 0, false, err
	}
	defer doneOp()

	sl := e.syncFolderLock(acc.ID, folderName)
	if err := sl.acquire(ctx); err != nil {
		return 0, false, err
	}
	defer sl.release()

	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}
	f, err := e.db.GetFolder(acc.ID, folderName)
	if err != nil {
		return 0, false, err
	}
	if f != nil && (f.Missing || f.NoSelect || f.NeedsRecheck) {
		return 0, false, e.guardFolderVerified(acc.ID, folderName)
	}
	if f == nil || f.OldestLoadedUID <= 1 {
		return 0, false, nil
	}

	sess, err := e.OpenSession(ctx, acc)
	if err != nil {
		return 0, false, err
	}
	defer sess.Close()

	mbox, err := sess.Client.Select(folderName, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return 0, false, fmt.Errorf("SELECT %s: %w", folderName, err)
	}
	if _, rebuilt, err := e.db.HandleUIDValidityChange(acc.ID, folderName, mbox.UIDValidity); err != nil {
		return 0, false, err
	} else if rebuilt {
		return 0, false, errors.New("文件夹标识已变化，请刷新当前文件夹")
	}

	var uidRange imap.UIDSet
	uidRange.AddRange(1, imap.UID(f.OldestLoadedUID-1))
	searchData, err := sess.Client.UIDSearch(&imap.SearchCriteria{UID: []imap.UIDSet{uidRange}}, nil).Wait()
	if err != nil {
		return 0, false, fmt.Errorf("UID SEARCH older: %w", err)
	}
	olderUIDs := searchData.AllUIDs()
	sort.Slice(olderUIDs, func(i, j int) bool { return olderUIDs[i] < olderUIDs[j] })
	// Filter strictly < OldestLoadedUID (some IMAP servers treat range end inclusively or return max UID).
	filtered := olderUIDs[:0]
	for _, u := range olderUIDs {
		if uint32(u) < f.OldestLoadedUID {
			filtered = append(filtered, u)
		}
	}
	olderUIDs = filtered

	if len(olderUIDs) == 0 {
		_ = e.db.UpdateFolderSyncState(acc.ID, folderName, mbox.UIDValidity, f.UnreadCount, f.UnreadKnown, f.OldestLoadedUID, false)
		return 0, false, nil
	}

	start := max(0, len(olderUIDs)-pageSize)
	pageUIDs := olderUIDs[start:]
	fetched, err := fetchHeaders(sess, acc.ID, folderName, mbox.UIDValidity, pageUIDs)
	if err != nil {
		return 0, false, err
	}
	if err := e.db.UpsertMessageHeaders(fetched); err != nil {
		return 0, false, err
	}

	newOldest := uint32(pageUIDs[0])
	hasMore := start > 0
	if err := e.db.UpdateFolderSyncState(acc.ID, folderName, mbox.UIDValidity, f.UnreadCount, f.UnreadKnown, newOldest, hasMore); err != nil {
		return 0, false, err
	}
	return len(fetched), hasMore, nil
}

// FetchBody loads a message's body from local SQLite cache, or inspects BODYSTRUCTURE and
// fetches ONLY text/HTML/inline cid: parts via BODY.PEEK[<part>] (never downloading attachments
// or marking \Seen), falling back to BODY.PEEK[] only when BODYSTRUCTURE is unavailable.
func (e *Engine) FetchBody(ctx context.Context, acc store.AccountRecord, id store.MessageIdentity) (*store.MessageRecord, []store.InlineResourceRecord, error) {
	doneOp, err := e.beginAccountOp(acc.ID)
	if err != nil {
		return nil, nil, err
	}
	defer doneOp()

	// 必须在命中 SQLite 本地正文缓存之前核对目录状态，防止 Missing/NoSelect/NeedsRecheck 目录透出旧正文缓存。
	if err := e.guardFolderVerified(acc.ID, id.FolderName); err != nil {
		return nil, nil, err
	}
	cached, inlines, err := e.db.LoadMessageBody(id)
	if err != nil {
		return nil, nil, err
	}
	if cached != nil && cached.BodyCached {
		return cached, inlines, nil
	}
	if !acc.Enabled {
		return nil, nil, errors.New("账户已暂停，启用后可加载正文")
	}
	if e.IsAccountBlocked(acc.ID) {
		return nil, nil, ErrAccountUnavailable
	}

	plain, html, snippet, atts, inl, ok, err := e.fetchSelectiveBodyPeek(ctx, acc, id)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		raw, err := e.fetchRawMessagePeek(ctx, acc, id)
		if err != nil {
			return nil, nil, err
		}
		parsed, err := render.ParseMIME(raw)
		if err != nil {
			return nil, nil, err
		}
		plain = parsed.PlainText
		html = parsed.HTML
		snippet = parsed.Snippet
		atts = make([]store.AttachmentMeta, 0, len(parsed.Attachments))
		for _, a := range parsed.Attachments {
			atts = append(atts, store.AttachmentMeta{
				ID:          a.ID,
				Filename:    a.Filename,
				ContentType: a.ContentType,
				Size:        a.Size,
			})
		}
		inl = make([]store.InlineResourceRecord, 0, len(parsed.Inlines))
		for _, r := range parsed.Inlines {
			inl = append(inl, store.InlineResourceRecord{
				CID:         r.CID,
				ContentType: r.ContentType,
				Data:        r.Data,
			})
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if e.IsAccountBlocked(acc.ID) {
		return nil, nil, ErrAccountUnavailable
	}
	if err := e.db.SaveMessageBody(id, plain, html, snippet, atts, inl); err != nil {
		return nil, nil, err
	}
	return e.db.LoadMessageBody(id)
}

// FetchAttachment fetches a specific attachment's sanitized filename and bytes on demand via
// BODY.PEEK[<PartID>] (avoiding full-message download) with a strict 25 MiB decoded limit.
func (e *Engine) FetchAttachment(ctx context.Context, acc store.AccountRecord, id store.MessageIdentity, attachmentID string) (string, []byte, error) {
	doneOp, err := e.beginAccountOp(acc.ID)
	if err != nil {
		return "", nil, err
	}
	defer doneOp()
	if err := e.guardFolderVerified(acc.ID, id.FolderName); err != nil {
		return "", nil, err
	}
	if !acc.Enabled {
		return "", nil, errors.New("账户已暂停，启用后可下载附件")
	}
	if e.IsAccountBlocked(acc.ID) {
		return "", nil, ErrAccountUnavailable
	}

	// Fast path: fetch ONLY the target MIME part via BODY.PEEK[<PartID>] when recorded in metadata.
	if cached, _, err := e.db.LoadMessageBody(id); err == nil && cached != nil {
		for _, meta := range cached.Attachments {
			if meta.ID == attachmentID && meta.PartID != "" {
				partNums, pErr := parsePartPath(meta.PartID)
				if pErr != nil {
					break
				}
				rawPart, fErr := e.fetchPartPeek(ctx, acc, id, partNums)
				if fErr != nil {
					return "", nil, fErr
				}
				decoded, exceeded, dErr := render.DecodeTransferEncoding(rawPart, meta.Encoding, render.MaxAttachmentBytes)
				if exceeded {
					return "", nil, fmt.Errorf("附件 %s 超过 25 MiB 大小限制: %w", render.SanitizeFilename(meta.Filename), render.ErrAttachmentTooLarge)
				}
				if dErr != nil {
					return "", nil, fmt.Errorf("解码附件失败: %w", dErr)
				}
				return render.SanitizeFilename(meta.Filename), decoded, nil
			}
		}
	}

	// Fallback for legacy cached messages lacking PartID: fetch raw RFC 5322 message via BODY.PEEK[].
	raw, err := e.fetchRawMessagePeek(ctx, acc, id)
	if err != nil {
		return "", nil, err
	}
	parsed, err := render.ParseMIME(raw)
	if err != nil {
		return "", nil, err
	}
	for _, a := range parsed.Attachments {
		if a.ID == attachmentID {
			if a.TooLarge {
				return "", nil, fmt.Errorf("附件 %s 超过 25 MiB 大小限制: %w", render.SanitizeFilename(a.Filename), render.ErrAttachmentTooLarge)
			}
			return render.SanitizeFilename(a.Filename), a.Data, nil
		}
	}
	return "", nil, errors.New("未找到指定附件")
}

type mimePartTarget struct {
	Part        []int
	ContentType string
	Charset     string
	Encoding    string
	CID         string
	Size        uint32
}

type bodyStructurePlan struct {
	TextParts   []mimePartTarget
	HTMLParts   []mimePartTarget
	Inlines     []mimePartTarget
	Attachments []store.AttachmentMeta
}

const maxInlinePartBytes = 10 * 1024 * 1024 // 10 MiB cap for automatic inline cid: resources

func inspectBodyStructure(bs imap.BodyStructure) bodyStructurePlan {
	var plan bodyStructurePlan
	if bs == nil {
		return plan
	}
	attIdx := 0
	bs.Walk(func(path []int, part imap.BodyStructure) bool {
		sp, ok := part.(*imap.BodyStructureSinglePart)
		if !ok {
			return true
		}
		if sp.MessageRFC822 != nil {
			// Expose embedded RFC822 message as an attachment rather than flattening nested parts.
			partNums := append([]int(nil), path...)
			if len(partNums) == 0 {
				partNums = []int{1}
			}
			attIdx++
			name := sp.Filename()
			if name == "" {
				name = fmt.Sprintf("message-%d.eml", attIdx)
			}
			plan.Attachments = append(plan.Attachments, store.AttachmentMeta{
				ID:          fmt.Sprintf("att-%d", attIdx),
				PartID:      formatPartPath(partNums),
				Encoding:    strings.TrimSpace(sp.Encoding),
				Filename:    render.SanitizeFilename(render.DecodeHeader(name)),
				ContentType: "message/rfc822",
				Size:        int64(sp.Size),
			})
			return false
		}

		partNums := append([]int(nil), path...)
		if len(partNums) == 0 {
			partNums = []int{1}
		}
		ct := strings.ToLower(strings.TrimSpace(sp.MediaType()))
		cid := render.NormalizeCID(sp.ID)
		disp := ""
		if d := sp.Disposition(); d != nil {
			disp = strings.ToLower(strings.TrimSpace(d.Value))
		}
		charset := ""
		if sp.Params != nil {
			for k, v := range sp.Params {
				if strings.EqualFold(k, "charset") {
					charset = v
					break
				}
			}
		}

		// Inline CID-referenced non-text asset (e.g. cid:logo.png).
		if cid != "" && !strings.HasPrefix(ct, "text/") {
			if sp.Size <= maxInlinePartBytes {
				plan.Inlines = append(plan.Inlines, mimePartTarget{
					Part:        partNums,
					ContentType: ct,
					Encoding:    strings.TrimSpace(sp.Encoding),
					CID:         cid,
					Size:        sp.Size,
				})
			}
			if disp == "attachment" {
				attIdx++
				plan.Attachments = append(plan.Attachments, store.AttachmentMeta{
					ID:          fmt.Sprintf("att-%d", attIdx),
					PartID:      formatPartPath(partNums),
					Encoding:    strings.TrimSpace(sp.Encoding),
					Filename:    render.SanitizeFilename(render.DecodeHeader(sp.Filename())),
					ContentType: ct,
					Size:        int64(sp.Size),
				})
			}
			return true
		}

		if disp == "attachment" || (ct != "text/plain" && ct != "text/html") {
			attIdx++
			plan.Attachments = append(plan.Attachments, store.AttachmentMeta{
				ID:          fmt.Sprintf("att-%d", attIdx),
				PartID:      formatPartPath(partNums),
				Encoding:    strings.TrimSpace(sp.Encoding),
				Filename:    render.SanitizeFilename(render.DecodeHeader(sp.Filename())),
				ContentType: ct,
				Size:        int64(sp.Size),
			})
			return true
		}

		target := mimePartTarget{
			Part:        partNums,
			ContentType: ct,
			Charset:     charset,
			Encoding:    strings.TrimSpace(sp.Encoding),
			Size:        sp.Size,
		}
		if ct == "text/html" {
			plan.HTMLParts = append(plan.HTMLParts, target)
		} else {
			plan.TextParts = append(plan.TextParts, target)
		}
		return true
	})
	return plan
}

func formatPartPath(parts []int) string {
	ss := make([]string, len(parts))
	for i, n := range parts {
		ss[i] = strconv.Itoa(n)
	}
	return strings.Join(ss, ".")
}

func parsePartPath(s string) ([]int, error) {
	if s == "" {
		return nil, errors.New("empty part path")
	}
	segs := strings.Split(s, ".")
	out := make([]int, 0, len(segs))
	for _, seg := range segs {
		n, err := strconv.Atoi(strings.TrimSpace(seg))
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("invalid part path %q", s)
		}
		out = append(out, n)
	}
	return out, nil
}

func (e *Engine) fetchSelectiveBodyPeek(ctx context.Context, acc store.AccountRecord, id store.MessageIdentity) (string, string, string, []store.AttachmentMeta, []store.InlineResourceRecord, bool, error) {
	if err := e.guardSelectableFolder(acc.ID, id.FolderName); err != nil {
		return "", "", "", nil, nil, false, err
	}
	sess, err := e.OpenSession(ctx, acc)
	if err != nil {
		return "", "", "", nil, nil, false, err
	}
	defer sess.Close()

	mbox, err := sess.Client.Select(id.FolderName, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return "", "", "", nil, nil, false, fmt.Errorf("SELECT %s: %w", id.FolderName, err)
	}
	if mbox.UIDValidity != id.UIDValidity {
		return "", "", "", nil, nil, false, errors.New("文件夹标识已变化，无法读取旧邮件，请刷新")
	}

	var uidSet imap.UIDSet
	uidSet.AddNum(imap.UID(id.UID))
	bsMsgs, err := sess.Client.Fetch(uidSet, &imap.FetchOptions{
		UID:           true,
		BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
	}).Collect()
	if err != nil {
		return "", "", "", nil, nil, false, err
	}
	if len(bsMsgs) == 0 {
		return "", "", "", nil, nil, false, errors.New("邮件已从服务器移走或删除")
	}

	plan := inspectBodyStructure(bsMsgs[0].BodyStructure)
	if len(plan.TextParts) == 0 && len(plan.HTMLParts) == 0 && len(plan.Attachments) == 0 {
		return "", "", "", nil, nil, false, nil
	}

	// Build selective BODY.PEEK[<part>] list ONLY for text, HTML, and inline cid: resources.
	type sectionBinding struct {
		section *imap.FetchItemBodySection
		target  mimePartTarget
		kind    string // "plain" | "html" | "inline"
	}
	var bindings []sectionBinding
	var sections []*imap.FetchItemBodySection
	addTarget := func(t mimePartTarget, kind string) {
		sec := &imap.FetchItemBodySection{Part: t.Part, Peek: true}
		bindings = append(bindings, sectionBinding{section: sec, target: t, kind: kind})
		sections = append(sections, sec)
	}
	for _, t := range plan.TextParts {
		addTarget(t, "plain")
	}
	for _, t := range plan.HTMLParts {
		addTarget(t, "html")
	}
	for _, t := range plan.Inlines {
		addTarget(t, "inline")
	}

	var plainParts []string
	var htmlParts []string
	var inlines []store.InlineResourceRecord

	if len(sections) > 0 {
		partMsgs, err := sess.Client.Fetch(uidSet, &imap.FetchOptions{
			UID:         true,
			BodySection: sections,
		}).Collect()
		if err != nil {
			return "", "", "", nil, nil, false, err
		}
		if len(partMsgs) == 0 {
			return "", "", "", nil, nil, false, errors.New("邮件已从服务器移走或删除")
		}
		msgBuf := partMsgs[0]
		for _, b := range bindings {
			rawPart := msgBuf.FindBodySection(b.section)
			if len(rawPart) == 0 {
				continue
			}
			decoded, exceeded, dErr := render.DecodeTransferEncoding(rawPart, b.target.Encoding, render.MaxAttachmentBytes)
			if exceeded || (dErr != nil && len(decoded) == 0) {
				continue
			}
			switch b.kind {
			case "plain":
				plainParts = append(plainParts, render.DecodeTextCharset(decoded, b.target.Charset))
			case "html":
				htmlParts = append(htmlParts, render.DecodeTextCharset(decoded, b.target.Charset))
			case "inline":
				inlines = append(inlines, store.InlineResourceRecord{
					CID:         b.target.CID,
					ContentType: b.target.ContentType,
					Data:        decoded,
				})
			}
		}
	}

	plain := strings.TrimSpace(strings.Join(plainParts, "\n\n"))
	html := strings.TrimSpace(strings.Join(htmlParts, "\n"))
	if plain == "" && html == "" && len(plan.Attachments) == 0 {
		return "", "", "", nil, nil, false, nil
	}
	if plain == "" && html != "" {
		san := render.SanitizeHTML(html, render.SanitizeOptions{})
		plain = san.PlainText
	}
	snippet := render.MakeSnippet(plain, 80)
	return plain, html, snippet, plan.Attachments, inlines, true, nil
}

func (e *Engine) fetchPartPeek(ctx context.Context, acc store.AccountRecord, id store.MessageIdentity, partNums []int) ([]byte, error) {
	if err := e.guardSelectableFolder(acc.ID, id.FolderName); err != nil {
		return nil, err
	}
	sess, err := e.OpenSession(ctx, acc)
	if err != nil {
		return nil, err
	}
	defer sess.Close()

	mbox, err := sess.Client.Select(id.FolderName, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return nil, fmt.Errorf("SELECT %s: %w", id.FolderName, err)
	}
	if mbox.UIDValidity != id.UIDValidity {
		return nil, errors.New("文件夹标识已变化，无法下载旧附件，请刷新")
	}

	var uidSet imap.UIDSet
	uidSet.AddNum(imap.UID(id.UID))
	section := &imap.FetchItemBodySection{Part: partNums, Peek: true}
	msgs, err := sess.Client.Fetch(uidSet, &imap.FetchOptions{
		UID:         true,
		BodySection: []*imap.FetchItemBodySection{section},
	}).Collect()
	if err != nil {
		return nil, err
	}
	if len(msgs) == 0 {
		return nil, errors.New("邮件已从服务器移走或删除")
	}
	raw := msgs[0].FindBodySection(section)
	if len(raw) == 0 {
		return nil, errors.New("未获取到附件内容")
	}
	return raw, nil
}

func (e *Engine) fetchRawMessagePeek(ctx context.Context, acc store.AccountRecord, id store.MessageIdentity) ([]byte, error) {
	if err := e.guardSelectableFolder(acc.ID, id.FolderName); err != nil {
		return nil, err
	}
	sess, err := e.OpenSession(ctx, acc)
	if err != nil {
		return nil, err
	}
	defer sess.Close()

	mbox, err := sess.Client.Select(id.FolderName, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return nil, fmt.Errorf("SELECT %s: %w", id.FolderName, err)
	}
	if mbox.UIDValidity != id.UIDValidity {
		return nil, errors.New("文件夹标识已变化，无法读取旧邮件，请刷新")
	}

	var uidSet imap.UIDSet
	uidSet.AddNum(imap.UID(id.UID))
	section := &imap.FetchItemBodySection{Peek: true}
	msgs, err := sess.Client.Fetch(uidSet, &imap.FetchOptions{
		UID:         true,
		BodySection: []*imap.FetchItemBodySection{section},
	}).Collect()
	if err != nil {
		return nil, err
	}
	if len(msgs) == 0 {
		return nil, errors.New("邮件已从服务器移走或删除")
	}
	raw := msgs[0].FindBodySection(section)
	if len(raw) == 0 {
		return nil, errors.New("未获取到邮件正文")
	}
	return raw, nil
}

// QueueAcceptedSeen 将已被界面接受的已读更改立即持久化到本地数据库，不依赖联网上下文；
// 若账户已从数据库移除则返回 ErrAccountRemoved，绝不为已移除账户重建记录。
func (e *Engine) QueueAcceptedSeen(id store.MessageIdentity, seen bool) error {
	cur, err := e.db.GetAccount(id.AccountID)
	if err != nil {
		return err
	}
	if cur == nil {
		return ErrAccountRemoved
	}
	_, err = e.db.QueuePendingFlagOp(id, seen)
	return err
}

// SetSeen 拦截暂停与移除期间的新操作，先将已读更改持久化到本地待同步队列，再尝试联网同步。
func (e *Engine) SetSeen(ctx context.Context, acc store.AccountRecord, id store.MessageIdentity, seen bool) error {
	if !acc.Enabled {
		return errors.New("账户已暂停")
	}
	if e.IsAccountBlocked(acc.ID) {
		return ErrAccountUnavailable
	}
	cur, err := e.db.GetAccount(acc.ID)
	if err != nil {
		return err
	}
	if cur == nil {
		return ErrAccountRemoved
	}
	if !cur.Enabled {
		return errors.New("账户已暂停")
	}
	if _, err := e.db.QueuePendingFlagOp(id, seen); err != nil {
		return err
	}
	_, err = e.SyncPendingOps(ctx, *cur)
	return err
}

// SyncPendingOps flushes persisted \Seen operations for acc in serialized order.
// Verifies UIDVALIDITY and current server flags before writing, confirms ops by op_version so
// concurrent toggles are never swallowed, and leaves unconfirmed ops queued on transient failure.
func (e *Engine) SyncPendingOps(ctx context.Context, acc store.AccountRecord) (int, error) {
	if !acc.Enabled {
		return 0, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	doneOp, err := e.beginAccountOp(acc.ID)
	if err != nil {
		return 0, err
	}
	defer doneOp()

	lock := e.accountLock(acc.ID)
	if err := lock.acquire(ctx); err != nil {
		return 0, err
	}
	defer lock.release()
	if e.IsAccountBlocked(acc.ID) {
		return 0, ErrAccountUnavailable
	}

	ops, err := e.db.ListPendingFlagOps(acc.ID)
	if err != nil || len(ops) == 0 {
		return 0, err
	}

	sess, err := e.OpenSession(ctx, acc)
	if err != nil {
		return 0, err
	}
	defer sess.Close()

	confirmed := 0
	var firstFolderErr error
	const maxPasses = 5
	for pass := 0; pass < maxPasses && len(ops) > 0; pass++ {
		byFolder := make(map[string][]store.PendingFlagOp)
		for _, op := range ops {
			byFolder[op.Identity.FolderName] = append(byFolder[op.Identity.FolderName], op)
		}
		// 按确定顺序遍历文件夹（优先 INBOX），避免随机 map 迭代导致单个异常目录阻断其他正常目录。
		folderNames := make([]string, 0, len(byFolder))
		for folder := range byFolder {
			folderNames = append(folderNames, folder)
		}
		sort.Slice(folderNames, func(i, j int) bool {
			iInbox := strings.EqualFold(folderNames[i], "INBOX")
			jInbox := strings.EqualFold(folderNames[j], "INBOX")
			if iInbox != jInbox {
				return iInbox
			}
			return folderNames[i] < folderNames[j]
		})

		progress := false
		superseded := false

		for _, folder := range folderNames {
			folderOps := byFolder[folder]
			fRec, fErr := e.db.GetFolder(acc.ID, folder)
			// 查询失败、目录已消失、不可选或待核对 UIDVALIDITY 时均跳过回放并保留 pending_ops，不阻断其他正常目录。
			if fErr != nil || (fRec != nil && (fRec.Missing || fRec.NoSelect || fRec.NeedsRecheck)) {
				continue
			}

			mbox, err := sess.Client.Select(folder, nil).Wait()
			if err != nil {
				var imapErr *imap.Error
				if ctx.Err() == nil && errors.As(err, &imapErr) {
					if firstFolderErr == nil {
						firstFolderErr = fmt.Errorf("SELECT %s for flag sync: %w", folder, err)
					}
					continue
				}
				return confirmed, fmt.Errorf("SELECT %s for flag sync: %w", folder, err)
			}

			// If folder's persisted UIDVALIDITY differs from server, leave rebuild & dropped-op notification
			// to SyncFolder/HandleUIDValidityChange instead of silently deleting ops or overwriting uid_validity.
			if fRec != nil && fRec.UIDValidity != 0 && fRec.UIDValidity != mbox.UIDValidity {
				continue
			}

			folderSuperseded := false
			for _, op := range folderOps {
				// Never replay an op against a different UIDVALIDITY!
				if mbox.UIDValidity != op.Identity.UIDValidity {
					if removed, _ := e.db.RemovePendingFlagOpVersion(op.Identity, op.OpVersion); removed {
						progress = true
					}
					continue
				}

				var uidSet imap.UIDSet
				uidSet.AddNum(imap.UID(op.Identity.UID))

				// Check if message still exists and whether server already reached target state.
				msgs, err := sess.Client.Fetch(uidSet, &imap.FetchOptions{UID: true, Flags: true}).Collect()
				if err != nil {
					return confirmed, err
				}
				if len(msgs) == 0 {
					// Message moved or deleted on server: drop obsolete op if version unchanged.
					if removed, _ := e.db.RemovePendingFlagOpVersion(op.Identity, op.OpVersion); removed {
						progress = true
					}
					continue
				}

				serverSeen := slices.Contains(msgs[0].Flags, imap.FlagSeen)
				if serverSeen == op.TargetSeen {
					ok, cErr := e.db.ConfirmPendingFlagOp(op.Identity, op.OpVersion, op.TargetSeen)
					if cErr != nil {
						return confirmed, cErr
					}
					if ok {
						confirmed++
						progress = true
					} else {
						superseded = true
						folderSuperseded = true
					}
					continue
				}

				storeOp := imap.StoreFlagsAdd
				if !op.TargetSeen {
					storeOp = imap.StoreFlagsDel
				}
				// 发起 STORE 前后均记录时间，覆盖服务端在 tagged OK 前抢跑推送的 IDLE 单边 FETCH 回声。
				e.recordLocalStore(acc.ID)
				storeCmd := sess.Client.Store(uidSet, &imap.StoreFlags{
					Op:     storeOp,
					Silent: true,
					Flags:  []imap.Flag{imap.FlagSeen},
				}, nil)
				if err := storeCmd.Close(); err != nil {
					return confirmed, err
				}
				e.recordLocalStore(acc.ID)

				ok, cErr := e.db.ConfirmPendingFlagOp(op.Identity, op.OpVersion, op.TargetSeen)
				if cErr != nil {
					return confirmed, cErr
				}
				if ok {
					confirmed++
					progress = true
				} else {
					// A newer local read/unread toggle arrived while STORE was in flight; re-sync on next pass.
					superseded = true
					folderSuperseded = true
				}
			}

			// 仅校准未读计数，绝不改写 oldest_loaded_uid、has_more 或 needs_recheck。
			if !folderSuperseded {
				if st, err := sess.Client.Status(folder, &imap.StatusOptions{NumUnseen: true}).Wait(); err == nil && st != nil && st.NumUnseen != nil {
					_ = e.db.UpdateFolderUnreadCount(acc.ID, folder, mbox.UIDValidity, int(*st.NumUnseen))
				}
			}
		}

		if !progress && !superseded {
			break
		}
		ops, err = e.db.ListPendingFlagOps(acc.ID)
		if err != nil {
			return confirmed, err
		}
	}

	return confirmed, firstFolderErr
}

func fetchHeaders(sess *mail.Session, accountID, folderName string, uidValidity uint32, uids []imap.UID) ([]store.MessageRecord, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	var uidSet imap.UIDSet
	for _, u := range uids {
		uidSet.AddNum(u)
	}
	msgs, err := sess.Client.Fetch(uidSet, &imap.FetchOptions{
		UID:           true,
		Flags:         true,
		Envelope:      true,
		InternalDate:  true,
		BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
	}).Collect()
	if err != nil {
		return nil, fmt.Errorf("UID FETCH headers: %w", err)
	}

	out := make([]store.MessageRecord, 0, len(msgs))
	for _, msg := range msgs {
		if msg.UID == 0 {
			continue
		}
		rec := store.MessageRecord{
			Identity: store.MessageIdentity{
				AccountID:   accountID,
				FolderName:  folderName,
				UIDValidity: uidValidity,
				UID:         uint32(msg.UID),
			},
			Unread:         !slices.Contains(msg.Flags, imap.FlagSeen),
			HasAttachments: hasAttachmentsInStructure(msg.BodyStructure),
			ReceivedAt:     msg.InternalDate,
		}
		if msg.Envelope != nil {
			rec.Subject = render.DecodeHeader(msg.Envelope.Subject)
			if rec.Subject == "" {
				rec.Subject = "（无主题）"
			}
			if len(msg.Envelope.From) > 0 {
				from := msg.Envelope.From[0]
				rec.FromAddr = from.Addr()
				rec.FromName = render.DecodeHeader(from.Name)
				if rec.FromName == "" {
					rec.FromName = rec.FromAddr
				}
			}
			if len(msg.Envelope.To) > 0 {
				addrs := make([]string, 0, len(msg.Envelope.To))
				for _, to := range msg.Envelope.To {
					addrs = append(addrs, to.Addr())
				}
				rec.ToAddr = strings.Join(addrs, ", ")
			}
			if rec.ReceivedAt.IsZero() && !msg.Envelope.Date.IsZero() {
				rec.ReceivedAt = msg.Envelope.Date
			}
		}
		if rec.ReceivedAt.IsZero() {
			rec.ReceivedAt = time.Now()
		}
		out = append(out, rec)
	}
	return out, nil
}

func (e *Engine) reconcileWindowFlags(sess *mail.Session, accountID, folderName string, uidValidity uint32, uids []imap.UID, changedSince uint64) (int, error) {
	if len(uids) == 0 {
		return 0, nil
	}
	pendingOps, err := e.db.ListPendingFlagOpsByFolder(accountID, folderName)
	if err != nil {
		return 0, err
	}
	pendingSet := make(map[uint32]bool, len(pendingOps))
	for _, op := range pendingOps {
		if op.Identity.UIDValidity == uidValidity {
			pendingSet[op.Identity.UID] = true
		}
	}

	var uidSet imap.UIDSet
	for _, u := range uids {
		uidSet.AddNum(u)
	}
	fetchOpts := &imap.FetchOptions{
		UID:   true,
		Flags: true,
	}
	if changedSince > 0 {
		fetchOpts.ChangedSince = changedSince
	}
	msgs, err := sess.Client.Fetch(uidSet, fetchOpts).Collect()
	if err != nil {
		return 0, err
	}
	updates := make(map[store.MessageIdentity]bool, len(msgs))
	for _, m := range msgs {
		uid := uint32(m.UID)
		if uid == 0 || pendingSet[uid] {
			continue
		}
		unread := !slices.Contains(m.Flags, imap.FlagSeen)
		updates[store.MessageIdentity{
			AccountID:   accountID,
			FolderName:  folderName,
			UIDValidity: uidValidity,
			UID:         uid,
		}] = unread
	}
	return e.db.UpdateMessagesUnreadFromServer(updates)
}

func hasAttachmentsInStructure(bs imap.BodyStructure) bool {
	if bs == nil {
		return false
	}
	switch v := bs.(type) {
	case *imap.BodyStructureSinglePart:
		if v.Extended != nil && v.Extended.Disposition != nil && strings.EqualFold(v.Extended.Disposition.Value, "attachment") {
			return true
		}
		return !strings.EqualFold(v.Type, "text") && !strings.EqualFold(v.Type, "multipart") && v.ID == ""
	case *imap.BodyStructureMultiPart:
		for _, child := range v.Children {
			if hasAttachmentsInStructure(child) {
				return true
			}
		}
	}
	return false
}

func buildFolderRecords(accountID, provider string, listData []*imap.ListData) []store.FolderRecord {
	folders := make([]store.FolderRecord, 0, len(listData))
	explicitRoles := make(map[string]bool)
	virtualRoots := make(map[string]string)

	// 第一轮：逐条记录原始路径、三态分隔符与明确 SPECIAL-USE 属性。
	// RFC 5258 / RFC 9051 规定扩展 LIST（如 RETURN (SPECIAL-USE)）对虚拟父容器可能返回 \NonExistent 而非 \Noselect，
	// 且 \NonExistent 语义上蕴含不可选。
	for _, ld := range listData {
		if ld == nil {
			continue
		}
		noSel := hasMailboxAttr(ld.Attrs, imap.MailboxAttrNoSelect) || hasMailboxAttr(ld.Attrs, imap.MailboxAttrNonExistent)
		delim := ""
		if ld.Delim != 0 {
			delim = string(ld.Delim)
		}
		special := detectSpecialUse(ld.Attrs)
		if !noSel {
			// 记录该目录携带的全部明确 SPECIAL-USE 属性，避免多属性目录的次要角色在第二轮被别名回退误占。
			for _, role := range detectAllSpecialUses(ld.Attrs) {
				explicitRoles[role] = true
			}
		}
		if store.IsGmailVirtualRoot(provider, ld.Mailbox, noSel) {
			virtualRoots[ld.Mailbox] = delim
		}
		folders = append(folders, store.FolderRecord{
			AccountID:      accountID,
			Name:           ld.Mailbox,
			SpecialUse:     special,
			NoSelect:       noSel,
			Delimiter:      delim,
			DelimiterKnown: true,
		})
	}

	// 第二轮：受限别名回退（仅限无明确属性占用、且位于顶层或 Gmail 顶层虚拟容器直接子级的可选目录）。
	for i := range folders {
		f := &folders[i]
		if !f.NoSelect && !store.IsInboxFolder(f.Name, f.NoSelect) && f.SpecialUse == "" {
			if seg, eligible := aliasCandidateSegment(f.Name, f.Delimiter, virtualRoots); eligible {
				if role := detectSpecialUseByAlias(seg); role != "" && !explicitRoles[role] {
					f.SpecialUse = role
				}
			}
		}
		f.DisplayName = localizedFolderName(f.Name, f.SpecialUse, f.Delimiter, f.NoSelect)
	}
	return folders
}

func aliasCandidateSegment(mailbox, delim string, virtualRoots map[string]string) (string, bool) {
	if delim == "" {
		return mailbox, true
	}
	if !strings.Contains(mailbox, delim) {
		return mailbox, true
	}
	for vrName, vrDelim := range virtualRoots {
		if vrDelim == "" {
			continue
		}
		prefix := vrName + vrDelim
		if strings.HasPrefix(mailbox, prefix) {
			rest := mailbox[len(prefix):]
			if rest != "" && !strings.Contains(rest, delim) {
				return rest, true
			}
		}
	}
	return "", false
}

func hasMailboxAttr(attrs []imap.MailboxAttr, target imap.MailboxAttr) bool {
	for _, a := range attrs {
		if strings.EqualFold(string(a), string(target)) {
			return true
		}
	}
	return false
}

var specialUsePriority = []struct {
	attr imap.MailboxAttr
	role string
}{
	{imap.MailboxAttrSent, "sent"},
	{imap.MailboxAttrDrafts, "drafts"},
	{imap.MailboxAttrJunk, "junk"},
	{imap.MailboxAttrTrash, "trash"},
	{imap.MailboxAttrArchive, "archive"},
	{imap.MailboxAttrFlagged, "flagged"},
	{imap.MailboxAttrImportant, "important"},
	{imap.MailboxAttrAll, "all"},
}

func detectSpecialUse(attrs []imap.MailboxAttr) string {
	// 固定多属性优先级，避免服务端返回属性顺序不同造成角色抖动。
	for _, item := range specialUsePriority {
		if hasMailboxAttr(attrs, item.attr) {
			return item.role
		}
	}
	return ""
}

func detectAllSpecialUses(attrs []imap.MailboxAttr) []string {
	var roles []string
	for _, item := range specialUsePriority {
		if hasMailboxAttr(attrs, item.attr) {
			roles = append(roles, item.role)
		}
	}
	return roles
}

func detectSpecialUseByAlias(segment string) string {
	// 保留原始首尾空格不做 TrimSpace，避免将用户刻意带空格的自建文件夹误判为系统文件夹。
	key := strings.ToLower(segment)
	switch key {
	case "sent", "sent messages", "sent items", "sent mail", "已发送", "已发邮件":
		return "sent"
	case "drafts", "draft", "草稿箱", "草稿":
		return "drafts"
	case "junk", "junk e-mail", "junk email", "spam", "垃圾邮件":
		return "junk"
	case "trash", "deleted", "deleted messages", "deleted items", "bin", "已删除", "已删除邮件", "废纸篓", "回收站":
		return "trash"
	case "archive", "archives", "归档":
		return "archive"
	case "flagged", "starred", "星标邮件", "已加星标":
		return "flagged"
	case "important", "重要", "重要邮件":
		return "important"
	case "all mail", "全部邮件", "所有邮件":
		return "all"
	default:
		return ""
	}
}

func localizedFolderName(mailbox, special, delim string, noSelect bool) string {
	if store.IsInboxFolder(mailbox, noSelect) {
		return "收件箱"
	}
	switch special {
	case "sent":
		return "已发送"
	case "junk":
		return "垃圾邮件"
	case "trash":
		return "已删除"
	case "drafts":
		return "草稿箱"
	case "archive":
		return "归档"
	case "all":
		return "全部邮件"
	case "flagged":
		return "星标邮件"
	case "important":
		return "重要邮件"
	default:
		return store.LastSegment(mailbox, delim)
	}
}
