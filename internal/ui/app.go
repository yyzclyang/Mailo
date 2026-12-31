package ui

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"mailo/internal/mail"
	"mailo/internal/netx"
	"mailo/internal/platform/macos"
	"mailo/internal/render"
	"mailo/internal/sample"
	"mailo/internal/store"
	msync "mailo/internal/sync"
	"mailo/internal/webview"
)

type readerActionKind int

const (
	readerActionNone readerActionKind = iota
	readerActionClear
	readerActionShow
)

type pendingReaderAction struct {
	kind          readerActionKind
	gen           uint64
	key           sample.MessageKey
	rawHTML       string
	inlines       map[string]webview.Resource
	remotes       map[string]webview.Resource
	updateRemote  bool
	updateBlocked bool
	updateSnippet bool
	startDwell    bool
	dwellAccount  *store.AccountRecord
}

type sidebarEditKind int

const (
	sidebarEditNone sidebarEditKind = iota
	sidebarEditCreateGroup
	sidebarEditRenameGroup
	sidebarEditRenameAccount
)

type sidebarEditState struct {
	kind      sidebarEditKind
	targetID  string
	draft     string
	origName  string
	errMsg    string
	needFocus bool
}

// interruptedBodyLoad 记录因移除账户被中断或跳过的未缓存正文加载，
// 仅当移除失败且同一封邮件及同一加载代次仍处于选中状态时恢复加载。
type interruptedBodyLoad struct {
	key sample.MessageKey
	gen uint64
}

// seenSaveJob 表示一条已被界面接受、待按序持久化到本地 SQLite 的已读更改。
type seenSaveJob struct {
	id         store.MessageIdentity
	targetSeen bool
}

// PrototypeApp manages the Mailo native window, menu bar tray, application menu,
// isolated WebView reader, settings, sync engine, and layout persistence.
type PrototypeApp struct {
	mu                sync.Mutex
	state             *State
	prefsStore        *store.PrefsStore
	db                *store.DB
	secrets           macos.SecretStore
	dialer            *netx.Dialer
	oauthMgr          *mail.OAuthTokenManager
	syncEngine        *msync.Engine
	scheduler         *msync.Scheduler
	imgFetcher        *render.RemoteImageFetcher
	useSampleFallback bool
	settings          SettingsUIState
	win               *mygo.Window
	settingsWin       *mygo.Window
	tray              *mygo.Tray
	reader            *webview.Reader
	quitting          bool
	darkMode          bool
	windowActive      bool
	menuInstalled     bool
	stopWakeMonitor   func()
	stopNetMonitor    func()

	// Remote image fetch cancellation (revoked on email switch / pause / proxy change).
	remoteImgCancel  context.CancelFunc
	remoteImgGen     uint64
	remoteImgLoading bool

	// Bottom infinite-scroll pagination status (keyed by accountID + "\x00" + folderName).
	olderLoadingKey     string
	olderLoadingGen     uint64
	olderErrorKey       string
	olderErrorMsg       string
	olderWaitScrollGrow bool
	olderSettledMaxY    float32

	// Pane widths & collapse.
	sidebarWidth         float32
	sidebarDragOvershoot float32
	listWidth            float32
	autoCompact          bool

	// List & scroll handles.
	sidebarScroll          ui.ScrollState
	listState              ui.ListState
	listScroll             ui.ScrollState
	listScrollSnapshotY    float32
	listScrollSnapshotMaxY float32
	listSelected           int
	plainScroll            ui.ScrollState
	searchHandle           ui.Handle
	addEmailHandle         ui.Handle
	sidebarEditHandle      ui.Handle
	sidebarEdit            sidebarEditState

	// 侧栏文件夹、邮箱与分组拖拽状态及顺序落库代次控制（防旧快照覆盖、退出死锁与并发乱序落库）。
	folderDragCanceled          bool
	wasDraggingGroupedAcc       bool
	folderDropPreview           *FolderDropSpec
	accountDropPreview          *AccountDropSpec
	groupDropPreview            *GroupDropSpec
	accountGroupGen             uint64
	accountGroupInFlight        int
	accountGroupReloadNeeded    bool
	accountGroupReloadScheduled bool
	accountGroupMenuDirty       bool
	menuRefreshPending          bool
	pendingSelectAccountID      string
	accountGroupMu              sync.Mutex
	accountGroupQueue           []accountGroupSaveJob
	accountGroupSaving          bool
	accountGroupStopped         bool
	accountGroupIdle            chan struct{}
	deletingAccounts            map[string]bool
	deleteInterruptedBody       map[string]interruptedBodyLoad
	accountDeleteWG             sync.WaitGroup
	seenSaveQueue               []seenSaveJob
	seenSaveRunning             bool
	seenSaveIdle                chan struct{}
	folderOrderGen              map[string]uint64
	folderOrderPersistedGen     map[string]uint64
	folderOrderInFlight         map[string]int
	folderReloadPending         map[string]bool
	manualFolderSyncing         map[string]bool
	manualFolderResume          map[string]bool
	pendingListScrollReset      bool
	folderOrderMu               sync.Mutex
	folderOrderQueue            []folderOrderSaveJob
	folderOrderSaving           bool
	folderOrderStopped          bool
	folderOrderIdle             chan struct{}
	folderReloadWG              sync.WaitGroup
	saveFolderOrderFn           func(accountID, parentKey string, orderedNames []string) error
	onAfterLoadFoldersDB        func(accountID string)
	onAfterHistoryDB            func(accountID string)
	onAccountReloadStart        func(accountID string)
	trayRefreshPending          bool

	// 同账户缓存回读与历史增量刷新共享的串行/代次控制（防并发双读、历史旧快照覆盖新树及丢补刷）。
	accountLoadActive map[string]bool
	accountLoadDirty  map[string]bool
	accountLoadDone   map[string]chan struct{}
	accountRefreshGen map[string]uint64

	// 所有 WebView Clear/Show 统一收口到主线程执行，后台协程仅登记待执行动作并触发 Invalidate，杜绝与 MyGo 主线程互等死锁。
	pendingReaderAction *pendingReaderAction
	onFlushReaderAction func(pendingReaderAction)

	// Cached SQLite FTS search results (queried asynchronously with debounce outside a.mu so UI frames never block on disk I/O).
	listDataGen         uint64
	searchInputBuf      string
	searchCacheKey      string
	searchCacheData     []*sample.Email
	searchInFlightKey   string
	searchFailedKey     string
	searchGen           uint64
	searchDebounceTimer *time.Timer
	searchWG            sync.WaitGroup

	// 500ms dwell timer for marking read (dwellDuration 可在测试中覆写以加速验证).
	dwellTimer    *time.Timer
	dwellGen      uint64
	dwellDuration time.Duration
	htmlDwellGen  uint64
	htmlDwellAcc  *store.AccountRecord

	// Pending toast message from non-view callbacks.
	pendingToast string

	// 验证码内存冲突记录（不存号码）与最近一次复制成功的单槽位对勾反馈。
	codeConflictKeys   map[sample.MessageKey]bool
	copiedCodeTarget   codeFeedbackTarget
	copiedCodeSeq      uint64
	copiedCodeDuration time.Duration
	writeClipboardFn   func(code string) error
}

