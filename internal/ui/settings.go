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
	AddGroupID       string // 空字符串表示「未分组」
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

	// 设置页「邮箱账户」当前展开的单行详情对应的账户编号
	ExpandedAccountID string

	// Rename inline state
	RenameAccountID string
	RenameDraft     string
	RenameError     string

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

	// 设置页移除账户确认气泡及按账户隔离的失败提示状态（与 ExpandedAccountID 解耦）
	ConfirmDeleteID     string
	ConfirmDeleteReveal bool
	DeleteErrors        map[string]string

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

func (a *PrototypeApp) clearSettingsRenameLocked() {
	a.settings.RenameAccountID = ""
	a.settings.RenameDraft = ""
	a.settings.RenameError = ""
}

func (a *PrototypeApp) clearSettingsNetEditLocked() {
	a.settings.NetEditAccountID = ""
	a.settings.NetEditCustomPass = ""
	a.settings.NetEditCustomPassTouched = false
	a.settings.NetEditError = ""
}

func (a *PrototypeApp) clearSettingsConfirmDeleteLocked() {
	a.settings.ConfirmDeleteID = ""
	a.settings.ConfirmDeleteReveal = false
}

func (a *PrototypeApp) clearSettingsDeleteErrorsLocked() {
	clear(a.settings.DeleteErrors)
}

// clearSettingsAccountDetailLocked 收起设置页邮箱详情并取消未保存的改名、网络编辑与移除确认。
func (a *PrototypeApp) clearSettingsAccountDetailLocked() {
	a.settings.ExpandedAccountID = ""
	a.clearSettingsRenameLocked()
	a.clearSettingsNetEditLocked()
	a.clearSettingsConfirmDeleteLocked()
}

// isAccountVisibleInSettingsLocked 判断账户当前在设置页是否可见（存在且未位于已收起的分组中）。
func (a *PrototypeApp) isAccountVisibleInSettingsLocked(accID string) bool {
	if accID == "" {
		return false
	}
	var target *sample.Account
	for _, acc := range a.state.Accounts {
		if acc != nil && acc.ID == accID {
			target = acc
			break
		}
	}
	if target == nil {
		return false
	}
	if target.GroupID != "" {
		if g := a.state.GroupByID(target.GroupID); g != nil && g.SettingsCollapsed {
			return false
		}
	}
	return true
}

// pruneSettingsAccountDetailLocked 清理设置页中已删除或处于已收起分组内的失效详情、编辑与确认状态。
func (a *PrototypeApp) pruneSettingsAccountDetailLocked() {
	if a.settings.ExpandedAccountID != "" && !a.isAccountVisibleInSettingsLocked(a.settings.ExpandedAccountID) {
		a.settings.ExpandedAccountID = ""
	}
	if a.settings.RenameAccountID != "" && !a.isAccountVisibleInSettingsLocked(a.settings.RenameAccountID) {
		a.clearSettingsRenameLocked()
	}
	if a.settings.NetEditAccountID != "" && !a.isAccountVisibleInSettingsLocked(a.settings.NetEditAccountID) {
		a.clearSettingsNetEditLocked()
	}
	if a.settings.ConfirmDeleteID != "" && !a.isAccountVisibleInSettingsLocked(a.settings.ConfirmDeleteID) {
		a.clearSettingsConfirmDeleteLocked()
	}
	for id := range a.settings.DeleteErrors {
		if !a.isAccountVisibleInSettingsLocked(id) {
			delete(a.settings.DeleteErrors, id)
		}
	}
	// 重命名与网络编辑依附于展开详情；若已无展开账户，清理孤立编辑态避免拦截 Esc。
	if a.settings.ExpandedAccountID == "" {
		a.clearSettingsRenameLocked()
		a.clearSettingsNetEditLocked()
	}
}

