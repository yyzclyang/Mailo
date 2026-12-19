package ui

import (
	"context"
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"mailo/internal/netx"
	"mailo/internal/sample"
	"mailo/internal/store"
)

// SettingsUIState holds form state for Settings -> Accounts, Appearance, Network, and Cache tabs.
type SettingsUIState struct {
	Tab string // "accounts" | "appearance" | "network" | "cache"

	// Global proxy form
	GlobalName        string
	GlobalURL         string
	GlobalUser        string
	GlobalPass        string
	GlobalPassTouched bool
	GlobalAllowImg    bool
	GlobalStatus      string

	// Add account sheet (standalone multi-step flow)
	AddOpen          bool
	AddStep          string // "email" | "credentials"
	AddShowProviders bool   // expands in-place "或 / 选择提供商" grouped list under email input
	AddHelpOpen      bool
	AddProvider      string // "qq" | "163" | "gmail" | "outlook"
	AddEmail         string
	AddPassword      string
	AddMode          string // "direct" | "global" | "custom" | "system"
	AddCustomName    string
	AddCustomURL     string
	AddCustomUser    string
	AddCustomPass    string
	AddOAuthURL      string
	AddGmailPassword bool
	ReauthID         string
	ReauthOAuth      bool
	AddSaving        chan struct{}
	AddTesting       bool
	AddTestGen       uint64
	AddCancel        context.CancelFunc
	AddError         string
	AddSuccess       string

	// Rename inline state
	RenameAccountID string
	RenameDraft     string

	// Existing-account network mode editor state
	NetEditAccountID         string
	NetEditMode              string
	NetEditCustomName        string
	NetEditCustomURL         string
	NetEditCustomUser        string
	NetEditCustomPass        string
	NetEditCustomPassTouched bool
	NetEditAllowImg          bool
	NetEditError             string

	// Confirm delete modal
	ConfirmDeleteID    string
	ConfirmDeleteEmail string

	// Cache management tab state (design 0004)
	CacheSummary          store.CacheSummary
	CacheStatus           string
	ConfirmClearAllPaused []store.AccountCacheStat
}

func newSettingsUIState() SettingsUIState {
	return SettingsUIState{
		Tab:     "accounts",
		AddStep: "email",
		AddMode: string(netx.ModeDirect),
	}
}

func (a *PrototypeApp) loadNetworkFormFromDB() {
	if a.db == nil {
		return
	}
	gp, err := a.db.GetGlobalProxy()
	if err != nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if gp == nil {
		a.settings.GlobalName = ""
		a.settings.GlobalURL = ""
		a.settings.GlobalUser = ""
		a.settings.GlobalPass = ""
		a.settings.GlobalPassTouched = false
		a.settings.GlobalAllowImg = false
		return
	}
	a.settings.GlobalName = gp.Name
	a.settings.GlobalURL = gp.URL
	a.settings.GlobalUser = gp.Username
	a.settings.GlobalPass = ""
	a.settings.GlobalPassTouched = false
	a.settings.GlobalAllowImg = gp.AllowRemoteImages
}

// ReloadAccountsFromDB refreshes the sidebar accounts from SQLite when DB is attached.
func (a *PrototypeApp) ReloadAccountsFromDB() {
	if a.db == nil {
		return
	}
	recs, err := a.db.ListAccounts()
	if err != nil {
		return
	}

	a.mu.Lock()
	if len(recs) == 0 && a.useSampleFallback {
		a.mu.Unlock()
		return
	}

	prevByID := make(map[string]*sample.Account, len(a.state.Accounts))
	for _, acc := range a.state.Accounts {
		prevByID[acc.ID] = acc
	}

	accounts := make([]*sample.Account, 0, len(recs))
	for _, rec := range recs {
		acc := &sample.Account{
			ID:          rec.ID,
			Provider:    rec.Provider,
			UsesOAuth:   rec.UsesOAuth,
			Email:       rec.Email,
			DisplayName: rec.DisplayName,
			NetworkMode: networkModeLabel(rec.NetworkMode),
			Enabled:     rec.Enabled,
			NotifyBadge: rec.NotifyBadge,
			Expanded:    false,
			Folders: []*sample.Folder{
				{Name: "INBOX", DisplayName: "收件箱"},
			},
		}
		if prev, ok := prevByID[rec.ID]; ok {
			acc.Expanded = prev.Expanded
			acc.Folders = prev.Folders
			acc.ConnError = prev.ConnError
		}
		accounts = append(accounts, acc)
	}
	a.state.Accounts = accounts

	// Ensure selected account remains valid.
	if a.state.CurrentAccount() == nil {
		if len(accounts) > 0 {
			a.state.SelectedAccountID = accounts[0].ID
			a.state.SelectedFolder = "INBOX"
		} else {
			a.state.SelectedAccountID = ""
			a.state.SelectedFolder = ""
		}
		a.state.clearSelectionAndPending()
		a.listSelected = -1
	}
	a.mu.Unlock()

	a.refreshTray()
	a.installAppMenu()
	a.invalidate()
}