// NewPrototypeApp builds a PrototypeApp backed by prefsStore (without account DB, for prototype tests).
func NewPrototypeApp(prefsStore *store.PrefsStore) *PrototypeApp {
	return NewApp(prefsStore, nil, macos.NewMemorySecretStore(), netx.NewDialer())
}

// 为应用注入数据库、凭据存储和网络连接器。
func NewApp(prefsStore *store.PrefsStore, db *store.DB, secrets macos.SecretStore, dialer *netx.Dialer) *PrototypeApp {
	prefs, _ := prefsStore.Load()
	st := NewPrototypeState(prefs)
	app := &PrototypeApp{
		state:                   st,
		prefsStore:              prefsStore,
		db:                      db,
		secrets:                 secrets,
		dialer:                  dialer,
		useSampleFallback:       true,
		settings:                newSettingsUIState(),
		sidebarWidth:            float32(prefs.SidebarWidth),
		listWidth:               float32(prefs.ListWidth),
		listSelected:            -1,
		windowActive:            true,
		deletingAccounts:        make(map[string]bool),
		folderOrderGen:          make(map[string]uint64),
		folderOrderPersistedGen: make(map[string]uint64),
		folderOrderInFlight:     make(map[string]int),
		folderReloadPending:     make(map[string]bool),
		manualFolderSyncing:     make(map[string]bool),
		manualFolderResume:      make(map[string]bool),
		accountLoadActive:       make(map[string]bool),
		accountLoadDirty:        make(map[string]bool),
		accountLoadDone:         make(map[string]chan struct{}),
		accountRefreshGen:       make(map[string]uint64),
	}
	if db != nil {
		// Production mode (Milestone 5): remove sample accounts; empty DB shows clean onboarding state.
		app.useSampleFallback = false
		app.state.Groups = nil
		app.state.Accounts = nil
		app.state.SelectedAccountID = ""
		app.state.SelectedFolder = ""
		app.initSyncComponents()
		app.ReloadAccountsFromDB()
		app.mu.Lock()
		accountIDs := make([]string, 0, len(app.state.Accounts))
		for _, acc := range app.state.Accounts {
			accountIDs = append(accountIDs, acc.ID)
		}
		app.mu.Unlock()
		for _, id := range accountIDs {
			app.loadCachedAccountView(id)
		}
		app.loadNetworkFormFromDB()
	} else {
		app.initSyncComponents()
	}
	return app
}

// Setup configures MyGo application hooks before App.Run().
func (a *PrototypeApp) Setup() error {
	if err := webview.RegisterScheme(); err != nil {
		return err
	}

	mygo.App.SetName("Mailo")
	mygo.App.SetActivationPolicy(mygo.ActivationPolicyRegular)
	applyMyGoThemeSource(a.state.Prefs.ThemeMode)
	if a.scheduler != nil {
		stopWake := mygo.Power.OnResume(a.scheduler.NotifyWakeOrNetworkRecovery)
		stopNet := macos.StartNetworkMonitor(2*time.Second, a.scheduler.NotifyWakeOrNetworkRecovery)
		a.mu.Lock()
		a.stopWakeMonitor = stopWake
		a.stopNetMonitor = stopNet
		a.mu.Unlock()
		mygo.App.OnWillQuit(func(*mygo.QuitEvent) {
			a.stopPowerAndNetworkMonitors()
		})
	}

	mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) {
		a.stopPowerAndNetworkMonitors()
		a.mu.Lock()
		a.quitting = true
		a.cancelAddTestLocked()
		saving := a.settings.AddSaving
		if saving != nil && a.settings.AddCancel != nil {
			a.settings.AddCancel()
		}
		a.cancelDwellLocked()
		a.cancelRemoteImageFetchLocked()
		a.cancelSearchLocked()
		a.clearAllVerificationCodeStateLocked()
		sw := a.settingsWin
		a.settingsWin = nil
		a.mu.Unlock()
		if saving != nil {
			<-saving
		}
		if sw != nil {
			sw.Close()
		}
		if a.scheduler != nil {
			a.scheduler.Stop()
		}
		a.waitAccountDeletes()
		a.waitSeenSaves()
		if a.scheduler != nil {
			a.scheduler.FlushBeforeQuit(2 * time.Second)
		}
		a.waitAccountGroupSaves()
		a.stopFolderOrderSaves()
		a.waitFolderOrderReloads()
		a.searchWG.Wait()
		a.savePrefs()
	})
	mygo.App.OnWillQuit(func(*mygo.QuitEvent) {
		if a.tray != nil {
			a.tray.Destroy()
		}
		if a.reader != nil {
			a.reader.Destroy()
		}
	})
	mygo.App.OnWindowAllClosed(func() {
		// Keep Mailo resident in the menu bar when the main window is hidden.
	})
	mygo.App.OnActivate(func(hasVisibleWindows bool) {
		if !hasVisibleWindows {
			a.ShowMainWindow()
		}
	})
	mygo.App.WhenReady(a.onReady)
	return nil
}

