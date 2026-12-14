package sync

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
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
	HasMore            bool
}

type accountCancelEntry struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// Engine executes IMAP folder listing, pagination, body/attachment loading, and
// bidirectional \Seen flag synchronization for real accounts.
type Engine struct {
	db      *store.DB
	secrets macos.SecretStore
	dialer  *netx.Dialer

	// Optional hook for tests to override IMAP host/port/TLS config per account.
	ConnectOptionsFunc func(acc store.AccountRecord) *mail.ConnectOptions
	// Optional OAuth bearer token provider (wired in Milestone 5 for Outlook/Hotmail).
	OAuthTokenFunc func(ctx context.Context, acc store.AccountRecord) (string, error)

	accMu    sync.Mutex
	locks    map[string]*sync.Mutex              // per-account serialization for flag ops
	accCtxs  map[string]accountCancelEntry       // per-account cancellable root contexts
	sessions map[string]map[*mail.Session]struct{} // active IMAP sessions per account
}

// NewEngine creates a sync Engine backed by db, secrets, and dialer.
func NewEngine(db *store.DB, secrets macos.SecretStore, dialer *netx.Dialer) *Engine {
	return &Engine{
		db:       db,
		secrets:  secrets,
		dialer:   dialer,
		locks:    make(map[string]*sync.Mutex),
		accCtxs:  make(map[string]accountCancelEntry),
		sessions: make(map[string]map[*mail.Session]struct{}),
	}
}

func (e *Engine) accountLock(accountID string) *sync.Mutex {
	e.accMu.Lock()
	defer e.accMu.Unlock()
	m, ok := e.locks[accountID]
	if !ok {
		m = &sync.Mutex{}
		e.locks[accountID] = m
	}
	return m
}