// settingsWindowView renders the native macOS Settings window using the real system
// traffic-light close button at the top-left and a VibrancySidebar navigation rail.
func (a *PrototypeApp) settingsWindowView(c *ui.Context) {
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

	if c.Shortcut(0, ui.KeyEscape) {
		a.closeSettingsWindow()
		return
	}

	bar := c.TitleBar()
	topInset := max(bar.Height, float32(44))

	root := ui.Row(c).Fill().AlignItems(ui.Stretch)
	if !c.Vibrancy() {
		root.Background(p.Shell)
	}
	root.Children(func() {
		// Left macOS frosted-glass navigation rail (leaves topInset clear for native traffic lights).
		ui.Column(c).Width(186).Shrink(0).Children(func() {
			ui.Box(c).Height(topInset).DragWindow()
			ui.Column(c).Grow(1).Padding(4, 12, 16, 12).Gap(4).Children(func() {
				ui.Text(c, "设置").FontSize(16).Bold().TextColor(p.Text).Padding(0, 10, 10, 10).DragWindow()
				for _, item := range []struct {
					id    string
					label string
					icon  *ui.SVG
				}{
					{"accounts", "邮箱账户", svgAccounts},
					{"appearance", "外观主题", svgContrast},
					{"network", "网络与代理", svgNetwork},
					{"cache", "本地缓存", svgCache},
				} {
					it := item
					active := a.settings.Tab == it.id
					nav := ui.Row(c.Key("snav-"+it.id)).
						Padding(8, 10).Gap(9).Radius(8).
						AlignItems(ui.Center).Cursor(ui.CursorPointer)
					fg := p.Text
					icCol := p.TextMuted
					if active {
						nav.Background(p.SidebarActiveBg)
						fg = p.SidebarActiveText
						icCol = p.SidebarActiveText
					} else if nav.Hovered() {
						nav.Background(p.Hover)
					}
					if nav.Clicked() {
						a.settings.Tab = it.id
						if it.id == "network" {
							a.loadNetworkFormFromDB()
						} else if it.id == "cache" {
							a.refreshCacheSummary()
						}
					}
					nav.Children(func() {
						ui.Icon(c, it.icon).FontSize(14).TextColor(icCol).Shrink(0)
						t := ui.Text(c, it.label).FontSize(13).TextColor(fg)
						if active {
							t.Bold()
						}
					})
				}
			})
		})

		ui.Box(c).Width(1).Background(p.Divider).Shrink(0)

		// Right spacious content area with draggable top strip.
		ui.Column(c).Grow(1).MinWidth(0).Background(p.Content).Children(func() {
			ui.Box(c).Height(22).DragWindow()
			ui.Scroll(c.Key("settings-body")).Grow(1).MinWidth(0).Padding(0, 26, 24, 26).Children(func() {
				switch a.settings.Tab {
				case "appearance":
					a.settingsAppearanceTab(c, p)
				case "network":
					a.settingsNetworkTab(c, p)
				case "cache":
					a.settingsCacheTab(c, p)
				default:
					a.settingsAccountsTab(c, p)
				}
			})
		})
	})
}

