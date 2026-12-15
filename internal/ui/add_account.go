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
					ui.Row(c).Justify(ui.Center).AlignItems(ui.Center).Gap(8).Padding(0, 0, 16, 0).Children(func() {
						renderProviderIcon(c, spec.ID, 22)
						ui.Textf(c, "登录 %s", spec.DisplayName).FontSize(17).Bold().TextColor(p.Text)
					})

					ui.Column(c).Gap(12).Children(func() {
						if a.settings.AddTesting {
							ui.Text(c, emailTrim).FontSize(13).TextColor(p.Text)
							if a.settings.AddSaving != nil {
								ui.Text(c, "正在保存账户…").FontSize(13).TextColor(p.TextMuted)
								return
							}
							if authURL := a.settings.AddOAuthURL; authURL != "" {
								ui.Column(c).Padding(10).Radius(10).Background(p.BannerBg).Border(1, p.SelectedBorder).Gap(6).Children(func() {
									ui.Text(c, "正在等待浏览器完成微软授权…").FontSize(13).Bold().TextColor(p.Accent)
									ui.Text(c, "请在打开的系统浏览器中登录并同意 IMAP 权限，完成后将自动返回 Mailo 并校验收件箱。").FontSize(11.5).TextColor(p.Text)
									ui.Row(c).Gap(8).Children(func() {
										if pillButton(c, "open-ms-login", "重新打开浏览器", "primary", false, p) {
											_ = mygo.Shell.OpenExternal(authURL)
										}
										if pillButton(c, "copy-ms-url", "复制授权链接", "secondary", false, p) {
											mygo.Clipboard.WriteText(authURL)
											a.setToast("已复制微软授权链接")
										}
									})
								})
							} else {
								ui.Text(c, "正在验证收件箱访问权限…").FontSize(13).TextColor(p.TextMuted)
							}
							return
						}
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

						if spec.ID != "outlook" {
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
								ui.Text(c, "• Outlook / Hotmail：采用微软 OAuth 2.0（PKCE）浏览器安全登录。").FontSize(11.5).TextColor(p.TextMuted)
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

				if a.settings.AddSaving != nil {
					return
				}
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
					} else {
						key, label := "add-submit", "登录"
						if a.settings.AddProvider == "outlook" {
							key, label = "add-ms-auth", "在浏览器中登录"
						}
						if sheetBtn(key, label, true, false) {
							a.startAddAccountTestAndSave()
						}
					}
				}
			})
		})
	})
	if dlg.Dismissed() {
		if a.settings.AddSaving != nil {
			a.settings.AddOpen = true
			return
		}
		a.mu.Lock()
		a.cancelAddTestLocked()
		a.settings.AddStep = "email"
		a.settings.AddShowProviders = false
		a.settings.AddHelpOpen = false
		a.mu.Unlock()
	}
}