func (a *PrototypeApp) onReady() {
	a.mu.Lock()
	a.menuInstalled = true
	a.mu.Unlock()
	a.installAppMenu()
	a.setupTray()

	prefs := a.state.Prefs
	winOpts := mygo.WindowOptions{
		Title:                "Mailo",
		Width:                prefs.WindowWidth,
		Height:               prefs.WindowHeight,
		MinWidth:             store.MinWindowWidth,
		MinHeight:            store.MinWindowHeight,
		TitleBarStyle:        mygo.TitleBarHidden,
		TrafficLightPosition: &mygo.Point{X: 16, Y: 15},
		Vibrancy:             mygo.VibrancyUnderWindow,
		Transparent:          true,
		BackgroundColor:      "light-dark(#ecf1f4, #211e21)",
		Content:              ui.View(a.view),
	}
	if prefs.WindowX != nil && prefs.WindowY != nil {
		winOpts.Position = &mygo.Point{X: *prefs.WindowX, Y: *prefs.WindowY}
	}

	win := mygo.NewWindow(winOpts)
	a.mu.Lock()
	a.win = win
	a.mu.Unlock()

	reader, err := webview.NewReader(
		win,
		func(opened string) {
			a.setToast("已在系统浏览器打开链接")
		},
		func(blocked string) {
			a.setToast("已拦截不安全链接或自动跳转")
		},
	)
	if err == nil {
		a.mu.Lock()
		a.reader = reader
		a.mu.Unlock()
	} else {
		log.Printf("mailo/ui: initialize isolated webview reader failed: %v", err)
		a.setToast("邮件渲染视图初始化失败，将降级为纯文本展示")
	}

	a.win.OnClose(func(e *mygo.CloseEvent) {
		a.mu.Lock()
		quitting := a.quitting
		a.mu.Unlock()
		if !quitting {
			e.PreventDefault()
			a.HideToMenuBar()
		}
	})
	a.win.OnBlur(func() {
		a.mu.Lock()
		a.windowActive = false
		a.cancelDwellLocked()
		a.mu.Unlock()
	})
	a.win.OnFocus(func() {
		a.mu.Lock()
		a.windowActive = true
		a.maybeRestartDwellOnFocusLocked()
		a.mu.Unlock()
	})
	a.win.OnMove(func() { a.savePrefs() })
	a.win.OnResize(func() {
		b := a.win.Bounds()
		a.mu.Lock()
		a.autoCompact = b.Width > 0 && b.Width < 860
		a.mu.Unlock()
		a.savePrefs()
	})

	a.refreshTray()
	a.startBackgroundScheduler()
	a.win.Invalidate()
}

// showMainWindowOnMain 在主线程同步恢复主窗口与 Dock 图标，避免异步排队覆盖后续弹出的设置窗口。
func (a *PrototypeApp) showMainWindowOnMain() {
	a.mu.Lock()
	w := a.win
	q := a.quitting
	a.mu.Unlock()
	if w == nil || q {
		return
	}
	mygo.App.SetActivationPolicy(mygo.ActivationPolicyRegular)
	w.Show()
	w.Focus()
	mygo.App.Focus()
	w.Invalidate()
}

// ShowMainWindow restores the Dock icon and brings the main window to the foreground.
// Safe to call from any goroutine (including the single-instance activation socket).
func (a *PrototypeApp) ShowMainWindow() {
	a.mu.Lock()
	win := a.win
	quitting := a.quitting
	a.mu.Unlock()
	if win == nil || quitting {
		return
	}
	a.postMainAsync(a.showMainWindowOnMain)
}

// HideToMenuBar hides the main window and Dock icon while keeping the menu bar tray active.
func (a *PrototypeApp) HideToMenuBar() {
	a.savePrefs()
	a.mu.Lock()
	a.windowActive = false
	a.cancelDwellLocked()
	a.mu.Unlock()
	if a.win != nil {
		a.win.Hide()
	}
	mygo.App.SetActivationPolicy(mygo.ActivationPolicyAccessory)
}

type appMenuAccountSnap struct {
	ID    string
	Label string
}

func (a *PrototypeApp) buildAppMenuItems() []*mygo.MenuItem {
	a.mu.Lock()
	accounts := make([]appMenuAccountSnap, 0, len(a.state.Accounts))
	for _, acc := range a.state.Accounts {
		if acc == nil {
			continue
		}
		accounts = append(accounts, appMenuAccountSnap{
			ID:    acc.ID,
			Label: acc.Label(),
		})
	}
	a.mu.Unlock()

	mailSubmenu := []*mygo.MenuItem{
		{
			Label:       "刷新当前账户",
			Accelerator: "CmdOrCtrl+R",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				a.triggerRefreshCurrent()
			},
		},
		{
			Label:       "聚焦搜索",
			Accelerator: "CmdOrCtrl+F",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				a.focusSearch()
			},
		},
		{
			Label:       "切换已读/未读",
			Accelerator: "CmdOrCtrl+Shift+U",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				a.triggerToggleRead()
			},
		},
	}

	if len(accounts) > 0 {
		mailSubmenu = append(mailSubmenu, mygo.Separator())
		for i, acc := range accounts {
			accID := acc.ID
			accel := ""
			if i < 9 {
				accel = fmt.Sprintf("CmdOrCtrl+%d", i+1)
			}
			mailSubmenu = append(mailSubmenu, &mygo.MenuItem{
				Label:       fmt.Sprintf("切换到 %s", acc.Label),
				Accelerator: accel,
				Click: func(*mygo.MenuItem, *mygo.Window) {
					a.ShowMainWindow()
					a.switchAccountByID(accID)
				},
			})
		}
	}

	return []*mygo.MenuItem{
		{
			Label: "Mailo",
			Submenu: []*mygo.MenuItem{
				{Label: "关于 Mailo", Role: mygo.RoleAbout},
				mygo.Separator(),
				{
					Label:       "设置…",
					Accelerator: "CmdOrCtrl+,",
					Click: func(*mygo.MenuItem, *mygo.Window) {
						a.openSettings()
					},
				},
				{
					Label: "添加账户…",
					Click: func(*mygo.MenuItem, *mygo.Window) {
						a.ShowMainWindow()
						a.openAddAccount()
					},
				},
				mygo.Separator(),
				{
					Label:       "退出 Mailo",
					Accelerator: "CmdOrCtrl+Q",
					Click: func(*mygo.MenuItem, *mygo.Window) {
						mygo.App.Quit()
					},
				},
			},
		},
		{
			Label: "文件",
			Submenu: []*mygo.MenuItem{
				{
					Label:       "关闭窗口",
					Accelerator: "CmdOrCtrl+W",
					Click: func(_ *mygo.MenuItem, w *mygo.Window) {
						if a.isSettingsWindow(w) {
							a.closeSettingsWindow()
							return
						}
						a.HideToMenuBar()
					},
				},
			},
		},
		{
			Label: "编辑",
			Submenu: []*mygo.MenuItem{
				{Label: "撤销", Role: mygo.RoleUndo},
				{Label: "重做", Role: mygo.RoleRedo},
				mygo.Separator(),
				{Label: "剪切", Role: mygo.RoleCut},
				{Label: "拷贝", Role: mygo.RoleCopy},
				{Label: "粘贴", Role: mygo.RolePaste},
				{Label: "全选", Role: mygo.RoleSelectAll},
			},
		},
		{
			Label:   "邮件",
			Submenu: mailSubmenu,
		},
		{
			Label: "窗口",
			Submenu: []*mygo.MenuItem{
				{Label: "最小化", Role: mygo.RoleMinimize},
				{Label: "缩放", Role: mygo.RoleZoom},
			},
		},
	}
}

// postMainAsync 通过窗口 Update 将回调异步投递到主线程；退出态或无窗口时返回 false。
func (a *PrototypeApp) postMainAsync(fn func()) bool {
	a.mu.Lock()
	if a.quitting {
		a.mu.Unlock()
		return false
	}
	w := a.win
	if w == nil {
		w = a.settingsWin
	}
	a.mu.Unlock()
	if w == nil {
		return false
	}
	w.Update(func() {
		a.mu.Lock()
		quitting := a.quitting
		a.mu.Unlock()
		if quitting {
			return
		}
		fn()
	})
	return true
}

