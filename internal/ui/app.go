package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"mailo/internal/render"
	"mailo/internal/sample"
	"mailo/internal/store"
	"mailo/internal/webview"
)

// PrototypeApp manages the Milestone 1 native window, menu bar tray, application menu,
// isolated WebView reader, and layout persistence.
type PrototypeApp struct {
	mu           sync.Mutex
	state        *State
	prefsStore   *store.PrefsStore
	win          *mygo.Window
	tray         *mygo.Tray
	reader       *webview.Reader
	quitting     bool
	darkMode     bool
	windowActive bool

	// Pane widths & collapse (bound to ui.Split).
	sidebarWidth float32
	listWidth    float32
	autoCompact  bool

	// List & scroll handles.
	listState    ui.ListState
	listScroll   ui.ScrollState
	listSelected int
	plainScroll  ui.ScrollState
	searchHandle ui.Handle

	// 500ms dwell timer for marking read.
	dwellTimer *time.Timer
	dwellGen   uint64

	// Pending toast message from non-view callbacks.
	pendingToast string
}

// NewPrototypeApp builds a PrototypeApp backed by prefsStore.
func NewPrototypeApp(prefsStore *store.PrefsStore) *PrototypeApp {
	prefs, _ := prefsStore.Load()
	st := NewPrototypeState(prefs)
	return &PrototypeApp{
		state:        st,
		prefsStore:   prefsStore,
		sidebarWidth: float32(prefs.SidebarWidth),
		listWidth:    float32(prefs.ListWidth),
		listSelected: -1,
		windowActive: true,
	}
}