// ReloadAccountsFromDB 在单次读取事务中刷新分组和邮箱列表，按版本丢弃过期读取并合批在途写入期间的重载请求。
func (a *PrototypeApp) ReloadAccountsFromDB() {
	if a.db == nil {
		return
	}

	for {
		a.mu.Lock()
		if a.quitting {
			a.mu.Unlock()
			return
		}
		if a.accountGroupInFlight > 0 {
			// 仍有在途写入，保留重载需求并等待写队列排空后再统一回读。
			a.accountGroupReloadNeeded = true
			a.mu.Unlock()
			return
		}
		snapGen := a.accountGroupGen
		a.mu.Unlock()

		groupRecs, recs, err := a.db.ListGroupsAndAccounts()
		if err != nil {
			a.setToast("读取邮箱列表失败：" + err.Error())
			return
		}

		a.mu.Lock()
		if a.quitting {
			a.mu.Unlock()
			return
		}
		if a.accountGroupInFlight > 0 {
			// 读取期间收到新写入，丢弃旧快照并保留重载需求，待新写入落盘后重试。
			a.accountGroupReloadNeeded = true
			a.mu.Unlock()
			return
		}
		if a.accountGroupGen != snapGen {
			// 读取期间已有新操作落盘，丢弃旧快照并基于最新状态重读，避免漏掉本次重载。
			a.mu.Unlock()
			continue
		}
		a.accountGroupReloadNeeded = false
		if len(recs) == 0 && len(groupRecs) == 0 && a.useSampleFallback {
			a.mu.Unlock()
			return
		}

		groups := make([]*AccountGroup, 0, len(groupRecs))
		for _, gr := range groupRecs {
			groups = append(groups, &AccountGroup{
				ID:                gr.ID,
				Name:              gr.Name,
				SidebarCollapsed:  gr.SidebarCollapsed,
				SettingsCollapsed: gr.SettingsCollapsed,
			})
		}

		prevByID := make(map[string]*sample.Account, len(a.state.Accounts))
		for _, acc := range a.state.Accounts {
			prevByID[acc.ID] = acc
		}

		accounts := make([]*sample.Account, 0, len(recs))
		for _, rec := range recs {
			acc := &sample.Account{
				ID:          rec.ID,
				GroupID:     rec.GroupID,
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
		prevSelectedAccountID := a.state.SelectedAccountID
		a.state.Groups = groups
		a.state.Accounts = accounts

		accountSwitched := false
		if a.pendingSelectAccountID != "" {
			targetID := a.pendingSelectAccountID
			a.pendingSelectAccountID = ""
			if a.state.SelectAccount(targetID) {
				accountSwitched = true
			}
		}

		// 清理已不存在或落入已收起分组的账户在设置页残留的展开、编辑与确认状态。
		a.pruneSettingsAccountDetailLocked()

		// Ensure selected account remains valid.
		if a.state.CurrentAccount() == nil {
			if len(accounts) > 0 {
				a.state.SelectedAccountID = accounts[0].ID
				if f := accounts[0].FirstSelectableFolder(); f != nil {
					a.state.SelectedFolder = f.Name
				} else {
					a.state.SelectedFolder = "INBOX"
				}
			} else {
				a.state.SelectedAccountID = ""
				a.state.SelectedFolder = ""
			}
			a.state.clearSelectionAndPending()
			accountSwitched = true
		}
		if accountSwitched || a.state.SelectedAccountID != prevSelectedAccountID {
			a.resetListScrollLocked()
			a.cancelDwellLocked()
			a.cancelRemoteImageFetchLocked()
			a.queueReaderClearLocked(a.state.BodyLoadGen)
		}
		a.mu.Unlock()

		a.refreshTray()
		a.scheduleAppMenuRefresh()
		a.invalidate()
		return
	}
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
		handled := false
		a.mu.Lock()
		isAccountsTab := a.settings.Tab != "appearance" && a.settings.Tab != "network" && a.settings.Tab != "cache"
		if isAccountsTab {
			a.pruneSettingsAccountDetailLocked()
			switch {
			case a.settings.ConfirmDeleteID != "":
				a.clearSettingsConfirmDeleteLocked()
				handled = true
			case a.settings.RenameAccountID != "":
				// 移除中保留重命名草稿且禁止 Esc 清空，失败后可继续编辑。
				if !a.deletingAccounts[a.settings.RenameAccountID] {
					a.clearSettingsRenameLocked()
				}
				handled = true
			case a.settings.NetEditAccountID != "":
				// 移除中保留代理编辑草稿且禁止 Esc 清空，失败后可继续编辑。
				if !a.deletingAccounts[a.settings.NetEditAccountID] {
					a.clearSettingsNetEditLocked()
				}
				handled = true
			}
		}
		a.mu.Unlock()
		if handled {
			return
		}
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
						a.mu.Lock()
						if a.settings.Tab != it.id && it.id != "accounts" {
							a.clearSettingsAccountDetailLocked()
							a.clearSettingsDeleteErrorsLocked()
						}
						a.settings.Tab = it.id
						a.mu.Unlock()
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
			bodyScroll := ui.Scroll(c.Key("settings-body")).Grow(1).MinWidth(0).Padding(0, 26, 24, 26)
			scrollBounds := bodyScroll.Bounds()
			bodyScroll.Children(func() {
				switch a.settings.Tab {
				case "appearance":
					a.settingsAppearanceTab(c, p)
				case "network":
					a.settingsNetworkTab(c, p)
				case "cache":
					a.settingsCacheTab(c, p)
				default:
					a.settingsAccountsTab(c, p, scrollBounds)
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
			if toggleSwitch(c, "gp-allow-img", "允许通过此代理加载远程图片", a.settings.GlobalAllowImg, false, p) {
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

// deleteIconChip 渲染设置页单行常驻的移除图标按钮，返回按钮元素用于气泡定位及点击状态。
func deleteIconChip(c *ui.Context, key string, active, disabled bool, p Palette) (ui.Element, bool) {
	fg := p.Danger
	if disabled {
		fg = p.TextSub.Alpha(0.38)
	}
	btn := ui.Row(c.Key(key)).
		Width(24).Height(24).Radius(6).
		AlignItems(ui.Center).Justify(ui.Center).
		KeepFocus().
		Shrink(0)
	if !active && !disabled {
		btn.Tooltip("移除账户")
	}
	if !disabled {
		btn.Cursor(ui.CursorPointer)
		if active || btn.Hovered() {
			btn.Background(p.Danger.Alpha(0.11))
		}
	}
	clicked := !disabled && btn.Clicked()
	btn.Children(func() {
		ui.Icon(c, svgTrash).FontSize(13).TextColor(fg)
	})
	return btn, clicked
}

// renderAccountDeletePopover 在触发移除图标旁渲染紧凑的浮层确认气泡，支持模态焦点陷阱、自动翻转、指向尖角与防穿透收起。
func (a *PrototypeApp) renderAccountDeletePopover(c *ui.Context, p Palette, anchor ui.Element, acc *sample.Account) {
	accID := acc.ID
	accEmail := acc.Email
	anchorRect := anchor.Bounds()
	open := true

	// 全屏透明遮罩拦截外部点击与滚轮，避免穿透误点底层控件；KeepFocus 配合关闭时恢复打开前焦点。
	ui.Overlay(c, func() {
		back := ui.Box(c.Key("del-pop-backdrop")).
			Absolute().Left(0).Top(0).Right(0).Bottom(0).
			KeepFocus().
			HandleInput(func(ev ui.InputEvent) bool {
				if ev.Kind == ui.InputScroll {
					a.mu.Lock()
					a.clearSettingsConfirmDeleteLocked()
					a.mu.Unlock()
					a.invalidate()
					return true
				}
				return false
			})
		if back.Clicked() {
			open = false
		}
	})

	if !open {
		a.mu.Lock()
		if a.settings.ConfirmDeleteID == accID {
			a.clearSettingsConfirmDeleteLocked()
		}
		a.mu.Unlock()
		return
	}

	popBg := p.Content
	popBorder := ui.RGBA(0x18, 0x20, 0x2C, 0.14)
	popShadow := ui.RGBA(0, 0, 0, 0.14)
	warnCol := ui.RGB(0xD9, 0x77, 0x06)
	if p.Dark {
		popBg = p.Surface
		popBorder = ui.RGBA(0xFF, 0xFF, 0xFF, 0.14)
		popShadow = ui.RGBA(0, 0, 0, 0.45)
		warnCol = ui.RGB(0xF5, 0x9E, 0x0B)
	}

	confirmed := false
	ui.PopoverBase(c, anchor, &open, func(panel ui.Element) {
		panel.
			AttachTo(anchor, ui.AnchorBottom, ui.AnchorTop).
			AttachEdgeMargin(10).
			Margin(8, 0, 0, 0).
			Width(280).
			Padding(12, 13).
			Radius(10).
			Background(popBg).
			Border(1, popBorder).
			Shadow(0, 8, 24, 0, popShadow).
			DrawOver(func(pa *ui.Painter, r ui.Rect) {
				at, _ := panel.AttachedAnchors()
				isAbove := at == ui.AnchorTop || at == ui.AnchorTopLeft || at == ui.AnchorTopRight || at == ui.AnchorTopStart || at == ui.AnchorTopEnd
				cx := r.X + r.W/2
				if anchorRect.W > 0 {
					cx = anchorRect.X + anchorRect.W/2
				}
				cx = max(r.X+16, min(cx, r.X+r.W-16))

				const halfW float32 = 6
				const tipH float32 = 6
				var fill, stroke ui.Path
				if isAbove {
					fill.MoveTo(cx-halfW, r.Y+r.H-1.2).
						LineTo(cx, r.Y+r.H+tipH).
						LineTo(cx+halfW, r.Y+r.H-1.2).
						Close()
					stroke.MoveTo(cx-halfW, r.Y+r.H-0.5).
						LineTo(cx, r.Y+r.H+tipH).
						LineTo(cx+halfW, r.Y+r.H-0.5)
				} else {
					fill.MoveTo(cx-halfW, r.Y+1.2).
						LineTo(cx, r.Y-tipH).
						LineTo(cx+halfW, r.Y+1.2).
						Close()
					stroke.MoveTo(cx-halfW, r.Y+0.5).
						LineTo(cx, r.Y-tipH).
						LineTo(cx+halfW, r.Y+0.5)
				}
				pa.FillPath(&fill, popBg)
				pa.StrokePath(&stroke, 1, popBorder)
			})

		// Modal 放在 panel 内层（无 popover 引用），使焦点陷阱与默认聚焦「取消」生效并阻断键盘穿透，
		// 同时在气泡关闭后由 MyGo 自动恢复打开前的焦点。
		ui.Column(c).Modal().Gap(10).Children(func() {
			ui.Row(c).Gap(8).AlignItems(ui.Start).Children(func() {
				ui.Icon(c, svgCircleAlert).FontSize(15).TextColor(warnCol).Margin(1, 0, 0, 0).Shrink(0)
				ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
					ui.Textf(c, "移除 %s？", accEmail).
						FontSize(12.5).Bold().TextColor(p.Text)
					ui.Text(c, "将清除本地缓存、登录凭据、专属代理及未同步的已读更改，不影响服务器邮件。").
						FontSize(11.5).TextColor(p.TextMuted)
				})
			})
			ui.Row(c).Gap(8).Justify(ui.End).AlignItems(ui.Center).Children(func() {
				if focusablePillButton(c, "del-cancel-"+accID, "取消", "secondary", true, false, p) {
					open = false
				}
				if focusablePillButton(c, "del-confirm-"+accID, "确认移除", "danger-solid", false, false, p) {
					open = false
					confirmed = true
				}
			})
		})
	})

	if confirmed {
		a.mu.Lock()
		if a.settings.ConfirmDeleteID == accID {
			a.clearSettingsConfirmDeleteLocked()
		}
		a.mu.Unlock()
		a.deleteAccount(accID)
		return
	}
	if !open {
		a.mu.Lock()
		if a.settings.ConfirmDeleteID == accID {
			a.clearSettingsConfirmDeleteLocked()
		}
		a.mu.Unlock()
	}
}

func (a *PrototypeApp) settingsAccountsTab(c *ui.Context, p Palette, scrollBounds ui.Rect) {
	a.mu.Lock()
	groups := make([]AccountGroup, 0, len(a.state.Groups))
	groupIndex := make(map[string]int, len(a.state.Groups))
	for _, g := range a.state.Groups {
		if g == nil {
			continue
		}
		groupIndex[g.ID] = len(groups)
		groups = append(groups, *g)
	}
	byGroup := make([][]*sample.Account, len(groups))
	var ungrouped []*sample.Account
	totalAccounts := 0
	for _, acc := range a.state.Accounts {
		if acc == nil {
			continue
		}
		totalAccounts++
		if idx, ok := groupIndex[acc.GroupID]; ok {
			byGroup[idx] = append(byGroup[idx], acc)
		} else {
			ungrouped = append(ungrouped, acc)
		}
	}
	deletingByID := make(map[string]bool, len(a.deletingAccounts))
	for id, active := range a.deletingAccounts {
		if active {
			deletingByID[id] = true
		}
	}
	deleteErrors := make(map[string]string, len(a.settings.DeleteErrors))
	for id, msg := range a.settings.DeleteErrors {
		if msg != "" {
			deleteErrors[id] = msg
		}
	}
	a.mu.Unlock()

	var confirmAnchor ui.Element
	var confirmAcc *sample.Account

	renderAccountCard := func(cardKey string, list []*sample.Account) {
		ui.Column(c.Key(cardKey)).
			Radius(10).
			Clip().
			Background(p.Surface).
			Border(1, p.Divider).
			Children(func() {
				for idx, acc := range list {
					accCopy := acc
					if idx > 0 {
						ui.Box(c).Height(1).Margin(0, 14).Background(p.Divider)
					}
					expanded := a.settings.ExpandedAccountID == accCopy.ID
					renaming := expanded && a.settings.RenameAccountID == accCopy.ID
					editingNet := expanded && a.settings.NetEditAccountID == accCopy.ID
					editingDetail := renaming || editingNet
					deletingThis := deletingByID[accCopy.ID]
					confirmingThis := !deletingThis && a.settings.ConfirmDeleteID == accCopy.ID

					row := ui.Row(c.Key("set-row-"+accCopy.ID)).
						Height(43).
						Padding(0, 14).
						Gap(10).
						AlignItems(ui.Center)
					if !editingDetail {
						row.Cursor(ui.CursorPointer)
						if row.Hovered() {
							row.Background(p.Hover)
						}
					}

					var rmBtn ui.Element
					var switchClicked, removeClicked, chevClicked, submitRename bool
					row.Children(func() {
						renderProviderIcon(c, accCopy.Provider, 20)

						if renaming {
							inp := ui.TextInput(c.Key("ren-"+accCopy.ID), &a.settings.RenameDraft).
								Grow(1).MinWidth(0).FontSize(13).Placeholder("留空恢复完整邮箱地址").
								Tooltip(accCopy.Email).
								Disabled(deletingThis)
							if !deletingThis {
								inp.AutoFocus()
								if inp.Changed() {
									a.settings.RenameError = ""
								}
							}
							submitRename = !deletingThis && inp.Submitted()
						} else {
							lblColor := p.Text
							if !accCopy.Enabled || deletingThis {
								lblColor = p.TextMuted
							}
							name := accCopy.Label()
							showEmail := expanded && accCopy.Email != "" && !strings.EqualFold(name, accCopy.Email)
							if showEmail {
								// 名称限宽并优先分配剩余空间给邮箱地址，悬停均展示完整地址。
								ui.Row(c).Grow(1).MinWidth(0).Gap(8).AlignItems(ui.Center).Children(func() {
									ui.Text(c, name).
										FontSize(13).
										TextColor(lblColor).
										SingleLine().
										MinWidth(0).
										MaxWidth(104).
										Shrink(0).
										Tooltip(accCopy.Email)
									ui.Text(c, accCopy.Email).
										FontSize(12).
										TextColor(p.TextMuted).
										SingleLine().
										MinWidth(0).
										Grow(1).
										Tooltip(accCopy.Email)
								})
							} else {
								ui.Text(c, name).
									FontSize(13).
									TextColor(lblColor).
									SingleLine().
									MinWidth(0).
									Grow(1).
									Tooltip(accCopy.Email)
							}
						}
						if a.db != nil && !a.useSampleFallback {
							rmBtn, removeClicked = deleteIconChip(c, "rm-btn-"+accCopy.ID, confirmingThis, deletingThis, p)
							if confirmingThis {
								confirmAnchor = rmBtn
								confirmAcc = accCopy
							}
						}

						statusText := accCopy.NetworkMode
						if deletingThis {
							statusText = "移除中..."
						}
						ui.Text(c, statusText).
							FontSize(11.5).
							TextColor(p.TextMuted).
							Shrink(0)

						swTip := "启用邮箱"
						if accCopy.Enabled {
							swTip = "暂停邮箱"
						}
						if compactSwitch(c, "set-en-"+accCopy.ID, accCopy.Enabled, deletingThis, swTip, p) && !deletingThis {
							switchClicked = true
						}

						chevIcon := svgChevronRight
						chevTip := "展开详情"
						if expanded {
							chevIcon = svgChevronDown
							chevTip = "收起详情"
						}
						// 移除中若正展开未保存的改名或网络草稿，禁用收起按钮防止草稿丢失。
						chevDisabled := deletingThis && editingDetail
						chevBtn := ui.Row(c.Key("set-chev-" + accCopy.ID)).
							Width(22).Height(22).Radius(6).
							AlignItems(ui.Center).Justify(ui.Center).
							Shrink(0)
						if chevDisabled {
							chevBtn.Disabled(true)
						} else {
							chevBtn.Cursor(ui.CursorPointer).Tooltip(chevTip)
							if chevBtn.Hovered() {
								chevBtn.Background(p.Hover)
							}
						}
						chevClicked = !chevDisabled && chevBtn.Clicked()
						chevBtn.Children(func() {
							ui.Icon(c, chevIcon).FontSize(11).TextColor(p.TextSub)
						})
					})

					rowClicked := !editingDetail && row.Clicked()
					if switchClicked {
						a.setAccountEnabled(accCopy.ID, !accCopy.Enabled)
					} else if removeClicked && !deletingThis {
						a.mu.Lock()
						if a.settings.ConfirmDeleteID == accCopy.ID {
							a.clearSettingsConfirmDeleteLocked()
							confirmAcc = nil
						} else {
							a.settings.ConfirmDeleteID = accCopy.ID
							a.settings.ConfirmDeleteReveal = false
							confirmAnchor = rmBtn
							confirmAcc = accCopy
						}
						a.mu.Unlock()
					} else if chevClicked || rowClicked {
						a.mu.Lock()
						if expanded {
							a.clearSettingsAccountDetailLocked()
						} else {
							a.clearSettingsAccountDetailLocked()
							a.settings.ExpandedAccountID = accCopy.ID
						}
						a.mu.Unlock()
					}

					if expanded {
						ui.Box(c).Height(1).Background(p.Divider)
						ui.Column(c.Key("set-detail-"+accCopy.ID)).
							Padding(7, 14).
							Background(p.Content).
							Gap(8).
							Children(func() {
								ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
									if toggleSwitch(c, "nt-"+accCopy.ID, "菜单栏未读提醒", accCopy.NotifyBadge, deletingThis, p) && !deletingThis {
										a.setAccountNotify(accCopy.ID, !accCopy.NotifyBadge)
									}
									ui.Spacer(c)
									if renaming {
										cancel := pillButton(c, "ren-cancel-"+accCopy.ID, "取消", "ghost", deletingThis, p)
										save := pillButton(c, "ren-save-"+accCopy.ID, "保存", "primary", deletingThis, p) || submitRename
										if save && !deletingThis {
											if err := a.renameAccount(accCopy.ID, a.settings.RenameDraft); err != nil {
												a.mu.Lock()
												a.settings.RenameError = "重命名失败：" + err.Error()
												a.mu.Unlock()
											} else {
												a.mu.Lock()
												a.clearSettingsRenameLocked()
												a.mu.Unlock()
											}
										} else if cancel && !deletingThis {
											a.mu.Lock()
											a.clearSettingsRenameLocked()
											a.mu.Unlock()
										}
									} else if pillButton(c, "ren-btn-"+accCopy.ID, "重命名", "secondary", editingNet || deletingThis, p) {
										a.mu.Lock()
										if a.settings.NetEditAccountID == "" {
											a.settings.RenameAccountID = accCopy.ID
											a.settings.RenameDraft = accCopy.DisplayName
											a.settings.RenameError = ""
										}
										a.mu.Unlock()
									}
									if pillButton(c, "net-btn-"+accCopy.ID, "网络设置", "secondary", a.db == nil || a.useSampleFallback || renaming || deletingThis, p) {
										if a.settings.NetEditAccountID == accCopy.ID {
											a.mu.Lock()
											a.clearSettingsNetEditLocked()
											a.mu.Unlock()
										} else {
											a.openAccountNetworkEditor(accCopy.ID)
										}
									}
									if accCopy.Enabled && !a.useSampleFallback && (accCopy.Provider == "gmail" || accCopy.UsesOAuth) {
										label := "重新授权"
										if accCopy.Provider == "gmail" {
											label = "登录方式"
										}
										a.mu.Lock()
										addSaving := a.settings.AddSaving != nil
										a.mu.Unlock()
										if pillButton(c, "reauth-"+accCopy.ID, label, "secondary", addSaving || deletingThis, p) {
											a.openAddAccount()
											a.mu.Lock()
											a.settings.ReauthID = accCopy.ID
											a.settings.ReauthOAuth = accCopy.UsesOAuth
											a.settings.AddGmailPassword = accCopy.Provider == "gmail" && !accCopy.UsesOAuth
											a.settings.AddEmail = accCopy.Email
											a.settings.AddProvider = accCopy.Provider
											a.settings.AddStep = "credentials"
											a.mu.Unlock()
										}
									}
								})

								if renaming && a.settings.RenameError != "" {
									ui.Text(c, a.settings.RenameError).FontSize(11.5).TextColor(p.Danger)
								}

								if a.settings.NetEditAccountID == accCopy.ID {
									ui.Column(c.Key("netedit-"+accCopy.ID)).Padding(10).Radius(8).Background(p.Surface).Border(1, p.Divider).Gap(8).Children(func() {
										ui.Text(c, "网络接入模式").FontSize(12).Bold().TextColor(p.Text)
										if picked, ok := segmentedControl(c, "netedit-mode-"+accCopy.ID, []segOption{
											{id: string(netx.ModeDirect), label: "直连"},
											{id: string(netx.ModeGlobal), label: "全局代理"},
											{id: string(netx.ModeCustom), label: "自定义代理"},
											{id: string(netx.ModeSystem), label: "跟随系统"},
										}, a.settings.NetEditMode, deletingThis, p); ok && !deletingThis {
											a.settings.NetEditMode = picked
											a.settings.NetEditError = ""
										}
										if a.settings.NetEditMode == string(netx.ModeCustom) {
											ui.Column(c).Gap(6).Children(func() {
												ui.TextInput(c.Key("ne-name-"+accCopy.ID), &a.settings.NetEditCustomName).Placeholder("代理名称（如：专属代理）").Disabled(deletingThis)
												ui.TextInput(c.Key("ne-url-"+accCopy.ID), &a.settings.NetEditCustomURL).Placeholder("socks5://127.0.0.1:1080 或 http://127.0.0.1:7890").Disabled(deletingThis)
												ui.Row(c).Gap(6).Children(func() {
													ui.TextInput(c.Key("ne-user-"+accCopy.ID), &a.settings.NetEditCustomUser).Grow(1).Placeholder("用户名（可选）").Disabled(deletingThis)
													prevPass := a.settings.NetEditCustomPass
													ui.TextInput(c.Key("ne-pass-"+accCopy.ID), &a.settings.NetEditCustomPass).Password().Grow(1).Placeholder("密码（留空保持；改地址时自动清空）").Disabled(deletingThis)
													if !deletingThis && a.settings.NetEditCustomPass != prevPass {
														a.settings.NetEditCustomPassTouched = true
													}
												})
												if toggleSwitch(c, "ne-img-"+accCopy.ID, "允许通过此代理加载远程图片", a.settings.NetEditAllowImg, deletingThis, p) && !deletingThis {
													a.settings.NetEditAllowImg = !a.settings.NetEditAllowImg
												}
											})
										}
										if a.settings.NetEditError != "" {
											ui.Text(c, a.settings.NetEditError).FontSize(11.5).TextColor(p.Danger)
										}
										ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
											if pillButton(c, "ne-cancel-"+accCopy.ID, "取消", "ghost", deletingThis, p) {
												a.mu.Lock()
												a.clearSettingsNetEditLocked()
												a.mu.Unlock()
											}
											if pillButton(c, "ne-save-"+accCopy.ID, "保存网络设置", "primary", deletingThis, p) {
												a.saveAccountNetworkEdit(accCopy.ID)
											}
										})
									})
								}
							})
					}

					if delErrMsg := deleteErrors[accCopy.ID]; !deletingThis && delErrMsg != "" {
						ui.Box(c).Height(1).Background(p.Divider)
						ui.Row(c.Key("del-err-"+accCopy.ID)).
							Padding(7, 14).
							Gap(8).
							Background(p.Danger.Alpha(0.07)).
							AlignItems(ui.Center).
							Children(func() {
								ui.Icon(c, svgCircleAlert).FontSize(13).TextColor(p.Danger).Shrink(0)
								ui.Text(c, delErrMsg).
									FontSize(11.5).TextColor(p.Danger).MinWidth(0).Grow(1)
								if a.db != nil && !a.useSampleFallback && pillButton(c, "del-retry-"+accCopy.ID, "重试", "danger", false, p) {
									// 重试须重新打开确认气泡并默认聚焦取消；保留错误至显式提交或关闭，避免取消后无法再试。
									a.mu.Lock()
									a.settings.ConfirmDeleteID = accCopy.ID
									a.settings.ConfirmDeleteReveal = true
									a.mu.Unlock()
									confirmAnchor = rmBtn
									confirmAcc = accCopy
								}
								if pillButton(c, "del-err-close-"+accCopy.ID, "关闭", "ghost", false, p) {
									a.mu.Lock()
									delete(a.settings.DeleteErrors, accCopy.ID)
									a.mu.Unlock()
								}
							})
					}
				}
			})
	}

	ui.Column(c).Gap(12).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Text(c, "邮箱账户").FontSize(14).Bold().TextColor(p.Text).Grow(1)
			if pillButton(c, "acc-add-btn", "＋ 添加邮箱", "primary", false, p) {
				a.openAddAccount()
			}
		})

		if len(groups) == 0 && totalAccounts == 0 {
			if a.settings.ConfirmDeleteID != "" {
				a.mu.Lock()
				a.clearSettingsConfirmDeleteLocked()
				a.mu.Unlock()
			}
			ui.Column(c).Padding(24).Radius(10).Background(p.Surface).Border(1, p.Divider).AlignItems(ui.Center).Gap(6).Children(func() {
				ui.Text(c, "暂无邮箱账户").FontSize(13).TextColor(p.TextMuted)
				ui.Text(c, "点击右上角「＋ 添加邮箱」接入邮箱账户。").FontSize(11.5).TextColor(p.TextSub)
			})
			return
		}

		for gi, grp := range groups {
			grpCopy := grp
			grpAccounts := byGroup[gi]
			ui.Column(c.Key("set-grp-sec-" + grpCopy.ID)).Gap(6).Children(func() {
				hdr := ui.Row(c.Key("set-grp-hdr-"+grpCopy.ID)).
					Padding(4, 6).
					Gap(6).
					Radius(6).
					AlignItems(ui.Center).
					Cursor(ui.CursorPointer)
				if hdr.Hovered() {
					hdr.Background(p.Hover)
				}
				if hdr.Clicked() {
					a.toggleGroupCollapse(grpCopy.ID, store.GroupCollapseSettings)
				}
				hdr.Children(func() {
					chevIcon := svgChevronDown
					if grpCopy.SettingsCollapsed {
						chevIcon = svgChevronRight
					}
					ui.Icon(c, chevIcon).FontSize(10.5).TextColor(p.TextSub).Shrink(0)
					ui.Text(c, grpCopy.Name).FontSize(12.5).Bold().TextColor(p.TextMuted).SingleLine().MinWidth(0).Grow(1)
				})
				if !grpCopy.SettingsCollapsed && len(grpAccounts) > 0 {
					renderAccountCard("set-grp-card-"+grpCopy.ID, grpAccounts)
				}
			})
		}

		if len(ungrouped) > 0 {
			renderAccountCard("set-ungrouped-card", ungrouped)
		}
	})

	if a.settings.ConfirmDeleteID != "" {
		if confirmAcc == nil {
			a.mu.Lock()
			a.clearSettingsConfirmDeleteLocked()
			a.mu.Unlock()
			return
		}
		anchorOutOfView := false
		if scrollBounds.W > 0 && scrollBounds.H > 0 {
			if ab := confirmAnchor.Bounds(); ab.W > 0 && ab.H > 0 {
				cy := ab.Y + ab.H/2
				cx := ab.X + ab.W/2
				if cy < scrollBounds.Y || cy > scrollBounds.Y+scrollBounds.H ||
					cx < scrollBounds.X || cx > scrollBounds.X+scrollBounds.W {
					anchorOutOfView = true
				}
			}
		}
		if anchorOutOfView {
			if a.settings.ConfirmDeleteReveal {
				// 刚由重试打开确认气泡时，先将上方可视区外的触发图标滚入视口，避免按上一帧 Bounds 误清。
				confirmAnchor.ScrollIntoView()
			} else {
				a.mu.Lock()
				a.clearSettingsConfirmDeleteLocked()
				a.mu.Unlock()
				return
			}
		} else if a.settings.ConfirmDeleteReveal {
			a.mu.Lock()
			a.settings.ConfirmDeleteReveal = false
			a.mu.Unlock()
		}
		a.renderAccountDeletePopover(c, p, confirmAnchor, confirmAcc)
	}
}