func (a *PrototypeApp) settingsAppearanceTab(c *ui.Context, p Palette) {
	a.mu.Lock()
	curMode := store.NormalizeThemeMode(a.state.Prefs.ThemeMode)
	a.mu.Unlock()

	ui.Column(c).Gap(14).Children(func() {
		ui.Text(c, "外观主题").FontSize(14).Bold().TextColor(p.Text)
		ui.Text(c, "切换浅色、深色或自动跟随 macOS 系统外观；窗口材质、界面与邮件正文底色会同步更新。").
			FontSize(12).TextColor(p.TextMuted)

		// Three macOS System Settings-style visual theme cards
		ui.Row(c).Gap(14).Children(func() {
			for _, item := range []struct {
				mode  string
				label string
				desc  string
			}{
				{store.ThemeSystem, "跟随系统", "自动匹配 macOS 外观"},
				{store.ThemeLight, "浅色", "通透冰雾与纯白卡片"},
				{store.ThemeDark, "深色", "深邃玻璃与曜黑阅读"},
			} {
				it := item
				selected := curMode == it.mode
				borderCol := p.Divider
				var borderW float32 = 1
				if selected {
					borderCol = p.Accent
					borderW = 2
				}
				card := ui.Column(c.Key("theme-card-"+it.mode)).
					Grow(1).
					MinWidth(0).
					Padding(10).
					Gap(8).
					Radius(10).
					Background(p.Surface).
					Border(borderW, borderCol).
					AlignItems(ui.Center).
					Cursor(ui.CursorPointer)
				if !selected && card.Hovered() {
					card.Background(p.SurfaceStrong)
				}
				if card.Clicked() {
					a.SetThemeMode(it.mode)
				}
				card.Children(func() {
					// Mini window thumbnail preview (proportional widths so all 3 cards align equally)
					renderThumbHalf := func(shell, cardBg, lineBg, accent ui.Color, sideW float32) {
						ui.Row(c).Grow(1).MinWidth(0).Height(56).Background(shell).Padding(6).Gap(4).Children(func() {
							ui.Column(c).Width(sideW).Gap(4).Shrink(0).Children(func() {
								ui.Box(c).Height(6).Radius(3).Background(accent)
								ui.Box(c).Height(5).Radius(2.5).Background(lineBg)
								ui.Box(c).Height(5).Radius(2.5).Background(lineBg)
							})
							ui.Column(c).Grow(1).MinWidth(0).Radius(5).Background(cardBg).Padding(5).Gap(4).Children(func() {
								ui.Box(c).Height(5).WidthPercent(70).Radius(2.5).Background(lineBg)
								ui.Box(c).Height(4).WidthPercent(95).Radius(2).Background(lineBg.Alpha(0.55))
								ui.Box(c).Height(4).WidthPercent(80).Radius(2).Background(lineBg.Alpha(0.4))
							})
						})
					}

					ui.Row(c).WidthPercent(100).Height(56).Radius(7).Clip().Border(1, p.CardBorder).Children(func() {
						switch it.mode {
						case store.ThemeLight:
							renderThumbHalf(LightPalette.Shell, LightPalette.Content, LightPalette.SurfaceStrong, LightPalette.SidebarActiveBg, 22)
						case store.ThemeDark:
							renderThumbHalf(DarkPalette.Shell, DarkPalette.Content, DarkPalette.SurfaceStrong, DarkPalette.SidebarActiveBg, 22)
						default:
							renderThumbHalf(LightPalette.Shell, LightPalette.Content, LightPalette.SurfaceStrong, LightPalette.SidebarActiveBg, 14)
							renderThumbHalf(DarkPalette.Shell, DarkPalette.Content, DarkPalette.SurfaceStrong, DarkPalette.SidebarActiveBg, 14)
						}
					})

					lbl := ui.Text(c, it.label).FontSize(13).TextColor(p.Text)
					if selected {
						lbl.Bold()
					}
					ui.Text(c, it.desc).FontSize(11).TextColor(p.TextMuted)
				})
			}
		})

		ui.Row(c).Padding(10, 12).Radius(8).Background(p.Surface).Border(1, p.Divider).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Icon(c, svgSun).FontSize(14).TextColor(p.TextMuted).Shrink(0)
			ui.Text(c, "提示：也可随时点击主窗口右上角的主题图标在「跟随系统 / 浅色 / 深色」之间一键切换。").
				FontSize(11.5).TextColor(p.TextMuted)
		})
	})
}

func (a *PrototypeApp) settingsNetworkTab(c *ui.Context, p Palette) {
	ui.Column(c).Gap(12).Children(func() {
		ui.Text(c, "全局代理").FontSize(14).Bold().TextColor(p.Text)
		ui.Text(c, "支持 socks5://host:port 或 http://host:port，代理密码加密保存在本地数据库。").
			FontSize(12).TextColor(p.TextMuted)

		ui.Column(c).Padding(14).Radius(10).Background(p.Surface).Border(1, p.Divider).Gap(10).Children(func() {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "名称").Width(56).FontSize(12).TextColor(p.TextMuted)
				ui.TextInput(c.Key("gp-name"), &a.settings.GlobalName).Grow(1).Placeholder("本地代理")
			})
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "链接").Width(56).FontSize(12).TextColor(p.TextMuted)
				ui.TextInput(c.Key("gp-url"), &a.settings.GlobalURL).Grow(1).Placeholder("socks5://127.0.0.1:1080")
			})
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "账户").Width(56).FontSize(12).TextColor(p.TextMuted)
				ui.TextInput(c.Key("gp-user"), &a.settings.GlobalUser).Grow(1).Placeholder("可选")
			})
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "密码").Width(56).FontSize(12).TextColor(p.TextMuted)
				if ui.TextInput(c.Key("gp-pass"), &a.settings.GlobalPass).Password().Grow(1).Placeholder("可选（留空保持不变）").Changed() {
					a.settings.GlobalPassTouched = true
				}
			})
			ui.Box(c).Height(1).Margin(2, 0).Background(p.Divider)
			if toggleSwitch(c, "gp-allow-img", "允许通过此代理加载远程图片", a.settings.GlobalAllowImg, p) {
				a.settings.GlobalAllowImg = !a.settings.GlobalAllowImg
			}
			ui.Text(c, "代理负责阻止对本机和内网的访问，请仅信任具备此能力的代理；更换代理地址后将重置此授权。").
				FontSize(11).TextColor(p.TextSub)
		})

		if a.settings.GlobalStatus != "" {
			ui.Text(c, a.settings.GlobalStatus).FontSize(12).TextColor(p.Accent)
		}

		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			if a.db != nil && pillButton(c, "gp-clear", "清除全局代理", "danger", false, p) {
				if err := a.db.DeleteGlobalProxy(a.secrets); err != nil {
					a.settings.GlobalStatus = "清除失败：" + err.Error()
				} else {
					a.loadNetworkFormFromDB()
					a.cancelAndRestartGlobalProxyAccounts()
					a.settings.GlobalStatus = "已清除全局代理，并已断开使用全局代理的活跃连接"
				}
			}
			ui.Spacer(c)
			if a.db != nil && pillButton(c, "gp-save", "保存全局代理", "primary", false, p) {
				if a.settings.GlobalPassTouched && a.settings.GlobalPass != "" {
					a.db.RetryCredentialUnlock()
				}
				rec, urlChanged, err := a.db.SaveProxy(store.ProxyRecord{
					ID:                store.GlobalProxyID,
					Scope:             "global",
					Name:              a.settings.GlobalName,
					URL:               a.settings.GlobalURL,
					Username:          a.settings.GlobalUser,
					AllowRemoteImages: a.settings.GlobalAllowImg,
				}, a.settings.GlobalPass, a.settings.GlobalPassTouched, a.secrets)
				if err != nil {
					a.settings.GlobalStatus = "保存失败：" + err.Error()
				} else {
					a.settings.GlobalAllowImg = rec.AllowRemoteImages
					a.settings.GlobalPass = ""
					a.settings.GlobalPassTouched = false
					a.cancelAndRestartGlobalProxyAccounts()
					if urlChanged {
						a.settings.GlobalStatus = "已保存全局代理（地址变更，已重置代理密码与远程图片许可，并重连受影响账户）"
					} else {
						a.settings.GlobalStatus = "已保存全局代理（已通知受影响账户重建连接）"
					}
				}
			}
		})
	})
}

