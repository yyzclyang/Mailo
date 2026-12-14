package ui

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"mailo/internal/render"
	"mailo/internal/sample"
	"mailo/internal/store"
)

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
							chev := ui.Row(c.Key("exp-" + accCopy.ID)).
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
	dataGen := a.listDataGen
	needDBSearch := !useSample && a.db != nil && acc != nil && folder != nil && query != ""
	var searchKey string
	var emails []*sample.Email
	if needDBSearch {
		searchKey = fmt.Sprintf("%s\x00%s\x00%s\x00%v\x00%d", acc.ID, folder.Name, query, unreadOnly, dataGen)
		if a.searchCacheKey == searchKey {
			emails = a.searchCacheData
			needDBSearch = false
		}
	} else {
		emails = a.state.VisibleEmails()
	}
	pendingCount := len(a.state.PendingNew)
	if !needDBSearch {
		a.listSelected = a.state.SelectedIndex(emails)
	}
	a.mu.Unlock()

	// Execute SQLite FTS search OUTSIDE a.mu so background goroutines and UI state never contend on disk I/O.
	if needDBSearch {
		if found, err := a.db.SearchFolderMessages(acc.ID, folder.Name, query, 200); err == nil {
			emails = make([]*sample.Email, 0, len(found))
			for _, m := range found {
				if unreadOnly && !m.Unread {
					continue
				}
				emails = append(emails, storeMessageToUI(m))
			}
		}
		a.mu.Lock()
		a.searchCacheKey = searchKey
		a.searchCacheData = emails
		a.listSelected = a.state.SelectedIndex(emails)
		a.mu.Unlock()
	}

	if pendingCount > 0 && a.listScroll.Y <= 4 {
		a.mu.Lock()
		a.state.FlushPendingNew()
		a.listDataGen++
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
					a.listDataGen++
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