func (a *PrototypeApp) installAppMenu() {
	a.mu.Lock()
	ready := a.menuInstalled && !a.quitting
	a.mu.Unlock()
	if !ready {
		return
	}
	mygo.App.SetMenu(mygo.NewMenu(a.buildAppMenuItems()))
}

// scheduleAppMenuRefresh 通过主线程异步投递合并重建「邮件」应用菜单，避免后台读账户状态与退出互等。
func (a *PrototypeApp) scheduleAppMenuRefresh() {
	a.mu.Lock()
	if a.quitting || !a.menuInstalled || a.menuRefreshPending {
		a.mu.Unlock()
		return
	}
	a.menuRefreshPending = true
	a.mu.Unlock()

	if a.postMainAsync(func() {
		a.mu.Lock()
		a.menuRefreshPending = false
		ready := a.menuInstalled && !a.quitting
		a.mu.Unlock()
		if !ready {
			return
		}
		a.installAppMenu()
	}) {
		return
	}

	// postMainAsync 失败（无窗口/退出中）时绝不在后台协程直接调用 SetMenu，避免与主线程退出互等死锁。
	a.mu.Lock()
	a.menuRefreshPending = false
	a.mu.Unlock()
}

func (a *PrototypeApp) setupTray() {
	tray, err := mygo.NewTray(mygo.TrayOptions{
		Icon:           trayMonogramPNG(),
		IconIsTemplate: true,
		ToolTip:        "Mailo",
	})
	if err != nil {
		return
	}
	a.mu.Lock()
	a.tray = tray
	a.mu.Unlock()
	a.refreshTray()
}

type trayAccountSnap struct {
	ID               string
	GroupID          string
	Label            string
	Enabled          bool
	InboxUnread      int
	InboxUnreadKnown bool
}

type trayGroupSnap struct {
	ID       string
	Name     string
	Accounts []trayAccountSnap
}

// refreshTray 通过主线程异步投递合并刷新菜单栏，避免后台协程调用 Tray.SetTitle/SetMenu
// 触发 onMain 同步等待主线程并在 OnBeforeQuit 时形成 AB-BA 死锁。
func (a *PrototypeApp) refreshTray() {
	a.mu.Lock()
	if a.quitting || a.tray == nil || a.trayRefreshPending {
		a.mu.Unlock()
		return
	}
	a.trayRefreshPending = true
	a.mu.Unlock()

	if !a.postMainAsync(func() {
		a.mu.Lock()
		a.trayRefreshPending = false
		ready := !a.quitting && a.tray != nil
		a.mu.Unlock()
		if !ready {
			return
		}
		a.applyTrayRefresh()
	}) {
		a.mu.Lock()
		a.trayRefreshPending = false
		a.mu.Unlock()
	}
}

func (a *PrototypeApp) cancelSearchLocked() {
	a.searchGen++
	a.searchInFlightKey = ""
	if a.searchDebounceTimer != nil {
		a.searchDebounceTimer.Stop()
		a.searchDebounceTimer = nil
	}
}

func (a *PrototypeApp) applyTrayRefresh() {
	if a.tray == nil {
		return
	}
	a.mu.Lock()
	if a.quitting {
		a.mu.Unlock()
		return
	}
	total := a.state.MenuBarUnreadTotal()
	groups, ungrouped := a.snapshotTrayAccountsLocked()
	a.mu.Unlock()

	if total > 0 {
		a.tray.SetTitle(fmt.Sprintf("%d", total))
	} else {
		a.tray.SetTitle("")
	}
	a.tray.SetMenu(mygo.NewMenu(a.buildTrayMenuItems(groups, ungrouped)))
}

func (a *PrototypeApp) snapshotTrayAccountsLocked() ([]trayGroupSnap, []trayAccountSnap) {
	groupIndex := make(map[string]int, len(a.state.Groups))
	groupSnaps := make([]trayGroupSnap, 0, len(a.state.Groups))
	for _, g := range a.state.Groups {
		if g == nil {
			continue
		}
		groupIndex[g.ID] = len(groupSnaps)
		groupSnaps = append(groupSnaps, trayGroupSnap{
			ID:   g.ID,
			Name: g.Name,
		})
	}
	var ungrouped []trayAccountSnap
	for _, acc := range a.state.Accounts {
		if acc == nil {
			continue
		}
		unread := 0
		unreadKnown := false
		if inbox := acc.Inbox(); inbox != nil {
			unread = inbox.UnreadCount
			unreadKnown = inbox.UnreadKnown
		}
		snap := trayAccountSnap{
			ID:               acc.ID,
			GroupID:          acc.GroupID,
			Label:            acc.Label(),
			Enabled:          acc.Enabled,
			InboxUnread:      unread,
			InboxUnreadKnown: unreadKnown,
		}
		if idx, ok := groupIndex[acc.GroupID]; ok {
			groupSnaps[idx].Accounts = append(groupSnaps[idx].Accounts, snap)
		} else {
			ungrouped = append(ungrouped, snap)
		}
	}
	return groupSnaps, ungrouped
}