func (a *PrototypeApp) settingsAccountsTab(c *ui.Context, p Palette) {
	ui.Column(c).Gap(12).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Text(c, "邮箱账户").FontSize(14).Bold().TextColor(p.Text).Grow(1)
			if pillButton(c, "acc-add-btn", "＋ 添加账户", "primary", false, p) {
				a.openAddAccount()
			}
		})

		if a.settings.ConfirmDeleteID != "" {
			ui.Column(c).Padding(12).Radius(10).Background(p.BannerBg).Border(1, p.SelectedBorder).Gap(8).Children(func() {
				ui.Textf(c, "确认移除账户 %s？", a.settings.ConfirmDeleteEmail).FontSize(13).Bold().TextColor(p.Danger)
				ui.Text(c, "将清除本地缓存及该账户专属凭据，不删除服务器邮件，并保留共享全局代理。").
					FontSize(12).TextColor(p.TextMuted)
				ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
					if pillButton(c, "del-cancel", "取消", "secondary", false, p) {
						a.settings.ConfirmDeleteID = ""
						a.settings.ConfirmDeleteEmail = ""
					}
					if pillButton(c, "del-confirm", "确认移除", "danger-solid", false, p) {
						id := a.settings.ConfirmDeleteID
						a.settings.ConfirmDeleteID = ""
						a.settings.ConfirmDeleteEmail = ""
						a.deleteAccount(id)
					}
				})
			})
		}

		a.mu.Lock()
		accounts := append([]*sample.Account(nil), a.state.Accounts...)
		a.mu.Unlock()

		ui.Column(c).Gap(10).Children(func() {
			for idx, acc := range accounts {
				accCopy := acc
				i := idx
				ui.Column(c.Key("set-"+accCopy.ID)).Padding(13, 14).Radius(10).Background(p.Surface).Border(1, p.Divider).Gap(10).Children(func() {
					ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
						renderProviderIcon(c, accCopy.Provider, 22)
						ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
							ui.Text(c, accCopy.Label()).FontSize(13).Bold().TextColor(p.Text).SingleLine().MinWidth(0)
							if accCopy.DisplayName != "" {
								ui.Text(c, accCopy.Email).FontSize(11).TextColor(p.TextMuted).SingleLine().MinWidth(0)
							}
						})
						if pillButton(c, "net-btn-"+accCopy.ID, accCopy.NetworkMode, "secondary", a.db == nil || a.useSampleFallback, p) {
							if a.settings.NetEditAccountID == accCopy.ID {
								a.settings.NetEditAccountID = ""
								a.settings.NetEditError = ""
							} else {
								a.openAccountNetworkEditor(accCopy.ID)
							}
						}
						if iconChip(c, "ren-btn-"+accCopy.ID, svgEdit, "重命名", false, false, p) {
							a.settings.RenameAccountID = accCopy.ID
							a.settings.RenameDraft = accCopy.DisplayName
						}
						if iconChip(c, "up-btn-"+accCopy.ID, svgChevronUp, "上移", false, i == 0, p) {
							a.reorderAccount(i, i-1)
						}
						if iconChip(c, "dn-btn-"+accCopy.ID, svgChevronDown, "下移", false, i == len(accounts)-1, p) {
							a.reorderAccount(i, i+2)
						}
						if a.db != nil && !a.useSampleFallback && iconChip(c, "rm-btn-"+accCopy.ID, svgTrash, "移除账户", true, false, p) {
							a.settings.ConfirmDeleteID = accCopy.ID
							a.settings.ConfirmDeleteEmail = accCopy.Email
						}
					})

					if a.settings.RenameAccountID == accCopy.ID {
						ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
							ui.TextInput(c.Key("ren-"+accCopy.ID), &a.settings.RenameDraft).
								Grow(1).Placeholder("留空恢复完整邮箱地址")
							if pillButton(c, "ren-save-"+accCopy.ID, "保存", "primary", false, p) {
								a.renameAccount(accCopy.ID, a.settings.RenameDraft)
								a.settings.RenameAccountID = ""
							}
							if pillButton(c, "ren-cancel-"+accCopy.ID, "取消", "ghost", false, p) {
								a.settings.RenameAccountID = ""
							}
						})
					}

					if a.settings.NetEditAccountID == accCopy.ID {
						ui.Column(c.Key("netedit-"+accCopy.ID)).Padding(10).Radius(8).Background(p.Content).Border(1, p.Divider).Gap(8).Children(func() {
							ui.Text(c, "网络接入模式").FontSize(12).Bold().TextColor(p.Text)
							if picked, ok := segmentedControl(c, "netedit-mode-"+accCopy.ID, []segOption{
								{id: string(netx.ModeDirect), label: "直连"},
								{id: string(netx.ModeGlobal), label: "全局代理"},
								{id: string(netx.ModeCustom), label: "自定义代理"},
								{id: string(netx.ModeSystem), label: "跟随系统"},
							}, a.settings.NetEditMode, p); ok {
								a.settings.NetEditMode = picked
								a.settings.NetEditError = ""
							}
							if a.settings.NetEditMode == string(netx.ModeCustom) {
								ui.Column(c).Gap(6).Children(func() {
									ui.TextInput(c.Key("ne-name-"+accCopy.ID), &a.settings.NetEditCustomName).Placeholder("代理名称（如：专属代理）")
									ui.TextInput(c.Key("ne-url-"+accCopy.ID), &a.settings.NetEditCustomURL).Placeholder("socks5://127.0.0.1:1080 或 http://127.0.0.1:7890")
									ui.Row(c).Gap(6).Children(func() {
										ui.TextInput(c.Key("ne-user-"+accCopy.ID), &a.settings.NetEditCustomUser).Grow(1).Placeholder("用户名（可选）")
										prevPass := a.settings.NetEditCustomPass
										ui.TextInput(c.Key("ne-pass-"+accCopy.ID), &a.settings.NetEditCustomPass).Password().Grow(1).Placeholder("密码（留空保持；改地址时自动清空）")
										if a.settings.NetEditCustomPass != prevPass {
											a.settings.NetEditCustomPassTouched = true
										}
									})
									if toggleSwitch(c, "ne-img-"+accCopy.ID, "允许通过此代理加载远程图片", a.settings.NetEditAllowImg, p) {
										a.settings.NetEditAllowImg = !a.settings.NetEditAllowImg
									}
								})
							}
							if a.settings.NetEditError != "" {
								ui.Text(c, a.settings.NetEditError).FontSize(11.5).TextColor(p.Danger)
							}
							ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
								if pillButton(c, "ne-cancel-"+accCopy.ID, "取消", "ghost", false, p) {
									a.settings.NetEditAccountID = ""
									a.settings.NetEditError = ""
								}
								if pillButton(c, "ne-save-"+accCopy.ID, "保存网络设置", "primary", false, p) {
									a.saveAccountNetworkEdit(accCopy.ID)
								}
							})
						})
					}

					ui.Box(c).Height(1).Background(p.Divider)
					ui.Row(c).Gap(18).AlignItems(ui.Center).Children(func() {
						if toggleSwitch(c, "en-"+accCopy.ID, "启用账户", accCopy.Enabled, p) {
							a.setAccountEnabled(accCopy.ID, !accCopy.Enabled)
						}
						if toggleSwitch(c, "nt-"+accCopy.ID, "菜单栏未读提醒", accCopy.NotifyBadge, p) {
							a.setAccountNotify(accCopy.ID, !accCopy.NotifyBadge)
						}
						if !accCopy.Enabled || a.useSampleFallback || (accCopy.Provider != "gmail" && !accCopy.UsesOAuth) {
							return
						}
						label := "重新授权"
						if accCopy.Provider == "gmail" {
							label = "登录方式"
						}
						if pillButton(c, "reauth-"+accCopy.ID, label, "secondary", a.settings.AddSaving != nil, p) {
							a.openAddAccount()
							a.settings.ReauthID = accCopy.ID
							a.settings.ReauthOAuth = accCopy.UsesOAuth
							a.settings.AddGmailPassword = accCopy.Provider == "gmail" && !accCopy.UsesOAuth
							a.settings.AddEmail = accCopy.Email
							a.settings.AddProvider = accCopy.Provider
							a.settings.AddStep = "credentials"
						}
					})
				})
			}
		})
	})
}