func (a *PrototypeApp) cancelAddTestLocked() {
	if a.settings.AddSaving != nil {
		return
	}
	if a.settings.AddCancel != nil {
		a.settings.AddCancel()
		a.settings.AddCancel = nil
	}
	a.settings.AddTesting = false
	a.settings.AddOAuthURL = ""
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

func (a *PrototypeApp) startAddAccountTestAndSave() {
	if a.db == nil {
		a.setToast("当前为纯内存原型模式，未挂载数据库")
		return
	}
	form := &a.settings
	if form.AddTesting || a.quitting {
		return
	}
	form.AddError, form.AddSuccess = "", ""
	email := strings.TrimSpace(form.AddEmail)
	spec, err := mail.ProviderByID(form.AddProvider)
	if err != nil || email == "" {
		form.AddError = "请填写邮箱地址并选择服务商"
		return
	}
	password := form.AddPassword
	if spec.ID == "outlook" {
		password = ""
	} else if password == "" {
		form.AddError = "请填写" + spec.AuthLabel
		return
	}
	if id, dup, err := a.db.FindDuplicateAccount(spec.ID, email); err != nil {
		form.AddError = "检查已有账户失败：" + err.Error()
		return
	} else if dup {
		form.AddError = "该邮箱账户已添加，已定位到现有账户"
		a.mu.Lock()
		a.state.SelectAccount(id)
		a.mu.Unlock()
		a.invalidate()
		return
	}
	mode := netx.NetworkMode(form.AddMode)
	policy, err := a.buildPendingPolicy(mode, strings.TrimSpace(form.AddCustomName), strings.TrimSpace(form.AddCustomURL), strings.TrimSpace(form.AddCustomUser), form.AddCustomPass)
	if err != nil {
		form.AddError = err.Error()
		return
	}

	rec := store.AccountRecord{Provider: spec.ID, Email: email, Enabled: true, NotifyBadge: true, NetworkMode: mode}
	timeout := 20 * time.Second
	var sess *mail.PKCEAuthSession
	if spec.ID == "outlook" {
		sess, err = mail.StartPKCEAuthSession(mail.MicrosoftOAuthConfig{}, email)
		if err != nil {
			form.AddError = err.Error()
			return
		}
		timeout = 10 * time.Minute
		form.AddOAuthURL = sess.AuthURL
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	form.AddTestGen++
	gen := form.AddTestGen
	form.AddCancel = cancel
	form.AddTesting = true
	if sess != nil {
		if err := mygo.Shell.OpenExternal(sess.AuthURL); err != nil {
			a.setToast("自动打开浏览器失败，请点击「复制授权链接」手动打开")
		}
	}
	a.invalidate()

	go func() {
		defer cancel()
		var tok *mail.OAuthTokenSet
		var loginErr error
		if sess != nil {
			tok, loginErr = sess.WaitAndExchange(ctx, a.dialer, policy)
			if loginErr == nil {
				mygo.RunOnMain(func() {
					if form.AddTestGen == gen {
						form.AddOAuthURL = ""
						a.invalidate()
					}
				})
				if loginErr = ctx.Err(); loginErr == nil {
					_, loginErr = mail.TestOAuthLogin(ctx, a.dialer, policy, rec.Provider, email, tok.AccessToken, nil)
				}
			}
		} else {
			_, loginErr = mail.TestPasswordLogin(ctx, a.dialer, policy, rec.Provider, email, password, nil)
		}

		var done chan struct{}
		// 表单只在主线程更新，取消和进入保存阶段在同一线程上互斥。
		mygo.RunOnMain(func() {
			if a.quitting || form.AddTestGen != gen {
				return
			}
			form.AddOAuthURL = ""
			form.AddCancel = nil
			if loginErr == nil {
				loginErr = ctx.Err()
			}
			if loginErr != nil {
				form.AddTesting = false
				form.AddError = loginErr.Error()
				a.invalidate()
				return
			}
			done = make(chan struct{})
			form.AddSaving = done
			a.invalidate()
		})
		if done == nil {
			return
		}
		acc, dupID, saveErr := a.saveVerifiedAccount(rec, policy, password, tok)
		// 退出只等待落盘，主线程回调不得参与等待。
		close(done)
		mygo.RunOnMain(func() {
			if a.quitting || form.AddTestGen != gen || form.AddSaving != done {
				return
			}
			a.finishAddAccount(acc, dupID, saveErr)
		})
	}()
}

func (a *PrototypeApp) finishAddAccount(acc store.AccountRecord, dupID string, saveErr error) {
	form := &a.settings
	form.AddSaving = nil
	form.AddTesting = false
	if saveErr != nil {
		form.AddError = saveErr.Error()
		if errors.Is(saveErr, store.ErrDuplicateAccount) && dupID != "" {
			form.AddError = "该邮箱账户已存在，已定位到现有账户"
			a.mu.Lock()
			a.state.SelectAccount(dupID)
			a.mu.Unlock()
		}
		a.invalidate()
		return
	}
	form.AddOpen = false
	form.AddEmail, form.AddPassword, form.AddCustomPass = "", "", ""
	a.mu.Lock()
	a.useSampleFallback = false
	a.mu.Unlock()
	a.ReloadAccountsFromDB()
	a.mu.Lock()
	a.state.SelectAccount(acc.ID)
	a.mu.Unlock()
	if a.scheduler != nil {
		go func() {
			if err := a.scheduler.Reconcile(); err != nil {
				a.setToast("启动账户同步失败：" + err.Error())
			}
		}()
	} else {
		a.syncAccountManual(acc.ID, "INBOX")
	}
	a.setToast("已添加账户：" + acc.Email)
}

func (a *PrototypeApp) saveVerifiedAccount(rec store.AccountRecord, policy netx.Policy, password string, tok *mail.OAuthTokenSet) (store.AccountRecord, string, error) {
	if rec.NetworkMode == netx.ModeCustom {
		cfg := policy.Proxy
		cp, _, err := a.db.SaveProxy(store.ProxyRecord{
			Scope: "custom", Name: cfg.Name, URL: cfg.RawURL, Username: cfg.Username,
		}, cfg.Password, true, a.secrets)
		if err != nil {
			return rec, "", fmt.Errorf("保存自定义代理失败：%w", err)
		}
		rec.CustomProxyID = cp.ID
	}
	acc, dupID, err := a.db.AddAccount(rec, password, a.secrets)
	if err != nil {
		if rec.CustomProxyID != "" {
			err = errors.Join(err, a.db.DeleteUnusedCustomProxy(rec.CustomProxyID, a.secrets))
		}
		return rec, dupID, fmt.Errorf("保存账户失败：%w", err)
	}
	if tok != nil {
		a.mu.Lock()
		if a.oauthMgr == nil {
			a.oauthMgr = mail.NewOAuthTokenManager(a.dialer, a.secrets, mail.MicrosoftOAuthConfig{})
		}
		mgr := a.oauthMgr
		a.mu.Unlock()
		if err := mgr.SetInitialTokens(acc.ID, *tok); err != nil {
			return rec, "", fmt.Errorf("保存微软刷新令牌失败：%w", errors.Join(err, a.db.DeleteAccount(acc.ID, a.secrets)))
		}
	}
	return acc, "", nil
}
