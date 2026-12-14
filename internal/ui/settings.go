package ui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"mailo/internal/mail"
	"mailo/internal/netx"
	"mailo/internal/sample"
	"mailo/internal/store"
)

// SettingsUIState holds form state for Settings -> Accounts, Network, and Cache tabs.
type SettingsUIState struct {
	Tab string // "accounts" | "network" | "cache"

	// Global proxy form
	GlobalName        string
	GlobalURL         string
	GlobalUser        string
	GlobalPass        string
	GlobalPassTouched bool
	GlobalAllowImg    bool
	GlobalStatus      string

	// Add account form
	AddOpen       bool
	AddProvider   string // "qq" | "163" | "gmail" | "outlook"
	AddEmail      string
	AddPassword   string
	AddMode       string // "direct" | "global" | "custom" | "system"
	AddCustomName string
	AddCustomURL  string
	AddCustomUser string
	AddCustomPass string
	AddMSClientID string
	AddDeviceCode *mail.DeviceCodeChallenge
	AddTesting    bool
	AddTestGen    uint64
	AddCancel     context.CancelFunc
	AddError      string
	AddSuccess    string

	// Rename inline state
	RenameAccountID string
	RenameDraft     string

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
		Tab:         "accounts",
		AddProvider: "qq",
		AddMode:     string(netx.ModeDirect),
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
	a.invalidate()
}

func (a *PrototypeApp) cancelAddTestLocked() {
	if a.settings.AddCancel != nil {
		a.settings.AddCancel()
		a.settings.AddCancel = nil
	}
	a.settings.AddTesting = false
	a.settings.AddDeviceCode = nil
	a.settings.AddTestGen++
}