func (a *PrototypeApp) renameAccount(id, name string) {
	if a.db != nil && !a.useSampleFallback {
		if err := a.db.RenameAccount(id, name); err != nil {
			a.setToast("重命名账户失败：" + err.Error())
			return
		}
	}
	a.mu.Lock()
	for _, acc := range a.state.Accounts {
		if acc.ID == id {
			acc.DisplayName = strings.TrimSpace(name)
			break
		}
	}
	a.mu.Unlock()
	a.refreshTray()
	a.installAppMenu()
	a.invalidate()
}

func (a *PrototypeApp) setAccountEnabled(id string, enabled bool) {
	if a.db != nil && !a.useSampleFallback {
		if err := a.db.SetAccountEnabled(id, enabled); err != nil {
			a.setToast("更新账户启用状态失败：" + err.Error())
			return
		}
	}
	a.mu.Lock()
	for _, acc := range a.state.Accounts {
		if acc.ID == id {
			acc.Enabled = enabled
			if !enabled {
				a.cancelDwellLocked()
				a.cancelRemoteImageFetchLocked()
			}
			break
		}
	}
	a.mu.Unlock()
	if !enabled {
		if a.scheduler != nil && !a.useSampleFallback {
			a.scheduler.CancelAccount(id)
		} else if a.syncEngine != nil && !a.useSampleFallback {
			a.syncEngine.CancelAccount(id)
		}
		if a.oauthMgr != nil {
			a.oauthMgr.ClearMemoryToken(id)
		}
	} else if a.scheduler != nil && !a.useSampleFallback {
		go func() {
			if err := a.scheduler.Reconcile(); err != nil {
				a.setToast("恢复账户同步失败：" + err.Error())
			}
		}()
	}
	a.refreshTray()
	a.invalidate()
}

