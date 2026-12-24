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

func (s *SettingsUIState) useBrowserLogin() bool {
	return s.AddProvider == "outlook" || (s.AddProvider == "gmail" && mail.GoogleOAuthAvailable() && !s.AddGmailPassword)
}

func (a *PrototypeApp) addAccountModalView(c *ui.Context, p Palette) {
	closeAdd := func() {
		a.mu.Lock()
		a.cancelAddTestLocked()
		a.resetAddCredentialsLocked()
		a.settings.AddOpen = false
		a.settings.AddStep = "email"
		a.settings.AddEmail = ""
		a.settings.AddCustomName = ""
		a.settings.AddCustomURL = ""
		a.settings.AddGroupID = ""
		a.settings.AddShowProviders = false
		a.settings.AddHelpOpen = false
		a.settings.ReauthID = ""
		a.settings.ReauthOAuth = false
		// 关闭遮罩弹窗后，如当前前台已有未读正文则恢复 500ms 自动已读计时。
		a.maybeRestartDwellOnFocusLocked()
		a.mu.Unlock()
	}

	// 持锁拍摄所有与后台测试/保存协程共享的表单状态快照，消除主线程与后台协程之间的 Data Race。
	a.mu.Lock()
	if a.settings.AddStep == "" {
		a.settings.AddStep = "email"
	}
	addOpenBuf := a.settings.AddOpen
	addTesting := a.settings.AddTesting
	addSaving := a.settings.AddSaving != nil
	addOAuthURL := a.settings.AddOAuthURL
	addError := a.settings.AddError
	addSuccess := a.settings.AddSuccess
	a.mu.Unlock()

	dlg := ui.DialogBase(c, &addOpenBuf, func(back, panel ui.Element) {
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
			a.resetAddCredentialsLocked()
			if !ok {
				a.settings.AddProvider = ""
				a.settings.AddShowProviders = true
				a.settings.AddError = "未识别该邮箱域名，请直接从下方「选择提供商」中选取"
				a.mu.Unlock()
				return
			}
			a.settings.AddProvider = spec.ID
			a.settings.AddMode = string(spec.DefaultMode)
			a.settings.AddHelpOpen = false
			a.settings.AddStep = "credentials"
			a.mu.Unlock()
		}

		selectProvider := func(providerID string) {
			a.mu.Lock()
			a.cancelAddTestLocked()
			a.resetAddCredentialsLocked()
			a.settings.AddProvider = providerID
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
						if addTesting {
							ui.Text(c, emailTrim).FontSize(13).TextColor(p.Text)
							if addSaving {
								ui.Text(c, "正在保存账户…").FontSize(13).TextColor(p.TextMuted)
								return
							}
							if authURL := addOAuthURL; authURL != "" {
								ui.Column(c).Padding(10).Radius(10).Background(p.BannerBg).Border(1, p.SelectedBorder).Gap(6).Children(func() {
									ui.Text(c, "正在等待浏览器完成授权…").FontSize(13).Bold().TextColor(p.Accent)
									ui.Text(c, "请在打开的系统浏览器中登录并同意 IMAP 权限，完成后将自动返回 Mailo 并校验收件箱。").FontSize(11.5).TextColor(p.Text)
									ui.Row(c).Gap(8).Children(func() {
										if pillButton(c, "open-oauth-login", "重新打开浏览器", "primary", false, p) {
											_ = mygo.Shell.OpenExternal(authURL)
										}
										if pillButton(c, "copy-oauth-url", "复制授权链接", "secondary", false, p) {
											mygo.Clipboard.WriteText(authURL)
											a.setToast("已复制授权链接")
										}
									})
								})
							} else {
								ui.Text(c, "正在验证收件箱访问权限…").FontSize(13).TextColor(p.TextMuted)
							}
							return
						}
						editing := a.settings.ReauthID != ""
						if editing {
							ui.Text(c, emailTrim).FontSize(13).TextColor(p.Text)
							if spec.ID == "gmail" {
								method := "应用专用密码"
								if a.settings.ReauthOAuth {
									method = "Google 账号登录"
								}
								ui.Text(c, "当前使用"+method+"。验证成功后才会替换凭据。").FontSize(12).TextColor(p.TextMuted)
								if !mail.GoogleOAuthAvailable() {
									ui.Text(c, "当前版本仅支持应用专用密码。").FontSize(12).TextColor(p.TextMuted)
								}
							}
							ui.Text(c, "本地邮件和网络设置会保留。").FontSize(12).TextColor(p.TextMuted)
						} else {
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
								if ui.TextInput(c.Key("add-email-step2"), &a.settings.AddEmail).Placeholder(ph).Changed() {
									// 更换邮箱地址后清空已填密码，避免将上一账户的密码发给新账户。
									a.settings.AddPassword = ""
									a.settings.AddError = ""
									a.settings.AddSuccess = ""
								}
							})

							a.mu.Lock()
							addGroups := make([]AccountGroup, 0, len(a.state.Groups))
							for _, g := range a.state.Groups {
								if g != nil {
									addGroups = append(addGroups, *g)
								}
							}
							a.mu.Unlock()

							if len(addGroups) > 0 {
								ui.Column(c).Gap(5).Children(func() {
									ui.Text(c, "所属分组").FontSize(12).Bold().TextColor(p.Text)
									selectedLabel := "未分组"
									if a.settings.AddGroupID != "" {
										foundGroup := false
										for _, g := range addGroups {
											if g.ID == a.settings.AddGroupID {
												selectedLabel = g.Name
												foundGroup = true
												break
											}
										}
										if !foundGroup {
											selectedLabel = "所选分组已删除"
										}
									}
									sel := ui.SelectBase(c.Key("add-group-select"), &a.settings.AddGroupID)
									trig := sel.Trigger.
										Height(32).
										Padding(0, 10).
										Radius(8).
										Background(p.Surface).
										Border(1, p.CardBorder).
										AlignItems(ui.Center).
										Justify(ui.SpaceBetween).
										Cursor(ui.CursorPointer)
									if trig.Hovered() {
										trig.Background(p.SurfaceStrong)
									}
									if trig.Changed() {
										a.settings.AddError = ""
									}
									trig.Children(func() {
										ui.Text(c, selectedLabel).FontSize(12.5).TextColor(p.Text).SingleLine().MinWidth(0).Grow(1)
										ui.Icon(c, svgChevronDown).FontSize(11).TextColor(p.TextMuted).Shrink(0)
									})
									sel.Popup(func(panel ui.Element) {
										panel.Margin(4, 0, 0, 0).
											Padding(4).
											Radius(9).
											Background(p.Content).
											Border(1, p.CardBorder).
											Shadow(0, 6, 20, 0, ui.RGBA(0, 0, 0, 0.18))
										ui.Scroll(c.Key("add-group-popup-scroll")).MaxHeight(200).Children(func() {
											ui.Column(c).Gap(1).Children(func() {
												renderOpt := func(id, label string) {
													item := sel.Item(id).
														Padding(6, 10).
														Radius(6).
														AlignItems(ui.Center).
														Justify(ui.SpaceBetween).
														Cursor(ui.CursorPointer)
													fg := p.Text
													switch {
													case item.Highlighted():
														item.Background(p.Accent)
														fg = ui.RGB(255, 255, 255)
													case id == a.settings.AddGroupID:
														item.Background(p.Surface)
													}
													item.Children(func() {
														t := ui.Text(c, label).FontSize(12.5).TextColor(fg).SingleLine().MinWidth(0).Grow(1)
														if id == a.settings.AddGroupID && !item.Highlighted() {
															t.Bold()
														}
													})
												}
												for _, g := range addGroups {
													renderOpt(g.ID, g.Name)
												}
												renderOpt("", "未分组")
											})
										})
									})
								})
							}
						}

						if spec.ID == "gmail" && mail.GoogleOAuthAvailable() {
							method := "oauth"
							if a.settings.AddGmailPassword {
								method = "password"
							}
							if picked, ok := segmentedControl(c, "gmail-login", []segOption{
								{"oauth", "使用 Google 账号登录"},
								{"password", "应用专用密码"},
							}, method, false, p); ok {
								a.settings.AddGmailPassword = picked == "password"
								a.settings.AddPassword, a.settings.AddError = "", ""
							}
						}
						if !a.settings.useBrowserLogin() {
							passLabel := "授权码"
							passPH := "网页邮箱生成的 IMAP 授权码"
							if spec.ID == "gmail" {
								passLabel = "应用专用密码"
								passPH = "Google 账户应用专用密码（需开启两步验证）"
							}
							ui.Column(c).Gap(5).Children(func() {
								ui.Text(c, passLabel).FontSize(12).Bold().TextColor(p.Text)
								ui.TextInput(c.Key("add-pass"), &a.settings.AddPassword).Password().Placeholder(passPH)
							})
						}

						if editing {
							if addError != "" {
								ui.Text(c, addError).FontSize(12).TextColor(p.Danger)
							}
							return
						}

						ui.Column(c).Gap(5).Children(func() {
							ui.Text(c, "网络模式").FontSize(12).Bold().TextColor(p.Text)
							if picked, ok := segmentedControl(c, "add-net-mode", []segOption{
								{string(netx.ModeDirect), "直连"},
								{string(netx.ModeGlobal), "全局代理"},
								{string(netx.ModeCustom), "自定义代理"},
								{string(netx.ModeSystem), "跟随系统"},
							}, a.settings.AddMode, false, p); ok {
								a.settings.AddMode = picked
							}
						})

						if a.settings.AddMode == string(netx.ModeCustom) {
							ui.Column(c).Gap(8).Children(func() {
								if ui.TextInput(c.Key("add-curl"), &a.settings.AddCustomURL).Placeholder("代理链接，例如 socks5://127.0.0.1:1080").Changed() {
									// 代理地址变化后清空旧代理凭据，避免发送到新的代理服务器。
									a.mu.Lock()
									a.settings.AddCustomUser = ""
									a.settings.AddCustomPass = ""
									a.settings.AddError = ""
									a.mu.Unlock()
								}
								ui.Row(c).Gap(8).Children(func() {
									ui.TextInput(c.Key("add-cuser"), &a.settings.AddCustomUser).Grow(1).Placeholder("代理账户（可选）")
									ui.TextInput(c.Key("add-cpass"), &a.settings.AddCustomPass).Password().Grow(1).Placeholder("代理密码（可选）")
								})
							})
						}

						if addError != "" {
							ui.Text(c, addError).FontSize(12).TextColor(p.Danger)
						}
						if addSuccess != "" {
							ui.Text(c, addSuccess).FontSize(12).TextColor(p.Accent)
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
								if inp.Changed() {
									a.settings.AddPassword = ""
									a.settings.AddGmailPassword = false
									a.settings.AddError = ""
									a.settings.AddSuccess = ""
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

						if addError != "" {
							ui.Text(c, addError).FontSize(12).TextColor(p.Danger).Padding(2, 4, 0, 4)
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
								gmailHelp := "• Gmail：开启两步验证后生成 Google 应用专用密码。"
								if mail.GoogleOAuthAvailable() {
									gmailHelp = "• Gmail：支持 Google 浏览器授权或应用专用密码。"
								}
								ui.Text(c, gmailHelp).FontSize(11.5).TextColor(p.TextMuted)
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
					if a.settings.ReauthID == "" && sheetBtn("add-back", "返回", false, addTesting) {
						a.mu.Lock()
						a.cancelAddTestLocked()
						a.resetAddCredentialsLocked()
						a.settings.AddStep = "email"
						a.mu.Unlock()
					}
				}

				ui.Spacer(c)

				if addSaving {
					return
				}
				if sheetBtn("add-cancel", "取消", false, false) {
					closeAdd()
				}

				if step == "credentials" {
					if addTesting {
						cancelLbl := "取消测试"
						if a.settings.useBrowserLogin() {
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
						if a.settings.useBrowserLogin() {
							key, label = "add-oauth", "在浏览器中登录"
							if a.settings.ReauthID != "" && a.settings.ReauthOAuth {
								label = "重新授权"
							}
						} else if a.settings.ReauthID != "" {
							label = "验证并保存"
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
		a.mu.Lock()
		savingNow := a.settings.AddSaving != nil
		a.mu.Unlock()
		if savingNow {
			return
		}
		closeAdd()
	}
}

// resetAddCredentialsLocked 清空添加账户表单的密码、自定义代理凭据并重置认证方式。
func (a *PrototypeApp) resetAddCredentialsLocked() {
	a.settings.AddPassword = ""
	a.settings.AddGmailPassword = false
	a.settings.AddCustomUser = ""
	a.settings.AddCustomPass = ""
	a.settings.AddError = ""
	a.settings.AddSuccess = ""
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

func (a *PrototypeApp) buildPendingPolicy(ctx context.Context, mode netx.NetworkMode, customName, customURL, customUser, customPass string) (netx.Policy, error) {
	policy := netx.Policy{Mode: mode}
	switch mode {
	case netx.ModeGlobal:
		cfg, err := a.db.LoadProxyConfigContext(ctx, store.GlobalProxyID, a.secrets)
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
	a.mu.Lock()
	if form.AddTesting || a.quitting {
		a.mu.Unlock()
		return
	}
	form.AddError, form.AddSuccess = "", ""
	email := strings.TrimSpace(form.AddEmail)
	provider := form.AddProvider
	password := form.AddPassword
	oauth := form.useBrowserLogin()
	reauth, previousOAuth := form.ReauthID, form.ReauthOAuth
	mode := netx.NetworkMode(form.AddMode)
	selectedGroupID := ""
	if reauth == "" {
		selectedGroupID = strings.TrimSpace(form.AddGroupID)
	}
	name, raw := strings.TrimSpace(form.AddCustomName), strings.TrimSpace(form.AddCustomURL)
	user, pass := strings.TrimSpace(form.AddCustomUser), form.AddCustomPass
	deletingReauth := reauth != "" && a.deletingAccounts[reauth]
	a.mu.Unlock()

	setFormErr := func(msg string) {
		a.mu.Lock()
		form.AddError = msg
		a.mu.Unlock()
	}

	spec, err := mail.ProviderByID(provider)
	if err != nil || email == "" {
		setFormErr("请填写邮箱地址并选择服务商")
		return
	}
	if oauth {
		password = ""
	} else if password == "" {
		setFormErr("请填写" + spec.AuthLabel)
		return
	}
	if deletingReauth {
		setFormErr("账户正在移除中，请稍候")
		return
	}
	if id, dup, err := a.db.FindDuplicateAccount(spec.ID, email); err != nil {
		setFormErr("检查已有账户失败：" + err.Error())
		return
	} else if reauth != "" {
		if id != reauth || (spec.ID != "gmail" && spec.ID != "outlook") {
			setFormErr("账户信息已变更，请重新打开设置")
			return
		}
	} else if dup {
		a.mu.Lock()
		form.AddError = "该邮箱账户已添加，已定位到现有账户"
		a.state.SelectAccount(id)
		a.mu.Unlock()
		a.invalidate()
		return
	}
	a.db.RetryCredentialUnlock()
	rec := store.AccountRecord{GroupID: selectedGroupID, Provider: spec.ID, UsesOAuth: oauth, Email: email, Enabled: true, NotifyBadge: true, NetworkMode: mode}
	parent := context.Background()
	if reauth != "" {
		parent = a.accountContext(reauth)
	}
	task, cancel := context.WithCancel(parent)
	a.mu.Lock()
	if a.quitting || form.AddTesting {
		a.mu.Unlock()
		cancel()
		return
	}
	form.AddTestGen++
	gen := form.AddTestGen
	form.AddCancel = cancel
	form.AddTesting = true
	a.mu.Unlock()
	a.invalidate()

	go func() {
		defer cancel()
		var policy netx.Policy
		var loginErr error
		if reauth != "" {
			existing, err := a.db.GetAccount(reauth)
			if err != nil || existing == nil || !existing.Enabled || existing.UsesOAuth != previousOAuth || existing.Provider != spec.ID || existing.Email != email {
				loginErr = errors.New("账户已暂停、移除或变更，请重新打开设置")
			} else if err := a.db.UnlockCredentials(task); err != nil {
				loginErr = fmt.Errorf("无法解锁本地凭据：%w", err)
			} else {
				rec = *existing
				policy, loginErr = a.db.EffectivePolicy(task, rec, a.secrets)
			}
		} else {
			policy, loginErr = a.buildPendingPolicy(task, mode, name, raw, user, pass)
		}
		var tok *mail.OAuthTokenSet
		var sess *mail.PKCEAuthSession
		timeout := 20 * time.Second
		var cfg mail.OAuthConfig
		if loginErr == nil && oauth && task.Err() == nil {
			timeout = 10 * time.Minute
			if spec.ID == "gmail" {
				cfg, loginErr = mail.GoogleOAuthConfig()
			}
			if loginErr == nil && task.Err() == nil {
				sess, loginErr = mail.StartPKCEAuthSession(cfg, email)
			}
		}
		ctx, stop := context.WithTimeout(task, timeout)
		defer stop()
		if sess != nil && loginErr == nil {
			a.postMainAsync(func() {
				a.mu.Lock()
				if a.quitting || form.AddTestGen != gen || ctx.Err() != nil {
					a.mu.Unlock()
					return
				}
				form.AddOAuthURL = sess.AuthURL
				a.mu.Unlock()
				if err := mygo.Shell.OpenExternal(sess.AuthURL); err != nil {
					a.setToast("自动打开浏览器失败，请点击「复制授权链接」手动打开")
				}
				a.invalidate()
			})
			tok, loginErr = sess.WaitAndExchange(ctx, a.dialer, policy)
			if loginErr == nil {
				a.postMainAsync(func() {
					a.mu.Lock()
					if form.AddTestGen == gen {
						form.AddOAuthURL = ""
					}
					a.mu.Unlock()
					a.invalidate()
				})
				if loginErr = ctx.Err(); loginErr == nil {
					// 浏览器授权完成后用独立 30s 超时校验 IMAP，避免复用 10 分钟浏览器超时。
					imapCtx, imapStop := context.WithTimeout(task, 30*time.Second)
					_, loginErr = mail.TestOAuthLogin(imapCtx, a.dialer, policy, rec.Provider, email, tok.AccessToken, nil)
					imapStop()
				}
			}
		} else if loginErr == nil && ctx.Err() == nil && !oauth {
			_, loginErr = mail.TestPasswordLogin(ctx, a.dialer, policy, rec.Provider, email, password, nil)
		}

		var done chan struct{}
		// 通过 a.mu 串行化状态切换与退出检查，绝不在退出时阻塞等待主线程回调。
		a.mu.Lock()
		if a.quitting || form.AddTestGen != gen {
			a.mu.Unlock()
			return
		}
		form.AddOAuthURL = ""
		if loginErr == nil {
			loginErr = ctx.Err()
		}
		if loginErr != nil {
			form.AddCancel = nil
			form.AddTesting = false
			form.AddError = loginErr.Error()
			a.mu.Unlock()
			a.invalidate()
			return
		}
		done = make(chan struct{})
		form.AddSaving = done
		a.mu.Unlock()
		a.invalidate()

		acc, dupID, saveErr := a.saveVerifiedAccount(task, rec, policy, password, tok)
		// 退出只等待落盘，主线程回调不得参与等待；无窗口环境下兜底直接收尾不丢失状态复位。
		close(done)
		finish := func() {
			a.mu.Lock()
			ok := !a.quitting && form.AddTestGen == gen && form.AddSaving == done
			a.mu.Unlock()
			if !ok {
				return
			}
			a.finishAddAccount(acc, dupID, saveErr)
		}
		if !a.postMainAsync(finish) {
			finish()
		}
	}()
}

func (a *PrototypeApp) finishAddAccount(acc store.AccountRecord, dupID string, saveErr error) {
	form := &a.settings
	a.mu.Lock()
	form.AddSaving = nil
	form.AddCancel = nil
	form.AddTesting = false
	if saveErr != nil {
		if errors.Is(saveErr, store.ErrGroupNotFound) {
			form.AddGroupID = ""
			a.mu.Unlock()
			a.ReloadAccountsFromDB()
			a.mu.Lock()
			remainingGroups := len(a.state.Groups)
			if remainingGroups > 0 {
				form.AddError = "所选分组已被删除，请重新选择所属分组"
			} else {
				form.AddError = "所选分组已被删除，当前已无分组；再次确认后该邮箱将添加到「未分组」"
			}
			a.mu.Unlock()
			a.invalidate()
			return
		}
		form.AddError = saveErr.Error()
		if errors.Is(saveErr, store.ErrDuplicateAccount) && dupID != "" {
			form.AddError = "该邮箱账户已存在，已定位到现有账户"
			a.state.SelectAccount(dupID)
		}
		a.mu.Unlock()
		a.invalidate()
		return
	}
	form.AddOpen = false
	form.AddEmail, form.AddPassword = "", ""
	form.AddGroupID = ""
	form.AddCustomName, form.AddCustomURL, form.AddCustomUser, form.AddCustomPass = "", "", "", ""
	form.AddGmailPassword = false
	form.ReauthOAuth = false
	editing := form.ReauthID != ""
	if editing {
		form.ReauthID = ""
	} else {
		a.useSampleFallback = false
		a.pendingSelectAccountID = acc.ID
	}
	a.maybeRestartDwellOnFocusLocked()
	a.mu.Unlock()

	if editing {
		if a.scheduler != nil {
			a.scheduler.CancelAccount(acc.ID)
		} else if a.syncEngine != nil {
			a.syncEngine.CancelAccount(acc.ID)
		}
		a.setAccountConnError(acc.ID, "")
	}
	a.ReloadAccountsFromDB()
	if !editing {
		a.mu.Lock()
		if a.state.SelectAccount(acc.ID) {
			a.pendingSelectAccountID = ""
		}
		a.mu.Unlock()
	}
	if a.scheduler != nil {
		go func() {
			if err := a.scheduler.Reconcile(); err != nil {
				a.setToast("启动账户同步失败：" + err.Error())
			}
		}()
	} else {
		a.syncAccountManual(acc.ID, "INBOX")
	}
	if editing {
		a.setToast("已更新账户登录凭据：" + acc.Email)
	} else {
		a.setToast("已添加账户：" + acc.Email)
	}
}

func (a *PrototypeApp) saveVerifiedAccount(ctx context.Context, rec store.AccountRecord, policy netx.Policy, password string, tok *mail.OAuthTokenSet) (store.AccountRecord, string, error) {
	if tok != nil {
		password = tok.RefreshToken
	}
	if rec.ID != "" {
		err := a.oauthMgr.ReplaceLogin(ctx, rec.ID, tok, func(ctx context.Context) error {
			return a.db.ReplaceAccountLogin(ctx, rec, tok != nil, password, a.secrets)
		})
		if err == nil {
			rec.UsesOAuth = tok != nil
		}
		return rec, "", err
	}
	var proxy *netx.ProxyConfig
	if rec.NetworkMode == netx.ModeCustom {
		proxy = policy.Proxy
	}
	acc, dupID, err := a.db.AddAccountWithProxy(ctx, rec, password, proxy, a.secrets)
	if err != nil {
		return rec, dupID, fmt.Errorf("保存账户失败：%w", err)
	}
	if tok != nil {
		a.mu.Lock()
		if a.oauthMgr == nil {
			a.oauthMgr = mail.NewOAuthTokenManager(a.dialer, a.secrets, mail.MicrosoftOAuthConfig{})
		}
		mgr := a.oauthMgr
		a.mu.Unlock()
		mgr.CacheAccessToken(acc.ID, *tok)
	}
	return acc, "", nil
}