// Setup configures MyGo application hooks before App.Run().
func (a *PrototypeApp) Setup() error {
	if err := webview.RegisterScheme(); err != nil {
		return err
	}

	mygo.App.SetName("Mailo")
	mygo.App.SetActivationPolicy(mygo.ActivationPolicyRegular)

	mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) {
		a.mu.Lock()
		a.quitting = true
		a.cancelDwellLocked()
		a.mu.Unlock()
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
	a.installAppMenu()
	a.setupTray()

	prefs := a.state.Prefs
	winOpts := mygo.WindowOptions{
		Title:           "Mailo",
		Width:           prefs.WindowWidth,
		Height:          prefs.WindowHeight,
		MinWidth:        store.MinWindowWidth,
		MinHeight:       store.MinWindowHeight,
		BackgroundColor: "light-dark(#ffffff, #1d1e21)",
		Content:         ui.View(a.view),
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

func (a *PrototypeApp) installAppMenu() {
	accountItems := make([]*mygo.MenuItem, 0, 9)
	for i := 0; i < 9; i++ {
		idx := i
		accountItems = append(accountItems, &mygo.MenuItem{
			Label:       fmt.Sprintf("切换到第 %d 个账户", idx+1),
			Accelerator: fmt.Sprintf("CmdOrCtrl+%d", idx+1),
			Click: func(*mygo.MenuItem, *mygo.Window) {
				a.switchAccountByIndex(idx)
			},
		})
	}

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
		mygo.Separator(),
	}
	mailSubmenu = append(mailSubmenu, accountItems...)

	menu := mygo.NewMenu([]*mygo.MenuItem{
		{
			Label: "Mailo",
			Submenu: []*mygo.MenuItem{
				{Role: mygo.RoleAbout},
				mygo.Separator(),
				{
					Label:       "设置…",
					Accelerator: "CmdOrCtrl+,",
					Click: func(*mygo.MenuItem, *mygo.Window) {
						a.openSettings()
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
					Click: func(*mygo.MenuItem, *mygo.Window) {
						a.HideToMenuBar()
					},
				},
			},
		},
		{Role: mygo.RoleEditMenu},
		{
			Label:   "邮件",
			Submenu: mailSubmenu,
		},
		{Role: mygo.RoleWindowMenu},
	})
	mygo.App.SetMenu(menu)
}

func (a *PrototypeApp) setupTray() {
	tray, err := mygo.NewTray(mygo.TrayOptions{
		Icon:           TrayEnvelopePNG(),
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
					a.listSelected = -1
					a.cancelDwellLocked()
				}
				dark := a.darkMode
				a.mu.Unlock()
				if changed && a.reader != nil {
					a.reader.Clear(dark)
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
				a.setToast("已触发所有已启用账户同步（样例模式）")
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

func (a *PrototypeApp) switchAccountByIndex(idx int) {
	a.mu.Lock()
	changed := a.state.SelectAccountByIndex(idx)
	if changed {
		a.listSelected = -1
		a.cancelDwellLocked()
	}
	dark := a.darkMode
	a.mu.Unlock()
	if changed {
		if a.reader != nil {
			a.reader.Clear(dark)
		}
		a.invalidate()
	}
}

func (a *PrototypeApp) triggerRefreshCurrent() {
	a.mu.Lock()
	acc := a.state.CurrentAccount()
	if acc == nil || !acc.Enabled {
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()
	a.setToast(fmt.Sprintf("已刷新 %s（样例模式）", acc.Label()))
}

func (a *PrototypeApp) triggerToggleRead() {
	a.mu.Lock()
	changed := a.state.ToggleSelectedRead()
	if changed {
		a.cancelDwellLocked()
	}
	a.mu.Unlock()
	if changed {
		a.refreshTray()
		a.invalidate()
	}
}

func (a *PrototypeApp) focusSearch() {
	a.searchHandle.Focus()
	a.invalidate()
}

func (a *PrototypeApp) openSettings() {
	a.mu.Lock()
	a.state.SettingsOpen = true
	a.mu.Unlock()
	a.invalidate()
}

func (a *PrototypeApp) setToast(msg string) {
	a.mu.Lock()
	a.pendingToast = msg
	a.mu.Unlock()
	a.invalidate()
}

func (a *PrototypeApp) invalidate() {
	if a.win != nil {
		a.win.Invalidate()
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
	gen := a.state.BeginSelectEmail(m)
	acc := a.state.CurrentAccount()
	dark := a.darkMode
	lightPaper := a.state.LightPaperBg
	a.mu.Unlock()

	if a.reader != nil {
		a.reader.Clear(dark)
	}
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
		if !useHTML {
			a.state.BodyPlainText = m.PlainText
		}
		active := a.windowActive
		enabled := acc != nil && acc.Enabled
		a.mu.Unlock()

		if useHTML && a.reader != nil {
			res := a.reader.Show(webview.RenderInput{
				RawHTML:         m.HTML,
				InlineResources: m.InlineResources,
				DarkMode:        dark,
				LightBackground: lightPaper,
			})
			a.mu.Lock()
			if a.state.CanCommitBody(gen, m.Key) {
				a.state.BodyBlockedRemote = res.BlockedRemoteCount
				if m.Snippet == "" && res.PlainText != "" {
					m.Snippet = truncateRunes(res.PlainText, 64)
				}
			}
			a.mu.Unlock()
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

	ui.Column(c).Fill().Background(p.Content).Children(func() {
		a.toolbarView(c, p)
		ui.Box(c).Height(1).Background(p.Divider)
		a.workspaceView(c, p)
	})

	a.settingsModalView(c, p)
}

func (a *PrototypeApp) rerenderActiveHTML() {
	a.mu.Lock()
	m := a.state.SelectedEmail()
	htmlMode := a.state.BodyHTMLMode
	dark := a.darkMode
	lightPaper := a.state.LightPaperBg
	a.mu.Unlock()
	if m != nil && htmlMode && a.reader != nil {
		a.reader.Show(webview.RenderInput{
			RawHTML:         m.HTML,
			InlineResources: m.InlineResources,
			DarkMode:        dark,
			LightBackground: lightPaper,
		})
	}
}

func (a *PrototypeApp) toolbarView(c *ui.Context, p Palette) {
	a.mu.Lock()
	acc := a.state.CurrentAccount()
	paused := acc != nil && !acc.Enabled
	collapsed := a.state.Prefs.SidebarCollapsed || a.autoCompact
	a.mu.Unlock()

	ui.Row(c).Height(52).Padding(0, 14).Gap(8).AlignItems(ui.Center).Background(p.Sidebar).Children(func() {
		toggleLabel := "收起侧栏"
		if collapsed {
			toggleLabel = "展开侧栏"
		}
		if ui.Button(c, toggleLabel).Clicked() {
			a.mu.Lock()
			a.autoCompact = false
			a.state.Prefs.SidebarCollapsed = !a.state.Prefs.SidebarCollapsed
			a.mu.Unlock()
			a.savePrefs()
		}

		if ui.Button(c, "刷新").Disabled(paused).Tooltip("刷新当前账户 (⌘R)").Clicked() {
			a.triggerRefreshCurrent()
		}

		// Prototype simulation controls for verifying Milestone 1 acceptance criteria.
		if ui.Button(c, "+5新信").Disabled(paused).Tooltip("原型测试：模拟当前文件夹新增 5 封邮件").Clicked() {
			atTop := a.listScroll.Y <= 4
			a.mu.Lock()
			a.state.SimulateIncomingFive(atTop)
			a.mu.Unlock()
			a.refreshTray()
		}
		if ui.Button(c, "-2移走").Tooltip("原型测试：模拟移走 2 封新邮件").Clicked() {
			a.mu.Lock()
			a.state.SimulateRemoveTwoPending()
			a.mu.Unlock()
			a.refreshTray()
		}

		ui.Spacer(c)

		ui.TextInput(c.Key("search"), &a.state.SearchQuery).
			Bind(&a.searchHandle).
			Width(240).
			Placeholder("搜索当前文件夹已缓存邮件… (⌘F)").
			Label("搜索邮件")

		if ui.Button(c, "设置").Tooltip("设置 (⌘,)").Clicked() {
			a.openSettings()
		}
	})
}

func (a *PrototypeApp) workspaceView(c *ui.Context, p Palette) {
	a.mu.Lock()
	collapsed := a.state.Prefs.SidebarCollapsed || a.autoCompact
	a.mu.Unlock()

	if collapsed {
		split := ui.Split(c.Key("split-main-collapsed"), &a.listWidth,
			func() { a.listPaneView(c, p) },
			func() { a.readerPaneView(c, p) },
		).Grow(1).SplitReset(float32(store.DefaultListWidth)).SplitLimits(ui.SplitLimits{
			FirstMin:  float32(store.MinListWidth),
			FirstMax:  float32(store.MaxListWidth),
			SecondMin: 320,
		})
		if split.Changed() {
			a.savePrefs()
		}
		return
	}

	outer := ui.Split(c.Key("split-outer"), &a.sidebarWidth,
		func() { a.sidebarView(c, p) },
		func() {
			inner := ui.Split(c.Key("split-inner"), &a.listWidth,
				func() { a.listPaneView(c, p) },
				func() { a.readerPaneView(c, p) },
			).Fill().SplitReset(float32(store.DefaultListWidth)).SplitLimits(ui.SplitLimits{
				FirstMin:  float32(store.MinListWidth),
				FirstMax:  float32(store.MaxListWidth),
				SecondMin: 320,
			})
			if inner.Changed() {
				a.savePrefs()
			}
		},
	).Grow(1).SplitReset(float32(store.DefaultSidebarWidth)).SplitLimits(ui.SplitLimits{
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

	ui.Column(c).Fill().Background(p.Sidebar).Padding(10, 8).Gap(4).Children(func() {
		ui.Row(c).Padding(4, 8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "账户（样例原型）").FontSize(11).Bold().TextColor(p.TextMuted).Grow(1)
		})

		ui.Scroll(c.Key("sidebar-scroll")).Grow(1).Children(func() {
			ui.Column(c).Gap(2).Children(func() {
				for idx, acc := range accounts {
					accCopy := acc
					accIdx := idx
					isSelectedInbox := selAccID == accCopy.ID && accCopy.Inbox() != nil && selFolder == accCopy.Inbox().Name
					rowBg := p.Sidebar
					if isSelectedInbox {
						rowBg = p.Selected
					}

					row := ui.Row(c.Key("acc-"+accCopy.ID)).
						Padding(6, 8).
						Gap(6).
						Radius(6).
						AlignItems(ui.Center).
						Background(rowBg).
						Tooltip(accCopy.Email).
						Cursor(ui.CursorPointer)
					if row.Hovered() && !isSelectedInbox {
						row.Background(p.Hover)
					}

					// Build account row with expand toggle, provider badge, name, and unread/paused indicator.
					row.Children(func() {
						arrow := "▸"
						if accCopy.Expanded {
							arrow = "▾"
						}
						arrowBtn := ui.Button(c.Key("exp-"+accCopy.ID), arrow).Padding(2, 4).FontSize(11)
						if arrowBtn.Clicked() {
							a.mu.Lock()
							accCopy.Expanded = !accCopy.Expanded
							a.mu.Unlock()
						}

						glyph, col := ProviderBadge(accCopy.Provider)
						ui.Row(c).Width(18).Height(18).Radius(4).
							Background(ui.RGB(col.R, col.G, col.B)).
							AlignItems(ui.Center).Justify(ui.Center).Shrink(0).Children(func() {
							ui.Text(c, glyph).FontSize(10).Bold().TextColor(ui.RGB(255, 255, 255))
						})

						ui.Text(c, accCopy.Label()).
							FontSize(13).
							TextColor(p.Text).
							NoWrap().
							Ellipsis("…").
							Grow(1)

						if !accCopy.Enabled {
							ui.Text(c, "已暂停").FontSize(11).TextColor(p.TextMuted).Shrink(0)
						} else if inbox := accCopy.Inbox(); inbox != nil && inbox.UnreadCount > 0 {
							ui.Textf(c, "%d", inbox.UnreadCount).FontSize(12).Bold().TextColor(p.Accent).Shrink(0)
						}
					})

					if row.Clicked() {
						a.mu.Lock()
						changed := a.state.SelectAccount(accCopy.ID)
						if changed {
							a.listSelected = -1
							a.cancelDwellLocked()
						}
						dark := a.darkMode
						a.mu.Unlock()
						if changed && a.reader != nil {
							a.reader.Clear(dark)
						}
					}

					if accCopy.Expanded {
						for _, f := range accCopy.Folders {
							fCopy := f
							isSelFolder := selAccID == accCopy.ID && selFolder == fCopy.Name
							fBg := p.Sidebar
							if isSelFolder {
								fBg = p.Selected
							}
							fRow := ui.Row(c.Key("f-"+accCopy.ID+"-"+fCopy.Name)).
								Padding(5, 8, 5, 32).
								Gap(6).
								Radius(6).
								AlignItems(ui.Center).
								Background(fBg).
								Cursor(ui.CursorPointer)
							if fRow.Hovered() && !isSelFolder {
								fRow.Background(p.Hover)
							}
							if fRow.Clicked() {
								a.mu.Lock()
								changed := a.state.SelectFolder(accCopy.ID, fCopy.Name)
								if changed {
									a.listSelected = -1
									a.cancelDwellLocked()
								}
								dark := a.darkMode
								a.mu.Unlock()
								if changed && a.reader != nil {
									a.reader.Clear(dark)
								}
							}
							fRow.Children(func() {
								ui.Text(c, fCopy.DisplayName).FontSize(12).TextColor(p.Text).Grow(1).NoWrap().Ellipsis("…")
								if fCopy.Name == "INBOX" && accCopy.Enabled && fCopy.UnreadCount > 0 {
									ui.Textf(c, "%d", fCopy.UnreadCount).FontSize(11).TextColor(p.TextMuted)
								}
							})
						}
					}

					// Quick reorder helper in prototype (drag-and-drop backed by SQLite in Milestone 2).
					_ = accIdx
				}
			})
		})

		ui.Divider(c)
		if ui.Button(c, "＋ 添加账户（里程碑 2 接入）").Clicked() {
			a.openSettings()
		}
	})
}

func (a *PrototypeApp) listPaneView(c *ui.Context, p Palette) {
	a.mu.Lock()
	acc := a.state.CurrentAccount()
	folder := a.state.CurrentFolder()
	emails := a.state.VisibleEmails()
	pendingCount := len(a.state.PendingNew)
	query := strings.TrimSpace(a.state.SearchQuery)
	a.listSelected = a.state.SelectedIndex(emails)
	a.mu.Unlock()

	// If user scrolled back to the top while pending emails exist, flush them automatically.
	if pendingCount > 0 && a.listScroll.Y <= 4 {
		a.mu.Lock()
		a.state.FlushPendingNew()
		emails = a.state.VisibleEmails()
		pendingCount = 0
		a.listSelected = a.state.SelectedIndex(emails)
		a.mu.Unlock()
	}

	ui.Column(c).Fill().Background(p.Content).Children(func() {
		// Folder header
		ui.Row(c).Padding(10, 14).Gap(8).AlignItems(ui.Center).Children(func() {
			title := "收件箱"
			if folder != nil {
				title = folder.DisplayName
			}
			ui.Text(c, title).FontSize(14).Bold().TextColor(p.Text).Grow(1)
			if acc != nil && !acc.Enabled {
				ui.Text(c, "已暂停 · 仅缓存").FontSize(11).TextColor(p.TextMuted)
			} else if query != "" {
				ui.Textf(c, "已缓存匹配 %d 封", len(emails)).FontSize(11).TextColor(p.TextMuted)
			}
		})
		ui.Box(c).Height(1).Background(p.Divider)

		// Pending new emails banner (shown only when scrolled down in history).
		if pendingCount > 0 {
			banner := ui.Row(c.Key("pending-banner")).
				Padding(8, 14).
				Background(p.BannerBg).
				AlignItems(ui.Center).
				Justify(ui.Center).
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
			ui.Box(c).Height(1).Background(p.Divider)
		}

		if len(emails) == 0 {
			ui.Column(c).Grow(1).AlignItems(ui.Center).Justify(ui.Center).Padding(24).Gap(6).Children(func() {
				if query != "" {
					ui.Text(c, "未在已缓存邮件中找到匹配结果").FontSize(13).TextColor(p.Text)
					ui.Text(c, "更早的历史邮件可能尚未加载").FontSize(12).TextColor(p.TextMuted)
				} else {
					ui.Text(c, "此文件夹暂无邮件").FontSize(13).TextColor(p.TextMuted)
				}
			})
			return
		}

		a.listState.Selected = &a.listSelected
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

		prevSelected := a.listSelected
		listEl := ui.List(c.Key("email-list"), &a.listState, len(emails)).
			TrackScroll(&a.listScroll).
			Grow(1).
			Rows(func(r ui.ListRow) {
				m := emails[r.Index]
				bg := p.Content
				if r.Selected() {
					bg = p.Selected
				} else if r.Hovered() {
					bg = p.Hover
				}

				ui.Column(r.Context).
					Padding(10, 14).
					Gap(3).
					MinHeight(78).
					Background(bg).
					Children(func() {
						// Row 1: unread dot + sender + attachment + time
						ui.Row(r.Context).Gap(6).AlignItems(ui.Center).Children(func() {
							if m.Unread {
								ui.Box(r.Context).Width(7).Height(7).Radius(4).Background(p.Accent).Shrink(0)
							}
							sender := ui.Text(r.Context, m.FromName).FontSize(13).TextColor(p.Text).NoWrap().Ellipsis("…").Grow(1)
							if m.Unread {
								sender.Bold()
							}
							if m.HasAttachments {
								ui.Text(r.Context, "📎").FontSize(11).TextColor(p.TextMuted).Shrink(0)
							}
							ui.Text(r.Context, formatShortTime(m.ReceivedAt)).FontSize(11).TextColor(p.TextMuted).Shrink(0)
						})

						// Row 2: subject
						subj := ui.Text(r.Context, m.Subject).FontSize(13).TextColor(p.Text).NoWrap().Ellipsis("…")
						if m.Unread {
							subj.Bold()
						}

						// Row 3: snippet (omitted when unavailable per design 0004)
						if m.Snippet != "" {
							ui.Text(r.Context, m.Snippet).FontSize(12).TextColor(p.TextMuted).NoWrap().Ellipsis("…")
						}
					})
				ui.Box(r.Context).Height(1).Background(p.Divider)
			})

		if listEl.Changed() || a.listSelected != prevSelected {
			if a.listSelected >= 0 && a.listSelected < len(emails) {
				a.selectEmail(emails[a.listSelected])
			} else {
				a.selectEmail(nil)
			}
		}
	})
}

func (a *PrototypeApp) readerPaneView(c *ui.Context, p Palette) {
	a.mu.Lock()
	acc := a.state.CurrentAccount()
	m := a.state.SelectedEmail()
	loading := a.state.BodyLoading
	htmlMode := a.state.BodyHTMLMode
	plainText := a.state.BodyPlainText
	blockedRemote := a.state.BodyBlockedRemote
	lightPaper := a.state.LightPaperBg
	paused := acc != nil && !acc.Enabled
	a.mu.Unlock()

	ui.Column(c).Fill().Background(p.Content).Children(func() {
		if m == nil {
			ui.Column(c).Fill().AlignItems(ui.Center).Justify(ui.Center).Gap(6).Children(func() {
				ui.Text(c, "选择一封邮件开始阅读").FontSize(14).TextColor(p.TextMuted)
				ui.Text(c, "支持 ↑ / ↓ 切换，空格翻页，⌘F 搜索").FontSize(12).TextColor(p.TextMuted)
			})
			return
		}

		// Fixed native email header
		ui.Column(c).Padding(16, 22, 12, 22).Gap(6).Background(p.Content).Children(func() {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, m.Subject).FontSize(17).Bold().TextColor(p.Text).Grow(1)
				readLabel := "标为未读"
				if m.Unread {
					readLabel = "标为已读"
				}
				if ui.Button(c, readLabel).Disabled(paused).Tooltip("切换已读状态 (⌘⇧U)").Clicked() {
					a.triggerToggleRead()
				}
				if htmlMode && p.Dark {
					bgLabel := "浅色正文底"
					if lightPaper {
						bgLabel = "跟随深色底"
					}
					if ui.Button(c, bgLabel).Clicked() {
						a.mu.Lock()
						a.state.LightPaperBg = !a.state.LightPaperBg
						a.mu.Unlock()
						a.rerenderActiveHTML()
					}
				}
			})

			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Textf(c, "%s <%s>", m.FromName, m.FromAddr).FontSize(13).Bold().TextColor(p.Text).Grow(1)
				ui.Text(c, m.ReceivedAt.Format("2006-01-02 15:04")).FontSize(12).TextColor(p.TextMuted)
			})
			ui.Textf(c, "收件人：%s", m.To).FontSize(12).TextColor(p.TextMuted)

			// Remote image blocked banner
			if htmlMode && blockedRemote > 0 {
				ui.Row(c).Padding(8, 12).Radius(6).Background(p.BannerBg).Gap(10).AlignItems(ui.Center).Children(func() {
					ui.Textf(c, "已阻止 %d 处远程图片或外部资源，保护隐私与网络边界", blockedRemote).
						FontSize(12).TextColor(p.Text).Grow(1)
					if ui.Button(c, "加载图片").Disabled(paused).Clicked() {
						a.setToast("真实远程图片安全网关将在里程碑 3 接入")
					}
				})
			}

			// Attachments bar
			if len(m.Attachments) > 0 {
				ui.Row(c).Gap(8).Padding(4, 0, 0, 0).AlignItems(ui.Center).Children(func() {
					for _, att := range m.Attachments {
						attCopy := att
						safeName := render.SanitizeFilename(attCopy.Filename)
						if ui.Button(c.Key("att-"+attCopy.ID), fmt.Sprintf("📎 %s (%s) · 下载", safeName, formatSize(attCopy.Size))).
							Disabled(paused).Clicked() {
							a.saveAttachment(attCopy)
						}
					}
				})
			}
		})

		ui.Box(c).Height(1).Background(p.Divider)

		// Independent scrolling body container
		if loading {
			ui.Column(c).Grow(1).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
				ui.Text(c, "正在加载正文…").FontSize(13).TextColor(p.TextMuted)
			})
			return
		}

		if paused && !m.BodyCached {
			ui.Column(c).Grow(1).AlignItems(ui.Center).Justify(ui.Center).Gap(8).Children(func() {
				ui.Text(c, "账户已暂停，启用后可加载正文").FontSize(14).TextColor(p.Text)
				if ui.PrimaryButton(c, "打开设置启用账户").Clicked() {
					a.openSettings()
				}
			})
			return
		}

		if htmlMode && a.reader != nil {
			ui.WebView(c, a.reader.WebView()).Grow(1)
			return
		}

		ui.Scroll(c.Key("plain-body")).Focusable().TrackScroll(&a.plainScroll).Grow(1).Padding(18, 24).Children(func() {
			ui.Text(c, plainText).FontSize(14).TextColor(p.Text).Selectable()
		})
	})
}

func (a *PrototypeApp) settingsModalView(c *ui.Context, p Palette) {
	ui.Modal(c, &a.state.SettingsOpen, func() {
		ui.Column(c).Width(460).Gap(14).Children(func() {
			ui.Text(c, "设置 · 桌面原型验证").FontSize(17).Bold().TextColor(p.Text)
			ui.Text(c, "用于验收账户暂停、菜单栏提醒开关与账户排序。真实账户与代理配置将在里程碑 2 接入。").
				FontSize(12).TextColor(p.TextMuted)

			ui.Divider(c)

			a.mu.Lock()
			accounts := append([]*sample.Account(nil), a.state.Accounts...)
			a.mu.Unlock()

			for idx, acc := range accounts {
				accCopy := acc
				i := idx
				ui.Column(c.Key("set-"+accCopy.ID)).Padding(10).Radius(8).Background(p.Sidebar).Gap(8).Children(func() {
					ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
						ui.Text(c, accCopy.Email).FontSize(13).Bold().TextColor(p.Text).Grow(1)
						if ui.Button(c, "上移").Disabled(i == 0).Clicked() {
							a.mu.Lock()
							a.state.ReorderAccount(i, i-1)
							a.mu.Unlock()
							a.refreshTray()
						}
						if ui.Button(c, "下移").Disabled(i == len(accounts)-1).Clicked() {
							a.mu.Lock()
							a.state.ReorderAccount(i, i+2)
							a.mu.Unlock()
							a.refreshTray()
						}
					})
					ui.Row(c).Gap(16).AlignItems(ui.Center).Children(func() {
						enabled := accCopy.Enabled
						if ui.Checkbox(c.Key("en-"+accCopy.ID), &enabled, "启用账户").Changed() {
							a.mu.Lock()
							accCopy.Enabled = enabled
							if !enabled {
								a.cancelDwellLocked()
							}
							a.mu.Unlock()
							a.refreshTray()
						}
						notify := accCopy.NotifyBadge
						if ui.Checkbox(c.Key("nt-"+accCopy.ID), &notify, "菜单栏未读提醒").Changed() {
							a.mu.Lock()
							accCopy.NotifyBadge = notify
							a.mu.Unlock()
							a.refreshTray()
						}
					})
				})
			}

			ui.Row(c).Justify(ui.End).Gap(8).Children(func() {
				if ui.PrimaryButton(c, "完成").Clicked() {
					a.state.SettingsOpen = false
				}
			})
		})
	})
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
