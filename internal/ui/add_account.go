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
	"mailo/internal/store"
)

// addAccountModalView renders the standalone "添加账户" sheet separate from Settings:
// Step 1 ("email"): email input + "继续" + "从列表中选取。" (expands in-place "或 / 选择提供商" grouped list).
// Step 2 ("credentials"): credential input (auth code / app password / Microsoft OAuth) + network mode.
func (a *PrototypeApp) addAccountModalView(c *ui.Context, p Palette) {
	closeAdd := func() {
		a.mu.Lock()
		a.cancelAddTestLocked()
		a.settings.AddOpen = false
		a.settings.AddStep = "email"
		a.settings.AddShowProviders = false
		a.settings.AddHelpOpen = false
		a.mu.Unlock()
	}

	if a.settings.AddStep == "" {
		a.settings.AddStep = "email"
	}

	dlg := ui.DialogBase(c, &a.settings.AddOpen, func(back, panel ui.Element) {
		back.Background(ui.RGBA(0, 0, 0, 0.34))
		panel.Width(444).MinHeight(388).Radius(16).Clip().
			Background(p.Content).
			Border(1, p.CardBorder).
			Shadow(0, 14, 40, 0, ui.RGBA(0, 0, 0, 0.24))

		step := a.settings.AddStep
		emailTrim := strings.TrimSpace(a.settings.AddEmail)
		primaryBlue := ui.RGB(0x00, 0x7A, 0xFF)
		focusRing := ui.RGB(0x5E, 0x9E, 0xFF)
		if p.Dark {
			primaryBlue = ui.RGB(0x0A, 0x84, 0xFF)
			focusRing = ui.RGB(0x4C, 0x95, 0xFF)
		}

		advanceFromEmail := func() {
			spec, ok := mail.DetectProviderFromEmail(emailTrim)
			a.mu.Lock()
			a.cancelAddTestLocked()
			if !ok {
				a.settings.AddProvider = ""
				a.settings.AddShowProviders = true
				a.settings.AddError = "未识别该邮箱域名，请直接从下方「选择提供商」中选取"
				a.mu.Unlock()
				return
			}
			a.settings.AddProvider = spec.ID
			a.settings.AddMode = string(spec.DefaultMode)
			a.settings.AddError = ""
			a.settings.AddSuccess = ""
			a.settings.AddHelpOpen = false
			a.settings.AddStep = "credentials"
			a.mu.Unlock()
		}

		selectProvider := func(providerID string) {
			a.mu.Lock()
			a.cancelAddTestLocked()
			a.settings.AddProvider = providerID
			a.settings.AddError = ""
			a.settings.AddSuccess = ""
			a.settings.AddHelpOpen = false
			if spec, err := mail.ProviderByID(providerID); err == nil {
				a.settings.AddMode = string(spec.DefaultMode)
			}
			a.settings.AddStep = "credentials"
			a.mu.Unlock()
		}

		// Soft rounded sheet action button.
		sheetBtn := func(key, label string, primary, disabled bool) bool {
			bg := p.SurfaceStrong
			fg := p.Text
			if primary {
				bg = primaryBlue
				fg = ui.RGB(255, 255, 255)
			}
			if disabled {
				bg = p.Surface
				fg = p.TextSub
			}
			btn := ui.Row(c.Key(key)).
				Height(30).
				Padding(0, 15).
				Radius(8).
				Background(bg).
				AlignItems(ui.Center).
				Justify(ui.Center).
				Shrink(0)
			if !disabled {
				btn.Cursor(ui.CursorPointer)
				if btn.Hovered() {
					if primary {
						btn.Background(primaryBlue.Alpha(0.88))
					} else {
						btn.Background(p.Hover)
					}
				}
			}
			clicked := !disabled && btn.Clicked()
			btn.Children(func() {
				t := ui.Text(c, label).FontSize(13).TextColor(fg)
				if primary {
					t.Bold()
				}
			})
			return clicked
		}

		// Render each brand wordmark row inside the grouped "选择提供商" container.
		providerWordmarkRow := func(key, providerID string, renderBrand func()) {
			row := ui.Row(c.Key(key)).
				Height(54).
				Padding(0, 16).
				AlignItems(ui.Center).
				Cursor(ui.CursorPointer)
			if row.Hovered() {
				row.Background(p.Hover)
			}
			if row.Clicked() {
				selectProvider(providerID)
			}
			row.Children(renderBrand)
		}

		ui.Column(c).MinHeight(388).Children(func() {
			// Main sheet body
			ui.Column(c).Grow(1).Padding(22, 22, 16, 22).Children(func() {
				switch step {
				case "credentials":
					spec, err := mail.ProviderByID(a.settings.AddProvider)
					if err != nil {
						a.settings.AddStep = "email"
						return
					}
					glyph, badgeCol := ProviderBadge(spec.ID)
					ui.Row(c).Justify(ui.Center).AlignItems(ui.Center).Gap(8).Padding(0, 0, 16, 0).Children(func() {
						ui.Row(c).Width(22).Height(22).Radius(6).
							Background(ui.RGB(badgeCol.R, badgeCol.G, badgeCol.B)).
							AlignItems(ui.Center).Justify(ui.Center).Shrink(0).Children(func() {
							ui.Text(c, glyph).FontSize(10.5).Bold().TextColor(ui.RGB(255, 255, 255))
						})
						ui.Textf(c, "登录 %s", spec.DisplayName).FontSize(17).Bold().TextColor(p.Text)
					})

					ui.Column(c).Gap(12).Children(func() {
						ui.Column(c).Gap(5).Children(func() {
							ui.Text(c, "电子邮件地址").FontSize(12).Bold().TextColor(p.Text)
							ph := "user@qq.com"
							switch spec.ID {
							case "163":
								ph = "user@163.com"
							case "gmail":
								ph = "user@gmail.com"
							case "outlook":
								ph = "user@outlook.com"
							}
							ui.TextInput(c.Key("add-email-step2"), &a.settings.AddEmail).Placeholder(ph)
						})

						if spec.ID == "outlook" {
							ui.Column(c).Gap(5).Children(func() {
								ui.Text(c, "微软客户端 ID").FontSize(12).Bold().TextColor(p.Text)
								ui.TextInput(c.Key("add-ms-cid"), &a.settings.AddMSClientID).
									Placeholder("公共客户端 Application ID（或 MAILO_MS_CLIENT_ID）")
							})
							if ch := a.settings.AddDeviceCode; ch != nil {
								ui.Column(c).Padding(10).Radius(10).Background(p.BannerBg).Border(1, p.SelectedBorder).Gap(6).Children(func() {
									ui.Textf(c, "一次性代码：%s", ch.UserCode).FontSize(15).Bold().TextColor(p.Accent)
									ui.Textf(c, "请在浏览器打开 %s 输入上方代码完成登录（剩余 %d 秒）",
										ch.VerificationURI, max(0, int(time.Until(ch.ExpiresAt).Seconds()))).FontSize(11.5).TextColor(p.Text)
									ui.Row(c).Gap(8).Children(func() {
										if pillButton(c, "copy-ms-code", "复制代码", "secondary", false, p) {
											mygo.Clipboard.WriteText(ch.UserCode)
											a.setToast("已复制一次性代码")
										}
										if pillButton(c, "open-ms-login", "打开微软登录页", "primary", false, p) {
											_ = mygo.Shell.OpenExternal(ch.VerificationURI)
										}
									})
								})
							}
						} else {
							passLabel := "授权码"
							passPH := "网页邮箱生成的 IMAP 授权码"
							if spec.ID == "gmail" {
								passLabel = "应用专用密码"
								passPH = "Google 账户应用专用密码（需开启两步验证）"
							}
							ui.Column(c).Gap(5).Children(func() {
								ui.Text(c, passLabel).FontSize(12).Bold().TextColor(p.Text)
								ui.TextInput(c.Key("add-pass"), &a.settings.AddPassword).Placeholder(passPH)
							})
						}

						ui.Column(c).Gap(5).Children(func() {
							ui.Text(c, "网络模式").FontSize(12).Bold().TextColor(p.Text)
							if picked, ok := segmentedControl(c, "add-net-mode", []segOption{
								{string(netx.ModeDirect), "直连"},
								{string(netx.ModeGlobal), "全局代理"},
								{string(netx.ModeCustom), "自定义代理"},
								{string(netx.ModeSystem), "跟随系统"},
							}, a.settings.AddMode, p); ok {
								a.settings.AddMode = picked
							}
						})

						if a.settings.AddMode == string(netx.ModeCustom) {
							ui.Column(c).Gap(8).Children(func() {
								ui.TextInput(c.Key("add-curl"), &a.settings.AddCustomURL).Placeholder("代理链接，例如 socks5://127.0.0.1:1080")
								ui.Row(c).Gap(8).Children(func() {
									ui.TextInput(c.Key("add-cuser"), &a.settings.AddCustomUser).Grow(1).Placeholder("代理账户（可选）")
									ui.TextInput(c.Key("add-cpass"), &a.settings.AddCustomPass).Grow(1).Placeholder("代理密码（可选）")
								})
							})
						}

						if a.settings.AddError != "" {
							ui.Text(c, a.settings.AddError).FontSize(12).TextColor(p.Danger)
						}
						if a.settings.AddSuccess != "" {
							ui.Text(c, a.settings.AddSuccess).FontSize(12).TextColor(p.Accent)
						}
					})

				default: // "email" — Step 1 email input + in-place expandable "或 / 选择提供商" list
					ui.Row(c).Justify(ui.Center).Padding(0, 0, 16, 0).Children(func() {
						ui.Text(c, "添加账户").FontSize(18).Bold().TextColor(p.Text)
					})

					ui.Column(c).Gap(8).Children(func() {
						ui.Text(c, "输入电子邮件地址").FontSize(13).Bold().TextColor(p.Text).Padding(0, 0, 0, 4)

						// Tall rounded email field with focus ring.
						isFocused := a.addEmailHandle.FocusWithin(c)
						boxBorder := p.CardBorder
						var boxBorderW float32 = 1
						if isFocused {
							boxBorder = focusRing
							boxBorderW = 2
						}
						ui.Row(c.Key("add-email-box")).
							Height(42).
							Padding(0, 14).
							Radius(11).
							Background(p.Surface).
							Border(boxBorderW, boxBorder).
							AlignItems(ui.Center).
							Children(func() {
								inp := ui.TextInputBase(c.Key("add-email"), &a.settings.AddEmail).
									Bind(&a.addEmailHandle).
									Grow(1).
									FontSize(15).
									TextColor(p.Text).
									Placeholder("user@example.com").
									Label("输入电子邮件地址")
								if inp.Changed() && a.settings.AddError != "" {
									a.settings.AddError = ""
								}
								if inp.Submitted() && emailTrim != "" {
									advanceFromEmail()
								}
							})

						// Action row under email input.
						canContinue := emailTrim != ""
						ui.Row(c).Padding(4, 2, 0, 4).AlignItems(ui.Start).Gap(10).Children(func() {
							if !a.settings.AddShowProviders {
								ui.Column(c).Grow(1).Gap(2).Children(func() {
									ui.Text(c, "登录邮件账户提供商或").FontSize(12).TextColor(p.TextMuted)
									pickLink := ui.Text(c, "从列表中选取。").FontSize(12).TextColor(primaryBlue).Cursor(ui.CursorPointer)
									if pickLink.Clicked() {
										a.mu.Lock()
										a.settings.AddShowProviders = true
										a.settings.AddError = ""
										a.settings.AddHelpOpen = false
										a.mu.Unlock()
									}
								})
							} else {
								ui.Spacer(c)
							}

							if sheetBtn("add-continue", "继续", canContinue, !canContinue) {
								advanceFromEmail()
							}
						})

						if a.settings.AddError != "" {
							ui.Text(c, a.settings.AddError).FontSize(12).TextColor(p.Danger).Padding(2, 4, 0, 4)
						}

						// In-place "──── 或 ──── / 选择提供商" grouped brand list.
						if a.settings.AddShowProviders {
							ui.Row(c).Padding(8, 4, 4, 4).Gap(12).AlignItems(ui.Center).Children(func() {
								ui.Box(c).Height(1).Grow(1).Background(p.Divider)
								ui.Text(c, "或").FontSize(12).TextColor(p.TextMuted)
								ui.Box(c).Height(1).Grow(1).Background(p.Divider)
							})

							ui.Text(c, "选择提供商").FontSize(13).Bold().TextColor(p.Text).Padding(2, 0, 2, 4)

							ui.Column(c).Radius(12).Clip().Background(p.Surface).Border(1, p.Divider).Children(func() {
								providerWordmarkRow("pick-outlook", "outlook", func() {
									msCol := ui.RGB(0x00, 0x78, 0xD4)
									if p.Dark {
										msCol = ui.RGB(0x4D, 0xA3, 0xFF)
									}
									ui.Text(c, "Microsoft Outlook").FontSize(19).TextColor(msCol)
								})

								ui.Box(c).Height(1).Margin(0, 14).Background(p.Divider)

								providerWordmarkRow("pick-gmail", "gmail", func() {
									ui.Row(c).AlignItems(ui.Center).Children(func() {
										ui.Text(c, "G").FontSize(22).Bold().TextColor(ui.RGB(0x42, 0x85, 0xF4))
										ui.Text(c, "o").FontSize(22).Bold().TextColor(ui.RGB(0xEA, 0x43, 0x35))
										ui.Text(c, "o").FontSize(22).Bold().TextColor(ui.RGB(0xFB, 0xBC, 0x05))
										ui.Text(c, "g").FontSize(22).Bold().TextColor(ui.RGB(0x42, 0x85, 0xF4))
										ui.Text(c, "l").FontSize(22).Bold().TextColor(ui.RGB(0x34, 0xA8, 0x53))
										ui.Text(c, "e").FontSize(22).Bold().TextColor(ui.RGB(0xEA, 0x43, 0x35))
									})
								})

								ui.Box(c).Height(1).Margin(0, 14).Background(p.Divider)

								providerWordmarkRow("pick-163", "163", func() {
									ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
										ui.Text(c, "163").FontSize(24).Bold().TextColor(ui.RGB(0xD9, 0x1E, 0x18))
										ui.Column(c).Gap(1).Children(func() {
											ui.Text(c, "网易免费邮").FontSize(13.5).Bold().TextColor(p.Text)
											ui.Text(c, "mail.163.com").FontSize(11).TextColor(p.TextSub)
										})
									})
								})

								ui.Box(c).Height(1).Margin(0, 14).Background(p.Divider)

								providerWordmarkRow("pick-qq", "qq", func() {
									qqCol := ui.RGB(0x12, 0x96, 0xDB)
									if p.Dark {
										qqCol = ui.RGB(0x38, 0xB6, 0xFF)
									}
									ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
										ui.Text(c, "QQ").FontSize(24).Bold().TextColor(qqCol)
										ui.Column(c).Gap(1).Children(func() {
											ui.Text(c, "QQ 邮箱").FontSize(13.5).Bold().TextColor(p.Text)
											ui.Text(c, "mail.qq.com").FontSize(11).TextColor(p.TextSub)
										})
									})
								})
							})
						}

						if a.settings.AddHelpOpen {
							ui.Column(c).Margin(8, 0, 0, 0).Padding(11, 13).Radius(10).Background(p.Surface).Border(1, p.Divider).Gap(4).Children(func() {
								ui.Text(c, "支持自动识别的邮箱类型").FontSize(12).Bold().TextColor(p.Text)
								ui.Text(c, "• QQ / Foxmail、163：请在网页邮箱设置中开启 IMAP 并生成授权码。").FontSize(11.5).TextColor(p.TextMuted)
								ui.Text(c, "• Gmail：开启两步验证后生成 Google 应用专用密码，默认走全局代理。").FontSize(11.5).TextColor(p.TextMuted)
								ui.Text(c, "• Outlook / Hotmail：采用微软 OAuth 2.0 浏览器设备码安全登录。").FontSize(11.5).TextColor(p.TextMuted)
							})
						}
					})
				}
				ui.Spacer(c)
			})

			// Bottom action footer separated by crisp 1px hairline.
			ui.Box(c).Height(1).Background(p.Divider)
			ui.Row(c).Height(56).Padding(0, 20).Gap(8).AlignItems(ui.Center).Children(func() {
				if step == "email" {
					helpBg := p.SurfaceStrong
					helpFg := p.Text
					if a.settings.AddHelpOpen {
						helpBg = primaryBlue
						helpFg = ui.RGB(255, 255, 255)
					}
					helpBtn := ui.Row(c.Key("add-help")).
						Width(26).Height(26).Radius(13).
						Background(helpBg).
						AlignItems(ui.Center).Justify(ui.Center).
						Cursor(ui.CursorPointer).Tooltip("查看支持的邮箱与授权码说明")
					if helpBtn.Clicked() {
						a.settings.AddHelpOpen = !a.settings.AddHelpOpen
					}
					helpBtn.Children(func() {
						ui.Text(c, "?").FontSize(13.5).Bold().TextColor(helpFg)
					})
				} else {
					if sheetBtn("add-back", "返回", false, a.settings.AddTesting) {
						a.mu.Lock()
						a.cancelAddTestLocked()
						a.settings.AddStep = "email"
						a.settings.AddError = ""
						a.mu.Unlock()
					}
				}

				ui.Spacer(c)

				if sheetBtn("add-cancel", "取消", false, false) {
					closeAdd()
				}

				if step == "credentials" {
					if a.settings.AddTesting {
						cancelLbl := "取消测试"
						if a.settings.AddProvider == "outlook" {
							cancelLbl = "取消授权"
						}
						if sheetBtn("add-abort", cancelLbl, false, false) {
							a.mu.Lock()
							a.cancelAddTestLocked()
							a.settings.AddError = "已取消操作"
							a.mu.Unlock()
						}
					} else if a.settings.AddProvider == "outlook" {
						if sheetBtn("add-ms-auth", "获取设备代码", true, false) {
							a.startMicrosoftDeviceAuth()
						}
					} else {
						if sheetBtn("add-submit", "登录", true, false) {
							a.startAddAccountTestAndSave()
						}
					}
				}
			})
		})
	})
	if dlg.Dismissed() {
		a.mu.Lock()
		a.cancelAddTestLocked()
		a.settings.AddStep = "email"
		a.settings.AddShowProviders = false
		a.settings.AddHelpOpen = false
		a.mu.Unlock()
	}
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