func (a *PrototypeApp) startMicrosoftDeviceAuth() {
	if a.db == nil {
		a.setToast("当前为纯内存原型模式，未挂载数据库")
		return
	}

	a.mu.Lock()
	a.cancelAddTestLocked()
	email := strings.TrimSpace(a.settings.AddEmail)
	mode := netx.NetworkMode(a.settings.AddMode)
	clientID := strings.TrimSpace(a.settings.AddMSClientID)
	customName := strings.TrimSpace(a.settings.AddCustomName)
	customURL := strings.TrimSpace(a.settings.AddCustomURL)
	customUser := strings.TrimSpace(a.settings.AddCustomUser)
	customPass := a.settings.AddCustomPass
	a.settings.AddError = ""
	a.settings.AddSuccess = ""

	if email == "" {
		a.settings.AddError = "请填写微软邮箱地址（Outlook / Hotmail）"
		a.mu.Unlock()
		return
	}
	if existingID, dup, err := a.db.FindDuplicateAccount("outlook", email); err == nil && dup {
		a.settings.AddError = "该邮箱账户已添加，已定位到现有账户"
		a.state.SelectAccount(existingID)
		a.mu.Unlock()
		a.invalidate()
		return
	}

	policy, err := a.buildPendingPolicyLocked(mode, customName, customURL, customUser, customPass)
	if err != nil {
		a.settings.AddError = err.Error()
		a.mu.Unlock()
		return
	}

	cfg := mail.MicrosoftOAuthConfig{ClientID: clientID}
	if cfg.EffectiveClientID() == "" {
		a.settings.AddError = "请填写微软公共客户端 ID（或设置环境变量 MAILO_MS_CLIENT_ID）"
		a.mu.Unlock()
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	a.settings.AddTesting = true
	a.settings.AddCancel = cancel
	gen := a.settings.AddTestGen
	a.mu.Unlock()

	go func() {
		defer cancel()
		ch, err := mail.StartDeviceCodeFlow(ctx, a.dialer, policy, cfg)
		a.mu.Lock()
		if a.settings.AddTestGen != gen {
			a.mu.Unlock()
			return
		}
		if err != nil {
			a.settings.AddTesting = false
			a.settings.AddCancel = nil
			a.settings.AddError = err.Error()
			a.mu.Unlock()
			a.invalidate()
			return
		}
		a.settings.AddDeviceCode = ch
		a.mu.Unlock()
		a.invalidate()

		tok, err := mail.PollDeviceCodeToken(ctx, a.dialer, policy, cfg, ch)
		a.mu.Lock()
		if a.settings.AddTestGen != gen {
			a.mu.Unlock()
			return
		}
		a.settings.AddTesting = false
		a.settings.AddCancel = nil
		a.settings.AddDeviceCode = nil
		if err != nil {
			a.settings.AddError = err.Error()
			a.mu.Unlock()
			a.invalidate()
			return
		}

		// Persist custom proxy if needed, save account, store refresh token in Keychain & access token in memory.
		customProxyID := ""
		if mode == netx.ModeCustom {
			if customName == "" {
				customName = "自定义代理"
			}
			cp, _, pErr := a.db.SaveProxy(store.ProxyRecord{
				Scope:    "custom",
				Name:     customName,
				URL:      customURL,
				Username: customUser,
			}, customPass, true, a.secrets)
			if pErr != nil {
				a.settings.AddError = "保存自定义代理失败：" + pErr.Error()
				a.mu.Unlock()
				a.invalidate()
				return
			}
			customProxyID = cp.ID
		}

		accRec, dupID, saveErr := a.db.AddAccount(store.AccountRecord{
			Provider:      "outlook",
			Email:         email,
			Enabled:       true,
			NotifyBadge:   true,
			NetworkMode:   mode,
			CustomProxyID: customProxyID,
		}, "", a.secrets)
		if saveErr != nil {
			if errors.Is(saveErr, store.ErrDuplicateAccount) && dupID != "" {
				a.settings.AddError = "该邮箱账户已存在，已定位到现有账户"
				a.state.SelectAccount(dupID)
			} else {
				a.settings.AddError = "保存账户失败：" + saveErr.Error()
			}
			a.mu.Unlock()
			a.invalidate()
			return
		}

		if a.oauthMgr != nil {
			a.oauthMgr = mail.NewOAuthTokenManager(a.dialer, a.secrets, cfg)
			_ = a.oauthMgr.SetInitialTokens(accRec.ID, *tok)
		}
		a.useSampleFallback = false
		a.settings.AddOpen = false
		a.settings.AddEmail = ""
		a.settings.AddSuccess = fmt.Sprintf("已授权并添加微软账户 %s", accRec.Email)
		a.mu.Unlock()

		a.ReloadAccountsFromDB()
		if a.scheduler != nil {
			_ = a.scheduler.Reconcile()
		}
		a.setToast("微软账户已授权并开始同步：" + accRec.Email)
	}()
}

func (a *PrototypeApp) buildPendingPolicyLocked(mode netx.NetworkMode, customName, customURL, customUser, customPass string) (netx.Policy, error) {
	policy := netx.Policy{Mode: mode}
	switch mode {
	case netx.ModeGlobal:
		cfg, err := a.db.LoadProxyConfig(store.GlobalProxyID, a.secrets)
		if err != nil {
			return policy, errors.New("读取全局代理配置失败：" + err.Error())
		}
		if cfg == nil {
			return policy, errors.New("尚未配置全局代理，请先在「网络」中配置或改选其他模式")
		}
		policy.Proxy = cfg
	case netx.ModeCustom:
		if customName == "" {
			customName = "自定义代理"
		}
		scheme, host, port, err := netx.ParseProxyURL(customURL)
		if err != nil {
			return policy, err
		}
		policy.Proxy = &netx.ProxyConfig{
			Name:     customName,
			RawURL:   customURL,
			Scheme:   scheme,
			Host:     host,
			Port:     port,
			Username: customUser,
			Password: customPass,
		}
	}
	return policy, nil
}

func (a *PrototypeApp) startAddAccountTestAndSave() {
	if a.db == nil {
		a.setToast("当前为纯内存原型模式，未挂载数据库")
		return
	}

	a.mu.Lock()
	a.cancelAddTestLocked()

	provider := a.settings.AddProvider
	email := strings.TrimSpace(a.settings.AddEmail)
	password := a.settings.AddPassword
	mode := netx.NetworkMode(a.settings.AddMode)
	customName := strings.TrimSpace(a.settings.AddCustomName)
	customURL := strings.TrimSpace(a.settings.AddCustomURL)
	customUser := strings.TrimSpace(a.settings.AddCustomUser)
	customPass := a.settings.AddCustomPass

	a.settings.AddError = ""
	a.settings.AddSuccess = ""

	if email == "" || password == "" {
		a.settings.AddError = "请填写邮箱地址和授权码"
		a.mu.Unlock()
		return
	}

	// Duplicate check before dialing network.
	if existingID, dup, err := a.db.FindDuplicateAccount(provider, email); err == nil && dup {
		a.settings.AddError = "该邮箱账户已添加，已定位到现有账户"
		a.state.SelectAccount(existingID)
		a.mu.Unlock()
		a.invalidate()
		return
	}

	var policy netx.Policy
	policy.Mode = mode
	switch mode {
	case netx.ModeGlobal:
		cfg, err := a.db.LoadProxyConfig(store.GlobalProxyID, a.secrets)
		if err != nil {
			a.settings.AddError = "读取全局代理配置失败：" + err.Error()
			a.mu.Unlock()
			return
		}
		if cfg == nil {
			a.settings.AddError = "尚未配置全局代理，请先在「网络」中配置或改选其他模式"
			a.mu.Unlock()
			return
		}
		policy.Proxy = cfg

	case netx.ModeCustom:
		if customName == "" {
			customName = "自定义代理"
		}
		scheme, host, port, err := netx.ParseProxyURL(customURL)
		if err != nil {
			a.settings.AddError = err.Error()
			a.mu.Unlock()
			return
		}
		policy.Proxy = &netx.ProxyConfig{
			Name:     customName,
			RawURL:   customURL,
			Scheme:   scheme,
			Host:     host,
			Port:     port,
			Username: customUser,
			Password: customPass,
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	a.settings.AddTesting = true
	a.settings.AddCancel = cancel
	gen := a.settings.AddTestGen
	a.mu.Unlock()

	go func() {
		defer cancel()
		_, err := mail.TestPasswordLogin(ctx, a.dialer, policy, provider, email, password, nil)

		a.mu.Lock()
		if a.settings.AddTestGen != gen {
			// Canceled or superseded: discard late result and never persist orphan credentials.
			a.mu.Unlock()
			return
		}
		a.settings.AddTesting = false
		a.settings.AddCancel = nil
		if err != nil {
			a.settings.AddError = err.Error()
			a.mu.Unlock()
			a.invalidate()
			return
		}

		// Persist custom proxy if needed, then persist account & Keychain credential.
		customProxyID := ""
		if mode == netx.ModeCustom {
			cp, _, pErr := a.db.SaveProxy(store.ProxyRecord{
				Scope:    "custom",
				Name:     customName,
				URL:      customURL,
				Username: customUser,
			}, customPass, true, a.secrets)
			if pErr != nil {
				a.settings.AddError = "保存自定义代理失败：" + pErr.Error()
				a.mu.Unlock()
				a.invalidate()
				return
			}
			customProxyID = cp.ID
		}

		accRec, dupID, saveErr := a.db.AddAccount(store.AccountRecord{
			Provider:      provider,
			Email:         email,
			Enabled:       true,
			NotifyBadge:   true,
			NetworkMode:   mode,
			CustomProxyID: customProxyID,
		}, password, a.secrets)
		if saveErr != nil {
			if errors.Is(saveErr, store.ErrDuplicateAccount) && dupID != "" {
				a.settings.AddError = "该邮箱账户已存在，已定位到现有账户"
				a.state.SelectAccount(dupID)
			} else {
				a.settings.AddError = "保存账户失败：" + saveErr.Error()
			}
			a.mu.Unlock()
			a.invalidate()
			return
		}

		a.useSampleFallback = false
		a.settings.AddOpen = false
		a.settings.AddEmail = ""
		a.settings.AddPassword = ""
		a.settings.AddCustomPass = ""
		a.settings.AddSuccess = fmt.Sprintf("已添加账户 %s", accRec.Email)
		a.mu.Unlock()

		a.ReloadAccountsFromDB()
		a.mu.Lock()
		a.state.SelectAccount(accRec.ID)
		a.mu.Unlock()
		if a.scheduler != nil {
			_ = a.scheduler.Reconcile()
		} else {
			a.syncAccountManual(accRec.ID, "INBOX")
		}
		a.setToast("账户已添加并开始首次同步：" + accRec.Email)
	}()
}

func (a *PrototypeApp) settingsModalView(c *ui.Context, p Palette) {
	ui.Modal(c, &a.state.SettingsOpen, func() {
		ui.Column(c).Width(540).Gap(12).Children(func() {
			ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Text(c, "设置").FontSize(17).Bold().TextColor(p.Text).Grow(1)
				if ui.Button(c, "账户").Clicked() {
					a.settings.Tab = "accounts"
				}
				if ui.Button(c, "网络").Clicked() {
					a.settings.Tab = "network"
					a.loadNetworkFormFromDB()
				}
				if ui.Button(c, "缓存").Clicked() {
					a.settings.Tab = "cache"
					a.refreshCacheSummary()
				}
			})
			ui.Divider(c)

			switch a.settings.Tab {
			case "network":
				a.settingsNetworkTab(c, p)
			case "cache":
				a.settingsCacheTab(c, p)
			default:
				a.settingsAccountsTab(c, p)
			}

			ui.Divider(c)
			ui.Row(c).Justify(ui.End).Gap(8).Children(func() {
				if ui.PrimaryButton(c, "完成").Clicked() {
					a.mu.Lock()
					a.cancelAddTestLocked()
					a.state.SettingsOpen = false
					a.mu.Unlock()
				}
			})
		})
	})
}

func (a *PrototypeApp) settingsNetworkTab(c *ui.Context, p Palette) {
	ui.Column(c).Gap(10).Children(func() {
		ui.Text(c, "全局代理").FontSize(14).Bold().TextColor(p.Text)
		ui.Text(c, "支持 socks5://host:port 或 http://host:port，代理密码仅保存在 macOS 钥匙串。").
			FontSize(12).TextColor(p.TextMuted)

		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "名称").Width(64).FontSize(12).TextColor(p.TextMuted)
			ui.TextInput(c.Key("gp-name"), &a.settings.GlobalName).Grow(1).Placeholder("本地代理")
		})
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "链接").Width(64).FontSize(12).TextColor(p.TextMuted)
			ui.TextInput(c.Key("gp-url"), &a.settings.GlobalURL).Grow(1).Placeholder("socks5://127.0.0.1:1080")
		})
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "账户").Width(64).FontSize(12).TextColor(p.TextMuted)
			ui.TextInput(c.Key("gp-user"), &a.settings.GlobalUser).Grow(1).Placeholder("可选")
		})
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "密码").Width(64).FontSize(12).TextColor(p.TextMuted)
			if ui.TextInput(c.Key("gp-pass"), &a.settings.GlobalPass).Grow(1).Placeholder("可选（留空保持不变）").Changed() {
				a.settings.GlobalPassTouched = true
			}
		})

		ui.Checkbox(c.Key("gp-allow-img"), &a.settings.GlobalAllowImg, "允许通过此代理加载远程图片")
		ui.Text(c, "代理负责阻止对本机和内网的访问，请仅信任具备此能力的代理。更换代理地址后将重置此授权。").
			FontSize(11).TextColor(p.TextMuted)

		if a.settings.GlobalStatus != "" {
			ui.Text(c, a.settings.GlobalStatus).FontSize(12).TextColor(p.Accent)
		}

		ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
			if a.db != nil && ui.Button(c, "清除全局代理").Clicked() {
				if err := a.db.DeleteGlobalProxy(a.secrets); err != nil {
					a.settings.GlobalStatus = "清除失败：" + err.Error()
				} else {
					a.loadNetworkFormFromDB()
					a.settings.GlobalStatus = "已清除全局代理"
				}
			}
			if a.db != nil && ui.PrimaryButton(c, "保存全局代理").Clicked() {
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
					if urlChanged {
						a.mu.Lock()
						a.cancelRemoteImageFetchLocked()
						a.mu.Unlock()
						a.settings.GlobalStatus = "已保存全局代理（地址变更，已重置远程图片许可）"
					} else {
						a.settings.GlobalStatus = "已保存全局代理"
					}
				}
			}
		})
	})
}