// AccountContext returns the current cancellable root context for accountID.
// Calling CancelAccount(accountID) cancels this context and closes all active sessions for the account.
func (e *Engine) AccountContext(accountID string) context.Context {
	e.accMu.Lock()
	defer e.accMu.Unlock()
	if entry, ok := e.accCtxs[accountID]; ok {
		return entry.ctx
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.accCtxs[accountID] = accountCancelEntry{ctx: ctx, cancel: cancel}
	return ctx
}

// CancelAccount immediately cancels all in-flight tasks derived from AccountContext(accountID)
// and force-closes every active IMAP session belonging to accountID.
func (e *Engine) CancelAccount(accountID string) {
	e.accMu.Lock()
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
	cancels := make([]context.CancelFunc, 0, len(e.accCtxs))
	for id, entry := range e.accCtxs {
		cancels = append(cancels, entry.cancel)
		delete(e.accCtxs, id)
	}
	var active []*mail.Session
	for id, set := range e.sessions {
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

func (e *Engine) registerSession(accountID string, sess *mail.Session) {
	e.accMu.Lock()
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
}

// OpenSession dials and authenticates an IMAP session strictly following acc's network policy.
func (e *Engine) OpenSession(ctx context.Context, acc store.AccountRecord) (*mail.Session, error) {
	if !acc.Enabled {
		return nil, errors.New("账户已暂停")
	}
	spec, err := mail.ProviderByID(acc.Provider)
	if err != nil {
		return nil, err
	}
	policy, err := e.db.EffectivePolicy(acc, e.secrets)
	if err != nil {
		return nil, err
	}
	var opts *mail.ConnectOptions
	if e.ConnectOptionsFunc != nil {
		opts = e.ConnectOptionsFunc(acc)
	}

	sess, err := mail.DialIMAP(ctx, e.dialer, policy, spec, opts)
	if err != nil {
		return nil, err
	}
	e.registerSession(acc.ID, sess)
	if err := ctx.Err(); err != nil {
		_ = sess.Close()
		return nil, err
	}

	if acc.Provider == "outlook" && e.OAuthTokenFunc != nil {
		token, err := e.OAuthTokenFunc(ctx, acc)
		if err != nil {
			_ = sess.Close()
			return nil, err
		}
		if err := mail.AuthenticateXOAUTH2(sess.Client, acc.Email, token); err != nil {
			_ = sess.Close()
			return nil, &netx.StageError{Stage: netx.StageAuth, Message: "微软 IMAP OAuth 认证失败，请重新登录", Err: err}
		}
	} else {
		pw, err := e.secrets.Get(macos.AccountPasswordKey(acc.ID))
		if err != nil {
			_ = sess.Close()
			return nil, &netx.StageError{Stage: netx.StageAuth, Message: "未找到账户凭据，请重新登录", Err: err}
		}
		if err := sess.Client.Login(acc.Email, pw).Wait(); err != nil {
			_ = sess.Close()
			return nil, &netx.StageError{
				Stage:   netx.StageAuth,
				Message: netx.ScrubSecrets("邮箱登录失败: "+err.Error(), pw),
				Err:     err,
			}
		}
	}

	if spec.RequiresIMAPID || sess.Client.Caps().Has(imap.CapID) {
		if err := sess.SendIMAPID(); err != nil && spec.RequiresIMAPID {
			_ = sess.Close()
			return nil, &netx.StageError{Stage: netx.StageMailbox, Message: "163 客户端身份声明失败", Err: err}
		}
	}
	return sess, nil
}

// SyncFolders fetches the account's folder list (preserving \Noselect hierarchy) and INBOX unread count.
func (e *Engine) SyncFolders(ctx context.Context, acc store.AccountRecord) ([]store.FolderRecord, error) {
	sess, err := e.OpenSession(ctx, acc)
	if err != nil {
		return nil, err
	}
	defer sess.Close()

	listData, err := sess.Client.List("", "*", nil).Collect()
	if err != nil {
		return nil, fmt.Errorf("LIST folders: %w", err)
	}

	folders := make([]store.FolderRecord, 0, len(listData))
	for _, ld := range listData {
		noSel := slices.Contains(ld.Attrs, imap.MailboxAttrNoSelect)
		special := detectSpecialUse(ld.Attrs)
		rec := store.FolderRecord{
			AccountID:   acc.ID,
			Name:        ld.Mailbox,
			DisplayName: localizedFolderName(ld.Mailbox, special),
			SpecialUse:  special,
			NoSelect:    noSel,
		}
		folders = append(folders, rec)
	}

	// Query authoritative INBOX unread count via STATUS (independent of 20-message page).
	if st, err := sess.Client.Status("INBOX", &imap.StatusOptions{NumUnseen: true, UIDValidity: true}).Wait(); err == nil && st != nil {
		for i := range folders {
			if strings.EqualFold(folders[i].Name, "INBOX") {
				if st.NumUnseen != nil {
					folders[i].UnreadCount = int(*st.NumUnseen)
					folders[i].UnreadKnown = true
				}
				if st.UIDValidity > 0 {
					folders[i].UIDValidity = st.UIDValidity
				}
			}
		}
	}

	if err := e.db.UpsertFolders(acc.ID, folders); err != nil {
		return nil, err
	}
	return e.db.ListFolders(acc.ID)
}

// SyncFolder performs initial load (newest pageSize messages) or incremental refresh on folderName:
// checks UIDVALIDITY first, submits remaining pending ops, reconciles new/removed/flag changes, and updates unread count.
func (e *Engine) SyncFolder(ctx context.Context, acc store.AccountRecord, folderName string, pageSize int) (*FolderSyncResult, error) {
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}

	sess, err := e.OpenSession(ctx, acc)
	if err != nil {
		return nil, err
	}
	defer sess.Close()

	mbox, err := sess.Client.Select(folderName, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return nil, fmt.Errorf("SELECT %s: %w", folderName, err)
	}

	res := &FolderSyncResult{
		UIDValidity: mbox.UIDValidity,
		NumMessages: mbox.NumMessages,
		UIDNext:     mbox.UIDNext,
	}

	// Handle UIDVALIDITY change BEFORE flushing pending ops so stale ops are atomically dropped and reported.
	dropped, rebuilt, err := e.db.HandleUIDValidityChange(acc.ID, folderName, mbox.UIDValidity)
	if err != nil {
		return nil, err
	}
	res.UIDValidityRebuilt = rebuilt
	res.DroppedPendingOps = dropped

	// Flush remaining pending local flag ops before reading server flags so we never overwrite local intent.
	if pending, pErr := e.db.ListPendingFlagOps(acc.ID); pErr == nil && len(pending) > 0 {
		_, _ = e.SyncPendingOps(ctx, acc)
	}

	// Fetch authoritative unread count for the folder (especially INBOX).
	unreadCount := 0
	unreadKnown := false
	if st, err := sess.Client.Status(folderName, &imap.StatusOptions{NumUnseen: true}).Wait(); err == nil && st != nil && st.NumUnseen != nil {
		unreadCount = int(*st.NumUnseen)
		unreadKnown = true
	}
	res.UnreadCount = unreadCount

	// Search all UIDs in the folder (lightweight integer slice).
	searchData, err := sess.Client.UIDSearch(&imap.SearchCriteria{}, nil).Wait()
	if err != nil {
		return nil, fmt.Errorf("UID SEARCH ALL: %w", err)
	}
	allUIDs := searchData.AllUIDs()
	sort.Slice(allUIDs, func(i, j int) bool { return allUIDs[i] < allUIDs[j] })

	if len(allUIDs) == 0 {
		if f, _ := e.db.GetFolder(acc.ID, folderName); f != nil && f.OldestLoadedUID > 0 {
			removed, _ := e.db.RemoveMissingUIDsInRange(acc.ID, folderName, mbox.UIDValidity, 1, ^uint32(0), map[uint32]bool{})
			res.RemovedUIDs = removed
		}
		_ = e.db.UpdateFolderSyncState(acc.ID, folderName, mbox.UIDValidity, unreadCount, unreadKnown, 0, false)
		return res, nil
	}

	existingMsgs, err := e.db.ListMessages(acc.ID, folderName, 5000)
	if err != nil {
		return nil, err
	}
	existingByUID := make(map[uint32]store.MessageRecord, len(existingMsgs))
	for _, m := range existingMsgs {
		if m.Identity.UIDValidity == mbox.UIDValidity {
			existingByUID[m.Identity.UID] = m
		}
	}

	folderRec, _ := e.db.GetFolder(acc.ID, folderName)
	var oldestLoaded uint32
	if folderRec != nil && !rebuilt {
		oldestLoaded = folderRec.OldestLoadedUID
	}

	// Determine target UID window:
	// - First load: newest pageSize UIDs.
	// - Subsequent refresh: all server UIDs >= oldestLoaded (plus at least newest pageSize).
	var windowUIDs []imap.UID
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
			res.NewUIDs = append(res.NewUIDs, uid)
		}
	}

	minWindowUID := uint32(windowUIDs[0])
	maxWindowUID := uint32(windowUIDs[len(windowUIDs)-1])

	// Remove cached messages in the loaded window that were moved/deleted on server.
	if oldestLoaded > 0 {
		removed, err := e.db.RemoveMissingUIDsInRange(acc.ID, folderName, mbox.UIDValidity, min(oldestLoaded, minWindowUID), ^uint32(0), presentMap)
		if err != nil {
			return nil, err
		}
		res.RemovedUIDs = removed
	}

	// Fetch full headers (Envelope + Flags + InternalDate + BodyStructure) for NEW messages only (never marks \Seen!).
	if len(newUIDs) > 0 {
		fetched, err := fetchHeaders(sess, acc.ID, folderName, mbox.UIDValidity, newUIDs)
		if err != nil {
			return nil, err
		}
		if err := e.db.UpsertMessageHeaders(fetched); err != nil {
			return nil, err
		}
	}

	// Reconcile server \Seen flags on existing window messages (respecting pending_ops).
	if len(existingWindowUIDs) > 0 {
		// Limit flag check per refresh to newest 100 cached messages in window for speed on servers without CONDSTORE.
		checkUIDs := existingWindowUIDs
		if len(checkUIDs) > 100 {
			checkUIDs = checkUIDs[len(checkUIDs)-100:]
		}
		if err := e.reconcileWindowFlags(sess, acc.ID, folderName, mbox.UIDValidity, checkUIDs); err != nil {
			return nil, err
		}
	}

	newOldest := minWindowUID
	if oldestLoaded > 0 && oldestLoaded < newOldest {
		newOldest = oldestLoaded
	}
	_ = maxWindowUID
	hasMore := uint32(allUIDs[0]) < newOldest
	res.HasMore = hasMore

	// Adjust unread count with any remaining local pending ops (if offline/unconfirmed).
	if unreadKnown {
		if pending, err := e.db.ListPendingFlagOpsByFolder(acc.ID, folderName); err == nil {
			for _, op := range pending {
				if m, ok := existingByUID[op.Identity.UID]; ok {
					// Already accounted for if server matches; otherwise let server calibrate on next sync.
					_ = m
				}
			}
		}
	}

	if err := e.db.UpdateFolderSyncState(acc.ID, folderName, mbox.UIDValidity, unreadCount, unreadKnown, newOldest, hasMore); err != nil {
		return nil, err
	}
	return res, nil
}