func (a *PrototypeApp) buildPendingPolicy(mode netx.NetworkMode, customName, customURL, customUser, customPass string) (netx.Policy, error) {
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
	cfg := mail.MicrosoftOAuthConfig{ClientID: clientID}
	if cfg.EffectiveClientID() == "" {
		a.settings.AddError = "请填写微软公共客户端 ID（或设置环境变量 MAILO_MS_CLIENT_ID）"
		a.mu.Unlock()
		return
	}
	gen := a.settings.AddTestGen
	a.mu.Unlock()

	// Perform SQLite & Keychain lookups outside a.mu so UI frames never block on I/O.
	if existingID, dup, err := a.db.FindDuplicateAccount("outlook", email); err == nil && dup {
		a.mu.Lock()
		a.settings.AddError = "该邮箱账户已添加，已定位到现有账户"
		a.state.SelectAccount(existingID)
		a.mu.Unlock()
		a.invalidate()
		return
	}
	policy, err := a.buildPendingPolicy(mode, customName, customURL, customUser, customPass)
	if err != nil {
		a.mu.Lock()
		a.settings.AddError = err.Error()
		a.mu.Unlock()
		a.invalidate()
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	a.mu.Lock()
	if a.settings.AddTestGen != gen {
		a.mu.Unlock()
		cancel()
		return
	}
	a.settings.AddTesting = true
	a.settings.AddCancel = cancel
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
		if err != nil {
			a.mu.Lock()
			if a.settings.AddTestGen == gen {
				a.settings.AddTesting = false
				a.settings.AddCancel = nil
				a.settings.AddDeviceCode = nil
				a.settings.AddError = err.Error()
			}
			a.mu.Unlock()
			a.invalidate()
			return
		}

		// Verify IMAP XOAUTH2 + SELECT INBOX before persisting the account or refresh token.
		if _, err := mail.TestOAuthLogin(ctx, a.dialer, policy, "outlook", email, tok.AccessToken, nil); err != nil {
			a.mu.Lock()
			if a.settings.AddTestGen == gen {
				a.settings.AddTesting = false
				a.settings.AddCancel = nil
				a.settings.AddDeviceCode = nil
				a.settings.AddError = err.Error()
			}
			a.mu.Unlock()
			a.invalidate()
			return
		}

		a.mu.Lock()
		if a.settings.AddTestGen != gen {
			a.mu.Unlock()
			return
		}
		a.mu.Unlock()

		// Persist custom proxy, account, and Keychain refresh token outside a.mu.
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
				a.mu.Lock()
				if a.settings.AddTestGen == gen {
					a.settings.AddTesting = false
					a.settings.AddCancel = nil
					a.settings.AddDeviceCode = nil
					a.settings.AddError = "保存自定义代理失败：" + pErr.Error()
				}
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
			OAuthClientID: cfg.EffectiveClientID(),
		}, "", a.secrets)
		if saveErr != nil {
			a.mu.Lock()
			if a.settings.AddTestGen == gen {
				a.settings.AddTesting = false
				a.settings.AddCancel = nil
				a.settings.AddDeviceCode = nil
				if errors.Is(saveErr, store.ErrDuplicateAccount) && dupID != "" {
					a.settings.AddError = "该邮箱账户已存在，已定位到现有账户"
					a.state.SelectAccount(dupID)
				} else {
					a.settings.AddError = "保存账户失败：" + saveErr.Error()
				}
			}
			a.mu.Unlock()
			a.invalidate()
			return
		}

		a.mu.Lock()
		if a.oauthMgr == nil {
			a.oauthMgr = mail.NewOAuthTokenManager(a.dialer, a.secrets, mail.MicrosoftOAuthConfig{})
		}
		oauthMgr := a.oauthMgr
		a.mu.Unlock()

		if tokErr := oauthMgr.SetInitialTokens(accRec.ID, *tok); tokErr != nil {
			_ = a.db.DeleteAccount(accRec.ID, a.secrets)
			a.mu.Lock()
			if a.settings.AddTestGen == gen {
				a.settings.AddTesting = false
				a.settings.AddCancel = nil
				a.settings.AddDeviceCode = nil
				a.settings.AddError = "保存微软刷新令牌失败：" + tokErr.Error()
			}
			a.mu.Unlock()
			a.invalidate()
			return
		}

		a.mu.Lock()
		a.settings.AddTesting = false
		a.settings.AddCancel = nil
		a.settings.AddDeviceCode = nil
		a.useSampleFallback = false
		a.settings.AddOpen = false
		a.settings.AddEmail = ""
		a.settings.AddSuccess = fmt.Sprintf("已授权并添加微软账户 %s", accRec.Email)
		a.mu.Unlock()

		a.ReloadAccountsFromDB()
		a.mu.Lock()
		a.state.SelectAccount(accRec.ID)
		a.mu.Unlock()
		if a.scheduler != nil {
			if err := a.scheduler.Reconcile(); err != nil {
				a.setToast("启动账户同步失败：" + err.Error())
				return
			}
		}
		a.setToast("微软账户已授权并开始同步：" + accRec.Email)
	}()
}

