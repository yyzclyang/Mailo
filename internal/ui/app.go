package ui

import (
	"context"
	"fmt"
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

// PrototypeApp manages the Mailo native window, menu bar tray, application menu,
// isolated WebView reader, settings, sync engine, and layout persistence.
type PrototypeApp struct {
	mu                sync.Mutex
	readerMu          sync.Mutex // serializes WebView Clear/Show; always acquire BEFORE mu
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

	// Remote image fetch cancellation (revoked on email switch / pause / proxy change).
	remoteImgCancel  context.CancelFunc
	remoteImgGen     uint64
	remoteImgLoading bool

	// Bottom infinite-scroll pagination status (keyed by accountID + "\x00" + folderName).
	olderLoadingKey     string
	olderErrorKey       string
	olderErrorMsg       string
	olderWaitScrollGrow bool
	olderSettledMaxY    float32

	// Pane widths & collapse (bound to ui.Split).
	sidebarWidth float32
	listWidth    float32
	autoCompact  bool

	// List & scroll handles.
	listState      ui.ListState
	listScroll     ui.ScrollState
	listSelected   int
	plainScroll    ui.ScrollState
	searchHandle   ui.Handle
	addEmailHandle ui.Handle

	// Cached SQLite FTS search results (queried outside a.mu so UI frames never block on disk I/O).
	listDataGen     uint64
	searchCacheKey  string
	searchCacheData []*sample.Email

	// 500ms dwell timer for marking read.
	dwellTimer *time.Timer
	dwellGen   uint64

	// Pending toast message from non-view callbacks.
	pendingToast string
}

// NewPrototypeApp builds a PrototypeApp backed by prefsStore (without account DB, for prototype tests).
func NewPrototypeApp(prefsStore *store.PrefsStore) *PrototypeApp {
	return NewApp(prefsStore, nil, macos.NewMemorySecretStore(), netx.NewDialer())
}

// NewApp builds the Mailo application wired to SQLite, Keychain, and the unified network dialer.
func NewApp(prefsStore *store.PrefsStore, db *store.DB, secrets macos.SecretStore, dialer *netx.Dialer) *PrototypeApp {
	prefs, _ := prefsStore.Load()
	st := NewPrototypeState(prefs)
	app := &PrototypeApp{
		state:             st,
		prefsStore:        prefsStore,
		db:                db,
		secrets:           secrets,
		dialer:            dialer,
		useSampleFallback: true,
		settings:          newSettingsUIState(),
		sidebarWidth:      float32(prefs.SidebarWidth),
		listWidth:         float32(prefs.ListWidth),
		listSelected:      -1,
		windowActive:      true,
	}
	if db != nil {
		// Production mode (Milestone 5): remove sample accounts; empty DB shows clean onboarding state.
		app.useSampleFallback = false
		app.state.Accounts = nil
		app.state.SelectedAccountID = ""
		app.state.SelectedFolder = ""
		app.initSyncComponents()
		if recs, err := db.ListAccounts(); err == nil && len(recs) > 0 {
			app.ReloadAccountsFromDB()
			for _, rec := range recs {
				app.loadCachedAccountView(rec.ID)
			}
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

	mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) {
		a.mu.Lock()
		a.quitting = true
		a.cancelDwellLocked()
		a.cancelRemoteImageFetchLocked()
		sw := a.settingsWin
		a.settingsWin = nil
		a.mu.Unlock()
		if sw != nil {
			sw.Close()
		}
		if a.scheduler != nil {
			a.scheduler.FlushBeforeQuit(2 * time.Second)
			a.scheduler.Stop()
		}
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
		Vibrancy:             mygo.VibrancySidebar,
		Transparent:          true,
		BackgroundColor:      "light-dark(#ecf1f4, #211e21)",
		Content:              ui.View(a.view),
	}
	if prefs.WindowX != nil && prefs.WindowY != nil {
		winOpts.Position = &mygo.Point{X: *prefs.WindowX, Y: *prefs.WindowY}
	}

	a.win = mygo.NewWindow(winOpts)

	reader, err := webview.NewReader(
		a.win,
		func(opened string) {
			a.setToast("已在系统浏览器打开链接")
		},
		func(blocked string) {
			a.setToast("已拦截不安全链接或自动跳转")
		},
	)
	if err == nil {
		a.reader = reader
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

// ShowMainWindow restores the Dock icon and brings the main window to the foreground.
// Safe to call from any goroutine (including the single-instance activation socket).
func (a *PrototypeApp) ShowMainWindow() {
	if a.win == nil {
		return
	}
	mygo.App.SetActivationPolicy(mygo.ActivationPolicyRegular)
	a.win.Show()
	a.win.Focus()
	mygo.App.Focus()
	a.win.Invalidate()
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

func (a *PrototypeApp) buildAppMenuItems() []*mygo.MenuItem {
	a.mu.Lock()
	accounts := append([]*sample.Account(nil), a.state.Accounts...)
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
			idx := i
			accel := ""
			if idx < 9 {
				accel = fmt.Sprintf("CmdOrCtrl+%d", idx+1)
			}
			mailSubmenu = append(mailSubmenu, &mygo.MenuItem{
				Label:       fmt.Sprintf("切换到 %s", acc.Label()),
				Accelerator: accel,
				Click: func(*mygo.MenuItem, *mygo.Window) {
					a.ShowMainWindow()
					a.switchAccountByIndex(idx)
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
						a.ShowMainWindow()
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

func (a *PrototypeApp) installAppMenu() {
	a.mu.Lock()
	ready := a.menuInstalled
	a.mu.Unlock()
	if !ready {
		return
	}
	mygo.App.SetMenu(mygo.NewMenu(a.buildAppMenuItems()))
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
	a.tray = tray
	a.refreshTray()
}

func (a *PrototypeApp) refreshTray() {
	if a.tray == nil {
		return
	}
	a.mu.Lock()
	total := a.state.MenuBarUnreadTotal()
	accounts := append([]*sample.Account(nil), a.state.Accounts...)
	a.mu.Unlock()

	if total > 0 {
		a.tray.SetTitle(fmt.Sprintf("%d", total))
	} else {
		a.tray.SetTitle("")
	}

	items := []*mygo.MenuItem{
		{
			Label: "打开 Mailo",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				a.ShowMainWindow()
			},
		},
		mygo.Separator(),
	}

	for _, acc := range accounts {
		accID := acc.ID
		label := acc.Label()
		if !acc.Enabled {
			label = fmt.Sprintf("%s（已暂停）", label)
		} else if inbox := acc.Inbox(); inbox != nil && inbox.UnreadCount > 0 {
			label = fmt.Sprintf("%s  (%d)", label, inbox.UnreadCount)
		}
		items = append(items, &mygo.MenuItem{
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
		})
	}

	items = append(items,
		mygo.Separator(),
		&mygo.MenuItem{
			Label: "同步所有已启用账户",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				if a.scheduler != nil && !a.useSampleFallback {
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
				a.ShowMainWindow()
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

	a.tray.SetMenu(mygo.NewMenu(items))
}

func (a *PrototypeApp) savePrefs() {
	if a.prefsStore == nil {
		return
	}
	a.mu.Lock()
	p := a.state.Prefs
	p.SidebarWidth = int(a.sidebarWidth)
	p.ListWidth = int(a.listWidth)
	a.mu.Unlock()

	if a.win != nil {
		b := a.win.Bounds()
		if b.Width >= store.MinWindowWidth && b.Height >= store.MinWindowHeight {
			x, y := b.X, b.Y
			p.WindowX = &x
			p.WindowY = &y
			p.WindowWidth = b.Width
			p.WindowHeight = b.Height
		}
	}

	a.mu.Lock()
	a.state.Prefs = p
	a.mu.Unlock()
	_ = a.prefsStore.Save(p)
}

func (a *PrototypeApp) resetListScrollLocked() {
	a.listSelected = -1
	a.listScroll.Y = 0
	a.listScroll.MaxY = 0
	a.olderErrorKey = ""
	a.olderErrorMsg = ""
	a.olderWaitScrollGrow = false
	a.olderSettledMaxY = 0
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
	if acc == nil || !acc.Enabled {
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
		a.syncAccountManual(accID, folderName)
		a.setToast(fmt.Sprintf("正在刷新 %s…", accLabel))
		return
	}
	a.setToast(fmt.Sprintf("已刷新 %s（样例模式）", accLabel))
}

func (a *PrototypeApp) triggerToggleRead() {
	a.mu.Lock()
	m := a.state.SelectedEmail()
	changed := a.state.ToggleSelectedRead()
	useSample := a.useSampleFallback
	var targetSeen bool
	var key sample.MessageKey
	if changed && m != nil {
		a.cancelDwellLocked()
		targetSeen = !m.Unread
		key = m.Key
	}
	a.mu.Unlock()
	if !changed {
		return
	}
	a.refreshTray()
	a.invalidate()

	if !useSample && a.syncEngine != nil && a.db != nil {
		if recs, err := a.db.ListAccounts(); err == nil {
			for _, rec := range recs {
				if rec.ID == key.AccountID {
					go func(r store.AccountRecord) {
						ctx, cancel := context.WithTimeout(a.accountContext(r.ID), 15*time.Second)
						defer cancel()
						if err := a.syncEngine.SetSeen(ctx, r, store.MessageIdentity{
							AccountID:   key.AccountID,
							FolderName:  key.FolderName,
							UIDValidity: key.UIDValidity,
							UID:         key.UID,
						}, targetSeen); err != nil && ctx.Err() == nil {
							a.setToast("已读状态将在联网后重试同步：" + err.Error())
						}
						a.loadCachedAccountView(r.ID)
					}(rec)
					break
				}
			}
		}
	}
}

func (a *PrototypeApp) focusSearch() {
	a.searchHandle.Focus()
	a.invalidate()
}

func (a *PrototypeApp) openSettings() {
	a.mu.Lock()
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
	a.cancelAddTestLocked()
	a.mu.Unlock()
	if sw != nil {
		sw.Close()
	}
	a.invalidate()
}

func (a *PrototypeApp) openAddAccount() {
	a.mu.Lock()
	sw := a.settingsWin
	a.settingsWin = nil
	a.state.SettingsOpen = false
	a.cancelAddTestLocked()
	a.settings.AddOpen = true
	a.settings.AddStep = "email"
	a.settings.AddShowProviders = false
	a.settings.AddHelpOpen = false
	a.settings.AddError = ""
	a.settings.AddSuccess = ""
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
	if a.win != nil {
		a.win.Invalidate()
	}
	a.mu.Lock()
	sw := a.settingsWin
	a.mu.Unlock()
	if sw != nil {
		sw.Invalidate()
	}
}

func (a *PrototypeApp) cancelDwellLocked() {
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
	gen := a.state.BeginSelectEmail(m)
	acc := a.state.CurrentAccount()
	dark := a.darkMode
	lightPaper := a.state.LightPaperBg
	useSample := a.useSampleFallback
	a.mu.Unlock()

	a.clearReader(dark)
	a.plainScroll.Y = 0
	if m == nil {
		a.invalidate()
		return
	}

	// Paused account with uncached body -> show explicit prompt immediately.
	if acc != nil && !acc.Enabled && !m.BodyCached {
		a.mu.Lock()
		if a.state.CanCommitBody(gen, m.Key) {
			a.state.BodyLoading = false
			a.state.BodyHTMLMode = false
			a.state.BodyPlainText = ""
		}
		a.mu.Unlock()
		a.invalidate()
		return
	}

	if !useSample && a.syncEngine != nil {
		a.loadRealBodyAsync(m, gen)
		return
	}

	loadFn := func() {
		if m.SimulatedDelayMs > 0 && !m.BodyCached {
			time.Sleep(time.Duration(m.SimulatedDelayMs) * time.Millisecond)
		}

		a.mu.Lock()
		if !a.state.CanCommitBody(gen, m.Key) {
			// Stale response after user switched account/folder/email: discard!
			a.mu.Unlock()
			return
		}
		m.BodyCached = true
		a.state.BodyLoading = false
		useHTML := strings.TrimSpace(m.HTML) != ""
		a.state.BodyHTMLMode = useHTML
		if useHTML {
			a.state.BodyHTML = m.HTML
			a.state.BodyInlines = m.InlineResources
		} else {
			a.state.BodyPlainText = m.PlainText
		}
		active := a.windowActive
		enabled := acc != nil && acc.Enabled
		a.mu.Unlock()

		if useHTML {
			if res, shown := a.showHTMLIfCurrent(gen, m.Key, webview.RenderInput{
				RawHTML:         m.HTML,
				InlineResources: m.InlineResources,
				DarkMode:        dark,
				LightBackground: lightPaper,
			}); shown {
				a.mu.Lock()
				if a.state.CanCommitBody(gen, m.Key) {
					a.state.BodyBlockedRemote = res.BlockedRemoteCount
					if m.Snippet == "" && res.PlainText != "" {
						m.Snippet = truncateRunes(res.PlainText, 64)
					}
				}
				a.mu.Unlock()
			}
		}

		// Start 500ms dwell timer only for enabled accounts while window is foreground active.
		if enabled && active && m.Unread {
			a.mu.Lock()
			if a.state.CanCommitBody(gen, m.Key) {
				dwellGen := a.dwellGen
				a.dwellTimer = time.AfterFunc(500*time.Millisecond, func() {
					a.mu.Lock()
					ok := a.dwellGen == dwellGen && a.windowActive && a.state.CanCommitBody(gen, m.Key)
					marked := false
					if ok {
						marked = a.state.MarkReadIfEnabled(m)
					}
					a.mu.Unlock()
					if marked {
						a.refreshTray()
						a.invalidate()
					}
				})
			}
			a.mu.Unlock()
		}

		a.invalidate()
	}

	if m.SimulatedDelayMs > 0 && !m.BodyCached {
		go loadFn()
	} else {
		loadFn()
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

func (a *PrototypeApp) clearReader(dark bool) {
	if a.reader == nil {
		return
	}
	a.readerMu.Lock()
	defer a.readerMu.Unlock()
	a.reader.Clear(dark)
}

// showHTMLIfCurrent serializes WebView updates with readerMu and re-verifies generation/selection
// right before calling a.reader.Show so slow async loads can never overwrite a newer selection.
func (a *PrototypeApp) showHTMLIfCurrent(gen uint64, key sample.MessageKey, input webview.RenderInput) (render.SanitizeResult, bool) {
	if a.reader == nil {
		return render.SanitizeResult{}, false
	}
	a.readerMu.Lock()
	defer a.readerMu.Unlock()
	a.mu.Lock()
	ok := a.state.CanCommitBody(gen, key)
	a.mu.Unlock()
	if !ok {
		return render.SanitizeResult{}, false
	}
	return a.reader.Show(input), true
}

func (a *PrototypeApp) rerenderActiveHTML() {
	a.mu.Lock()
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
	a.mu.Unlock()
	if m != nil && htmlMode && strings.TrimSpace(rawHTML) != "" {
		a.showHTMLIfCurrent(gen, key, webview.RenderInput{
			RawHTML:         rawHTML,
			InlineResources: inlines,
			RemoteResources: remotes,
			DarkMode:        dark,
			LightBackground: lightPaper,
		})
	}
}