func (a *PrototypeApp) setAccountNotify(id string, notify bool) {
	if a.db != nil && !a.useSampleFallback {
		if err := a.db.SetAccountNotifyBadge(id, notify); err != nil {
			a.setToast("更新未读提醒设置失败：" + err.Error())
			return
		}
	}
	a.mu.Lock()
	for _, acc := range a.state.Accounts {
		if acc.ID == id {
			acc.NotifyBadge = notify
			break
		}
	}
	a.mu.Unlock()
	a.refreshTray()
	a.invalidate()
}

func (a *PrototypeApp) reorderAccount(fromIdx, toIdx int) {
	a.mu.Lock()
	moved := a.state.ReorderAccount(fromIdx, toIdx)
	var ids []string
	if moved {
		for _, acc := range a.state.Accounts {
			ids = append(ids, acc.ID)
		}
	}
	a.mu.Unlock()
	if moved && a.db != nil && !a.useSampleFallback {
		if err := a.db.SaveAccountOrder(ids); err != nil {
			a.setToast("保存账户排序失败：" + err.Error())
			a.ReloadAccountsFromDB()
			return
		}
	}
	a.refreshTray()
	a.installAppMenu()
	a.invalidate()
}

func (a *PrototypeApp) openAccountNetworkEditor(accountID string) {
	if a.db == nil || a.useSampleFallback {
		return
	}
	rec, err := a.db.GetAccount(accountID)
	if err != nil || rec == nil {
		return
	}
	a.settings.NetEditAccountID = accountID
	a.settings.NetEditMode = string(rec.NetworkMode)
	a.settings.NetEditCustomName = ""
	a.settings.NetEditCustomURL = ""
	a.settings.NetEditCustomUser = ""
	a.settings.NetEditCustomPass = ""
	a.settings.NetEditCustomPassTouched = false
	a.settings.NetEditAllowImg = false
	a.settings.NetEditError = ""
	if rec.CustomProxyID != "" {
		if cp, err := a.db.GetProxy(rec.CustomProxyID); err == nil && cp != nil {
			a.settings.NetEditCustomName = cp.Name
			a.settings.NetEditCustomURL = cp.URL
			a.settings.NetEditCustomUser = cp.Username
			a.settings.NetEditAllowImg = cp.AllowRemoteImages
		}
	}
}