func (a *PrototypeApp) settingsAccountsTab(c *ui.Context, p Palette) {
	ui.Column(c).Gap(10).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Text(c, "邮箱账户").FontSize(14).Bold().TextColor(p.Text).Grow(1)
			if a.db != nil {
				addLbl := "＋ 添加邮箱"
				if a.settings.AddOpen {
					addLbl = "收起添加表单"
				}
				if ui.Button(c, addLbl).Clicked() {
					a.mu.Lock()
					a.cancelAddTestLocked()
					a.settings.AddOpen = !a.settings.AddOpen
					a.settings.AddError = ""
					a.mu.Unlock()
				}
			}
		})

		if a.settings.AddOpen {
			a.addAccountFormView(c, p)
		}

		if a.settings.ConfirmDeleteID != "" {
			ui.Column(c).Padding(10).Radius(8).Background(p.BannerBg).Gap(8).Children(func() {
				ui.Textf(c, "确认移除账户 %s？", a.settings.ConfirmDeleteEmail).FontSize(13).Bold().TextColor(p.Danger)
				ui.Text(c, "将清除本地缓存及该账户专属凭据，不删除服务器邮件，并保留共享全局代理。").
					FontSize(12).TextColor(p.TextMuted)
				ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
					if ui.Button(c, "取消").Clicked() {
						a.settings.ConfirmDeleteID = ""
						a.settings.ConfirmDeleteEmail = ""
					}
					if ui.PrimaryButton(c, "确认移除").Clicked() {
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

		ui.Scroll(c.Key("settings-acc-list")).Height(260).Children(func() {
			ui.Column(c).Gap(8).Children(func() {
				for idx, acc := range accounts {
					accCopy := acc
					i := idx
					ui.Column(c.Key("set-"+accCopy.ID)).Padding(10).Radius(8).Background(p.Sidebar).Gap(6).Children(func() {
						ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
							ui.Text(c, accCopy.Label()).FontSize(13).Bold().TextColor(p.Text).Grow(1).NoWrap().Ellipsis("…")
							if accCopy.DisplayName != "" {
								ui.Text(c, accCopy.Email).FontSize(11).TextColor(p.TextMuted)
							}
							if ui.Button(c, "重命名").Clicked() {
								a.settings.RenameAccountID = accCopy.ID
								a.settings.RenameDraft = accCopy.DisplayName
							}
							if ui.Button(c, "上移").Disabled(i == 0).Clicked() {
								a.reorderAccount(i, i-1)
							}
							if ui.Button(c, "下移").Disabled(i == len(accounts)-1).Clicked() {
								a.reorderAccount(i, i+2)
							}
							if a.db != nil && !a.useSampleFallback && ui.Button(c, "移除").Clicked() {
								a.settings.ConfirmDeleteID = accCopy.ID
								a.settings.ConfirmDeleteEmail = accCopy.Email
							}
						})

						if a.settings.RenameAccountID == accCopy.ID {
							ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
								ui.TextInput(c.Key("ren-"+accCopy.ID), &a.settings.RenameDraft).
									Grow(1).Placeholder("留空恢复完整邮箱地址")
								if ui.PrimaryButton(c, "保存").Clicked() {
									a.renameAccount(accCopy.ID, a.settings.RenameDraft)
									a.settings.RenameAccountID = ""
								}
								if ui.Button(c, "取消").Clicked() {
									a.settings.RenameAccountID = ""
								}
							})
						}

						ui.Row(c).Gap(14).AlignItems(ui.Center).Children(func() {
							enabled := accCopy.Enabled
							if ui.Checkbox(c.Key("en-"+accCopy.ID), &enabled, "启用账户").Changed() {
								a.setAccountEnabled(accCopy.ID, enabled)
							}
							notify := accCopy.NotifyBadge
							if ui.Checkbox(c.Key("nt-"+accCopy.ID), &notify, "菜单栏未读提醒").Changed() {
								a.setAccountNotify(accCopy.ID, notify)
							}
							ui.Textf(c, "网络：%s", accCopy.NetworkMode).FontSize(11).TextColor(p.TextMuted)
						})
					})
				}
			})
		})
	})
}