func (a *PrototypeApp) buildTrayMenuItems(groupSnaps []trayGroupSnap, ungrouped []trayAccountSnap) []*mygo.MenuItem {
	items := []*mygo.MenuItem{
		{
			Label: "打开 Mailo",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				a.ShowMainWindow()
			},
		},
	}

	buildAccountItem := func(acc trayAccountSnap) *mygo.MenuItem {
		accID := acc.ID
		label := acc.Label
		if !acc.Enabled {
			label = fmt.Sprintf("%s（已暂停）", label)
		} else if acc.InboxUnreadKnown && acc.InboxUnread > 0 {
			label = fmt.Sprintf("%s  (%d)", label, acc.InboxUnread)
		}
		return &mygo.MenuItem{
			Label: label,
			Click: func(*mygo.MenuItem, *mygo.Window) {
				a.mu.Lock()
				changed := a.state.SelectAccount(accID)
				if changed {
					a.resetListScrollLocked()
					a.cancelDwellLocked()
					a.cancelRemoteImageFetchLocked()
				}
				dark := a.darkMode
				a.mu.Unlock()
				if changed {
					a.clearReader(dark)
				}
				a.ShowMainWindow()
			},
		}
	}

	// 跳过空分组；非空分组按侧栏顺序连续列为原生二级菜单，未分组始终平铺在下方。
	visibleGroups := make([]trayGroupSnap, 0, len(groupSnaps))
	for _, g := range groupSnaps {
		if len(g.Accounts) > 0 {
			visibleGroups = append(visibleGroups, g)
		}
	}
	if len(visibleGroups) > 0 || len(ungrouped) > 0 {
		items = append(items, mygo.Separator())
		for _, vg := range visibleGroups {
			unread := 0
			sub := make([]*mygo.MenuItem, 0, len(vg.Accounts))
			for _, acc := range vg.Accounts {
				if acc.Enabled && acc.InboxUnreadKnown && acc.InboxUnread > 0 {
					unread += acc.InboxUnread
				}
				sub = append(sub, buildAccountItem(acc))
			}
			label := vg.Name
			if unread > 0 {
				label = fmt.Sprintf("%s  (%d)", label, unread)
			}
			items = append(items, &mygo.MenuItem{
				Label:   label,
				Submenu: sub,
			})
		}
		if len(ungrouped) > 0 {
			if len(visibleGroups) > 0 {
				items = append(items, mygo.Separator())
			}
			for _, acc := range ungrouped {
				items = append(items, buildAccountItem(acc))
			}
		}
	}

	items = append(items,
		mygo.Separator(),
		&mygo.MenuItem{
			Label: "同步所有已启用账户",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				if a.scheduler != nil && !a.useSampleFallback {
					a.db.RetryCredentialUnlock()
					a.scheduler.RefreshAllEnabled()
					a.setToast("已触发所有已启用账户同步")
				} else {
					a.setToast("已触发所有已启用账户同步（样例模式）")
				}
			},
		},
		&mygo.MenuItem{
			Label: "设置…",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				a.showMainWindowOnMain()
				a.openSettings()
			},
		},
		mygo.Separator(),
		&mygo.MenuItem{
			Label: "退出 Mailo",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				mygo.App.Quit()
			},
		},
	)

	return items
}

func (a *PrototypeApp) stopPowerAndNetworkMonitors() {
	a.mu.Lock()
	stopNet := a.stopNetMonitor
	stopWake := a.stopWakeMonitor
	a.stopNetMonitor = nil
	a.stopWakeMonitor = nil
	a.mu.Unlock()
	if stopNet != nil {
		stopNet()
	}
	if stopWake != nil {
		stopWake()
	}
}

func (a *PrototypeApp) savePrefs() {
	if a.prefsStore == nil {
		return
	}
	a.mu.Lock()
	win := a.win
	sw := int(a.sidebarWidth)
	lw := int(a.listWidth)
	a.mu.Unlock()

	var (
		hasBounds bool
		bx, by    int
		bw, bh    int
	)
	if win != nil {
		b := win.Bounds()
		if b.Width >= store.MinWindowWidth && b.Height >= store.MinWindowHeight {
			hasBounds = true
			bx, by, bw, bh = b.X, b.Y, b.Width, b.Height
		}
	}

	// 仅回写窗口几何与栏宽，避免覆盖期间并发修改的 ThemeMode / SidebarCollapsed 等偏好字段。
	a.mu.Lock()
	a.state.Prefs.SidebarWidth = sw
	a.state.Prefs.ListWidth = lw
	if hasBounds {
		x, y := bx, by
		a.state.Prefs.WindowX = &x
		a.state.Prefs.WindowY = &y
		a.state.Prefs.WindowWidth = bw
		a.state.Prefs.WindowHeight = bh
	}
	p := a.state.Prefs
	a.mu.Unlock()
	_ = a.prefsStore.Save(p)
}

func (a *PrototypeApp) resetListScrollLocked() {
	a.listSelected = -1
	a.listScroll.Y = 0
	a.listScroll.MaxY = 0
	a.listScrollSnapshotY = 0
	a.listScrollSnapshotMaxY = 0
	a.olderErrorKey = ""
	a.olderErrorMsg = ""
	a.olderWaitScrollGrow = false
	a.olderSettledMaxY = 0
}

func (a *PrototypeApp) switchAccountByID(accountID string) {
	a.mu.Lock()
	changed := a.state.SelectAccount(accountID)
	if changed {
		a.resetListScrollLocked()
		a.cancelDwellLocked()
		a.cancelRemoteImageFetchLocked()
	}
	dark := a.darkMode
	a.mu.Unlock()
	if changed {
		a.clearReader(dark)
		a.invalidate()
	}
}

func (a *PrototypeApp) switchAccountByIndex(idx int) {
	a.mu.Lock()
	changed := a.state.SelectAccountByIndex(idx)
	if changed {
		a.resetListScrollLocked()
		a.cancelDwellLocked()
		a.cancelRemoteImageFetchLocked()
	}
	dark := a.darkMode
	a.mu.Unlock()
	if changed {
		a.clearReader(dark)
		a.invalidate()
	}
}

func (a *PrototypeApp) triggerRefreshCurrent() {
	a.mu.Lock()
	acc := a.state.CurrentAccount()
	folder := a.state.CurrentFolder()
	useSample := a.useSampleFallback
	if acc == nil || !acc.Enabled || a.deletingAccounts[acc.ID] {
		a.mu.Unlock()
		return
	}
	accID, accLabel := acc.ID, acc.Label()
	folderName := "INBOX"
	if folder != nil {
		folderName = folder.Name
	}
	a.mu.Unlock()
	if !useSample && a.syncEngine != nil {
		a.db.RetryCredentialUnlock()
		a.syncAccountManualWithOptions(accID, folderName, true)
		a.setToast(fmt.Sprintf("正在刷新 %s…", accLabel))
		return
	}
	a.setToast(fmt.Sprintf("已刷新 %s（样例模式）", accLabel))
}

func (a *PrototypeApp) triggerToggleRead() {
	a.mu.Lock()
	acc := a.state.CurrentAccount()
	if a.quitting || acc == nil || a.deletingAccounts[acc.ID] {
		a.mu.Unlock()
		return
	}
	m := a.state.SelectedEmail()
	changed := a.state.ToggleSelectedRead()
	if changed && m != nil {
		a.listDataGen++
		a.cancelDwellLocked()
		// 手动切回未读后取消本代阅读的自动标已读资格，防止之后切窗聚焦或开关弹窗违背意愿自动标回已读。
		if m.Unread {
			a.state.BodyReadyGen = 0
		}
		a.enqueueAcceptedSeenLocked(store.MessageIdentity{
			AccountID:   m.Key.AccountID,
			FolderName:  m.Key.FolderName,
			UIDValidity: m.Key.UIDValidity,
			UID:         m.Key.UID,
		}, !m.Unread)
	}
	a.mu.Unlock()
	if !changed {
		return
	}
	a.refreshTray()
	a.invalidate()
}

