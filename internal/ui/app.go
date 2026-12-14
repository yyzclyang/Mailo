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
	quitting      bool
	darkMode      bool
	windowActive  bool
	menuInstalled bool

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
						_ = a.syncEngine.SetSeen(ctx, r, store.MessageIdentity{
							AccountID:   key.AccountID,
							FolderName:  key.FolderName,
							UIDValidity: key.UIDValidity,
							UID:         key.UID,
						}, targetSeen)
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

// view renders the full 3-pane Mailo window on each frame.
func (a *PrototypeApp) view(c *ui.Context) {
	a.mu.Lock()
	themeMode := store.NormalizeThemeMode(a.state.Prefs.ThemeMode)
	a.mu.Unlock()
	switch themeMode {
	case store.ThemeLight:
		c.SetTheme(ui.LightTheme())
	case store.ThemeDark:
		c.SetTheme(ui.DarkTheme())
	}

	p := PaletteFor(c.Theme())
	a.mu.Lock()
	themeChanged := a.darkMode != p.Dark
	a.darkMode = p.Dark
	toast := a.pendingToast
	a.pendingToast = ""
	a.mu.Unlock()

	if toast != "" {
		c.Toast(toast)
	}
	if themeChanged {
		a.rerenderActiveHTML()
	}

	// Space scrolls body down one page when focus is in the email list (not in search input).
	if !a.searchHandle.FocusWithin(c) && a.listState.FocusWithin(c) {
		if c.Shortcut(0, ui.KeySpace) {
			a.pageDownBody()
		}
	}

	// Root shell: transparent over macOS VibrancySidebar when active, cool frost/warm dark fallback otherwise.
	root := ui.Column(c).Fill()
	if !c.Vibrancy() {
		root.Background(p.Shell)
	}
	root.Children(func() {
		a.toolbarView(c, p)
		a.workspaceView(c, p)
	})

	a.addAccountModalView(c, p)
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

// iconAction renders a frameless 28x28 monochrome SVG icon button with subtle hover tint.
func iconAction(c *ui.Context, key string, icon *ui.SVG, tip string, disabled bool, p Palette) bool {
	fg := p.TextMuted
	if disabled {
		fg = p.TextSub.Alpha(0.45)
	}
	btn := ui.Row(c.Key(key)).
		Width(28).Height(28).
		Radius(7).
		AlignItems(ui.Center).
		Justify(ui.Center).
		Tooltip(tip)
	if !disabled {
		btn.Cursor(ui.CursorPointer)
		if btn.Hovered() {
			btn.Background(p.Hover)
			fg = p.Text
		}
	}
	clicked := !disabled && btn.Clicked()
	btn.Children(func() {
		ui.Icon(c, icon).FontSize(15).TextColor(fg)
	})
	return clicked
}

func (a *PrototypeApp) toolbarView(c *ui.Context, p Palette) {
	a.mu.Lock()
	acc := a.state.CurrentAccount()
	folder := a.state.CurrentFolder()
	paused := acc != nil && !acc.Enabled
	a.mu.Unlock()

	bar := c.TitleBar()
	// Match the exact traffic-light bar height (btnHeight + 2*Y = 44pt) so traffic lights,
	// sidebar/refresh buttons, centered search pill, and right theme icon share one centerline.
	barH := bar.Height
	if barH <= 0 {
		barH = 44
	}
	leftInset := float32(14)
	if bar.Left > 0 {
		leftInset = bar.Left + 12
	}
	rightInset := max(bar.Right+12, float32(14))

	searchPlaceholder := "搜索当前文件夹…"
	if folder != nil {
		searchPlaceholder = fmt.Sprintf("在「%s」中搜索…", folder.DisplayName)
	}

	pillBg := ui.RGBA(0xFF, 0xFF, 0xFF, 0.72)
	if p.Dark {
		pillBg = ui.RGBA(0xFF, 0xFF, 0xFF, 0.08)
	}

	ui.Row(c).
		Height(barH).
		Padding(0, rightInset, 0, leftInset).
		Gap(6).
		AlignItems(ui.Center).
		DragWindow().
		Children(func() {
			if iconAction(c, "tb-sidebar", svgSidebar, "切换侧栏", false, p) {
				a.mu.Lock()
				a.autoCompact = false
				a.state.Prefs.SidebarCollapsed = !a.state.Prefs.SidebarCollapsed
				a.mu.Unlock()
				a.savePrefs()
			}
			if iconAction(c, "tb-refresh", svgRefresh, "刷新当前账户 (⌘R)", paused || acc == nil, p) {
				a.triggerRefreshCurrent()
			}

			ui.Box(c).Grow(1).Height(barH).DragWindow()

			// Centered pill search input aligned on the exact same vertical centerline.
			ui.Row(c.Key("search-pill")).
				Width(380).
				Height(28).
				Padding(0, 10).
				Gap(7).
				Radius(8).
				Background(pillBg).
				Border(1, p.CardBorder).
				AlignItems(ui.Center).
				Children(func() {
					ui.Icon(c, svgSearch).FontSize(13).TextColor(p.TextSub).Shrink(0)
					ui.TextInputBase(c.Key("search"), &a.state.SearchQuery).
						Bind(&a.searchHandle).
						Grow(1).
						FontSize(12.5).
						TextColor(p.Text).
						Placeholder(searchPlaceholder).
						Label("搜索邮件")
					if a.state.SearchQuery != "" {
						if iconAction(c, "tb-clear-search", svgClose, "清除搜索", false, p) {
							a.state.SearchQuery = ""
						}
					} else {
						ui.Text(c, "⌘F").FontSize(11).TextColor(p.TextSub).Shrink(0)
					}
				})

			ui.Box(c).Grow(1).Height(barH).DragWindow()

			a.mu.Lock()
			curTheme := store.NormalizeThemeMode(a.state.Prefs.ThemeMode)
			a.mu.Unlock()
			themeIcon := svgMonitor
			themeTip := "外观：跟随系统（点击切换为浅色）"
			switch curTheme {
			case store.ThemeLight:
				themeIcon = svgSun
				themeTip = "外观：浅色（点击切换为深色）"
			case store.ThemeDark:
				themeIcon = svgMoon
				themeTip = "外观：深色（点击切换为跟随系统）"
			}
			if iconAction(c, "tb-theme", themeIcon, themeTip, false, p) {
				next := nextThemeMode(curTheme)
				a.SetThemeMode(next)
			}
		})
}

func (a *PrototypeApp) workspaceView(c *ui.Context, p Palette) {
	a.mu.Lock()
	collapsed := a.state.Prefs.SidebarCollapsed || a.autoCompact
	a.mu.Unlock()

	contentCard := func(leftPadding float32) {
		shadowCol := ui.RGBA(0, 0, 0, 0.06)
		if p.Dark {
			shadowCol = ui.RGBA(0, 0, 0, 0.24)
		}
		ui.Row(c.Key("content-card-wrap")).Fill().Padding(0, 10, 10, leftPadding).Children(func() {
			ui.Row(c.Key("content-card")).
				Fill().
				Radius(12).
				Clip().
				Background(p.Content).
				Border(1, p.CardBorder).
				Shadow(0, 2, 12, 0, shadowCol).
				Children(func() {
					inner := ui.Split(c.Key("split-inner"), &a.listWidth,
						func() { a.listPaneView(c, p) },
						func() { a.readerPaneView(c, p) },
					).Fill().SplitReset(float32(store.DefaultListWidth)).SplitLimits(ui.SplitLimits{
						FirstMin:  float32(store.MinListWidth),
						FirstMax:  float32(store.MaxListWidth),
						SecondMin: 340,
					})
					if inner.Changed() {
						a.savePrefs()
					}
				})
		})
	}

	if collapsed {
		ui.Row(c).Grow(1).Children(func() {
			contentCard(10)
		})
		return
	}

	outer := ui.Split(c.Key("split-outer"), &a.sidebarWidth,
		func() { a.sidebarView(c, p) },
		func() { contentCard(0) },
	).Grow(1).SplitGap(0).SplitReset(float32(store.DefaultSidebarWidth)).SplitLimits(ui.SplitLimits{
		FirstMin:  float32(store.MinSidebarWidth),
		FirstMax:  float32(store.MaxSidebarWidth),
		SecondMin: 560,
	})
	if outer.Changed() {
		a.savePrefs()
	}
}

func (a *PrototypeApp) sidebarView(c *ui.Context, p Palette) {
	a.mu.Lock()
	accounts := append([]*sample.Account(nil), a.state.Accounts...)
	selAccID := a.state.SelectedAccountID
	selFolder := a.state.SelectedFolder
	a.mu.Unlock()

	ui.Column(c).Fill().Padding(4, 8, 10, 8).Gap(2).Children(func() {
		ui.Row(c).Padding(4, 4, 4, 8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "邮箱").FontSize(11.5).TextColor(p.TextMuted).Grow(1)
			addBtn := ui.Row(c.Key("sb-add-acc")).
				Width(22).Height(22).Radius(6).
				AlignItems(ui.Center).Justify(ui.Center).
				Cursor(ui.CursorPointer).Tooltip("添加邮箱").Shrink(0)
			addFg := p.TextMuted
			if addBtn.Hovered() {
				addBtn.Background(p.Hover)
				addFg = p.Text
			}
			if addBtn.Clicked() {
				a.openAddAccount()
			}
			addBtn.Children(func() {
				ui.Icon(c, svgPlus).FontSize(13).TextColor(addFg)
			})
		})

		if len(accounts) == 0 {
			ui.Column(c).Grow(1).AlignItems(ui.Center).Justify(ui.Center).Padding(16).Gap(10).Children(func() {
				ui.Icon(c, svgInbox).FontSize(26).TextColor(p.TextSub)
				ui.Text(c, "暂无邮箱账户").FontSize(13).TextColor(p.TextMuted)
				if ui.PrimaryButton(c, "添加邮箱").Clicked() {
					a.openAddAccount()
				}
			})
		} else {
			ui.Scroll(c.Key("sidebar-scroll")).Grow(1).Children(func() {
				ui.Column(c).Gap(2).Children(func() {
					for _, acc := range accounts {
						accCopy := acc
						isActiveAcc := selAccID == accCopy.ID
						// High-contrast active pill sits on the collapsed account row OR on its active expanded folder (never both).
						isAccountPill := isActiveAcc && !accCopy.Expanded
						textCol := p.Text
						mutedCol := p.TextMuted
						row := ui.Row(c.Key("acc-"+accCopy.ID)).
							Padding(6.5, 8).
							Gap(5).
							Radius(8).
							AlignItems(ui.Center).
							Tooltip(accCopy.Email).
							Cursor(ui.CursorPointer)
						if isAccountPill {
							row.Background(p.SidebarActiveBg)
							textCol = p.SidebarActiveText
							mutedCol = p.SidebarActiveText.Alpha(0.72)
						} else if row.Hovered() {
							row.Background(p.Hover)
						}

						var expandClicked bool
						row.Children(func() {
							chevIcon := svgChevronRight
							if accCopy.Expanded {
								chevIcon = svgChevronDown
							}
							chev := ui.Row(c.Key("exp-"+accCopy.ID)).
								Width(14).Height(14).Radius(4).
								AlignItems(ui.Center).Justify(ui.Center).Shrink(0)
							if chev.Hovered() {
								chev.Background(p.Hover)
							}
							if chev.Clicked() {
								expandClicked = true
							}
							chev.Children(func() {
								ui.Icon(c, chevIcon).FontSize(10.5).TextColor(mutedCol)
							})

							glyph, col := ProviderBadge(accCopy.Provider)
							ui.Row(c).Width(16).Height(16).Radius(4.5).
								Background(ui.RGB(col.R, col.G, col.B)).
								AlignItems(ui.Center).Justify(ui.Center).Shrink(0).Children(func() {
								ui.Text(c, glyph).FontSize(9.5).Bold().TextColor(ui.RGB(255, 255, 255))
							})

							lbl := ui.Text(c, accCopy.Label()).
								FontSize(12).
								TextColor(textCol).
								SingleLine().
								MinWidth(0).
								Grow(1)
							if isActiveAcc {
								lbl.Bold()
							}

							if !accCopy.Enabled {
								ui.Text(c, "已暂停").FontSize(10.5).TextColor(mutedCol).Shrink(0)
							} else if inbox := accCopy.Inbox(); inbox != nil && !inbox.UnreadKnown {
								ui.Text(c, "待同步").FontSize(10.5).TextColor(mutedCol).Shrink(0)
							} else if accCopy.ConnError != "" {
								errCol := p.Danger
								if isAccountPill {
									errCol = p.SidebarActiveText
								}
								ui.Text(c, "延迟").FontSize(10.5).TextColor(errCol).Tooltip(accCopy.ConnError).Shrink(0)
							} else if inbox := accCopy.Inbox(); inbox != nil && inbox.UnreadCount > 0 {
								ui.Textf(c, "%d", inbox.UnreadCount).FontSize(11.5).Bold().TextColor(textCol).Shrink(0)
							}
						})

						if expandClicked {
							a.mu.Lock()
							accCopy.Expanded = !accCopy.Expanded
							a.mu.Unlock()
						} else if row.Clicked() {
							a.mu.Lock()
							changed := a.state.SelectAccount(accCopy.ID)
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
						}

						if accCopy.Expanded {
							for _, f := range accCopy.Folders {
								fCopy := f
								depth := strings.Count(fCopy.Name, "/")
								indent := float32(24 + depth*12)
								if fCopy.NoSelect {
									ui.Row(c.Key("f-ns-"+accCopy.ID+"-"+fCopy.Name)).
										Padding(4, 10, 3, indent).
										AlignItems(ui.Center).
										Children(func() {
											ui.Text(c, fCopy.DisplayName).FontSize(11).TextColor(p.TextSub).SingleLine().MinWidth(0)
										})
									continue
								}
								isSelFolder := selAccID == accCopy.ID && selFolder == fCopy.Name
								fRow := ui.Row(c.Key("f-"+accCopy.ID+"-"+fCopy.Name)).
									Padding(6, 10, 6, indent).
									Gap(8).
									Radius(8).
									AlignItems(ui.Center).
									Cursor(ui.CursorPointer)
								if isSelFolder {
									fRow.Background(p.SidebarActiveBg)
								} else if fRow.Hovered() {
									fRow.Background(p.Hover)
								}
								if fRow.Clicked() {
									a.mu.Lock()
									changed := a.state.SelectFolder(accCopy.ID, fCopy.Name)
									useSample := a.useSampleFallback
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
									if changed && !useSample && accCopy.Enabled && len(fCopy.Emails) == 0 {
										a.syncAccountManual(accCopy.ID, fCopy.Name)
									}
								}
								fRow.Children(func() {
									icColor := p.TextMuted
									lblColor := p.Text
									badgeColor := p.TextMuted
									if isSelFolder {
										icColor = p.SidebarActiveText
										lblColor = p.SidebarActiveText
										badgeColor = p.SidebarActiveText
									}
									ui.Icon(c, folderIcon(fCopy.Name, fCopy.DisplayName)).FontSize(13).TextColor(icColor).Shrink(0)
									t := ui.Text(c, fCopy.DisplayName).FontSize(12).TextColor(lblColor).SingleLine().MinWidth(0).Grow(1)
									if isSelFolder {
										t.Bold()
									}
									if fCopy.Name == "INBOX" && accCopy.Enabled && fCopy.UnreadKnown && fCopy.UnreadCount > 0 {
										b := ui.Textf(c, "%d", fCopy.UnreadCount).FontSize(11.5).TextColor(badgeColor).Shrink(0)
										if isSelFolder {
											b.Bold()
										}
									}
								})
							}
						}
					}
				})
			})
		}

		// Sidebar ends cleanly without bottom Settings button (Settings is accessible via Mailo menu & ⌘,).
	})
}