func (a *PrototypeApp) renameAccount(id, name string) error {
	a.mu.Lock()
	if a.quitting || a.deletingAccounts[id] {
		a.mu.Unlock()
		return fmt.Errorf("账户正在移除中")
	}
	a.mu.Unlock()
	if a.db != nil && !a.useSampleFallback {
		if err := a.db.RenameAccount(id, name); err != nil {
			return err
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
	a.scheduleAppMenuRefresh()
	a.invalidate()
	return nil
}

func (a *PrototypeApp) setAccountEnabled(id string, enabled bool) {
	a.mu.Lock()
	if a.quitting || a.deletingAccounts[id] {
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()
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
			// 仅在暂停当前正在阅读的账户时取消自动已读与远图下载，避免误打断其他账户的阅读。
			if !enabled && a.state.SelectedAccountID == id {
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
	a.mu.Lock()
	if a.quitting || a.deletingAccounts[id] {
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()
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

func (a *PrototypeApp) openAccountNetworkEditor(accountID string) {
	if a.db == nil || a.useSampleFallback {
		return
	}
	a.mu.Lock()
	if a.quitting || a.deletingAccounts[accountID] {
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()
	rec, err := a.db.GetAccount(accountID)
	if err != nil || rec == nil {
		return
	}
	var cp *store.ProxyRecord
	if rec.CustomProxyID != "" {
		if got, err := a.db.GetProxy(rec.CustomProxyID); err == nil && got != nil {
			cp = got
		}
	}
	a.mu.Lock()
	if a.quitting || a.deletingAccounts[accountID] || a.settings.RenameAccountID != "" {
		a.mu.Unlock()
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
	if cp != nil {
		a.settings.NetEditCustomName = cp.Name
		a.settings.NetEditCustomURL = cp.URL
		a.settings.NetEditCustomUser = cp.Username
		a.settings.NetEditAllowImg = cp.AllowRemoteImages
	}
	a.mu.Unlock()
}

func (a *PrototypeApp) saveAccountNetworkEdit(accountID string) {
	if a.db == nil || a.useSampleFallback {
		return
	}
	a.mu.Lock()
	if a.quitting || a.deletingAccounts[accountID] {
		a.settings.NetEditError = "账户正在移除中，请稍候"
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()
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
	// sample.Account.NetworkMode 存中文展示标签，使用 networkModeLabel 匹配全局代理账户。
	if cur := a.state.CurrentAccount(); cur != nil && cur.NetworkMode == networkModeLabel(netx.ModeGlobal) {
		a.cancelRemoteImageFetchLocked()
	}
	deleting := make(map[string]bool, len(a.deletingAccounts))
	for id, active := range a.deletingAccounts {
		if active {
			deleting[id] = true
		}
	}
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
		if a.scheduler != nil && r.Enabled && !deleting[r.ID] {
			accID := r.ID
			go a.scheduler.RestartAccount(accID)
		}
	}
}

func (a *PrototypeApp) waitAccountDeletes() {
	a.accountDeleteWG.Wait()
}

// deleteAccount 异步停止目标账户同步并执行删除事务，避免阻塞主线程；
// 移除期间统一屏蔽调度与手动联网入口；失败时解除限制并按原启用状态恢复同步、保留草稿；
// 成功时立即在主线程锁内从内存移除该账户并维护选择、阅读视图、托盘与菜单，同时仍按原规则重载。
func (a *PrototypeApp) deleteAccount(id string) {
	if id == "" {
		return
	}
	a.mu.Lock()
	if a.quitting || a.deletingAccounts[id] {
		a.mu.Unlock()
		return
	}
	if a.deletingAccounts == nil {
		a.deletingAccounts = make(map[string]bool)
	}
	a.deletingAccounts[id] = true
	delete(a.deleteInterruptedBody, id)
	if a.settings.ConfirmDeleteID == id {
		a.clearSettingsConfirmDeleteLocked()
	}
	delete(a.settings.DeleteErrors, id)
	if a.folderDropPreview != nil && a.folderDropPreview.AccountID == id {
		a.folderDropPreview = nil
	}
	if a.accountDropPreview != nil && (a.accountDropPreview.SourceAccountID == id || a.accountDropPreview.AnchorAccountID == id) {
		a.accountDropPreview = nil
	}
	keyPrefix := id + "\x00"
	if strings.HasPrefix(a.olderLoadingKey, keyPrefix) {
		// 立即释放当前账户的分页占位并递增代次，避免移除期间阻塞其他账户分页或被旧回调误清。
		a.olderLoadingKey = ""
		a.olderLoadingGen++
	}
	wasEnabled := false
	for _, acc := range a.state.Accounts {
		if acc != nil && acc.ID == id {
			wasEnabled = acc.Enabled
			break
		}
	}
	if a.state.SelectedAccountID == id {
		a.cancelDwellLocked()
		a.cancelRemoteImageFetchLocked()
		// 若正在下载该账户的未缓存正文，立即递增代次作废旧回调防止写入错误文本，并登记待恢复身份。
		if cur := a.state.SelectedEmail(); cur != nil && cur.Key.AccountID == id && !cur.BodyCached && a.state.BodyLoading {
			a.state.BodyLoading = false
			a.state.BodyHTMLMode = false
			a.state.BodyPlainText = ""
			a.state.BodyLoadGen++
			a.recordDeleteInterruptedBodyLocked(id, cur.Key, a.state.BodyLoadGen, wasEnabled)
		}
	}
	useSample := a.useSampleFallback
	db := a.db
	secrets := a.secrets
	syncEngine := a.syncEngine
	scheduler := a.scheduler
	oauthMgr := a.oauthMgr
	a.accountDeleteWG.Add(1)
	a.mu.Unlock()

	// 手动同步和调度器共用引擎的移除标记，主线程无需等待持锁查库的调度器。
	if syncEngine != nil && !useSample {
		syncEngine.MarkAccountBlocked(id)
	}

	a.invalidate()

	go func() {
		defer a.accountDeleteWG.Done()

		if scheduler != nil && !useSample {
			scheduler.StopAccount(id)
		} else if syncEngine != nil && !useSample {
			syncEngine.CancelAccount(id)
		}
		// 删库前必须等待该账户所有在途手动任务（FetchBody/SyncFolder/LoadOlderPage）退出，防止落库孤儿 FTS 明文。
		if syncEngine != nil && !useSample {
			syncEngine.WaitAccount(id)
		}

		var delErr error
		if db != nil && !useSample {
			delErr = db.DeleteAccount(id, secrets)
		}

		if delErr == nil {
			if oauthMgr != nil {
				oauthMgr.ClearMemoryToken(id)
			}
			if syncEngine != nil && !useSample {
				syncEngine.CleanupAccount(id)
			}
		}
		if syncEngine != nil && !useSample {
			syncEngine.UnblockAccount(id)
		}

		finishOnMain := func() {
			a.mu.Lock()
			delete(a.deletingAccounts, id)
			interrupted, hasInterrupted := a.deleteInterruptedBody[id]
			delete(a.deleteInterruptedBody, id)
			quitting := a.quitting
			if delErr != nil {
				errMsg := "移除账户失败：" + delErr.Error()
				// 保留该账户未保存草稿与展开状态，并按账户隔离保存失败提示避免互相覆盖。
				if a.settings.DeleteErrors == nil {
					a.settings.DeleteErrors = make(map[string]string)
				}
				a.settings.DeleteErrors[id] = errMsg
				// 核对账户当前启用状态（避免移除失败瞬间被暂停后误恢复），且仅恢复因移除中断的未缓存正文。
				curEnabled := wasEnabled
				for _, item := range a.state.Accounts {
					if item != nil && item.ID == id {
						curEnabled = item.Enabled
						break
					}
				}
				selected := a.state.SelectedEmail()
				reloadBody := curEnabled && hasInterrupted &&
					selected != nil && selected.Key == interrupted.key &&
					!selected.BodyCached &&
					a.state.CanCommitBody(interrupted.gen, interrupted.key)
				a.mu.Unlock()
				if !quitting {
					// 在清除 deletingAccounts 之后才异步恢复同步，既杜绝二次移除重入窗口又不丢失首批事件。
					if curEnabled && scheduler != nil && !useSample {
						go func() {
							if rErr := scheduler.Reconcile(); rErr != nil {
								msg := errMsg + "（同步恢复失败：" + rErr.Error() + "）"
								a.mu.Lock()
								if a.settings.DeleteErrors != nil && a.settings.DeleteErrors[id] == errMsg {
									a.settings.DeleteErrors[id] = msg
								}
								a.mu.Unlock()
								a.setToast(msg)
							}
						}()
					}
					if reloadBody {
						a.selectEmail(selected)
					}
					a.setToast(errMsg)
				}
				return
			}
			if a.settings.ConfirmDeleteID == id {
				a.clearSettingsConfirmDeleteLocked()
			}
			delete(a.settings.DeleteErrors, id)
			if a.settings.RenameAccountID == id {
				a.clearSettingsRenameLocked()
			}
			if a.settings.NetEditAccountID == id {
				a.clearSettingsNetEditLocked()
			}
			if a.settings.ExpandedAccountID == id {
				a.settings.ExpandedAccountID = ""
			}
			if a.sidebarEdit.kind == sidebarEditRenameAccount && a.sidebarEdit.targetID == id {
				a.sidebarEdit = sidebarEditState{}
			}
			if a.pendingSelectAccountID == id {
				a.pendingSelectAccountID = ""
			}
			if a.folderDropPreview != nil && a.folderDropPreview.AccountID == id {
				a.folderDropPreview = nil
			}
			if a.accountDropPreview != nil && (a.accountDropPreview.SourceAccountID == id || a.accountDropPreview.AnchorAccountID == id) {
				a.accountDropPreview = nil
			}
			keyPrefix := id + "\x00"
			for k := range a.state.ExpandedFolders {
				if strings.HasPrefix(k, keyPrefix) {
					delete(a.state.ExpandedFolders, k)
				}
			}
			if strings.HasPrefix(a.olderLoadingKey, keyPrefix) {
				a.olderLoadingKey = ""
				a.olderLoadingGen++
			}
			if strings.HasPrefix(a.olderErrorKey, keyPrefix) {
				a.olderErrorKey = ""
				a.olderErrorMsg = ""
			}
			if strings.HasPrefix(a.searchCacheKey, keyPrefix) {
				a.searchCacheKey = ""
				a.searchCacheData = nil
			}

			// 无论分组写入是否在途或后续重载是否失败，均在主线程锁内立即从内存移除对应账户，
			// 保持其他账户分组、顺序与草稿不变，并递增 accountGroupGen 使删前旧快照失效。
			filtered := make([]*sample.Account, 0, len(a.state.Accounts))
			for _, acc := range a.state.Accounts {
				if acc != nil && acc.ID != id {
					filtered = append(filtered, acc)
				}
			}
			a.state.Accounts = filtered
			a.accountGroupGen++

			needClearReader := false
			if a.state.SelectedAccountID == id || (a.state.SelectedAccountID != "" && a.state.CurrentAccount() == nil) {
				if len(a.state.Accounts) > 0 {
					a.state.SelectedAccountID = a.state.Accounts[0].ID
					if f := a.state.Accounts[0].FirstSelectableFolder(); f != nil {
						a.state.SelectedFolder = f.Name
					} else {
						a.state.SelectedFolder = "INBOX"
					}
				} else {
					a.state.SelectedAccountID = ""
					a.state.SelectedFolder = ""
				}
				a.state.clearSelectionAndPending()
				a.resetListScrollLocked()
				a.cancelDwellLocked()
				a.cancelRemoteImageFetchLocked()
				a.listDataGen++
				needClearReader = true
			}
			a.clearAccountVerificationCodeStateLocked(id)
			dark := a.darkMode
			a.mu.Unlock()

			if quitting {
				return
			}
			if needClearReader {
				a.clearReader(dark)
			}
			a.refreshTray()
			a.scheduleAppMenuRefresh()
			a.invalidate()
			if db != nil && !useSample {
				a.ReloadAccountsFromDB()
			}
			a.setToast("已移除账户并清理专属凭据")
		}

		if a.postMainAsync(finishOnMain) {
			return
		}
		// 退出态绝不与主线程互等，仅释放标记即可；无窗口（如单测）直接在当前协程收尾。
		a.mu.Lock()
		if a.quitting {
			delete(a.deletingAccounts, id)
			delete(a.deleteInterruptedBody, id)
			a.mu.Unlock()
			return
		}
		a.mu.Unlock()
		finishOnMain()
	}()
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
			if picked, ok := segmentedControl(c, "cache-limit", opts, curID, false, p); ok && a.db != nil {
				for _, pr := range presets {
					if pr.id == picked {
						evicted, err := a.db.SetCacheLimitBytes(pr.bytes)
						if err != nil {
							a.settings.CacheStatus = "设置上限失败：" + err.Error()
						} else {
							if evicted > 0 {
								a.clearCachedBodiesInMemory("")
								// 部分 LRU 淘汰后从 SQLite 回读各账户真实的 BodyCached 标志，确保已暂停账户未被淘汰的正文仍可离线阅读。
								a.mu.Lock()
								accIDs := make([]string, 0, len(a.state.Accounts))
								for _, item := range a.state.Accounts {
									if item != nil {
										accIDs = append(accIDs, item.ID)
									}
								}
								a.mu.Unlock()
								for _, accID := range accIDs {
									id := accID
									go a.loadCachedAccountView(id)
								}
							}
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
								a.clearCachedBodiesInMemory("")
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
							a.clearCachedBodiesInMemory(stCopy.AccountID)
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
						a.clearCachedBodiesInMemory("")
						a.refreshCacheSummary()
						a.settings.CacheStatus = "已清理全部账户的正文缓存"
					}
				}
			}
		})
	})
}

// clearCachedBodiesInMemory 在清理或淘汰本地正文缓存后，同步清理内存中残留的正文与阅读区状态。
func (a *PrototypeApp) clearCachedBodiesInMemory(accountID string) {
	a.mu.Lock()
	for _, acc := range a.state.Accounts {
		if acc == nil || (accountID != "" && acc.ID != accountID) {
			continue
		}
		for _, f := range acc.Folders {
			if f == nil {
				continue
			}
			for _, m := range f.Emails {
				if m == nil {
					continue
				}
				m.BodyCached = false
				m.PlainText = ""
				m.HTML = ""
				m.InlineResources = nil
			}
		}
	}
	for _, m := range a.state.PendingNew {
		if m != nil && (accountID == "" || m.Key.AccountID == accountID) {
			m.BodyCached = false
			m.PlainText = ""
			m.HTML = ""
			m.InlineResources = nil
		}
	}
	a.searchCacheKey = ""
	a.searchCacheData = nil
	a.searchFailedKey = ""
	a.cancelSearchLocked()
	a.listDataGen++

	if cur := a.state.CurrentAccount(); cur != nil && (accountID == "" || cur.ID == accountID) && a.state.SelectedEmailKey != "" {
		a.cancelDwellLocked()
		a.cancelRemoteImageFetchLocked()
		// 清空当前选中态回到引导页，避免残留空白阅读区且在列表重点击同一封邮件无法触发重载。
		a.state.clearSelectedEmailOnly()
		a.listSelected = -1
		a.queueReaderClearLocked(a.state.BodyLoadGen)
	}
	a.mu.Unlock()
	a.invalidate()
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