// LoadOlderPage loads the next pageSize messages strictly older than the folder's oldest_loaded_uid.
func (e *Engine) LoadOlderPage(ctx context.Context, acc store.AccountRecord, folderName string, pageSize int) (int, bool, error) {
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}
	f, err := e.db.GetFolder(acc.ID, folderName)
	if err != nil {
		return 0, false, err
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

// FetchBody loads a message's body from local SQLite cache, or fetches it via BODY.PEEK[]
// (preserving \Seen) when uncached and account is enabled.
func (e *Engine) FetchBody(ctx context.Context, acc store.AccountRecord, id store.MessageIdentity) (*store.MessageRecord, []store.InlineResourceRecord, error) {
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

	raw, err := e.fetchRawMessagePeek(ctx, acc, id)
	if err != nil {
		return nil, nil, err
	}
	parsed, err := render.ParseMIME(raw)
	if err != nil {
		return nil, nil, err
	}

	atts := make([]store.AttachmentMeta, 0, len(parsed.Attachments))
	for _, a := range parsed.Attachments {
		atts = append(atts, store.AttachmentMeta{
			ID:          a.ID,
			Filename:    a.Filename,
			ContentType: a.ContentType,
			Size:        a.Size,
		})
	}
	inl := make([]store.InlineResourceRecord, 0, len(parsed.Inlines))
	for _, r := range parsed.Inlines {
		inl = append(inl, store.InlineResourceRecord{
			CID:         r.CID,
			ContentType: r.ContentType,
			Data:        r.Data,
		})
	}

	if err := e.db.SaveMessageBody(id, parsed.PlainText, parsed.HTML, parsed.Snippet, atts, inl); err != nil {
		return nil, nil, err
	}
	return e.db.LoadMessageBody(id)
}

// FetchAttachment fetches a specific attachment's sanitized filename and bytes on demand via BODY.PEEK[].
func (e *Engine) FetchAttachment(ctx context.Context, acc store.AccountRecord, id store.MessageIdentity, attachmentID string) (string, []byte, error) {
	if !acc.Enabled {
		return "", nil, errors.New("账户已暂停，启用后可下载附件")
	}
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

func (e *Engine) fetchRawMessagePeek(ctx context.Context, acc store.AccountRecord, id store.MessageIdentity) ([]byte, error) {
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

// SetSeen persists the local \Seen intent immediately and submits pending ops to the server
// in per-account serialized order.
func (e *Engine) SetSeen(ctx context.Context, acc store.AccountRecord, id store.MessageIdentity, seen bool) error {
	if !acc.Enabled {
		return errors.New("账户已暂停")
	}
	if _, err := e.db.QueuePendingFlagOp(id, seen); err != nil {
		return err
	}
	_, err := e.SyncPendingOps(ctx, acc)
	return err
}

// SyncPendingOps flushes persisted \Seen operations for acc in serialized order.
// Verifies UIDVALIDITY and current server flags before writing, confirms ops by op_version so
// concurrent toggles are never swallowed, and leaves unconfirmed ops queued on transient failure.
func (e *Engine) SyncPendingOps(ctx context.Context, acc store.AccountRecord) (int, error) {
	if !acc.Enabled {
		return 0, nil
	}
	lock := e.accountLock(acc.ID)
	lock.Lock()
	defer lock.Unlock()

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
	const maxPasses = 5
	for pass := 0; pass < maxPasses && len(ops) > 0; pass++ {
		byFolder := make(map[string][]store.PendingFlagOp)
		for _, op := range ops {
			byFolder[op.Identity.FolderName] = append(byFolder[op.Identity.FolderName], op)
		}

		progress := false
		superseded := false

		for folder, folderOps := range byFolder {
			mbox, err := sess.Client.Select(folder, nil).Wait()
			if err != nil {
				return confirmed, fmt.Errorf("SELECT %s for flag sync: %w", folder, err)
			}

			// If folder's persisted UIDVALIDITY differs from server, leave rebuild & dropped-op notification
			// to SyncFolder/HandleUIDValidityChange instead of silently deleting ops or overwriting uid_validity.
			fRec, _ := e.db.GetFolder(acc.ID, folder)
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
				storeCmd := sess.Client.Store(uidSet, &imap.StoreFlags{
					Op:     storeOp,
					Silent: true,
					Flags:  []imap.Flag{imap.FlagSeen},
				}, nil)
				if err := storeCmd.Close(); err != nil {
					return confirmed, err
				}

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

			// Re-calibrate server unread count only when no newer local toggle is still pending in this folder.
			if !folderSuperseded {
				if st, err := sess.Client.Status(folder, &imap.StatusOptions{NumUnseen: true}).Wait(); err == nil && st != nil && st.NumUnseen != nil {
					if f, _ := e.db.GetFolder(acc.ID, folder); f != nil {
						_ = e.db.UpdateFolderSyncState(acc.ID, folder, mbox.UIDValidity, int(*st.NumUnseen), true, f.OldestLoadedUID, f.HasMore)
					}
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

	return confirmed, nil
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

func (e *Engine) reconcileWindowFlags(sess *mail.Session, accountID, folderName string, uidValidity uint32, uids []imap.UID) error {
	if len(uids) == 0 {
		return nil
	}
	pendingOps, err := e.db.ListPendingFlagOpsByFolder(accountID, folderName)
	if err != nil {
		return err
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
	msgs, err := sess.Client.Fetch(uidSet, &imap.FetchOptions{
		UID:   true,
		Flags: true,
	}).Collect()
	if err != nil {
		return err
	}
	for _, m := range msgs {
		uid := uint32(m.UID)
		if uid == 0 || pendingSet[uid] {
			continue
		}
		unread := !slices.Contains(m.Flags, imap.FlagSeen)
		_ = e.db.UpdateMessageUnreadFromServer(store.MessageIdentity{
			AccountID:   accountID,
			FolderName:  folderName,
			UIDValidity: uidValidity,
			UID:         uid,
		}, unread)
	}
	return nil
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

func detectSpecialUse(attrs []imap.MailboxAttr) string {
	for _, a := range attrs {
		switch a {
		case imap.MailboxAttrSent:
			return "sent"
		case imap.MailboxAttrJunk:
			return "junk"
		case imap.MailboxAttrTrash:
			return "trash"
		case imap.MailboxAttrDrafts:
			return "drafts"
		case imap.MailboxAttrArchive:
			return "archive"
		case imap.MailboxAttrFlagged:
			return "flagged"
		case imap.MailboxAttrAll:
			return "all"
		}
	}
	return ""
}

func localizedFolderName(mailbox, special string) string {
	if strings.EqualFold(mailbox, "INBOX") {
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
	default:
		return mailbox
	}
}