func (a *PrototypeApp) saveAccountNetworkEdit(accountID string) {
	if a.db == nil || a.useSampleFallback {
		return
	}
	mode := netx.NetworkMode(a.settings.NetEditMode)
	var customProxy *store.ProxyRecord
	if mode == netx.ModeCustom {
		customProxy = &store.ProxyRecord{
			Scope:             "custom",
			Name:              strings.TrimSpace(a.settings.NetEditCustomName),
			URL:               strings.TrimSpace(a.settings.NetEditCustomURL),
			Username:          strings.TrimSpace(a.settings.NetEditCustomUser),
			AllowRemoteImages: a.settings.NetEditAllowImg,
		}
	}
	if customProxy != nil && a.settings.NetEditCustomPassTouched && a.settings.NetEditCustomPass != "" {
		a.db.RetryCredentialUnlock()
	}
	updated, urlChanged, err := a.db.UpdateAccountNetwork(
		accountID,
		mode,
		customProxy,
		a.settings.NetEditCustomPass,
		a.settings.NetEditCustomPassTouched,
		a.secrets,
	)
	if err != nil {
		a.settings.NetEditError = err.Error()
		return
	}

	a.mu.Lock()
	if a.state.SelectedAccountID == accountID {
		a.cancelRemoteImageFetchLocked()
	}
	for _, acc := range a.state.Accounts {
		if acc.ID == accountID && updated != nil {
			acc.NetworkMode = networkModeLabel(updated.NetworkMode)
			acc.ConnError = ""
			break
		}
	}
	a.settings.NetEditAccountID = ""
	a.settings.NetEditCustomPass = ""
	a.settings.NetEditCustomPassTouched = false
	a.settings.NetEditError = ""
	a.mu.Unlock()

	if a.syncEngine != nil {
		a.syncEngine.CancelAccount(accountID)
	}
	if a.scheduler != nil {
		go a.scheduler.RestartAccount(accountID)
	}
	if urlChanged {
		a.setToast("已更新账户网络设置（代理地址变更，已重置密码与远程图片许可并重连）")
	} else {
		a.setToast("已更新账户网络设置并重建连接")
	}
	a.invalidate()
}

func (a *PrototypeApp) cancelAndRestartGlobalProxyAccounts() {
	a.mu.Lock()
	a.cancelRemoteImageFetchLocked()
	a.mu.Unlock()
	if a.db == nil || a.useSampleFallback {
		return
	}
	recs, err := a.db.ListAccounts()
	if err != nil {
		return
	}
	for _, r := range recs {
		if r.NetworkMode != netx.ModeGlobal {
			continue
		}
		if a.syncEngine != nil {
			a.syncEngine.CancelAccount(r.ID)
		}
		if a.scheduler != nil && r.Enabled {
			accID := r.ID
			go a.scheduler.RestartAccount(accID)
		}
	}
}

func (a *PrototypeApp) deleteAccount(id string) {
	a.mu.Lock()
	a.cancelDwellLocked()
	a.cancelAddTestLocked()
	a.cancelRemoteImageFetchLocked()
	a.mu.Unlock()

	if a.syncEngine != nil && !a.useSampleFallback {
		a.syncEngine.CancelAccount(id)
	}
	if a.scheduler != nil && !a.useSampleFallback {
		a.scheduler.StopAccount(id)
	}
	if a.oauthMgr != nil {
		a.oauthMgr.ClearMemoryToken(id)
	}
	var delErr error
	if a.db != nil && !a.useSampleFallback {
		delErr = a.db.DeleteAccount(id, a.secrets)
	}
	a.ReloadAccountsFromDB()
	if delErr != nil {
		a.startBackgroundScheduler()
		a.setToast("移除账户失败：" + delErr.Error())
		return
	}
	a.setToast("已移除账户并清理专属凭据")
}

func (a *PrototypeApp) refreshCacheSummary() {
	if a.db == nil {
		return
	}
	if sum, err := a.db.GetCacheSummary(); err == nil {
		a.settings.CacheSummary = sum
	}
}