func (a *PrototypeApp) listPaneView(c *ui.Context, p Palette) {
	a.mu.Lock()
	acc := a.state.CurrentAccount()
	folder := a.state.CurrentFolder()
	query := strings.TrimSpace(a.state.SearchQuery)
	unreadOnly := a.state.UnreadOnly
	useSample := a.useSampleFallback
	var emails []*sample.Email
	if !useSample && a.db != nil && acc != nil && folder != nil && query != "" {
		if found, err := a.db.SearchFolderMessages(acc.ID, folder.Name, query, 200); err == nil {
			emails = make([]*sample.Email, 0, len(found))
			for _, m := range found {
				if unreadOnly && !m.Unread {
					continue
				}
				emails = append(emails, storeMessageToUI(m))
			}
		}
	} else {
		emails = a.state.VisibleEmails()
	}
	pendingCount := len(a.state.PendingNew)
	a.listSelected = a.state.SelectedIndex(emails)
	a.mu.Unlock()

	if pendingCount > 0 && a.listScroll.Y <= 4 {
		a.mu.Lock()
		a.state.FlushPendingNew()
		emails = a.state.VisibleEmails()
		pendingCount = 0
		a.listSelected = a.state.SelectedIndex(emails)
		a.mu.Unlock()
	}

	ui.Column(c).Fill().Background(p.Content).Children(func() {
		// List header: bold folder title on left + "全部 / 未读" segmented pill on right.
		ui.Row(c).Height(48).Padding(0, 16).Gap(8).AlignItems(ui.Center).Children(func() {
			title := "收件箱"
			if folder != nil {
				title = folder.DisplayName
			}
			ui.Text(c, title).FontSize(15).Bold().TextColor(p.Text).SingleLine().MinWidth(0).Grow(1)

			if acc != nil && !acc.Enabled {
				ui.Row(c).Padding(3, 8).Radius(6).Background(p.Surface).Children(func() {
					ui.Text(c, "已暂停").FontSize(11).TextColor(p.TextMuted)
				})
			}

			// Segmented All / Unread pill
			segShadow := ui.RGBA(0, 0, 0, 0.06)
			if p.Dark {
				segShadow = ui.RGBA(0, 0, 0, 0.22)
			}
			ui.Row(c.Key("filter-pill")).Padding(2).Radius(8).Background(p.Surface).Gap(2).AlignItems(ui.Center).Shrink(0).Children(func() {
				allBtn := ui.Row(c.Key("flt-all")).Padding(3, 9).Radius(6).Cursor(ui.CursorPointer)
				if !unreadOnly {
					allBtn.Background(p.Content).Shadow(0, 1, 2, 0, segShadow)
				}
				if allBtn.Clicked() {
					a.mu.Lock()
					a.state.UnreadOnly = false
					a.mu.Unlock()
				}
				allBtn.Children(func() {
					col := p.TextMuted
					if !unreadOnly {
						col = p.Text
					}
					t := ui.Text(c, "全部").FontSize(11.5).TextColor(col)
					if !unreadOnly {
						t.Bold()
					}
				})

				unrBtn := ui.Row(c.Key("flt-unr")).Padding(3, 9).Radius(6).Cursor(ui.CursorPointer)
				if unreadOnly {
					unrBtn.Background(p.Content).Shadow(0, 1, 2, 0, segShadow)
				}
				if unrBtn.Clicked() {
					a.mu.Lock()
					a.state.UnreadOnly = true
					a.mu.Unlock()
				}
				unrBtn.Children(func() {
					col := p.TextMuted
					if unreadOnly {
						col = p.Text
					}
					t := ui.Text(c, "未读").FontSize(11.5).TextColor(col)
					if unreadOnly {
						t.Bold()
					}
				})
			})
		})

		// Pending new emails pill (shown when browsing history).
		if pendingCount > 0 {
			ui.Row(c).Padding(4, 14, 8, 14).Justify(ui.Center).Children(func() {
				banner := ui.Row(c.Key("pending-banner")).
					Padding(5, 14).
					Radius(99).
					Background(p.BannerBg).
					Border(1, p.SelectedBorder).
					AlignItems(ui.Center).
					Cursor(ui.CursorPointer)
				if banner.Clicked() {
					a.mu.Lock()
					a.state.FlushPendingNew()
					a.mu.Unlock()
					a.listScroll.ScrollTo(0, 0, ui.Smooth)
					a.listState.ScrollTo(0, ui.Start)
				}
				banner.Children(func() {
					ui.Textf(c, "↑ %d 封新邮件", pendingCount).FontSize(12).Bold().TextColor(p.Accent)
				})
			})
		}

		if len(emails) == 0 {
			ui.Column(c).Grow(1).AlignItems(ui.Center).Justify(ui.Center).Padding(24).Gap(6).Children(func() {
				if query != "" {
					ui.Text(c, "未在已缓存邮件中找到匹配结果").FontSize(13).TextColor(p.Text)
					ui.Text(c, "更早的历史邮件可能尚未加载").FontSize(12).TextColor(p.TextMuted)
				} else if unreadOnly {
					ui.Text(c, "当前文件夹暂无未读邮件").FontSize(13).TextColor(p.TextMuted)
				} else {
					ui.Text(c, "此文件夹暂无邮件").FontSize(13).TextColor(p.TextMuted)
				}
			})
			return
		}

		a.listState.Selected = &a.listSelected
		a.listState.SelectionColor = p.Content
		a.listState.SelectionTextColor = p.Text
		a.listState.Key = func(i int) any {
			if i >= 0 && i < len(emails) {
				return emails[i].Key.String()
			}
			return i
		}
		a.listState.Label = func(i int) string {
			if i >= 0 && i < len(emails) {
				return emails[i].Subject
			}
			return ""
		}

		// Suppress ui.List's built-in full-bleed row hover/selection highlight so only
		// our inset floating rounded card paints hover & selection (no nested double shade).
		listTheme := *c.Theme()
		listTheme.Background = p.Content
		listTheme.SurfaceHover = ui.Transparent
		listTheme.SurfacePressed = ui.Transparent

		prevSelected := a.listSelected
		var listChanged bool
		ui.Themed(c.Key("email-list-theme"), &listTheme).Grow(1).Background(p.Content).Children(func() {
			listEl := ui.List(c.Key("email-list"), &a.listState, len(emails)).
				TrackScroll(&a.listScroll).
				Grow(1).
				Rows(func(r ui.ListRow) {
					m := emails[r.Index]
					a.mu.Lock()
					isUnread := m.Unread
					a.mu.Unlock()
					initial, avColor := SenderAvatar(m.FromName, m.FromAddr)

					ui.Row(r.Context).WidthPercent(100).Padding(2, 8).Children(func() {
						card := ui.Row(r.Context).
							Grow(1).
							MinWidth(0).
							Padding(10, 12, 10, 8).
							Gap(10).
							Radius(10).
							AlignItems(ui.Center)
						if r.Selected() {
							card.Background(p.Selected).Border(1, p.SelectedBorder)
						} else if r.Hovered() {
							card.Background(p.Hover)
						}

						card.Children(func() {
							// Unread indicator dot + circular 34x34 sender avatar.
							ui.Row(r.Context).Gap(6).AlignItems(ui.Center).Shrink(0).Children(func() {
								dot := ui.Box(r.Context).Width(6).Height(6).Radius(3)
								if isUnread {
									dot.Background(p.Accent)
								}
								ui.Row(r.Context).
									Width(34).Height(34).Radius(17).
									Background(avColor).
									AlignItems(ui.Center).Justify(ui.Center).
									Children(func() {
										ui.Text(r.Context, initial).FontSize(13.5).Bold().TextColor(ui.RGB(255, 255, 255))
									})
							})

							// 3-line text stack: Sender + Time / Subject + Paperclip / Snippet
							ui.Column(r.Context).Grow(1).MinWidth(0).Gap(2).Children(func() {
								ui.Row(r.Context).MinWidth(0).Gap(6).AlignItems(ui.Center).Children(func() {
									sender := ui.Text(r.Context, m.FromName).FontSize(13).TextColor(p.Text).SingleLine().MinWidth(0).Grow(1)
									if isUnread {
										sender.Bold()
									}
									ui.Text(r.Context, formatShortTime(m.ReceivedAt)).FontSize(11).TextColor(p.TextSub).Shrink(0)
								})

								ui.Row(r.Context).MinWidth(0).Gap(5).AlignItems(ui.Center).Children(func() {
									subj := ui.Text(r.Context, m.Subject).FontSize(12.5).TextColor(p.Text).SingleLine().MinWidth(0).Grow(1)
									if isUnread {
										subj.Bold()
									}
									if m.HasAttachments {
										ui.Icon(r.Context, svgPaperclip).FontSize(12).TextColor(p.TextSub).Shrink(0)
									}
								})

								if m.Snippet != "" {
									ui.Text(r.Context, m.Snippet).FontSize(12).TextColor(p.TextMuted).SingleLine().MinWidth(0)
								}
							})
						})
					})
				})
			listChanged = listEl.Changed()
		})

		if listChanged || a.listSelected != prevSelected {
			if a.listSelected >= 0 && a.listSelected < len(emails) {
				a.selectEmail(emails[a.listSelected])
			} else {
				a.selectEmail(nil)
			}
		}

		// Auto-load next page when scrolled near bottom, with explicit status indicator.
		if acc != nil && folder != nil && query == "" {
			fKey := folderPaginationKey(acc.ID, folder.Name)
			curY := a.listScroll.Y
			curMaxY := a.listScroll.MaxY

			a.mu.Lock()
			if a.olderWaitScrollGrow && a.olderLoadingKey == "" {
				// Release the post-load latch only after layout reflects the newly appended rows
				// (MaxY grew) or the user explicitly scrolled back up away from the bottom.
				if curMaxY > a.olderSettledMaxY+20 || (curMaxY > 0 && curY < curMaxY-160) {
					a.olderWaitScrollGrow = false
				}
			}
			isLoadingOlder := a.olderLoadingKey == fKey
			waitGrow := a.olderWaitScrollGrow
			olderErr := ""
			if a.olderErrorKey == fKey {
				olderErr = a.olderErrorMsg
			}
			hasMore := folder.HasMore
			a.mu.Unlock()

			nearBottom := curMaxY > 0 && curY > 0 && curY >= curMaxY-80
			if !a.useSampleFallback && acc.Enabled && !unreadOnly && hasMore && !isLoadingOlder && !waitGrow && olderErr == "" && nearBottom {
				if a.loadOlderPageCurrent() {
					isLoadingOlder = true
				}
			}

			atFooterZone := curMaxY == 0 || curY >= curMaxY-80
			if isLoadingOlder {
				ui.Row(c.Key("older-loading")).Height(34).Padding(0, 12).Gap(7).
					AlignItems(ui.Center).Justify(ui.Center).Background(p.Content).Children(func() {
					ui.Spinner(c).Size(13, 13)
					ui.Text(c, "正在加载更早邮件…").FontSize(11.5).TextColor(p.TextMuted)
				})
			} else if olderErr != "" {
				ui.Row(c.Key("older-error")).Height(34).Padding(0, 12).
					AlignItems(ui.Center).Justify(ui.Center).Background(p.Content).Children(func() {
					retry := ui.Row(c.Key("older-retry")).Padding(4, 10).Radius(6).Cursor(ui.CursorPointer).Tooltip(olderErr)
					if retry.Hovered() {
						retry.Background(p.Hover)
					}
					if retry.Clicked() {
						a.mu.Lock()
						a.olderErrorKey = ""
						a.olderErrorMsg = ""
						a.olderWaitScrollGrow = false
						a.mu.Unlock()
						a.loadOlderPageCurrent()
					}
					retry.Children(func() {
						ui.Text(c, "加载更早邮件失败，点击重试").FontSize(11.5).TextColor(p.Danger)
					})
				})
			} else if !a.useSampleFallback && atFooterZone {
				if hasMore && acc.Enabled {
					ui.Row(c.Key("older-more-hint")).Height(32).Padding(0, 12).
						AlignItems(ui.Center).Justify(ui.Center).Background(p.Content).Children(func() {
						more := ui.Row(c.Key("load-more")).Padding(3, 10).Radius(6).Cursor(ui.CursorPointer)
						if more.Hovered() {
							more.Background(p.Hover)
						}
						if more.Clicked() {
							a.mu.Lock()
							a.olderWaitScrollGrow = false
							a.mu.Unlock()
							a.loadOlderPageCurrent()
						}
						more.Children(func() {
							ui.Text(c, "继续下滑加载更早邮件").FontSize(11.5).TextColor(p.TextSub)
						})
					})
				} else if !hasMore && len(emails) > 0 {
					ui.Row(c.Key("older-done")).Height(30).Padding(0, 12).
						AlignItems(ui.Center).Justify(ui.Center).Background(p.Content).Children(func() {
						ui.Text(c, "已加载全部邮件").FontSize(11.5).TextColor(p.TextSub)
					})
				}
			}
		}
	})
}