func (a *PrototypeApp) startAddAccountTestAndSave() {
	if a.db == nil {
		a.setToast("当前为纯内存原型模式，未挂载数据库")
		return
	}

	a.mu.Lock()
	a.cancelAddTestLocked()

	email := strings.TrimSpace(a.settings.AddEmail)
	spec, ok := mail.DetectProviderFromEmail(email)
	if !ok && a.settings.AddProvider != "" {
		if fallback, err := mail.ProviderByID(a.settings.AddProvider); err == nil {
			spec, ok = fallback, true
		}
	}
	if !ok {
		a.settings.AddError = "请输入支持的邮箱地址（QQ / Foxmail、163、Gmail、Outlook）"
		a.mu.Unlock()
		return
	}
	provider := spec.ID
	a.settings.AddProvider = provider
	password := a.settings.AddPassword
	mode := netx.NetworkMode(a.settings.AddMode)
	customName := strings.TrimSpace(a.settings.AddCustomName)
	customURL := strings.TrimSpace(a.settings.AddCustomURL)
	customUser := strings.TrimSpace(a.settings.AddCustomUser)
	customPass := a.settings.AddCustomPass

	a.settings.AddError = ""
	a.settings.AddSuccess = ""

	if email == "" || password == "" {
		a.settings.AddError = "请填写邮箱地址和" + spec.AuthLabel
		a.mu.Unlock()
		return
	}
	gen := a.settings.AddTestGen
	a.mu.Unlock()

	// Perform SQLite & Keychain lookups outside a.mu.
	if existingID, dup, err := a.db.FindDuplicateAccount(provider, email); err == nil && dup {
		a.mu.Lock()
		a.settings.AddError = "该邮箱账户已添加，已定位到现有账户"
		a.state.SelectAccount(existingID)
		a.mu.Unlock()
		a.invalidate()
		return
	}
	policy, err := a.buildPendingPolicy(mode, customName, customURL, customUser, customPass)
	if err != nil {
		a.mu.Lock()
		a.settings.AddError = err.Error()
		a.mu.Unlock()
		a.invalidate()
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	a.mu.Lock()
	if a.settings.AddTestGen != gen {
		a.mu.Unlock()
		cancel()
		return
	}
	a.settings.AddTesting = true
	a.settings.AddCancel = cancel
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
		if err != nil {
			a.settings.AddTesting = false
			a.settings.AddCancel = nil
			a.settings.AddError = err.Error()
			a.mu.Unlock()
			a.invalidate()
			return
		}
		a.mu.Unlock()

		// Persist custom proxy & account outside a.mu.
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
				a.mu.Lock()
				if a.settings.AddTestGen == gen {
					a.settings.AddTesting = false
					a.settings.AddCancel = nil
					a.settings.AddError = "保存自定义代理失败：" + pErr.Error()
				}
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
			a.mu.Lock()
			if a.settings.AddTestGen == gen {
				a.settings.AddTesting = false
				a.settings.AddCancel = nil
				if errors.Is(saveErr, store.ErrDuplicateAccount) && dupID != "" {
					a.settings.AddError = "该邮箱账户已存在，已定位到现有账户"
					a.state.SelectAccount(dupID)
				} else {
					a.settings.AddError = "保存账户失败：" + saveErr.Error()
				}
			}
			a.mu.Unlock()
			a.invalidate()
			return
		}

		a.mu.Lock()
		a.settings.AddTesting = false
		a.settings.AddCancel = nil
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
			if err := a.scheduler.Reconcile(); err != nil {
				a.setToast("启动账户同步失败：" + err.Error())
				return
			}
		} else {
			a.syncAccountManual(accRec.ID, "INBOX")
		}
		a.setToast("账户已添加并开始首次同步：" + accRec.Email)
	}()
}