// recordDeleteInterruptedBodyLocked 登记因移除账户被跳过或中断的未缓存正文加载，
// 仅在未退出且该账户处于移除中、原账户已启用时记录，供移除失败后精确恢复。
func (a *PrototypeApp) recordDeleteInterruptedBodyLocked(accountID string, key sample.MessageKey, gen uint64, accountEnabled bool) {
	if a.quitting || !accountEnabled || !a.deletingAccounts[accountID] {
		return
	}
	if a.deleteInterruptedBody == nil {
		a.deleteInterruptedBody = make(map[string]interruptedBodyLoad)
	}
	a.deleteInterruptedBody[accountID] = interruptedBodyLoad{
		key: key,
		gen: gen,
	}
}

func (a *PrototypeApp) focusSearch() {
	a.searchHandle.Focus()
	a.invalidate()
}

func (a *PrototypeApp) openSettings() {
	a.mu.Lock()
	if a.settings.AddSaving != nil {
		a.mu.Unlock()
		return
	}
	a.settings.AddOpen = false
	a.cancelAddTestLocked()
	a.state.SettingsOpen = true
	existing := a.settingsWin
	hasMain := a.win != nil
	a.mu.Unlock()

	a.loadNetworkFormFromDB()
	a.refreshCacheSummary()

	if !hasMain {
		return
	}
	if existing != nil {
		mygo.App.SetActivationPolicy(mygo.ActivationPolicyRegular)
		existing.Show()
		existing.Focus()
		mygo.App.Focus()
		existing.Invalidate()
		return
	}

	sw := mygo.NewWindow(mygo.WindowOptions{
		Title:                "设置",
		Width:                760,
		Height:               520,
		TitleBarStyle:        mygo.TitleBarHidden,
		TrafficLightPosition: &mygo.Point{X: 16, Y: 16},
		DisableResize:        true,
		DisableMinimize:      true,
		DisableMaximize:      true,
		DisableFullScreen:    true,
		Vibrancy:             mygo.VibrancySidebar,
		Transparent:          true,
		BackgroundColor:      "light-dark(#ecf1f4, #211e21)",
		Content:              ui.View(a.settingsWindowView),
	})
	sw.OnClose(func(*mygo.CloseEvent) {
		a.mu.Lock()
		if a.settingsWin == sw {
			a.settingsWin = nil
		}
		a.state.SettingsOpen = false
		a.clearSettingsAccountDetailLocked()
		a.clearSettingsDeleteErrorsLocked()
		a.settings.GlobalPass = ""
		a.settings.GlobalPassTouched = false
		a.cancelAddTestLocked()
		a.mu.Unlock()
		a.invalidate()
	})

	a.mu.Lock()
	a.settingsWin = sw
	a.mu.Unlock()
	mygo.App.SetActivationPolicy(mygo.ActivationPolicyRegular)
	sw.Show()
	sw.Focus()
	mygo.App.Focus()
}

func (a *PrototypeApp) isSettingsWindow(w *mygo.Window) bool {
	if w == nil {
		return false
	}
	a.mu.Lock()
	sw := a.settingsWin
	a.mu.Unlock()
	return sw != nil && sw == w
}

func (a *PrototypeApp) closeSettingsWindow() {
	a.mu.Lock()
	sw := a.settingsWin
	a.settingsWin = nil
	a.state.SettingsOpen = false
	a.clearSettingsAccountDetailLocked()
	a.clearSettingsDeleteErrorsLocked()
	a.settings.GlobalPass = ""
	a.settings.GlobalPassTouched = false
	a.cancelAddTestLocked()
	a.mu.Unlock()
	if sw != nil {
		sw.Close()
	}
	a.invalidate()
}

func (a *PrototypeApp) openAddAccount() {
	a.openAddAccountWithGroup("")
}

func (a *PrototypeApp) openAddAccountWithGroup(groupID string) {
	a.mu.Lock()
	if a.settings.AddSaving != nil {
		a.mu.Unlock()
		return
	}
	// 打开「添加账户」弹窗会遮挡正文，立即取消自动已读计时以遵守“前台连续显示半秒”约束。
	a.cancelDwellLocked()
	sw := a.settingsWin
	a.settingsWin = nil
	a.state.SettingsOpen = false
	a.clearSettingsAccountDetailLocked()
	a.clearSettingsDeleteErrorsLocked()
	a.settings.GlobalPass = ""
	a.settings.GlobalPassTouched = false
	a.cancelAddTestLocked()
	a.settings.AddOpen = true
	a.settings.ReauthID = ""
	a.settings.ReauthOAuth = false
	a.resetAddCredentialsLocked()
	a.settings.AddGroupID = groupID
	a.settings.AddCustomName = ""
	a.settings.AddCustomURL = ""
	a.settings.AddStep = "email"
	a.settings.AddShowProviders = false
	a.settings.AddHelpOpen = false
	a.mu.Unlock()
	if sw != nil {
		sw.Close()
	}
	a.ShowMainWindow()
	a.invalidate()
}

func (a *PrototypeApp) setToast(msg string) {
	a.mu.Lock()
	a.pendingToast = msg
	a.mu.Unlock()
	a.invalidate()
}

func applyMyGoThemeSource(mode string) {
	switch store.NormalizeThemeMode(mode) {
	case store.ThemeLight:
		mygo.Theme.SetSource(mygo.ThemeLight)
	case store.ThemeDark:
		mygo.Theme.SetSource(mygo.ThemeDark)
	default:
		mygo.Theme.SetSource(mygo.ThemeSystem)
	}
}

// SetThemeMode switches Mailo's appearance ("system" | "light" | "dark"), syncs native macOS
// vibrancy & menus via mygo.Theme.SetSource when the desktop window is active, re-renders the
// isolated WebView, and persists to prefs.
func (a *PrototypeApp) SetThemeMode(mode string) {
	mode = store.NormalizeThemeMode(mode)
	a.mu.Lock()
	a.state.Prefs.ThemeMode = mode
	hasWin := a.win != nil
	a.mu.Unlock()
	if hasWin {
		applyMyGoThemeSource(mode)
	}
	a.savePrefs()
	a.invalidate()
}

func nextThemeMode(cur string) string {
	switch store.NormalizeThemeMode(cur) {
	case store.ThemeSystem:
		return store.ThemeLight
	case store.ThemeLight:
		return store.ThemeDark
	default:
		return store.ThemeSystem
	}
}

func (a *PrototypeApp) invalidate() {
	a.mu.Lock()
	win := a.win
	sw := a.settingsWin
	a.mu.Unlock()
	if win != nil {
		win.Invalidate()
	}
	if sw != nil {
		sw.Invalidate()
	}
}

func (a *PrototypeApp) cancelDwellLocked() {
	a.htmlDwellGen = 0
	a.htmlDwellAcc = nil
	if a.dwellTimer != nil {
		a.dwellTimer.Stop()
		a.dwellTimer = nil
	}
	a.dwellGen++
}