func (a *PrototypeApp) readerPaneView(c *ui.Context, p Palette) {
	a.mu.Lock()
	acc := a.state.CurrentAccount()
	m := a.state.SelectedEmail()
	mUnread := m != nil && m.Unread
	loading := a.state.BodyLoading
	htmlMode := a.state.BodyHTMLMode
	plainText := a.state.BodyPlainText
	blockedRemote := a.state.BodyBlockedRemote
	lightPaper := a.state.LightPaperBg
	paused := acc != nil && !acc.Enabled
	a.mu.Unlock()

	ui.Column(c).Fill().Background(p.Content).Children(func() {
		if m == nil {
			ui.Column(c).Fill().AlignItems(ui.Center).Justify(ui.Center).Gap(10).Children(func() {
				ui.Icon(c, svgMailOpen).FontSize(34).TextColor(p.TextSub.Alpha(0.6))
				ui.Text(c, "选择一封邮件开始阅读").FontSize(14).TextColor(p.TextMuted)
				ui.Text(c, "↑ / ↓ 切换邮件 · 空格翻页 · ⌘F 搜索").FontSize(12).TextColor(p.TextSub)
			})
			return
		}

		// Dedicated top icon action bar (separate from subject headline).
		ui.Row(c).Height(42).Padding(0, 16).Gap(4).AlignItems(ui.Center).Children(func() {
			readIcon := svgMailClosed
			readTip := "标为未读 (⌘⇧U)"
			if mUnread {
				readIcon = svgMailOpen
				readTip = "标为已读 (⌘⇧U)"
			}
			if iconAction(c, "rd-toggle-read", readIcon, readTip, paused, p) {
				a.triggerToggleRead()
			}

			if htmlMode && p.Dark {
				bgIcon := svgSun
				bgTip := "切换为浅色正文底"
				if lightPaper {
					bgIcon = svgMoon
					bgTip = "跟随深色正文底"
				}
				if iconAction(c, "rd-toggle-bg", bgIcon, bgTip, false, p) {
					a.mu.Lock()
					a.state.LightPaperBg = !a.state.LightPaperBg
					a.mu.Unlock()
					a.rerenderActiveHTML()
				}
			}

			ui.Spacer(c)

			if iconAction(c, "rd-close", svgClose, "关闭当前阅读", false, p) {
				a.listSelected = -1
				a.selectEmail(nil)
			}
		})
		ui.Box(c).Height(1).Background(p.Divider)

		// Spacious reading header: full-width subject + sender avatar row.
		initial, avColor := SenderAvatar(m.FromName, m.FromAddr)
		ui.Column(c).Padding(20, 26, 14, 26).Gap(14).Background(p.Content).Children(func() {
			ui.Text(c, m.Subject).FontSize(19).Bold().TextColor(p.Text)

			ui.Row(c).Gap(12).AlignItems(ui.Center).Children(func() {
				ui.Row(c).
					Width(36).Height(36).Radius(18).
					Background(avColor).
					AlignItems(ui.Center).Justify(ui.Center).Shrink(0).
					Children(func() {
						ui.Text(c, initial).FontSize(14).Bold().TextColor(ui.RGB(255, 255, 255))
					})

				ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
					ui.Row(c).MinWidth(0).Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Text(c, m.FromName).FontSize(13).Bold().TextColor(p.Text).Shrink(0)
						ui.Textf(c, "<%s>", m.FromAddr).FontSize(12).TextColor(p.TextMuted).SingleLine().MinWidth(0).Grow(1)
					})
					ui.Textf(c, "收件人：%s", m.To).FontSize(12).TextColor(p.TextMuted).SingleLine().MinWidth(0)
				})

				ui.Text(c, formatFullChineseTime(m.ReceivedAt)).FontSize(12).TextColor(p.TextSub).Shrink(0)
			})

			// Remote image blocked pill banner
			if htmlMode && blockedRemote > 0 {
				ui.Row(c).Padding(8, 12).Radius(8).Background(p.BannerBg).Border(1, p.SelectedBorder).Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Icon(c, svgImageOff).FontSize(14).TextColor(p.Accent).Shrink(0)
					ui.Textf(c, "已阻止 %d 处远程图片，保护隐私与网络边界", blockedRemote).
						FontSize(12).TextColor(p.Text).Grow(1)
					if ui.Button(c, "加载图片").Disabled(paused || a.remoteImgLoading).Clicked() {
						a.loadRemoteImagesForCurrent()
					}
				})
			}

			// Sleek attachment pill chips
			if len(m.Attachments) > 0 {
				ui.Row(c).Gap(8).Wrap().AlignItems(ui.Center).Children(func() {
					for _, att := range m.Attachments {
						attCopy := att
						safeName := render.SanitizeFilename(attCopy.Filename)
						chip := ui.Row(c.Key("att-"+attCopy.ID)).
							Padding(6, 10).
							Gap(6).
							Radius(8).
							Background(p.Surface).
							Border(1, p.Divider).
							AlignItems(ui.Center)
						if !paused {
							chip.Cursor(ui.CursorPointer)
							if chip.Hovered() {
								chip.Background(p.SurfaceStrong)
							}
							if chip.Clicked() {
								a.saveRealAttachment(m, attCopy)
							}
						}
						chip.Children(func() {
							ui.Icon(c, svgPaperclip).FontSize(12.5).TextColor(p.TextMuted).Shrink(0)
							ui.Text(c, safeName).FontSize(12).TextColor(p.Text)
							ui.Text(c, formatSize(attCopy.Size)).FontSize(11).TextColor(p.TextSub)
						})
					}
				})
			}
		})

		// Independent scrolling body container
		if loading {
			ui.Column(c).Grow(1).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
				ui.Text(c, "正在加载正文…").FontSize(13).TextColor(p.TextMuted)
			})
			return
		}

		if paused && !m.BodyCached {
			ui.Column(c).Grow(1).AlignItems(ui.Center).Justify(ui.Center).Gap(10).Children(func() {
				ui.Text(c, "账户已暂停，启用后可加载正文").FontSize(14).TextColor(p.Text)
				if ui.PrimaryButton(c, "前往设置启用账户").Clicked() {
					a.openSettings()
				}
			})
			return
		}

		if htmlMode && a.reader != nil {
			ui.WebView(c, a.reader.WebView()).Grow(1)
			return
		}

		ui.Scroll(c.Key("plain-body")).Focusable().TrackScroll(&a.plainScroll).Grow(1).Padding(12, 26, 28, 26).Children(func() {
			ui.Text(c, plainText).FontSize(14).TextColor(p.Text).Selectable()
		})
	})
}

var chineseWeekdays = [...]string{"周日", "周一", "周二", "周三", "周四", "周五", "周六"}

func formatFullChineseTime(t time.Time) string {
	return fmt.Sprintf("%d年%d月%d日 %s %02d:%02d",
		t.Year(), int(t.Month()), t.Day(), chineseWeekdays[t.Weekday()], t.Hour(), t.Minute())
}

func formatShortTime(t time.Time) string {
	now := time.Now()
	if t.Year() == now.Year() && t.YearDay() == now.YearDay() {
		return t.Format("15:04")
	}
	if t.Year() == now.Year() {
		return t.Format("01-02")
	}
	return t.Format("2006-01-02")
}

func formatSize(n int64) string {
	switch {
	case n >= 1024*1024*1024:
		return fmt.Sprintf("%.1f GB", float64(n)/(1024*1024*1024))
	case n >= 1024*1024:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	case n >= 1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func truncateRunes(s string, maxRunes int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxRunes {
		return string(r)
	}
	return string(r[:maxRunes]) + "…"
}