func (a *PrototypeApp) addAccountFormView(c *ui.Context, p Palette) {
	ui.Column(c).Padding(10).Radius(8).Background(p.Sidebar).Gap(8).Children(func() {
		ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "服务商").Width(64).FontSize(12).TextColor(p.TextMuted)
			for _, item := range []struct{ id, label string }{
				{"qq", "QQ 邮箱"},
				{"163", "163 邮箱"},
				{"gmail", "Gmail"},
				{"outlook", "Outlook"},
			} {
				it := item
				btn := ui.Button(c.Key("prov-"+it.id), it.label)
				if a.settings.AddProvider == it.id {
					btn.Background(p.Selected)
				}
				if btn.Clicked() {
					a.mu.Lock()
					a.cancelAddTestLocked()
					a.settings.AddProvider = it.id
					a.settings.AddError = ""
					if spec, err := mail.ProviderByID(it.id); err == nil {
						a.settings.AddMode = string(spec.DefaultMode)
					}
					a.mu.Unlock()
				}
			}
		})

		ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "网络模式").Width(64).FontSize(12).TextColor(p.TextMuted)
			for _, item := range []struct {
				mode  netx.NetworkMode
				label string
			}{
				{netx.ModeDirect, "直连"},
				{netx.ModeGlobal, "全局代理"},
				{netx.ModeCustom, "自定义代理"},
				{netx.ModeSystem, "跟随系统"},
			} {
				it := item
				btn := ui.Button(c.Key("mode-"+string(it.mode)), it.label)
				if a.settings.AddMode == string(it.mode) {
					btn.Background(p.Selected)
				}
				if btn.Clicked() {
					a.settings.AddMode = string(it.mode)
				}
			}
		})

		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "邮箱地址").Width(64).FontSize(12).TextColor(p.TextMuted)
			ph := "example@qq.com"
			switch a.settings.AddProvider {
			case "163":
				ph = "example@163.com"
			case "gmail":
				ph = "example@gmail.com"
			case "outlook":
				ph = "example@outlook.com"
			}
			ui.TextInput(c.Key("add-email"), &a.settings.AddEmail).Grow(1).Placeholder(ph)
		})

		if a.settings.AddProvider == "outlook" {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "客户端 ID").Width(64).FontSize(12).TextColor(p.TextMuted)
				ui.TextInput(c.Key("add-ms-cid"), &a.settings.AddMSClientID).Grow(1).
					Placeholder("微软公共客户端 Application ID（或 MAILO_MS_CLIENT_ID）")
			})
			if ch := a.settings.AddDeviceCode; ch != nil {
				ui.Column(c).Padding(10).Radius(6).Background(p.BannerBg).Gap(6).Children(func() {
					ui.Textf(c, "一次性代码：%s", ch.UserCode).FontSize(15).Bold().TextColor(p.Accent)
					ui.Textf(c, "请在浏览器打开 %s 输入上方代码完成登录（剩余 %d 秒）",
						ch.VerificationURI, max(0, int(time.Until(ch.ExpiresAt).Seconds()))).FontSize(11).TextColor(p.Text)
					ui.Row(c).Gap(8).Children(func() {
						if ui.Button(c, "复制代码").Clicked() {
							mygo.Clipboard.WriteText(ch.UserCode)
							a.setToast("已复制一次性代码")
						}
						if ui.PrimaryButton(c, "打开微软登录页").Clicked() {
							_ = mygo.Shell.OpenExternal(ch.VerificationURI)
						}
					})
				})
			}
		} else {
			passLabel := "授权码"
			passPH := "网页邮箱生成的 IMAP 授权码"
			if a.settings.AddProvider == "gmail" {
				passLabel = "专用密码"
				passPH = "Google 账户应用专用密码（需开启两步验证，勿填普通密码）"
			}
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, passLabel).Width(64).FontSize(12).TextColor(p.TextMuted)
				ui.TextInput(c.Key("add-pass"), &a.settings.AddPassword).Grow(1).Placeholder(passPH)
			})
		}

		if a.settings.AddMode == string(netx.ModeCustom) {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "代理链接").Width(64).FontSize(12).TextColor(p.TextMuted)
				ui.TextInput(c.Key("add-curl"), &a.settings.AddCustomURL).Grow(1).Placeholder("socks5://127.0.0.1:1080")
			})
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "代理认证").Width(64).FontSize(12).TextColor(p.TextMuted)
				ui.TextInput(c.Key("add-cuser"), &a.settings.AddCustomUser).Grow(1).Placeholder("账户（可选）")
				ui.TextInput(c.Key("add-cpass"), &a.settings.AddCustomPass).Grow(1).Placeholder("密码（可选）")
			})
		}

		if a.settings.AddError != "" {
			ui.Text(c, a.settings.AddError).FontSize(12).TextColor(p.Danger)
		}
		if a.settings.AddSuccess != "" {
			ui.Text(c, a.settings.AddSuccess).FontSize(12).TextColor(p.Accent)
		}

		ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
			if a.settings.AddTesting {
				cancelLbl := "取消测试"
				if a.settings.AddProvider == "outlook" {
					cancelLbl = "取消授权"
				}
				if ui.Button(c, cancelLbl).Clicked() {
					a.mu.Lock()
					a.cancelAddTestLocked()
					a.settings.AddError = "已取消操作"
					a.mu.Unlock()
				}
			} else if a.settings.AddProvider == "outlook" {
				if ui.PrimaryButton(c, "获取微软设备代码并授权").Clicked() {
					a.startMicrosoftDeviceAuth()
				}
			} else {
				if ui.PrimaryButton(c, "验证并添加").Clicked() {
					a.startAddAccountTestAndSave()
				}
			}
		})
	})
}