func (a *PrototypeApp) selectEmail(m *sample.Email) {
	a.mu.Lock()
	a.cancelDwellLocked()
	a.cancelRemoteImageFetchLocked()
	a.clearReaderCodeFeedbackLocked()
	gen := a.state.BeginSelectEmail(m)
	acc := a.state.CurrentAccount()
	deleting := acc != nil && a.deletingAccounts[acc.ID]
	dark := a.darkMode
	useSample := a.useSampleFallback
	a.mu.Unlock()

	a.clearReader(dark)
	a.plainScroll.Y = 0
	if m == nil {
		a.invalidate()
		return
	}

	// 暂停或移除期间只显示已缓存的正文，避免重新发起连接；
	// 移除期间跳过的已启用账户未缓存正文记录身份与代次，供移除失败后精确恢复。
	if acc != nil && (!acc.Enabled || deleting) && !m.BodyCached {
		a.mu.Lock()
		if a.state.CanCommitBody(gen, m.Key) {
			a.state.BodyLoading = false
			a.state.BodyHTMLMode = false
			a.state.BodyPlainText = ""
			if deleting {
				a.recordDeleteInterruptedBodyLocked(acc.ID, m.Key, gen, acc.Enabled)
			}
		}
		a.mu.Unlock()
		a.invalidate()
		return
	}

	if !useSample && a.syncEngine != nil {
		a.loadRealBodyAsync(m, gen)
		return
	}

	loadFn := func(onUIThread bool) {
		if m.SimulatedDelayMs > 0 && !m.BodyCached {
			time.Sleep(time.Duration(m.SimulatedDelayMs) * time.Millisecond)
		}

		// 在持有界面锁之外读取样例内容并识别验证码，避免扫描占用锁。
		a.mu.Lock()
		subjSnap := m.Subject
		htmlSnap := m.HTML
		plainSnap := m.PlainText
		a.mu.Unlock()
		useHTML := strings.TrimSpace(htmlSnap) != ""
		codeRes, codeConflict := computeEmailBodyVerificationCode(subjSnap, useHTML, htmlSnap, plainSnap)

		a.mu.Lock()
		if !a.state.CanCommitBody(gen, m.Key) {
			// Stale response after user switched account/folder/email: discard!
			a.mu.Unlock()
			return
		}
		m.BodyCached = true
		a.state.BodyLoading = false
		a.state.BodyHTMLMode = useHTML
		a.state.BodyCodeResult = codeRes
		a.state.BodyCodeConflict = codeConflict
		enabled := acc != nil && acc.Enabled && !a.deletingAccounts[acc.ID]
		active := a.windowActive && !a.settings.AddOpen
		if useHTML {
			a.state.BodyPlainText = plainSnap
			a.state.BodyHTML = htmlSnap
			a.state.BodyInlines = m.InlineResources
			a.queueReaderShowLocked(pendingReaderAction{
				kind:          readerActionShow,
				gen:           gen,
				key:           m.Key,
				rawHTML:       htmlSnap,
				inlines:       m.InlineResources,
				updateRemote:  true,
				updateSnippet: true,
				startDwell:    enabled && m.Unread,
			})
		} else {
			a.state.BodyPlainText = plainSnap
			a.state.BodyReadyGen = gen
			a.state.BodyCodeReadyGen = gen
			if codeConflict {
				a.markVerificationCodeConflictLocked(m.Key)
			}
			if enabled && active && m.Unread {
				a.startDwellMarkReadLocked(nil, m, gen)
			}
		}
		a.mu.Unlock()

		if useHTML && onUIThread {
			a.flushPendingReaderOnUI()
		}

		a.invalidate()
	}

	if m.SimulatedDelayMs > 0 && !m.BodyCached {
		go loadFn(false)
	} else {
		loadFn(true)
	}
}

func (a *PrototypeApp) pageDownBody() {
	a.mu.Lock()
	htmlMode := a.state.BodyHTMLMode
	a.mu.Unlock()

	if htmlMode {
		if a.reader != nil {
			a.reader.PageDown()
		}
		return
	}
	nextY := a.plainScroll.Y + 360
	if nextY > a.plainScroll.MaxY {
		nextY = a.plainScroll.MaxY
	}
	a.plainScroll.ScrollTo(0, nextY, ui.Smooth)
}

func (a *PrototypeApp) saveAttachment(att sample.Attachment) {
	safeName := render.SanitizeFilename(att.Filename)
	home, _ := os.UserHomeDir()
	defaultPath := safeName
	if home != "" {
		defaultPath = filepath.Join(home, "Downloads", safeName)
	}
	go func() {
		dst, err := mygo.Dialog.Save(mygo.SaveDialogOptions{
			Parent:      a.win,
			Title:       "保存附件",
			DefaultPath: defaultPath,
			ButtonLabel: "保存",
		})
		if err != nil || dst == "" {
			return
		}
		if err := os.WriteFile(dst, att.SampleData, 0o600); err != nil {
			a.setToast("保存附件失败：" + err.Error())
			return
		}
		a.setToast("已保存附件：" + filepath.Base(dst))
	}()
}

// queueReaderClearLocked schedules a generation-guarded WebView clear to run on the UI thread.
func (a *PrototypeApp) queueReaderClearLocked(gen uint64) {
	a.pendingReaderAction = &pendingReaderAction{
		kind: readerActionClear,
		gen:  gen,
	}
}

// queueReaderShowLocked schedules a generation-guarded WebView HTML render to run on the UI thread.
func (a *PrototypeApp) queueReaderShowLocked(act pendingReaderAction) {
	if act.startDwell {
		a.htmlDwellGen = act.gen
		a.htmlDwellAcc = act.dwellAccount
	}
	actCopy := act
	a.pendingReaderAction = &actCopy
}