func (a *PrototypeApp) settingsCacheTab(c *ui.Context, p Palette) {
	sum := a.settings.CacheSummary
	limitBytes := sum.LimitBytes
	if limitBytes <= 0 {
		limitBytes = store.DefaultCacheLimitBytes
	}
	ui.Column(c).Gap(10).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Text(c, "本地正文缓存").FontSize(14).Bold().TextColor(p.Text).Grow(1)
			ui.Textf(c, "总占用：%s / 上限 %s", formatSize(sum.TotalBytes), formatSize(limitBytes)).
				FontSize(12).TextColor(p.TextMuted)
		})
		ui.Text(c, "清理正文缓存会移除正文、内嵌图片和正文搜索索引；保留邮件头、短摘要、已读状态、待提交操作及已保存附件。").
			FontSize(11).TextColor(p.TextMuted)

		ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "容量上限").FontSize(12).TextColor(p.TextMuted)
			presets := []struct {
				id    string
				label string
				bytes int64
			}{
				{"256m", "256 MB", 256 * 1024 * 1024},
				{"512m", "512 MB", 512 * 1024 * 1024},
				{"1g", "1 GB", 1024 * 1024 * 1024},
				{"2g", "2 GB", 2 * 1024 * 1024 * 1024},
			}
			curID := "1g"
			opts := make([]segOption, 0, len(presets))
			for _, pr := range presets {
				opts = append(opts, segOption{id: pr.id, label: pr.label})
				if limitBytes == pr.bytes {
					curID = pr.id
				}
			}
			if picked, ok := segmentedControl(c, "cache-limit", opts, curID, p); ok && a.db != nil {
				for _, pr := range presets {
					if pr.id == picked {
						evicted, err := a.db.SetCacheLimitBytes(pr.bytes)
						if err != nil {
							a.settings.CacheStatus = "设置上限失败：" + err.Error()
						} else {
							a.refreshCacheSummary()
							a.settings.CacheStatus = fmt.Sprintf("上限已更新为 %s（已自动淘汰 %d 封最久未访问正文）", pr.label, evicted)
						}
						break
					}
				}
			}
		})

		if len(a.settings.ConfirmClearAllPaused) > 0 {
			ui.Column(c).Padding(12).Radius(10).Background(p.BannerBg).Border(1, p.SelectedBorder).Gap(6).Children(func() {
				ui.Text(c, "确认清理全部正文缓存？").FontSize(13).Bold().TextColor(p.Danger)
				var names []string
				for _, pa := range a.settings.ConfirmClearAllPaused {
					names = append(names, pa.Email)
				}
				ui.Textf(c, "以下已暂停账户将失去离线正文，需重新启用并联网后才能再次获取：%s", strings.Join(names, "、")).
					FontSize(12).TextColor(p.Text)
				ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
					if pillButton(c, "clr-cancel", "取消", "secondary", false, p) {
						a.settings.ConfirmClearAllPaused = nil
					}
					if pillButton(c, "clr-confirm", "确认清理全部", "danger-solid", false, p) {
						a.settings.ConfirmClearAllPaused = nil
						if a.db != nil {
							if err := a.db.ClearAllBodyCaches(); err != nil {
								a.settings.CacheStatus = "清理全部正文缓存失败：" + err.Error()
							} else {
								a.refreshCacheSummary()
								a.settings.CacheStatus = "已清理全部账户的正文缓存"
							}
						}
					}
				})
			})
		}

		// Visual cache usage progress bar
		var pct float32
		if sum.LimitBytes > 0 {
			pct = float32(sum.TotalBytes) / float32(sum.LimitBytes)
			if pct > 1 {
				pct = 1
			}
		}
		ui.Row(c).Height(6).Radius(3).Background(p.SurfaceStrong).Children(func() {
			if pct > 0 {
				ui.Box(c).Height(6).Width(max(6, pct*480)).Radius(3).Background(p.Accent)
			}
		})

		ui.Column(c).Gap(6).Children(func() {
			for _, st := range sum.Accounts {
				stCopy := st
				ui.Row(c.Key("cacc-"+stCopy.AccountID)).Padding(9, 12).Radius(8).Background(p.Surface).Border(1, p.Divider).AlignItems(ui.Center).Gap(8).Children(func() {
					label := stCopy.Email
					if !stCopy.Enabled {
						label += "（已暂停）"
					}
					ui.Text(c, label).FontSize(12.5).TextColor(p.Text).SingleLine().MinWidth(0).Grow(1)
					ui.Textf(c, "%s（%d 封）", formatSize(stCopy.Bytes), stCopy.CachedMsgs).FontSize(11.5).TextColor(p.TextMuted)
					if a.db != nil && pillButton(c, "cacc-clr-"+stCopy.AccountID, "清理", "ghost", stCopy.CachedMsgs == 0, p) {
						if err := a.db.ClearAccountBodyCache(stCopy.AccountID); err != nil {
							a.settings.CacheStatus = "清理失败：" + err.Error()
						} else {
							a.refreshCacheSummary()
							a.settings.CacheStatus = "已清理 " + stCopy.Email + " 的正文缓存"
						}
					}
				})
			}
		})

		if a.settings.CacheStatus != "" {
			ui.Text(c, a.settings.CacheStatus).FontSize(12).TextColor(p.Accent)
		}

		ui.Row(c).Justify(ui.End).Children(func() {
			if a.db != nil && pillButton(c, "clr-all-btn", "清理全部正文缓存", "danger", false, p) {
				paused, _ := a.db.PausedAccountsWithCachedBodies()
				if len(paused) > 0 {
					a.settings.ConfirmClearAllPaused = paused
				} else {
					if err := a.db.ClearAllBodyCaches(); err != nil {
						a.settings.CacheStatus = "清理全部正文缓存失败：" + err.Error()
					} else {
						a.refreshCacheSummary()
						a.settings.CacheStatus = "已清理全部账户的正文缓存"
					}
				}
			}
		})
	})
}

func networkModeLabel(m netx.NetworkMode) string {
	switch m {
	case netx.ModeDirect:
		return "直连"
	case netx.ModeGlobal:
		return "全局代理"
	case netx.ModeCustom:
		return "自定义代理"
	case netx.ModeSystem:
		return "跟随系统"
	default:
		return string(m)
	}
}