func (a *PrototypeApp) renameAccount(id, name string) {
	if a.db != nil && !a.useSampleFallback {
		_ = a.db.RenameAccount(id, name)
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
	a.invalidate()
}

func (a *PrototypeApp) setAccountEnabled(id string, enabled bool) {
	if a.db != nil && !a.useSampleFallback {
		_ = a.db.SetAccountEnabled(id, enabled)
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
	if a.scheduler != nil && !a.useSampleFallback {
		if !enabled {
			if a.oauthMgr != nil {
				a.oauthMgr.ClearMemoryToken(id)
			}
			go a.scheduler.StopAccount(id)
		} else {
			go func() { _ = a.scheduler.Reconcile() }()
		}
	}
	a.refreshTray()
	a.invalidate()
}

func (a *PrototypeApp) setAccountNotify(id string, notify bool) {
	if a.db != nil && !a.useSampleFallback {
		_ = a.db.SetAccountNotifyBadge(id, notify)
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
		_ = a.db.SaveAccountOrder(ids)
	}
	a.refreshTray()
	a.invalidate()
}

func (a *PrototypeApp) deleteAccount(id string) {
	a.mu.Lock()
	a.cancelDwellLocked()
	a.cancelAddTestLocked()
	a.mu.Unlock()

	if a.scheduler != nil && !a.useSampleFallback {
		a.scheduler.StopAccount(id)
	}
	if a.oauthMgr != nil {
		a.oauthMgr.ClearMemoryToken(id)
	}
	if a.db != nil && !a.useSampleFallback {
		_ = a.db.DeleteAccount(id, a.secrets)
	}
	a.ReloadAccountsFromDB()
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
	ui.Column(c).Gap(10).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Text(c, "本地正文缓存").FontSize(14).Bold().TextColor(p.Text).Grow(1)
			ui.Textf(c, "总占用：%s / 上限 %s", formatSize(sum.TotalBytes), formatSize(sum.LimitBytes)).
				FontSize(12).TextColor(p.TextMuted)
		})
		ui.Text(c, "清理正文缓存会移除正文、内嵌图片和正文搜索索引；保留邮件头、短摘要、已读状态、待提交操作及已保存附件。").
			FontSize(11).TextColor(p.TextMuted)

		ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "容量上限").Width(64).FontSize(12).TextColor(p.TextMuted)
			for _, preset := range []struct {
				label string
				bytes int64
			}{
				{"256 MB", 256 * 1024 * 1024},
				{"512 MB", 512 * 1024 * 1024},
				{"1 GB", 1024 * 1024 * 1024},
				{"2 GB", 2 * 1024 * 1024 * 1024},
			} {
				pr := preset
				btn := ui.Button(c.Key("lim-"+pr.label), pr.label)
				if sum.LimitBytes == pr.bytes {
					btn.Background(p.Selected)
				}
				if btn.Clicked() && a.db != nil {
					evicted, err := a.db.SetCacheLimitBytes(pr.bytes)
					if err != nil {
						a.settings.CacheStatus = "设置上限失败：" + err.Error()
					} else {
						a.refreshCacheSummary()
						a.settings.CacheStatus = fmt.Sprintf("上限已更新为 %s（已自动淘汰 %d 封最久未访问正文）", pr.label, evicted)
					}
				}
			}
		})

		if len(a.settings.ConfirmClearAllPaused) > 0 {
			ui.Column(c).Padding(10).Radius(8).Background(p.BannerBg).Gap(6).Children(func() {
				ui.Text(c, "确认清理全部正文缓存？").FontSize(13).Bold().TextColor(p.Danger)
				var names []string
				for _, pa := range a.settings.ConfirmClearAllPaused {
					names = append(names, pa.Email)
				}
				ui.Textf(c, "以下已暂停账户将失去离线正文，需重新启用并联网后才能再次获取：%s", strings.Join(names, "、")).
					FontSize(12).TextColor(p.Text)
				ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
					if ui.Button(c, "取消").Clicked() {
						a.settings.ConfirmClearAllPaused = nil
					}
					if ui.PrimaryButton(c, "确认清理全部").Clicked() {
						a.settings.ConfirmClearAllPaused = nil
						if a.db != nil {
							_ = a.db.ClearAllBodyCaches()
							a.refreshCacheSummary()
							a.settings.CacheStatus = "已清理全部账户的正文缓存"
						}
					}
				})
			})
		}

		ui.Scroll(c.Key("cache-acc-list")).Height(180).Children(func() {
			ui.Column(c).Gap(6).Children(func() {
				for _, st := range sum.Accounts {
					stCopy := st
					ui.Row(c.Key("cacc-"+stCopy.AccountID)).Padding(8, 10).Radius(6).Background(p.Sidebar).AlignItems(ui.Center).Gap(8).Children(func() {
						label := stCopy.Email
						if !stCopy.Enabled {
							label += "（已暂停）"
						}
						ui.Text(c, label).FontSize(12).TextColor(p.Text).Grow(1).NoWrap().Ellipsis("…")
						ui.Textf(c, "%s（%d 封）", formatSize(stCopy.Bytes), stCopy.CachedMsgs).FontSize(11).TextColor(p.TextMuted)
						if a.db != nil && ui.Button(c, "清理").Disabled(stCopy.CachedMsgs == 0).Clicked() {
							_ = a.db.ClearAccountBodyCache(stCopy.AccountID)
							a.refreshCacheSummary()
							a.settings.CacheStatus = "已清理 " + stCopy.Email + " 的正文缓存"
						}
					})
				}
			})
		})

		if a.settings.CacheStatus != "" {
			ui.Text(c, a.settings.CacheStatus).FontSize(12).TextColor(p.Accent)
		}

		ui.Row(c).Justify(ui.End).Children(func() {
			if a.db != nil && ui.Button(c, "清理全部正文缓存").Clicked() {
				paused, _ := a.db.PausedAccountsWithCachedBodies()
				if len(paused) > 0 {
					a.settings.ConfirmClearAllPaused = paused
				} else {
					_ = a.db.ClearAllBodyCaches()
					a.refreshCacheSummary()
					a.settings.CacheStatus = "已清理全部账户的正文缓存"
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