// flushPendingReaderOnUI executes any queued background WebView Clear/Show strictly on the UI thread,
// re-verifying BodyLoadGen / CanCommitBody so stale background actions never clobber newer selections.
// Returns true if an HTML render was executed (so view() can avoid redundant theme re-renders).
func (a *PrototypeApp) flushPendingReaderOnUI() bool {
	a.mu.Lock()
	if a.quitting || a.pendingReaderAction == nil {
		a.pendingReaderAction = nil
		a.mu.Unlock()
		return false
	}
	act := *a.pendingReaderAction
	a.pendingReaderAction = nil
	dark := a.darkMode
	lightPaper := a.state.LightPaperBg
	var valid bool
	switch act.kind {
	case readerActionClear:
		valid = a.state.BodyLoadGen == act.gen
	case readerActionShow:
		valid = a.state.CanCommitBody(act.gen, act.key)
	}
	hook := a.onFlushReaderAction
	a.mu.Unlock()

	if !valid {
		return false
	}
	if hook != nil {
		hook(act)
	}
	switch act.kind {
	case readerActionClear:
		if a.reader != nil {
			a.reader.Clear(dark)
		}
		return false
	case readerActionShow:
		if a.reader == nil {
			a.finishHTMLLoad(act.gen, act.key, false)
			return false
		}
		res := a.reader.Show(webview.RenderInput{
			RawHTML:         act.rawHTML,
			InlineResources: act.inlines,
			RemoteResources: act.remotes,
			DarkMode:        dark,
			LightBackground: lightPaper,
		}, func(ok bool) {
			a.finishHTMLLoad(act.gen, act.key, ok)
		})
		a.mu.Lock()
		if a.state.CanCommitBody(act.gen, act.key) && a.state.BodyHTMLMode {
			if act.updateRemote {
				a.state.BodyBlockedRemote = res.BlockedRemoteCount
				a.state.BodyRemoteURLs = res.RemoteImageURLs
			} else if act.updateBlocked {
				a.state.BodyBlockedRemote = res.BlockedRemoteCount
			}
			if act.updateSnippet {
				if m := a.state.SelectedEmail(); m != nil && m.Key == act.key && m.Snippet == "" && res.PlainText != "" {
					m.Snippet = truncateRunes(res.PlainText, 64)
				}
			}
		}
		a.mu.Unlock()
		return true
	}
	return false
}

// 只有当前正文首次加载成功才允许启动已读计时，失败时保留未读状态。
func (a *PrototypeApp) finishHTMLLoad(gen uint64, key sample.MessageKey, ok bool) {
	a.mu.Lock()
	if a.quitting || !a.state.CanCommitBody(gen, key) || !a.state.BodyHTMLMode {
		a.mu.Unlock()
		return
	}
	if !ok {
		a.cancelDwellLocked()
		a.cancelRemoteImageFetchLocked()
		a.state.BodyHTMLMode = false
		a.state.BodyRemoteURLs = nil
		a.state.BodyBlockedRemote = 0
		a.state.BodyCodeReadyGen = 0
		a.state.BodyCodeResult = render.VerificationCodeResult{}
		a.state.BodyCodeConflict = false
		needFallbackPlain := strings.TrimSpace(a.state.BodyPlainText) == ""
		rawHTML := a.state.BodyHTML
		a.queueReaderClearLocked(gen)
		a.mu.Unlock()

		// 避免持有全局 a.mu 期间对大 HTML 执行同步净化。
		if needFallbackPlain {
			fallback := strings.TrimSpace(render.SanitizeHTML(rawHTML, render.SanitizeOptions{}).PlainText)
			if fallback == "" {
				fallback = "正文加载失败，请重新打开邮件"
			}
			a.mu.Lock()
			if !a.quitting && a.state.CanCommitBody(gen, key) && !a.state.BodyHTMLMode && strings.TrimSpace(a.state.BodyPlainText) == "" {
				a.state.BodyPlainText = fallback
			}
			a.mu.Unlock()
		}
		a.invalidate()
		return
	}
	shouldInvalidate := false
	if a.state.BodyShownGen != gen {
		a.state.BodyShownGen = gen
		a.state.BodyReadyGen = gen
		a.state.BodyCodeReadyGen = gen
		if a.state.BodyCodeConflict {
			a.markVerificationCodeConflictLocked(key)
		}
		shouldInvalidate = true
		if m := a.state.SelectedEmail(); m != nil && m.Unread && a.windowActive && !a.settings.AddOpen && a.htmlDwellGen == gen {
			a.startDwellMarkReadLocked(a.htmlDwellAcc, m, gen)
		}
		a.htmlDwellGen = 0
		a.htmlDwellAcc = nil
	}
	a.mu.Unlock()
	if shouldInvalidate {
		a.invalidate()
	}
}

// maybeRestartDwellOnFocusLocked 窗口重新获得焦点且未被弹窗遮挡时，仅在当前正文已成功展示的前提下重启半秒已读计时。
func (a *PrototypeApp) maybeRestartDwellOnFocusLocked() {
	if a.quitting || !a.windowActive || a.settings.AddOpen || a.dwellTimer != nil {
		return
	}
	acc := a.state.CurrentAccount()
	m := a.state.SelectedEmail()
	if acc == nil || !acc.Enabled || a.deletingAccounts[acc.ID] || m == nil || !m.Unread {
		return
	}
	gen := a.state.BodyLoadGen
	if gen == 0 || a.state.BodyLoading || a.state.BodyReadyGen != gen || !a.state.CanCommitBody(gen, m.Key) {
		return
	}
	if a.state.BodyHTMLMode && a.state.BodyShownGen != gen {
		return
	}
	if a.useSampleFallback {
		a.startDwellMarkReadLocked(nil, m, gen)
		return
	}
	rec := store.AccountRecord{ID: acc.ID, Enabled: acc.Enabled}
	a.startDwellMarkReadLocked(&rec, m, gen)
}

// clearReader clears the WebView immediately; MUST only be called from the UI/main thread.
func (a *PrototypeApp) clearReader(dark bool) {
	a.mu.Lock()
	quitting := a.quitting
	a.pendingReaderAction = nil
	a.mu.Unlock()
	if quitting || a.reader == nil {
		return
	}
	a.reader.Clear(dark)
}

// rerenderActiveHTML re-renders the currently displayed HTML email on the UI thread (e.g. theme/paper toggle).
func (a *PrototypeApp) rerenderActiveHTML() {
	a.mu.Lock()
	if a.quitting {
		a.mu.Unlock()
		return
	}
	m := a.state.SelectedEmail()
	htmlMode := a.state.BodyHTMLMode
	gen := a.state.BodyLoadGen
	rawHTML := a.state.BodyHTML
	inlines := a.state.BodyInlines
	remotes := a.state.BodyRemoteResources
	if rawHTML == "" && m != nil {
		rawHTML = m.HTML
	}
	if len(inlines) == 0 && m != nil {
		inlines = m.InlineResources
	}
	dark := a.darkMode
	lightPaper := a.state.LightPaperBg
	var key sample.MessageKey
	if m != nil {
		key = m.Key
	}
	valid := m != nil && htmlMode && strings.TrimSpace(rawHTML) != "" && a.state.CanCommitBody(gen, key)
	if valid {
		a.pendingReaderAction = nil
	}
	a.mu.Unlock()
	if valid && a.reader != nil {
		a.reader.Show(webview.RenderInput{
			RawHTML:         rawHTML,
			InlineResources: inlines,
			RemoteResources: remotes,
			DarkMode:        dark,
			LightBackground: lightPaper,
		}, func(ok bool) {
			a.finishHTMLLoad(gen, key, ok)
		})
	}
}
