package ui

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/plugins/glass"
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
	if a.pendingListScrollReset {
		a.pendingListScrollReset = false
		a.resetListScrollLocked()
	}
	toast := a.pendingToast
	a.pendingToast = ""
	a.mu.Unlock()

	if toast != "" {
		c.Toast(toast)
	}
	handledHTMLRender := a.flushPendingReaderOnUI()
	if themeChanged && !handledHTMLRender {
		a.rerenderActiveHTML()
	}

	// Space scrolls body down one page when focus is in the email list (not in search input).
	if !a.searchHandle.FocusWithin(c) && a.listState.FocusWithin(c) {
		if c.Shortcut(0, ui.KeySpace) {
			a.pageDownBody()
		}
	}

	// Root shell: macOS VibrancyUnderWindow + 全窗口多角柔和氛围渐变底层（通过 root.Draw 保证在所有子视图之下绘制）。
	translucent := c.Vibrancy() && !c.Preferences().ReduceTransparency
	backdrop := ShellBackdropBitmap(p.Dark, translucent)
	root := ui.Column(c).Fill().Draw(func(painter *ui.Painter, r ui.Rect) {
		painter.Image(backdrop, r, ui.FillBox)
	})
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
	deleting := acc != nil && a.deletingAccounts[acc.ID]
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

	searchFocused := a.searchHandle.FocusWithin(c)
	pillBg := ui.RGBA(0xFF, 0xFF, 0xFF, 0.56)
	pillBorder := p.CardBorder
	if p.Dark {
		pillBg = ui.RGBA(0xFF, 0xFF, 0xFF, 0.07)
		if searchFocused {
			pillBg = ui.RGBA(0xFF, 0xFF, 0xFF, 0.12)
			pillBorder = ui.RGBA(0xFF, 0xFF, 0xFF, 0.18)
		}
	} else if searchFocused {
		pillBg = ui.RGBA(0xFF, 0xFF, 0xFF, 0.84)
		pillBorder = ui.RGBA(0x18, 0x20, 0x2C, 0.15)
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
				wasCollapsed := a.state.Prefs.SidebarCollapsed || a.autoCompact
				a.autoCompact = false
				a.state.Prefs.SidebarCollapsed = !wasCollapsed
				a.mu.Unlock()
				a.savePrefs()
			}
			if iconAction(c, "tb-refresh", svgRefresh, "刷新当前账户 (⌘R)", paused || deleting || acc == nil, p) {
				a.triggerRefreshCurrent()
			}

			ui.Box(c).Grow(1).Height(barH).DragWindow()

			// Centered pill search input aligned on the exact same vertical centerline.
			ui.Row(c.Key("search-pill")).
				Width(380).
				Height(28).
				Padding(0, 10).
				Gap(7).
				Radius(9).
				Background(pillBg).
				Border(1, pillBorder).
				AlignItems(ui.Center).
				Children(func() {
					ui.Icon(c, svgSearch).FontSize(13).TextColor(p.TextSub).Shrink(0)
					// 主线程绑定本地缓冲并以 CAS 写回 a.state.SearchQuery，消除竞态且不覆盖后台切账户清空。
					a.mu.Lock()
					prevQuery := a.state.SearchQuery
					a.searchInputBuf = prevQuery
					a.mu.Unlock()
					ui.TextInputBase(c.Key("search"), &a.searchInputBuf).
						Bind(&a.searchHandle).
						Grow(1).
						FontSize(12.5).
						TextColor(p.Text).
						Placeholder(searchPlaceholder).
						Label("搜索邮件")
					if a.searchInputBuf != "" {
						if iconAction(c, "tb-clear-search", svgClose, "清除搜索", false, p) {
							a.searchInputBuf = ""
						}
					} else {
						ui.Text(c, "⌘F").FontSize(11).TextColor(p.TextSub).Shrink(0)
					}
					if a.searchInputBuf != prevQuery {
						a.mu.Lock()
						if a.state.SearchQuery == prevQuery {
							a.state.SearchQuery = a.searchInputBuf
						}
						a.mu.Unlock()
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

const (
	workspaceSecondMinWidth = float32(560)
	sidebarCollapsedCardPad = float32(10)
)

var sidebarToggleAnimation = ui.Animation{
	Spring: ui.SpringOptions{
		Duration: 220 * time.Millisecond,
		Bounce:   0,
	},
}

// 计算当前窗口宽度下侧栏允许的最小与最大宽度。
func sidebarWidthBounds(workspaceW float32) (minW, maxW float32) {
	minW = float32(store.MinSidebarWidth)
	maxW = float32(store.MaxSidebarWidth)
	if workspaceW > 0 {
		if room := workspaceW - workspaceSecondMinWidth; room < maxW {
			maxW = max(minW, room)
		}
	}
	return minW, maxW
}

// 严格限幅拖拽或键盘调整后的侧栏宽度，不因 <= 0 回退默认值。
func clampSidebarWidth(w, workspaceW float32) float32 {
	minW, maxW := sidebarWidthBounds(workspaceW)
	return min(max(w, minW), maxW)
}

// 解析已配置侧栏宽度（未配置时回退默认宽度），再按当前窗口宽度限幅。
func configuredSidebarWidth(raw, workspaceW float32) float32 {
	if raw <= 0 {
		raw = float32(store.DefaultSidebarWidth)
	}
	return clampSidebarWidth(raw, workspaceW)
}

// 仅在侧栏完全展开静止时提供拖拽调宽、双击重置与键盘/无障碍分隔条支持。
func (a *PrototypeApp) sidebarResizeHandle(c *ui.Context, fullW, workspaceW float32) {
	const handleW = float32(6)
	step := c.Theme().Space(2.5)
	lo, hi := sidebarWidthBounds(workspaceW)

	handle := ui.Box(c.Key("sidebar-resize-handle")).
		Absolute().
		Top(0).
		Bottom(0).
		Left(fullW - handleW/2).
		Width(handleW).
		Focusable().
		Role(ui.RoleSplitter).
		Label("侧栏分隔条").
		Step(float64(step)).
		Cursor(ui.CursorResizeEW)

	setWidth := func(target float32) {
		clamped := clampSidebarWidth(target, workspaceW)
		if a.sidebarWidth != clamped {
			a.sidebarWidth = clamped
			a.savePrefs()
		}
	}

	dx, _, held := handle.Dragged()
	if handle.DoubleClicked() {
		handle.Focus()
		a.sidebarDragOvershoot = 0
		defW := float32(store.DefaultSidebarWidth)
		if a.sidebarWidth != defW {
			a.sidebarWidth = defW
			a.savePrefs()
		}
	} else if !held {
		a.sidebarDragOvershoot = 0
	} else {
		handle.Focus()
		if dx != 0 {
			want := fullW + dx + a.sidebarDragOvershoot
			clamped := clampSidebarWidth(want, workspaceW)
			a.sidebarDragOvershoot = want - clamped
			if a.sidebarWidth != clamped {
				a.sidebarWidth = clamped
				a.savePrefs()
			}
		}
	}
	if handle.Shortcut(0, ui.KeyLeft) {
		setWidth(fullW - step)
	}
	if handle.Shortcut(0, ui.KeyRight) {
		setWidth(fullW + step)
	}

	curW := configuredSidebarWidth(a.sidebarWidth, workspaceW)
	handle.Range(float64(lo), float64(hi), float64(curW))

	accent := c.Theme().Accent
	handle.Draw(func(p *ui.Painter, r ui.Rect) {
		if held || handle.Hovered() || handle.FocusVisible() {
			p.Fill(ui.Rect{X: r.X + (r.W-1)/2, Y: r.Y, W: 1, H: r.H}, accent, 0)
		}
	})
}

// 根据滚动偏移与容器高度生成上下边缘透明淡出遮罩，适配毛玻璃底透明透色。
func scrollEdgeMask(scrollY, maxY, height, topFade, bottomFade float32) (ui.LinearGradient, bool) {
	if height <= 40 || maxY <= 0 {
		return ui.LinearGradient{}, false
	}
	topStrength := min(max(scrollY/18, 0), 1)
	botStrength := min(max((maxY-scrollY)/24, 0), 1)
	if topStrength <= 0 && botStrength <= 0 {
		return ui.LinearGradient{}, false
	}
	opaque := ui.RGB(0, 0, 0)
	topStop := min(topFade/height, 0.14)
	botStop := max(1-bottomFade/height, 0.82)
	return ui.LinearGradient{
		Angle: 180,
		Stops: []ui.GradientStop{
			{Color: opaque.Alpha(1 - topStrength), At: 0},
			{Color: opaque, At: topStop},
			{Color: opaque, At: botStop},
			{Color: opaque.Alpha(1 - botStrength), At: 1},
		},
	}, true
}

// 在实底滚动区边缘叠加渐进模糊与柔和融边，滚动离开边界时平滑出现且不拦截点击；
// 系统开启「降低透明度」时跳过装饰，避免 Blur/ScrollEdge 回退为实色块遮挡正文。
func paintScrollEdgeFrost(c *ui.Context, keyPrefix string, bg ui.Color, scrollY, maxY float32, bottom bool) {
	if maxY <= 0 || c.Preferences().ReduceTransparency {
		return
	}
	const (
		topH    = float32(26)
		bottomH = float32(32)
		maxBlur = float32(4.5)
	)
	if topStrength := min(max(scrollY/18, 0), 1); topStrength > 0 {
		ui.Box(c.Key(keyPrefix + "-blur-top")).
			Absolute().Top(0).Left(0).Right(0).Height(topH).
			PassThrough().
			Material(glass.Blur{
				Radius: maxBlur * topStrength,
				Mask:   &ui.LinearGradient{From: ui.RGB(0, 0, 0), To: ui.Transparent, Angle: 180},
			})
		ui.Box(c.Key(keyPrefix + "-fade-top")).
			Absolute().Top(0).Left(0).Right(0).Height(topH).
			PassThrough().
			Opacity(topStrength).
			Material(glass.ScrollEdge{Background: bg})
	}
	if bottom {
		if botStrength := min(max((maxY-scrollY)/24, 0), 1); botStrength > 0 {
			ui.Box(c.Key(keyPrefix + "-blur-bot")).
				Absolute().Bottom(0).Left(0).Right(0).Height(bottomH).
				PassThrough().
				Material(glass.Blur{
					Radius: maxBlur * botStrength,
					Mask:   &ui.LinearGradient{From: ui.Transparent, To: ui.RGB(0, 0, 0), Angle: 180},
				})
			ui.Box(c.Key(keyPrefix + "-fade-bot")).
				Absolute().Bottom(0).Left(0).Right(0).Height(bottomH).
				PassThrough().
				Opacity(botStrength).
				Material(glass.ScrollEdge{Bottom: true, Background: bg})
		}
	}
}

func (a *PrototypeApp) workspaceView(c *ui.Context, p Palette) {
	a.mu.Lock()
	collapsed := a.state.Prefs.SidebarCollapsed || a.autoCompact
	a.mu.Unlock()
	if collapsed && a.sidebarEdit.kind != sidebarEditNone {
		a.cancelSidebarEdit()
	}

	contentCard := func(leftPadding float32) {
		shadowCol := ui.RGBA(0, 0, 0, 0.08)
		shadowBlur := float32(16)
		if p.Dark {
			shadowCol = ui.RGBA(0, 0, 0, 0.36)
			shadowBlur = 20
		}
		ui.Row(c.Key("content-card-wrap")).Fill().Padding(0, 10, 10, leftPadding).Children(func() {
			ui.Row(c.Key("content-card")).
				Fill().
				Radius(12).
				Clip().
				Background(p.Content).
				Border(1, p.CardBorder).
				Shadow(0, 3, shadowBlur, 0, shadowCol).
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

	target := float32(1)
	if collapsed {
		target = 0
	}
	// 固定工作区父节点链与裁剪边界，使内容区在展开、过渡与收起全过程中零重建、不丢焦点与选区。
	workspaceW, _ := c.Size()
	root := ui.Row(c.Key("workspace-root")).Grow(1).AlignItems(ui.Stretch)
	progress := min(max(root.AnimateTo("sidebar-open", target, sidebarToggleAnimation), 0), 1)
	settledOpen := !collapsed && progress >= 1
	settledClosed := collapsed && progress <= 0
	fullW := configuredSidebarWidth(a.sidebarWidth, workspaceW)
	visibleW := fullW * progress
	if settledClosed {
		visibleW = 0
	}
	if !settledOpen {
		a.sidebarDragOvershoot = 0
	}

	root.Children(func() {
		sidebarSlot := ui.Row(c.Key("sidebar-slot")).
			Fill().
			Width(visibleW).
			Shrink(0).
			Clip()
		if !settledOpen && !settledClosed {
			sidebarSlot.Disabled(true).DimDisabled(false)
		}
		sidebarSlot.Children(func() {
			if settledClosed {
				return
			}
			inner := ui.Row(c.Key("sidebar-inner")).
				Fill().
				Width(fullW).
				Shrink(0)
			if !settledOpen {
				inner.Translate(visibleW-fullW, 0).Opacity(0.25 + 0.75*progress)
			}
			inner.Children(func() {
				a.sidebarView(c, p)
			})
		})

		ui.Row(c.Key("content-slot")).
			Fill().
			Width(0).
			Grow(1).
			MinWidth(0).
			Clip().
			Children(func() {
				contentCard(sidebarCollapsedCardPad * (1 - progress))
			})

		if settledOpen {
			a.sidebarResizeHandle(c, fullW, workspaceW)
		}
	})
}

type sidebarFolderSnap struct {
	Name                     string
	DisplayName              string
	SpecialUse               string
	NoSelect                 bool
	DisplayParent            string
	DisplayDepth             int
	FlattenedFromVirtualRoot bool
	DuplicateDisplayName     bool
	NeedsRecheck             bool
	UnreadCount              int
	UnreadKnown              bool
	HasEmails                bool
	HasChildren              bool
	Collapsed                bool
	HasSelectedDescendant    bool
	SubtreeEndName           string
}

type sidebarAccountSnap struct {
	ID               string
	GroupID          string
	Provider         string
	Email            string
	DisplayName      string
	Label            string
	Enabled          bool
	Deleting         bool
	Expanded         bool
	ConnError        string
	HasInbox         bool
	InboxUnreadKnown bool
	InboxUnreadCount int
	Folders          []sidebarFolderSnap
	ValidateAcc      *sample.Account
}

type sidebarGroupSnap struct {
	ID                    string
	Name                  string
	SidebarCollapsed      bool
	UnreadCount           int
	HasActiveAccount      bool
	Accounts              []sidebarAccountSnap
	LastVisibleAccountID  string
	LastVisibleFolderName string
}

type sidebarSnapshot struct {
	Groups      []sidebarGroupSnap
	Ungrouped   []sidebarAccountSnap
	ValGroups   []*AccountGroup
	ValAccounts []*sample.Account
	DeletingIDs map[string]bool
	SelAccID    string
	SelFolder   string
	TotalAccs   int
}

func (a *PrototypeApp) snapshotSidebarLocked() sidebarSnapshot {
	valGroups := make([]*AccountGroup, 0, len(a.state.Groups))
	groupIndex := make(map[string]int, len(a.state.Groups))
	groupSnaps := make([]sidebarGroupSnap, 0, len(a.state.Groups))
	for _, g := range a.state.Groups {
		if g == nil {
			continue
		}
		groupIndex[g.ID] = len(groupSnaps)
		valGroups = append(valGroups, &AccountGroup{
			ID:                g.ID,
			Name:              g.Name,
			SidebarCollapsed:  g.SidebarCollapsed,
			SettingsCollapsed: g.SettingsCollapsed,
		})
		groupSnaps = append(groupSnaps, sidebarGroupSnap{
			ID:               g.ID,
			Name:             g.Name,
			SidebarCollapsed: g.SidebarCollapsed,
			UnreadCount:      a.state.GroupSidebarUnread(g.ID),
			HasActiveAccount: g.SidebarCollapsed && a.state.GroupHasActiveAccount(g.ID),
		})
	}

	deletingIDs := make(map[string]bool, len(a.deletingAccounts))
	for id, active := range a.deletingAccounts {
		if active {
			deletingIDs[id] = true
		}
	}

	valAccounts := make([]*sample.Account, 0, len(a.state.Accounts))
	var ungrouped []sidebarAccountSnap
	totalAccs := 0

	for _, acc := range a.state.Accounts {
		if acc == nil {
			continue
		}
		totalAccs++
		gid := acc.GroupID
		if gid != "" {
			if _, ok := groupIndex[gid]; !ok {
				gid = ""
			}
		}
		snap := sidebarAccountSnap{
			ID:          acc.ID,
			GroupID:     gid,
			Provider:    acc.Provider,
			Email:       acc.Email,
			DisplayName: acc.DisplayName,
			Label:       acc.Label(),
			Enabled:     acc.Enabled,
			Deleting:    deletingIDs[acc.ID],
			Expanded:    acc.Expanded,
			ConnError:   acc.ConnError,
			Folders:     make([]sidebarFolderSnap, 0, len(acc.Folders)),
		}
		if inbox := acc.Inbox(); inbox != nil {
			snap.HasInbox = true
			snap.InboxUnreadKnown = inbox.UnreadKnown
			snap.InboxUnreadCount = inbox.UnreadCount
		}
		valFolders := make([]*sample.Folder, 0, len(acc.Folders))
		for _, f := range acc.Folders {
			if f == nil {
				continue
			}
			valFolders = append(valFolders, &sample.Folder{
				Name:          f.Name,
				DisplayName:   f.DisplayName,
				SpecialUse:    f.SpecialUse,
				NoSelect:      f.NoSelect,
				DisplayParent: f.DisplayParent,
				DisplayDepth:  f.DisplayDepth,
			})
		}
		selFolderForAcc := ""
		if a.state.SelectedAccountID == acc.ID {
			selFolderForAcc = a.state.SelectedFolder
		}
		visibleEntries := VisibleSidebarFolders(acc.Folders, selFolderForAcc, func(name string) bool {
			return a.state.IsFolderCollapsed(acc.ID, name)
		})
		for _, entry := range visibleEntries {
			f := entry.Folder
			snap.Folders = append(snap.Folders, sidebarFolderSnap{
				Name:                     f.Name,
				DisplayName:              f.DisplayName,
				SpecialUse:               f.SpecialUse,
				NoSelect:                 f.NoSelect,
				DisplayParent:            f.DisplayParent,
				DisplayDepth:             f.DisplayDepth,
				FlattenedFromVirtualRoot: f.FlattenedFromVirtualRoot,
				DuplicateDisplayName:     f.DuplicateDisplayName,
				NeedsRecheck:             f.NeedsRecheck,
				UnreadCount:              f.UnreadCount,
				UnreadKnown:              f.UnreadKnown,
				HasEmails:                len(f.Emails) > 0,
				HasChildren:              entry.HasChildren,
				Collapsed:                entry.Collapsed,
				HasSelectedDescendant:    entry.HasSelectedDescendant,
				SubtreeEndName:           entry.SubtreeEndName,
			})
		}
		snap.ValidateAcc = &sample.Account{
			ID:       acc.ID,
			GroupID:  gid,
			Provider: acc.Provider,
			Folders:  valFolders,
		}
		valAccounts = append(valAccounts, &sample.Account{
			ID:      acc.ID,
			GroupID: gid,
		})
		if idx, ok := groupIndex[gid]; ok {
			groupSnaps[idx].Accounts = append(groupSnaps[idx].Accounts, snap)
		} else {
			ungrouped = append(ungrouped, snap)
		}
	}

	// 计算每个展开分组的最后一个可见行，供整组拖动排在后面时把横线画到子树最底部。
	for i := range groupSnaps {
		gs := &groupSnaps[i]
		if gs.SidebarCollapsed || len(gs.Accounts) == 0 {
			continue
		}
		lastAcc := gs.Accounts[len(gs.Accounts)-1]
		gs.LastVisibleAccountID = lastAcc.ID
		if lastAcc.Expanded && len(lastAcc.Folders) > 0 {
			gs.LastVisibleFolderName = lastAcc.Folders[len(lastAcc.Folders)-1].Name
		}
	}

	return sidebarSnapshot{
		Groups:      groupSnaps,
		Ungrouped:   ungrouped,
		ValGroups:   valGroups,
		ValAccounts: valAccounts,
		DeletingIDs: deletingIDs,
		SelAccID:    a.state.SelectedAccountID,
		SelFolder:   a.state.SelectedFolder,
		TotalAccs:   totalAccs,
	}
}

func lastSiblingForSource(acc *sample.Account, srcName string) string {
	if acc == nil {
		return ""
	}
	parentKey := ""
	found := false
	for _, f := range acc.Folders {
		if f != nil && f.Name == srcName {
			parentKey = f.DisplayParent
			found = true
			break
		}
	}
	if !found {
		return ""
	}
	last := ""
	for _, f := range acc.Folders {
		if f != nil && f.DisplayParent == parentKey {
			last = f.Name
		}
	}
	return last
}

func dropSpecsEqual(a, b *FolderDropSpec) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// 将提示放在账户行右侧，避免遮住相邻邮箱的图标和名称。
func accountTooltip(c *ui.Context, p Palette, row, trigger ui.Element, text string) {
	if text == "" {
		return
	}
	trigger.Description(text)
	ui.TooltipBase(c, trigger, func(tip ui.Element) {
		tip.AttachTo(row, ui.AnchorRight, ui.AnchorLeft).Margin(0, 0, 0, 6).
			MaxWidth(320).Padding(5, 8).Radius(5).
			Background(p.SidebarActiveBg).TextColor(p.SidebarActiveText).FontSize(12).
			Shadow(0, 2, 8, 0, ui.RGBA(0, 0, 0, 0.2)).
			Children(func() { ui.Text(c, text) })
	})
}

func (a *PrototypeApp) renderSidebarInlineInput(c *ui.Context, p Palette, key, placeholder string, leftPad float32, disabled bool, leading func()) {
	ui.Column(c.Key(key+"-wrap")).Padding(2, 4, 2, leftPad).Gap(3).Children(func() {
		ui.Row(c.Key(key+"-box")).
			Height(28).
			Padding(0, 8).
			Gap(5).
			Radius(7).
			Background(p.Content).
			Border(1.5, p.Accent).
			AlignItems(ui.Center).
			Children(func() {
				if leading != nil {
					leading()
				}
				inp := ui.TextInputBase(c.Key(key), &a.sidebarEdit.draft).
					Bind(&a.sidebarEditHandle).
					Grow(1).
					FontSize(12).
					TextColor(p.Text).
					Placeholder(placeholder).
					Disabled(disabled)
				if !disabled {
					if a.sidebarEdit.needFocus {
						a.sidebarEditHandle.Focus()
						a.sidebarEdit.needFocus = false
					}
					if inp.Changed() {
						a.sidebarEdit.errMsg = ""
					}
					if inp.Shortcut(0, ui.KeyEscape) {
						a.cancelSidebarEdit()
						return
					}
					if inp.Submitted() {
						a.commitSidebarEdit()
						return
					}
				}
			})
		if a.sidebarEdit.errMsg != "" {
			ui.Text(c, a.sidebarEdit.errMsg).FontSize(11).TextColor(p.Danger).Padding(0, 4)
		}
	})
}

func (a *PrototypeApp) sidebarView(c *ui.Context, p Palette) {
	const (
		rowLeft     = 4
		groupIndent = 8
		arrowWidth  = 22
		iconWidth   = 16
		rowGap      = 5
		folderInset = 6
		arrowShift  = 4
		depthStep   = 12
	)
	a.mu.Lock()
	snap := a.snapshotSidebarLocked()
	prevFolderPreview := a.folderDropPreview
	prevAccountPreview := a.accountDropPreview
	prevGroupPreview := a.groupDropPreview
	a.mu.Unlock()

	if c.KeyDown(ui.KeyEscape) {
		if a.sidebarEdit.kind != sidebarEditNone {
			if a.sidebarEdit.kind != sidebarEditRenameAccount || !snap.DeletingIDs[a.sidebarEdit.targetID] {
				a.cancelSidebarEdit()
			}
		} else {
			a.folderDragCanceled = true
			a.wasDraggingGroupedAcc = false
			prevFolderPreview = nil
			prevAccountPreview = nil
			prevGroupPreview = nil
			a.mu.Lock()
			a.folderDropPreview = nil
			a.accountDropPreview = nil
			a.groupDropPreview = nil
			a.mu.Unlock()
		}
	}

	var nextFolderPreview *FolderDropSpec
	var pendingFolderDrop *FolderDropSpec
	var nextAccountPreview *AccountDropSpec
	var pendingAccountDrop *AccountDropSpec
	var nextGroupPreview *GroupDropSpec
	var pendingGroupDrop *GroupDropSpec
	anyDragging := false
	draggingGroupedAcc := false

	blankContextMenu := func(m *ui.Menu) {
		if m.Item("添加邮箱").ID("sb-blank-add").Chosen() {
			a.openAddAccount()
		}
		if m.Item("新建分组").ID("sb-blank-new-group").Chosen() {
			a.beginCreateGroup()
		}
	}

	halfInsertAfter := func(el ui.Element) bool {
		_, py, over := el.PointerPosition()
		h := el.Bounds().H
		if over && h > 0 && py < h/2 {
			return false
		}
		return true
	}

	renderAccountAndFolders := func(accSnap sidebarAccountSnap, parentGroup *sidebarGroupSnap) {
		accLeft := float32(rowLeft)
		if accSnap.GroupID != "" {
			accLeft += groupIndent
		}

		isEditingAcc := a.sidebarEdit.kind == sidebarEditRenameAccount && a.sidebarEdit.targetID == accSnap.ID
		if isEditingAcc {
			a.renderSidebarInlineInput(c, p, "sb-ren-acc-"+accSnap.ID, "留空恢复完整邮箱地址", accLeft, accSnap.Deleting, func() {
				renderProviderIcon(c, accSnap.Provider, iconWidth)
			})
		} else {
			isActiveAcc := snap.SelAccID == accSnap.ID
			// High-contrast active pill sits on the collapsed account row OR on its active expanded folder (never both).
			isAccountPill := isActiveAcc && !accSnap.Expanded
			textCol := p.Text
			mutedCol := p.TextMuted
			row := ui.Row(c.Key("acc-"+accSnap.ID)).
				Padding(3.5, 8, 3.5, accLeft).
				Gap(rowGap).
				Radius(8).
				AlignItems(ui.Center).
				Cursor(ui.CursorPointer)
			accountTooltip(c, p, row, row, accSnap.Email)
			if isAccountPill {
				row.Background(p.SidebarActiveBg)
				textCol = p.SidebarActiveText
				mutedCol = p.SidebarActiveText.Alpha(0.72)
			} else if row.Hovered() {
				row.Background(p.Hover)
			}

			row.ContextMenu(func(m *ui.Menu) {
				m.Submenu("移动到分组", func(sub *ui.Menu) {
					for _, g := range snap.Groups {
						grpID := g.ID
						if sub.Item(g.Name).ID("mv-grp-"+grpID).Checked(accSnap.GroupID == grpID).Disabled(accSnap.Deleting).Chosen() && !accSnap.Deleting {
							a.moveAccountToGroup(accSnap.ID, grpID)
						}
					}
					if len(snap.Groups) > 0 {
						sub.Separator()
					}
					if sub.Item("未分组").ID("mv-ungrouped").Checked(accSnap.GroupID == "").Disabled(accSnap.Deleting).Chosen() && !accSnap.Deleting {
						a.moveAccountToGroup(accSnap.ID, "")
					}
				}).Disabled(accSnap.Deleting)
				if m.Item("重命名邮箱").ID("acc-rename").Disabled(accSnap.Deleting).Chosen() && !accSnap.Deleting {
					a.beginRenameSidebarAccount(accSnap.ID, accSnap.DisplayName)
				}
				if m.Item("新建分组").ID("acc-new-group").Chosen() {
					a.beginCreateGroup()
				}
			})

			accLineBefore := prevAccountPreview != nil && prevAccountPreview.Kind == accountDropRelative &&
				prevAccountPreview.AnchorAccountID == accSnap.ID && !prevAccountPreview.InsertAfter
			accLineAfter := prevAccountPreview != nil && prevAccountPreview.Kind == accountDropRelative &&
				prevAccountPreview.AnchorAccountID == accSnap.ID && prevAccountPreview.InsertAfter &&
				(!accSnap.Expanded || len(accSnap.Folders) == 0)
			grpLineAfterOnAcc := parentGroup != nil && prevGroupPreview != nil &&
				prevGroupPreview.TargetGroupID == parentGroup.ID && prevGroupPreview.InsertAfter &&
				parentGroup.LastVisibleAccountID == accSnap.ID && parentGroup.LastVisibleFolderName == ""

			var expandClicked bool
			row.Children(func() {
				chevIcon := svgChevronRight
				if accSnap.Expanded {
					chevIcon = svgChevronDown
				}
				// 仅放大箭头热区（22×22），不包裹服务商图标；点图标或邮箱名仍打开收件箱。
				chev := ui.Row(c.Key("exp-" + accSnap.ID)).
					Width(arrowWidth).Height(22).Radius(6).
					AlignItems(ui.Center).Justify(ui.Center).Shrink(0)
				if chev.Hovered() {
					if isAccountPill {
						chev.Background(p.SidebarActiveText.Alpha(0.14))
					} else {
						chev.Background(p.Hover)
					}
				}
				if chev.Clicked() {
					expandClicked = true
				}
				chev.Children(func() {
					ui.Icon(c, chevIcon).FontSize(10.5).TextColor(mutedCol)
				})

				renderProviderIcon(c, accSnap.Provider, iconWidth)

				lbl := ui.Text(c, accSnap.Label).
					FontSize(12).
					TextColor(textCol).
					SingleLine().
					MinWidth(0).
					Grow(1)
				if isActiveAcc {
					lbl.Bold()
				}

				showStatus := func(icon *ui.SVG, col ui.Color, tip string) {
					status := ui.Icon(c, icon).FontSize(13).TextColor(col).Shrink(0)
					accountTooltip(c, p, row, status, tip)
				}
				if accSnap.Deleting {
					showStatus(svgClock, mutedCol, "移除中...")
				} else if !accSnap.Enabled {
					showStatus(svgCirclePause, mutedCol, "已暂停")
				} else if accSnap.HasInbox && !accSnap.InboxUnreadKnown {
					showStatus(svgClock, mutedCol, "待同步")
				} else if accSnap.ConnError != "" {
					warnCol := ui.RGB(0xB4, 0x68, 0x00)
					// 选中背景与当前主题明暗相反。
					if p.Dark != isAccountPill {
						warnCol = ui.RGB(0xFF, 0xBF, 0x47)
					}
					showStatus(svgCircleAlert, warnCol, accSnap.ConnError)
				} else if accSnap.HasInbox && accSnap.InboxUnreadCount > 0 {
					ui.Textf(c, "%d", accSnap.InboxUnreadCount).FontSize(11.5).Bold().TextColor(textCol).Shrink(0)
				}

				if accLineBefore {
					ui.Box(c.Key("acc-drop-before-" + accSnap.ID)).
						Absolute().Top(0).Left(accLeft).Right(8).Height(2).Radius(1).Background(p.Accent)
				}
				if accLineAfter {
					ui.Box(c.Key("acc-drop-after-" + accSnap.ID)).
						Absolute().Bottom(0).Left(accLeft).Right(8).Height(2).Radius(1).Background(p.Accent)
				}
				if grpLineAfterOnAcc {
					ui.Box(c.Key("grp-drop-after-acc-" + accSnap.ID)).
						Absolute().Bottom(0).Left(rowLeft).Right(8).Height(2).Radius(1).Background(p.Accent)
				}
			})

			if !accSnap.Deleting {
				row.Drag(accountDragPayload{AccountID: accSnap.ID})
				if row.Dragging() {
					anyDragging = true
					if accSnap.GroupID != "" {
						draggingGroupedAcc = true
					}
				}
			}

			if payload, ok := ui.DragOver[accountDragPayload](row); ok {
				anyDragging = true
				if !a.folderDragCanceled && !accSnap.Deleting && !snap.DeletingIDs[payload.AccountID] {
					if spec, valid := ValidateAccountDropRelative(snap.ValGroups, snap.ValAccounts, payload.AccountID, accSnap.GroupID, accSnap.ID, halfInsertAfter(row)); valid {
						specCopy := spec
						nextAccountPreview = &specCopy
					}
				}
			}
			if payload, ok := ui.Drop[accountDragPayload](row); ok {
				if !a.folderDragCanceled && !accSnap.Deleting && !snap.DeletingIDs[payload.AccountID] {
					if spec, valid := ValidateAccountDropRelative(snap.ValGroups, snap.ValAccounts, payload.AccountID, accSnap.GroupID, accSnap.ID, halfInsertAfter(row)); valid {
						specCopy := spec
						pendingAccountDrop = &specCopy
					}
				}
			}
			if accSnap.GroupID != "" {
				if payload, ok := ui.DragOver[groupDragPayload](row); ok {
					anyDragging = true
					if !a.folderDragCanceled {
						if spec, valid := ValidateGroupDrop(snap.ValGroups, payload.GroupID, accSnap.GroupID, true); valid {
							specCopy := spec
							nextGroupPreview = &specCopy
						}
					}
				}
				if payload, ok := ui.Drop[groupDragPayload](row); ok {
					if !a.folderDragCanceled {
						if spec, valid := ValidateGroupDrop(snap.ValGroups, payload.GroupID, accSnap.GroupID, true); valid {
							specCopy := spec
							pendingGroupDrop = &specCopy
						}
					}
				}
			}

			if expandClicked {
				a.mu.Lock()
				for _, item := range a.state.Accounts {
					if item.ID == accSnap.ID {
						item.Expanded = !item.Expanded
						break
					}
				}
				a.mu.Unlock()
			} else if row.Clicked() {
				a.mu.Lock()
				changed := a.state.SelectAccount(accSnap.ID)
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
		}

		if accSnap.Expanded {
			for j := range accSnap.Folders {
				fSnap := accSnap.Folders[j]
				isLastVisibleFolder := j == len(accSnap.Folders)-1
				// 折叠箭头占用图标左侧的预留空间，同级图标始终居中对齐。
				indent := accLeft + float32(arrowWidth+rowGap+folderInset+fSnap.DisplayDepth*depthStep)
				isInbox := store.IsInboxFolder(fSnap.Name, fSnap.NoSelect)

				lineBeforeMatch := prevFolderPreview != nil && prevFolderPreview.AccountID == accSnap.ID && prevFolderPreview.LineRowName == fSnap.Name && !prevFolderPreview.LineAfter
				lineAfterMatch := prevFolderPreview != nil && prevFolderPreview.AccountID == accSnap.ID && prevFolderPreview.LineAfter &&
					(prevFolderPreview.LineRowName == fSnap.Name || (fSnap.Collapsed && prevFolderPreview.LineRowName == fSnap.SubtreeEndName))
				accLineAfterOnFolder := isLastVisibleFolder && prevAccountPreview != nil &&
					prevAccountPreview.Kind == accountDropRelative &&
					prevAccountPreview.AnchorAccountID == accSnap.ID && prevAccountPreview.InsertAfter
				grpLineAfterOnFolder := parentGroup != nil && prevGroupPreview != nil &&
					prevGroupPreview.TargetGroupID == parentGroup.ID && prevGroupPreview.InsertAfter &&
					parentGroup.LastVisibleAccountID == accSnap.ID && parentGroup.LastVisibleFolderName == fSnap.Name

				renderOverlayDropLines := func() {
					// 使用绝对定位覆盖绘制插入线，不改变列表布局与指针命中区，避免边界闪烁。
					if lineBeforeMatch {
						ui.Box(c.Key("f-drop-before-" + accSnap.ID + "-" + fSnap.Name)).
							Absolute().Top(0).Left(indent).Right(10).Height(2).Radius(1).Background(p.Accent)
					}
					if lineAfterMatch {
						ui.Box(c.Key("f-drop-after-" + accSnap.ID + "-" + fSnap.Name)).
							Absolute().Bottom(0).Left(indent).Right(10).Height(2).Radius(1).Background(p.Accent)
					}
					if accLineAfterOnFolder {
						ui.Box(c.Key("acc-drop-after-f-" + accSnap.ID + "-" + fSnap.Name)).
							Absolute().Bottom(0).Left(accLeft).Right(8).Height(2).Radius(1).Background(p.Accent)
					}
					if grpLineAfterOnFolder {
						ui.Box(c.Key("grp-drop-after-f-" + accSnap.ID + "-" + fSnap.Name)).
							Absolute().Bottom(0).Left(rowLeft).Right(8).Height(2).Radius(1).Background(p.Accent)
					}
				}

				var fRow ui.Element
				var folderToggleClicked bool
				rowIndent := indent
				if fSnap.HasChildren {
					rowIndent -= arrowWidth + rowGap
				}
				if fSnap.NoSelect {
					fRow = ui.Row(c.Key("f-ns-"+accSnap.ID+"-"+fSnap.Name)).
						Padding(3, 10, 3, rowIndent).
						Gap(rowGap).
						Radius(6).
						AlignItems(ui.Center)
					if fSnap.HasChildren {
						fRow.Cursor(ui.CursorPointer)
						if fRow.Hovered() {
							fRow.Background(p.Hover)
						}
					}
					if fSnap.DuplicateDisplayName || fSnap.FlattenedFromVirtualRoot || fSnap.DisplayName != fSnap.Name {
						fRow.Tooltip(fSnap.Name)
					}
					fRow.Children(func() {
						if fSnap.HasChildren {
							chevIcon := svgChevronDown
							if fSnap.Collapsed {
								chevIcon = svgChevronRight
							}
							chev := ui.Row(c.Key("f-exp-"+accSnap.ID+"-"+fSnap.Name)).
								Width(arrowWidth).Height(18).Radius(5).
								Margin(0, -arrowShift, 0, arrowShift).
								AlignItems(ui.Center).Justify(ui.Center).Shrink(0)
							if chev.Clicked() {
								folderToggleClicked = true
							}
							chev.Children(func() {
								ui.Icon(c, chevIcon).FontSize(9.5).TextColor(p.TextSub)
							})
						}
						nsColor := p.TextSub
						if fSnap.HasSelectedDescendant {
							nsColor = p.Text
						}
						nsText := ui.Text(c, fSnap.DisplayName).FontSize(11).TextColor(nsColor).SingleLine().MinWidth(0).Grow(1)
						if fSnap.HasSelectedDescendant {
							nsText.Bold()
							ui.Box(c).Width(6).Height(6).Radius(3).Background(p.Accent).Shrink(0)
						}
						renderOverlayDropLines()
					})
					if fSnap.HasChildren && (folderToggleClicked || fRow.Clicked()) {
						a.mu.Lock()
						a.state.ToggleFolderCollapsed(accSnap.ID, fSnap.Name)
						a.mu.Unlock()
					}
				} else {
					isSelFolder := snap.SelAccID == accSnap.ID && snap.SelFolder == fSnap.Name
					fPadTop := float32(6)
					if fSnap.HasChildren {
						fPadTop = 4
					}
					fRow = ui.Row(c.Key("f-"+accSnap.ID+"-"+fSnap.Name)).
						Padding(fPadTop, 10, fPadTop, rowIndent).
						Gap(rowGap).
						Radius(8).
						AlignItems(ui.Center).
						Cursor(ui.CursorPointer)
					if fSnap.DuplicateDisplayName || fSnap.FlattenedFromVirtualRoot || fSnap.DisplayName != fSnap.Name {
						fRow.Tooltip(fSnap.Name)
					}
					if isSelFolder {
						fRow.Background(p.SidebarActiveBg)
					} else if fRow.Hovered() {
						fRow.Background(p.Hover)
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
						if fSnap.HasChildren {
							chevIcon := svgChevronDown
							if fSnap.Collapsed {
								chevIcon = svgChevronRight
							}
							// 箭头热区独立于文件夹图标。
							chev := ui.Row(c.Key("f-exp-"+accSnap.ID+"-"+fSnap.Name)).
								Width(arrowWidth).Height(20).Radius(5).
								Margin(0, -arrowShift, 0, arrowShift).
								AlignItems(ui.Center).Justify(ui.Center).Shrink(0)
							if chev.Hovered() {
								if isSelFolder {
									chev.Background(p.SidebarActiveText.Alpha(0.14))
								} else {
									chev.Background(p.Hover)
								}
							}
							if chev.Clicked() {
								folderToggleClicked = true
							}
							chev.Children(func() {
								ui.Icon(c, chevIcon).FontSize(9.5).TextColor(icColor)
							})
						}
						ui.Row(c).Width(iconWidth).Justify(ui.Center).AlignItems(ui.Center).Shrink(0).Children(func() {
							ui.Icon(c, folderIcon(fSnap.Name, fSnap.SpecialUse, fSnap.NoSelect)).FontSize(13).TextColor(icColor).Shrink(0)
						})
						t := ui.Text(c, fSnap.DisplayName).FontSize(12).TextColor(lblColor).SingleLine().MinWidth(0).Grow(1)
						if isSelFolder || fSnap.HasSelectedDescendant {
							t.Bold()
						}
						if !isSelFolder && fSnap.HasSelectedDescendant {
							ui.Box(c).Width(6).Height(6).Radius(3).Background(p.Accent).Shrink(0)
						}
						if isInbox && accSnap.Enabled && fSnap.UnreadKnown && fSnap.UnreadCount > 0 {
							b := ui.Textf(c, "%d", fSnap.UnreadCount).FontSize(11.5).TextColor(badgeColor).Shrink(0)
							if isSelFolder {
								b.Bold()
							}
						}
						renderOverlayDropLines()
					})
					if folderToggleClicked {
						a.mu.Lock()
						a.state.ToggleFolderCollapsed(accSnap.ID, fSnap.Name)
						a.mu.Unlock()
					} else if fRow.Clicked() {
						a.mu.Lock()
						changed := a.state.SelectFolder(accSnap.ID, fSnap.Name)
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
						if !useSample && accSnap.Enabled && !accSnap.Deleting && ((changed && !fSnap.HasEmails) || fSnap.NeedsRecheck) {
							a.syncAccountManual(accSnap.ID, fSnap.Name)
						}
					}
				}

				// 绑定拖拽源（收件箱固定首位不可拖动，移除中的邮箱禁止拖动，普通 NoSelect 父节点可整树拖动）。
				if !isInbox && !accSnap.Deleting {
					fRow.Drag(folderDragPayload{AccountID: accSnap.ID, FolderName: fSnap.Name})
					if fRow.Dragging() {
						anyDragging = true
					}
				}

				// 预览与释放共用同一校验器，支持行上半区(insertBefore)与下半区(insertAfter)；收件箱仅接受 insertAfter。
				rowInsertAfter := func() bool {
					if isInbox {
						return true
					}
					return halfInsertAfter(fRow)
				}
				if payload, ok := ui.DragOver[folderDragPayload](fRow); ok {
					anyDragging = true
					if !a.folderDragCanceled && !accSnap.Deleting && !snap.DeletingIDs[payload.AccountID] && payload.AccountID == accSnap.ID {
						if spec, valid := ValidateFolderDrop(accSnap.ValidateAcc, payload.FolderName, fSnap.Name, rowInsertAfter()); valid {
							specCopy := spec
							nextFolderPreview = &specCopy
						}
					}
				}
				if payload, ok := ui.Drop[folderDragPayload](fRow); ok {
					if !a.folderDragCanceled && !accSnap.Deleting && !snap.DeletingIDs[payload.AccountID] && payload.AccountID == accSnap.ID {
						if spec, valid := ValidateFolderDrop(accSnap.ValidateAcc, payload.FolderName, fSnap.Name, rowInsertAfter()); valid {
							specCopy := spec
							pendingFolderDrop = &specCopy
						}
					}
				}
				// 展开的子文件夹同样作为所属邮箱/所属分组子树的一部分接收邮箱与整组拖动（排除移除中的来源与锚点）。
				if payload, ok := ui.DragOver[accountDragPayload](fRow); ok {
					anyDragging = true
					if !a.folderDragCanceled && !accSnap.Deleting && !snap.DeletingIDs[payload.AccountID] {
						if spec, valid := ValidateAccountDropRelative(snap.ValGroups, snap.ValAccounts, payload.AccountID, accSnap.GroupID, accSnap.ID, true); valid {
							specCopy := spec
							nextAccountPreview = &specCopy
						}
					}
				}
				if payload, ok := ui.Drop[accountDragPayload](fRow); ok {
					if !a.folderDragCanceled && !accSnap.Deleting && !snap.DeletingIDs[payload.AccountID] {
						if spec, valid := ValidateAccountDropRelative(snap.ValGroups, snap.ValAccounts, payload.AccountID, accSnap.GroupID, accSnap.ID, true); valid {
							specCopy := spec
							pendingAccountDrop = &specCopy
						}
					}
				}
				if accSnap.GroupID != "" {
					if payload, ok := ui.DragOver[groupDragPayload](fRow); ok {
						anyDragging = true
						if !a.folderDragCanceled {
							if spec, valid := ValidateGroupDrop(snap.ValGroups, payload.GroupID, accSnap.GroupID, true); valid {
								specCopy := spec
								nextGroupPreview = &specCopy
							}
						}
					}
					if payload, ok := ui.Drop[groupDragPayload](fRow); ok {
						if !a.folderDragCanceled {
							if spec, valid := ValidateGroupDrop(snap.ValGroups, payload.GroupID, accSnap.GroupID, true); valid {
								specCopy := spec
								pendingGroupDrop = &specCopy
							}
						}
					}
				}
			}

			// 账户文件夹列表末尾的隐形拖放区，方便将目录直接拖至当前同级最末位。
			if len(accSnap.Folders) > 1 {
				tailZone := ui.Row(c.Key("f-tail-" + accSnap.ID)).Height(10)
				if payload, ok := ui.DragOver[folderDragPayload](tailZone); ok {
					anyDragging = true
					if !a.folderDragCanceled && !accSnap.Deleting && !snap.DeletingIDs[payload.AccountID] && payload.AccountID == accSnap.ID {
						if lastName := lastSiblingForSource(accSnap.ValidateAcc, payload.FolderName); lastName != "" {
							if spec, valid := ValidateFolderDrop(accSnap.ValidateAcc, payload.FolderName, lastName, true); valid {
								specCopy := spec
								nextFolderPreview = &specCopy
							}
						}
					}
				}
				if payload, ok := ui.Drop[folderDragPayload](tailZone); ok {
					if !a.folderDragCanceled && !accSnap.Deleting && !snap.DeletingIDs[payload.AccountID] && payload.AccountID == accSnap.ID {
						if lastName := lastSiblingForSource(accSnap.ValidateAcc, payload.FolderName); lastName != "" {
							if spec, valid := ValidateFolderDrop(accSnap.ValidateAcc, payload.FolderName, lastName, true); valid {
								specCopy := spec
								pendingFolderDrop = &specCopy
							}
						}
					}
				}
				if payload, ok := ui.DragOver[accountDragPayload](tailZone); ok {
					anyDragging = true
					if !a.folderDragCanceled && !accSnap.Deleting && !snap.DeletingIDs[payload.AccountID] {
						if spec, valid := ValidateAccountDropRelative(snap.ValGroups, snap.ValAccounts, payload.AccountID, accSnap.GroupID, accSnap.ID, true); valid {
							specCopy := spec
							nextAccountPreview = &specCopy
						}
					}
				}
				if payload, ok := ui.Drop[accountDragPayload](tailZone); ok {
					if !a.folderDragCanceled && !accSnap.Deleting && !snap.DeletingIDs[payload.AccountID] {
						if spec, valid := ValidateAccountDropRelative(snap.ValGroups, snap.ValAccounts, payload.AccountID, accSnap.GroupID, accSnap.ID, true); valid {
							specCopy := spec
							pendingAccountDrop = &specCopy
						}
					}
				}
				if accSnap.GroupID != "" {
					if payload, ok := ui.DragOver[groupDragPayload](tailZone); ok {
						anyDragging = true
						if !a.folderDragCanceled {
							if spec, valid := ValidateGroupDrop(snap.ValGroups, payload.GroupID, accSnap.GroupID, true); valid {
								specCopy := spec
								nextGroupPreview = &specCopy
							}
						}
					}
					if payload, ok := ui.Drop[groupDragPayload](tailZone); ok {
						if !a.folderDragCanceled {
							if spec, valid := ValidateGroupDrop(snap.ValGroups, payload.GroupID, accSnap.GroupID, true); valid {
								specCopy := spec
								pendingGroupDrop = &specCopy
							}
						}
					}
				}
			}
		}
	}

	ui.Column(c).Fill().Padding(4, 0, 8, 0).Gap(2).Children(func() {
		headerRow := ui.Row(c.Key("sb-header")).Padding(4, 12, 4, 16).AlignItems(ui.Center)
		headerRow.ContextMenu(blankContextMenu)
		headerRow.Children(func() {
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

		showEmptyOnboarding := snap.TotalAccs == 0 && len(snap.Groups) == 0 && a.sidebarEdit.kind != sidebarEditCreateGroup
		if showEmptyOnboarding {
			emptyCol := ui.Column(c.Key("sb-empty")).Grow(1).AlignItems(ui.Center).Justify(ui.Center).Padding(16).Gap(10)
			emptyCol.ContextMenu(blankContextMenu)
			emptyCol.Children(func() {
				ui.Icon(c, svgInbox).FontSize(26).TextColor(p.TextSub)
				ui.Text(c, "暂无邮箱账户").FontSize(13).TextColor(p.TextMuted)
				if ui.PrimaryButton(c, "添加邮箱").Clicked() {
					a.openAddAccount()
				}
			})
		} else {
			scrollEl := ui.Scroll(c.Key("sidebar-scroll")).
				TrackScroll(&a.sidebarScroll).
				Padding(0, 8, 12, 8).
				ScrollbarInsets(2, 1, 2, 0).
				ScrollbarStyle(ui.ScrollbarStyle{
					TrackWidth: 6,
					ThumbWidth: 4,
					Radius:     2,
					Thumb:      p.TextSub.Alpha(0.28),
					Hover:      p.TextSub.Alpha(0.48),
					Active:     p.TextSub.Alpha(0.62),
				}).
				Grow(1)
			if !c.Preferences().ReduceTransparency {
				if mask, ok := scrollEdgeMask(a.sidebarScroll.Y, a.sidebarScroll.MaxY, scrollEl.Bounds().H, 20, 30); ok {
					scrollEl.MaskLinearGradient(mask)
				}
			}
			scrollEl.ContextMenu(blankContextMenu)
			scrollEl.Children(func() {
				ui.Column(c).MinHeightPercent(100).Gap(2).Children(func() {
					for gi := range snap.Groups {
						grpSnap := snap.Groups[gi]
						isEditingGroup := a.sidebarEdit.kind == sidebarEditRenameGroup && a.sidebarEdit.targetID == grpSnap.ID
						if isEditingGroup {
							a.renderSidebarInlineInput(c, p, "sb-ren-grp-"+grpSnap.ID, "输入分组名称", rowLeft, false, nil)
						} else {
							dropOnGroup := prevAccountPreview != nil && prevAccountPreview.Kind == accountDropOnGroup &&
								prevAccountPreview.TargetGroupID == grpSnap.ID
							grpLineBefore := prevGroupPreview != nil && prevGroupPreview.TargetGroupID == grpSnap.ID && !prevGroupPreview.InsertAfter
							grpLineAfterHere := prevGroupPreview != nil && prevGroupPreview.TargetGroupID == grpSnap.ID && prevGroupPreview.InsertAfter &&
								grpSnap.LastVisibleAccountID == ""

							gRow := ui.Row(c.Key("grp-"+grpSnap.ID)).
								Padding(5, 8, 5, rowLeft).
								Gap(rowGap).
								Radius(7).
								AlignItems(ui.Center).
								Cursor(ui.CursorPointer)
							if gi > 0 {
								gRow.Margin(4, 0, 0, 0)
							}
							if dropOnGroup {
								gRow.Background(p.Accent.Alpha(0.14)).Border(1, p.Accent.Alpha(0.55))
							} else if gRow.Hovered() {
								gRow.Background(p.Hover)
							}
							gRow.ContextMenu(func(m *ui.Menu) {
								if m.Item("添加邮箱").ID("grp-add-acc").Chosen() {
									a.openAddAccountWithGroup(grpSnap.ID)
								}
								if m.Item("新建分组").ID("grp-new-group").Chosen() {
									a.beginCreateGroup()
								}
								if m.Item("重命名分组").ID("grp-rename").Chosen() {
									a.beginRenameGroup(grpSnap.ID, grpSnap.Name)
								}
								m.Separator()
								if m.Item("删除分组").ID("grp-delete").Danger().Chosen() {
									a.deleteAccountGroup(grpSnap.ID)
								}
							})
							gRow.Children(func() {
								chevIcon := svgChevronDown
								if grpSnap.SidebarCollapsed {
									chevIcon = svgChevronRight
								}
								ui.Row(c).Width(18).Height(18).AlignItems(ui.Center).Justify(ui.Center).Shrink(0).Children(func() {
									ui.Icon(c, chevIcon).FontSize(10).TextColor(p.TextSub)
								})

								nameCol := p.TextMuted
								if grpSnap.HasActiveAccount || dropOnGroup {
									nameCol = p.Text
								}
								lbl := ui.Text(c, grpSnap.Name).FontSize(11.5).TextColor(nameCol).SingleLine().MinWidth(0).Grow(1)
								if grpSnap.HasActiveAccount {
									lbl.Bold()
									ui.Box(c).Width(6).Height(6).Radius(3).Background(p.Accent).Shrink(0)
								}
								if grpSnap.UnreadCount > 0 {
									ui.Textf(c, "%d", grpSnap.UnreadCount).FontSize(11.5).Bold().TextColor(p.TextMuted).Shrink(0)
								}

								if grpLineBefore {
									ui.Box(c.Key("grp-drop-before-" + grpSnap.ID)).
										Absolute().Top(0).Left(rowLeft).Right(8).Height(2).Radius(1).Background(p.Accent)
								}
								if grpLineAfterHere {
									ui.Box(c.Key("grp-drop-after-hdr-" + grpSnap.ID)).
										Absolute().Bottom(0).Left(rowLeft).Right(8).Height(2).Radius(1).Background(p.Accent)
								}
							})

							gRow.Drag(groupDragPayload{GroupID: grpSnap.ID})
							if gRow.Dragging() {
								anyDragging = true
							}
							if payload, ok := ui.DragOver[accountDragPayload](gRow); ok {
								anyDragging = true
								if !a.folderDragCanceled && !snap.DeletingIDs[payload.AccountID] {
									if spec, valid := ValidateAccountDropOnGroup(snap.ValGroups, snap.ValAccounts, payload.AccountID, grpSnap.ID); valid {
										specCopy := spec
										nextAccountPreview = &specCopy
									}
								}
							}
							if payload, ok := ui.Drop[accountDragPayload](gRow); ok {
								if !a.folderDragCanceled && !snap.DeletingIDs[payload.AccountID] {
									if spec, valid := ValidateAccountDropOnGroup(snap.ValGroups, snap.ValAccounts, payload.AccountID, grpSnap.ID); valid {
										specCopy := spec
										pendingAccountDrop = &specCopy
									}
								}
							}
							if payload, ok := ui.DragOver[groupDragPayload](gRow); ok {
								anyDragging = true
								if !a.folderDragCanceled {
									if spec, valid := ValidateGroupDrop(snap.ValGroups, payload.GroupID, grpSnap.ID, halfInsertAfter(gRow)); valid {
										specCopy := spec
										nextGroupPreview = &specCopy
									}
								}
							}
							if payload, ok := ui.Drop[groupDragPayload](gRow); ok {
								if !a.folderDragCanceled {
									if spec, valid := ValidateGroupDrop(snap.ValGroups, payload.GroupID, grpSnap.ID, halfInsertAfter(gRow)); valid {
										specCopy := spec
										pendingGroupDrop = &specCopy
									}
								}
							}
							if gRow.Clicked() {
								a.toggleGroupCollapse(grpSnap.ID, store.GroupCollapseSidebar)
							}
						}

						if !grpSnap.SidebarCollapsed {
							grpRef := grpSnap
							for ai := range grpSnap.Accounts {
								renderAccountAndFolders(grpSnap.Accounts[ai], &grpRef)
							}
						}
					}

					if a.sidebarEdit.kind == sidebarEditCreateGroup {
						a.renderSidebarInlineInput(c, p, "sb-create-grp", "输入分组名称", rowLeft, false, nil)
					}

					// 最后一组下方单独保留「移出分组」提示区，与组内末尾横线、文件夹末尾落点分开。
					// 释放帧里 row.Dragging() 已变为 false，需借助 wasDraggingGroupedAcc 保持该落点参与 Drop 命中。
					if len(snap.Groups) > 0 && !a.folderDragCanceled && (draggingGroupedAcc || a.wasDraggingGroupedAcc) {
						ungroupActive := prevAccountPreview != nil && prevAccountPreview.Kind == accountDropUngroupZone
						zoneBg := p.Surface
						zoneBorder := p.Divider
						zoneFg := p.TextMuted
						zoneText := "拖到此处移出分组"
						if ungroupActive {
							zoneBg = p.Accent.Alpha(0.14)
							zoneBorder = p.Accent
							zoneFg = p.Accent
							zoneText = "松手移出分组"
						}
						ungroupZone := ui.Row(c.Key("sb-ungroup-zone")).
							Height(30).
							Margin(6, 2, 4, 2).
							Padding(0, 10).
							Radius(8).
							Background(zoneBg).
							Border(1, zoneBorder).
							AlignItems(ui.Center).
							Justify(ui.Center)
						ungroupZone.Children(func() {
							t := ui.Text(c, zoneText).FontSize(11.5).TextColor(zoneFg)
							if ungroupActive {
								t.Bold()
							}
						})
						if payload, ok := ui.DragOver[accountDragPayload](ungroupZone); ok {
							anyDragging = true
							if !snap.DeletingIDs[payload.AccountID] {
								if spec, valid := ValidateAccountDropUngroup(snap.ValGroups, snap.ValAccounts, payload.AccountID); valid {
									specCopy := spec
									nextAccountPreview = &specCopy
								}
							}
						}
						if payload, ok := ui.Drop[accountDragPayload](ungroupZone); ok {
							if !snap.DeletingIDs[payload.AccountID] {
								if spec, valid := ValidateAccountDropUngroup(snap.ValGroups, snap.ValAccounts, payload.AccountID); valid {
									specCopy := spec
									pendingAccountDrop = &specCopy
								}
							}
						}
					}

					if len(snap.Groups) > 0 && len(snap.Ungrouped) > 0 {
						ui.Box(c).Height(4)
					}
					for uiIdx := range snap.Ungrouped {
						renderAccountAndFolders(snap.Ungrouped[uiIdx], nil)
					}

					// 底部空白占位既接收空白右键，也在拖动分组内邮箱到最下方时作为「移出分组」落点。
					tailBlank := ui.Box(c.Key("sb-blank-tail")).Grow(1).MinHeight(36)
					if len(snap.Groups) > 0 {
						if payload, ok := ui.DragOver[accountDragPayload](tailBlank); ok {
							anyDragging = true
							if !a.folderDragCanceled && !snap.DeletingIDs[payload.AccountID] {
								if spec, valid := ValidateAccountDropUngroup(snap.ValGroups, snap.ValAccounts, payload.AccountID); valid {
									specCopy := spec
									nextAccountPreview = &specCopy
								}
							}
						}
						if payload, ok := ui.Drop[accountDragPayload](tailBlank); ok {
							if !a.folderDragCanceled && !snap.DeletingIDs[payload.AccountID] {
								if spec, valid := ValidateAccountDropUngroup(snap.ValGroups, snap.ValAccounts, payload.AccountID); valid {
									specCopy := spec
									pendingAccountDrop = &specCopy
								}
							}
						}
					}
				})
			})

			// 拖拽接近侧栏上下边缘时平滑自动滚动长列表。
			if anyDragging && !a.folderDragCanceled {
				_, py, over := scrollEl.PointerPosition()
				b := scrollEl.Bounds()
				if over && b.H > 60 {
					const edgeZone float32 = 24
					const scrollStep float32 = 8
					if py < edgeZone && a.sidebarScroll.Y > 0 {
						a.sidebarScroll.Y -= scrollStep
						if a.sidebarScroll.Y < 0 {
							a.sidebarScroll.Y = 0
						}
						c.AnimationFrame()
					} else if py > b.H-edgeZone && a.sidebarScroll.Y < a.sidebarScroll.MaxY {
						a.sidebarScroll.Y += scrollStep
						if a.sidebarScroll.Y > a.sidebarScroll.MaxY {
							a.sidebarScroll.Y = a.sidebarScroll.MaxY
						}
						c.AnimationFrame()
					}
				}
			}
		}

		// 侧栏底部固定「设置」入口，与上方滚动区淡出遮罩自然衔接，支持键盘聚焦与回车/空格激活。
		a.mu.Lock()
		settingsOpen := a.state.SettingsOpen
		a.mu.Unlock()
		ui.Row(c.Key("sb-footer")).Padding(4, 8, 0, 8).Shrink(0).Children(func() {
			settingsBtn := ui.ButtonBase(c.Key("sb-settings")).
				Grow(1).
				Height(30).
				Padding(0, 10).
				Gap(8).
				Radius(7).
				Justify(ui.Start).
				AlignItems(ui.Center).
				Role(ui.RoleButton).
				Label("设置").
				Cursor(ui.CursorPointer).
				Tooltip("设置 (⌘,)")
			fg := p.TextMuted
			if settingsOpen {
				settingsBtn.Background(p.SidebarSubActive)
				fg = p.Text
			}
			if settingsBtn.Hovered() {
				settingsBtn.Background(p.Hover)
				fg = p.Text
			}
			if settingsBtn.Clicked() {
				a.openSettings()
			}
			settingsBtn.Children(func() {
				ui.Icon(c, svgSettings).FontSize(14).TextColor(fg).Shrink(0)
				ui.Text(c, "设置").FontSize(12.5).TextColor(fg).SingleLine()
			})
		})
	})

	a.wasDraggingGroupedAcc = draggingGroupedAcc && !a.folderDragCanceled
	if !anyDragging {
		a.folderDragCanceled = false
		nextFolderPreview = nil
		nextAccountPreview = nil
		nextGroupPreview = nil
	}
	previewChanged := !dropSpecsEqual(prevFolderPreview, nextFolderPreview) ||
		!accountDropSpecsEqual(prevAccountPreview, nextAccountPreview) ||
		!groupDropSpecsEqual(prevGroupPreview, nextGroupPreview)
	if previewChanged {
		a.mu.Lock()
		a.folderDropPreview = nextFolderPreview
		a.accountDropPreview = nextAccountPreview
		a.groupDropPreview = nextGroupPreview
		a.mu.Unlock()
		c.Invalidate()
	}
	// 遍历完整个侧栏后再执行重排与落库。
	if !a.folderDragCanceled {
		switch {
		case pendingFolderDrop != nil:
			a.mu.Lock()
			a.folderDropPreview = nil
			a.mu.Unlock()
			a.reorderFolder(pendingFolderDrop.AccountID, pendingFolderDrop.SourceName, pendingFolderDrop.TargetName, pendingFolderDrop.InsertAfter)
		case pendingAccountDrop != nil:
			a.mu.Lock()
			a.accountDropPreview = nil
			a.mu.Unlock()
			switch pendingAccountDrop.Kind {
			case accountDropOnGroup, accountDropUngroupZone:
				a.moveAccountToGroup(pendingAccountDrop.SourceAccountID, pendingAccountDrop.TargetGroupID)
			case accountDropRelative:
				a.moveAccountRelative(pendingAccountDrop.SourceAccountID, pendingAccountDrop.TargetGroupID, pendingAccountDrop.AnchorAccountID, pendingAccountDrop.InsertAfter)
			}
		case pendingGroupDrop != nil:
			a.mu.Lock()
			a.groupDropPreview = nil
			a.mu.Unlock()
			a.reorderAccountGroup(pendingGroupDrop.SourceGroupID, pendingGroupDrop.TargetGroupID, pendingGroupDrop.InsertAfter)
		}
	}
}

func (a *PrototypeApp) listPaneView(c *ui.Context, p Palette) {
	a.mu.Lock()
	// 顶部保持滚动距离，浏览历史时跟随原来的可见邮件。
	a.listState.KeepOffset = a.listScroll.Y <= 4
	if a.listState.KeepOffset && len(a.state.PendingNew) > 0 {
		a.state.FlushPendingNew()
		a.listDataGen++
		a.listState.ScrollTo(0, ui.Start)
	}
	acc := a.state.CurrentAccount()
	folder := a.state.CurrentFolder()
	query := strings.TrimSpace(a.state.SearchQuery)
	unreadOnly := a.state.UnreadOnly
	useSample := a.useSampleFallback
	dataGen := a.listDataGen
	needDBSearch := !useSample && a.db != nil && acc != nil && folder != nil && !folder.NeedsRecheck && query != ""
	var searchKey string
	var searchLoading bool
	var emails []*sample.Email
	if needDBSearch {
		searchKey = fmt.Sprintf("%s\x00%s\x00%s\x00%v\x00%d", acc.ID, folder.Name, query, unreadOnly, dataGen)
		if a.searchCacheKey == searchKey {
			emails = append([]*sample.Email(nil), a.searchCacheData...)
		} else if a.searchFailedKey == searchKey {
			// 本代查询已失败，降级使用内存过滤，避免每帧重绘触发无限重试风暴。
			emails = a.state.VisibleEmails()
		} else {
			// 先展示内存过滤结果，同时用 120ms 防抖在后台执行 SQLite FTS 查询，避免连续击键占满单连接。
			emails = a.state.VisibleEmails()
			searchLoading = true
			if a.searchInFlightKey != searchKey {
				a.searchGen++
				sGen := a.searchGen
				a.searchInFlightKey = searchKey
				accID := acc.ID
				fName := folder.Name
				qCopy := query
				uCopy := unreadOnly
				kCopy := searchKey
				dGen := dataGen
				if a.searchDebounceTimer != nil {
					a.searchDebounceTimer.Stop()
				}
				a.searchDebounceTimer = time.AfterFunc(120*time.Millisecond, func() {
					a.mu.Lock()
					if a.quitting || a.searchGen != sGen {
						a.mu.Unlock()
						return
					}
					a.searchWG.Add(1)
					a.mu.Unlock()
					defer a.searchWG.Done()

					found, err := a.db.SearchFolderMessages(accID, fName, qCopy, 200)
					a.mu.Lock()
					if a.quitting || a.searchGen != sGen {
						a.mu.Unlock()
						return
					}
					a.searchInFlightKey = ""
					if err != nil {
						a.searchFailedKey = kCopy
						a.mu.Unlock()
						a.invalidate()
						return
					}
					curF := a.state.CurrentFolder()
					if a.listDataGen == dGen && curF != nil && !curF.NeedsRecheck && a.state.SelectedAccountID == accID && curF.Name == fName {
						// 优先复用当前内存权威对象（已同步最新本地已读/未读状态），避免与异步写库竞态产生闪回。
						memByKey := make(map[string]*sample.Email, len(curF.Emails)+len(a.state.PendingNew))
						for _, em := range curF.Emails {
							if em != nil {
								memByKey[em.Key.String()] = em
							}
						}
						for _, em := range a.state.PendingNew {
							if em != nil {
								memByKey[em.Key.String()] = em
							}
						}
						res := make([]*sample.Email, 0, len(found))
						for _, m := range found {
							uiMsg := storeMessageToUI(m)
							if existing, ok := memByKey[uiMsg.Key.String()]; ok {
								uiMsg = existing
							}
							if uCopy && !uiMsg.Unread {
								continue
							}
							res = append(res, uiMsg)
						}
						a.searchCacheKey = kCopy
						a.searchCacheData = res
						a.searchFailedKey = ""
					}
					a.mu.Unlock()
					a.invalidate()
				})
			}
		}
	} else {
		if a.searchInFlightKey != "" || a.searchDebounceTimer != nil {
			a.cancelSearchLocked()
		}
		a.searchFailedKey = ""
		emails = a.state.VisibleEmails()
	}
	pendingCount := len(a.state.PendingNew)
	a.listSelected = a.state.SelectedIndex(emails)
	// 搜索中或列表为空时及时清零滚动位置快照，避免过期的 listScrollSnapshotY 误导后台同步新邮件判定。
	if query != "" || len(emails) == 0 {
		a.listScrollSnapshotY = 0
		a.listScrollSnapshotMaxY = 0
	}
	a.mu.Unlock()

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
			segBg := ui.RGBA(0x18, 0x20, 0x2C, 0.045)
			segActiveBg := p.Content
			segShadow := ui.RGBA(0, 0, 0, 0.07)
			if p.Dark {
				segBg = ui.RGBA(0xFF, 0xFF, 0xFF, 0.06)
				segActiveBg = ui.RGBA(0xFF, 0xFF, 0xFF, 0.13)
				segShadow = ui.RGBA(0, 0, 0, 0.24)
			}
			ui.Row(c.Key("filter-pill")).Padding(2).Radius(9).Background(segBg).Border(1, p.CardBorder).Gap(2).AlignItems(ui.Center).Shrink(0).Children(func() {
				allBtn := ui.Row(c.Key("flt-all")).Padding(3, 9).Radius(7).Cursor(ui.CursorPointer)
				if !unreadOnly {
					allBtn.Background(segActiveBg).Shadow(0, 1, 2, 0, segShadow)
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

				unrBtn := ui.Row(c.Key("flt-unr")).Padding(3, 9).Radius(7).Cursor(ui.CursorPointer)
				if unreadOnly {
					unrBtn.Background(segActiveBg).Shadow(0, 1, 2, 0, segShadow)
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
					if len(emails) == 0 {
						a.listScroll.Y = 0
						a.invalidate()
					} else {
						a.listScroll.ScrollTo(0, 0, ui.Smooth)
					}
				}
				banner.Children(func() {
					ui.Textf(c, "↑ %d 封新邮件", pendingCount).FontSize(12).Bold().TextColor(p.Accent)
				})
			})
		}

		if len(emails) == 0 {
			ui.Column(c).Grow(1).AlignItems(ui.Center).Justify(ui.Center).Padding(24).Gap(6).Children(func() {
				if searchLoading {
					ui.Text(c, "正在搜索已缓存邮件…").FontSize(13).TextColor(p.TextMuted)
				} else if query != "" {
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
					// 在单次锁内拷贝全部可变邮件展示字段，避免与后台正文加载产生 Data Race。
					a.mu.Lock()
					mKey := m.Key
					isUnread := m.Unread
					fromName := m.FromName
					fromAddr := m.FromAddr
					subject := m.Subject
					snippet := m.Snippet
					hasAtt := m.HasAttachments
					receivedAt := m.ReceivedAt
					listCopied := a.isCodeCopiedLocked(codeCopyList, mKey)
					a.mu.Unlock()
					listCode, hasListCode := a.listVerificationCode(m, mKey, subject)
					initial, avColor := SenderAvatar(fromName, fromAddr)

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
									sender := ui.Text(r.Context, fromName).FontSize(13).TextColor(p.Text).SingleLine().MinWidth(0).Grow(1)
									if isUnread {
										sender.Bold()
									}
									ui.Text(r.Context, formatShortTime(receivedAt)).FontSize(11).TextColor(p.TextSub).Shrink(0)
								})

								ui.Row(r.Context).MinWidth(0).Gap(5).AlignItems(ui.Center).Children(func() {
									subj := ui.Text(r.Context, subject).FontSize(12.5).TextColor(p.Text).SingleLine().MinWidth(0).Grow(1)
									if isUnread {
										subj.Bold()
									}
									if hasAtt {
										ui.Icon(r.Context, svgPaperclip).FontSize(12).TextColor(p.TextSub).Shrink(0)
									}
									if hasListCode {
										copyTip := fmt.Sprintf("复制验证码 %s", listCode)
										btn := ui.Row(r.Context.Key("list-copy-code-" + mKey.String())).
											Width(20).Height(18).Radius(5).
											AlignItems(ui.Center).Justify(ui.Center).Shrink(0).
											Cursor(ui.CursorPointer).
											Role(ui.RoleButton).
											Label(copyTip).
											Tooltip(copyTip)
										if btn.Hovered() {
											btn.Background(p.SurfaceStrong)
										}
										if btn.Clicked() {
											a.copyVerificationCode(codeCopyList, mKey, listCode)
										}
										btn.Children(func() {
											ic := svgCopy
											col := p.TextSub
											if listCopied {
												ic = svgCheck
												col = p.Accent
											} else if btn.Hovered() {
												col = p.Text
											}
											ui.Icon(r.Context, ic).FontSize(12).TextColor(col)
										})
									}
								})

								if snippet != "" {
									ui.Text(r.Context, snippet).FontSize(12).TextColor(p.TextMuted).SingleLine().MinWidth(0)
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
			a.listScrollSnapshotY = curY
			a.listScrollSnapshotMaxY = curMaxY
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
			deleting := a.deletingAccounts[acc.ID]
			a.mu.Unlock()

			nearBottom := curMaxY > 0 && curY > 0 && curY >= curMaxY-80
			if !a.useSampleFallback && acc.Enabled && !deleting && !unreadOnly && hasMore && !isLoadingOlder && !waitGrow && olderErr == "" && nearBottom {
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
					retry := ui.Row(c.Key("older-retry")).Padding(4, 10).Radius(6).Tooltip(olderErr)
					if !deleting {
						retry.Cursor(ui.CursorPointer)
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
					}
					retry.Children(func() {
						ui.Text(c, "加载更早邮件失败，点击重试").FontSize(11.5).TextColor(p.Danger)
					})
				})
			} else if !a.useSampleFallback && atFooterZone {
				if hasMore && acc.Enabled && !deleting {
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
	deleting := acc != nil && a.deletingAccounts[acc.ID]
	remoteImgLoading := a.remoteImgLoading
	var (
		mSubject       string
		mFromName      string
		mFromAddr      string
		mTo            string
		mReceivedAt    = time.Time{}
		mBodyCached    bool
		mAttachments   []sample.Attachment
		readerCodeKey  sample.MessageKey
		readerCode     string
		hasReaderCode  bool
		readerCodeCopy bool
	)
	if m != nil {
		mSubject = m.Subject
		mFromName = m.FromName
		mFromAddr = m.FromAddr
		mTo = m.To
		mReceivedAt = m.ReceivedAt
		mBodyCached = m.BodyCached
		if len(m.Attachments) > 0 {
			mAttachments = append([]sample.Attachment(nil), m.Attachments...)
		}
		readerCodeKey, readerCode, hasReaderCode = a.readerVerificationCodeLocked()
		if hasReaderCode {
			readerCodeCopy = a.isCodeCopiedLocked(codeCopyReader, readerCodeKey)
		}
	}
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
			if iconAction(c, "rd-toggle-read", readIcon, readTip, paused || deleting, p) {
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
		ui.Box(c).Height(1).Background(p.CardBorder)

		// Spacious reading header: full-width subject + sender avatar row.
		initial, avColor := SenderAvatar(mFromName, mFromAddr)
		ui.Column(c).Padding(20, 26, 14, 26).Gap(14).Background(p.Content).Children(func() {
			ui.Text(c, mSubject).FontSize(19).Bold().TextColor(p.Text)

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
						ui.Text(c, mFromName).FontSize(13).Bold().TextColor(p.Text).Shrink(0)
						ui.Textf(c, "<%s>", mFromAddr).FontSize(12).TextColor(p.TextMuted).SingleLine().MinWidth(0).Grow(1)
					})
					ui.Textf(c, "收件人：%s", mTo).FontSize(12).TextColor(p.TextMuted).SingleLine().MinWidth(0)
				})

				ui.Text(c, formatFullChineseTime(mReceivedAt)).FontSize(12).TextColor(p.TextSub).Shrink(0)
			})

			// 验证码一键复制胶囊：仅在正文展示成功且识别结果唯一时显示，不占多余空位。
			if hasReaderCode {
				copyLabel := fmt.Sprintf("复制验证码 %s", readerCode)
				ui.Row(c).AlignItems(ui.Center).Children(func() {
					pill := ui.Row(c.Key("rd-copy-code-"+readerCodeKey.String())).
						Padding(6, 12).
						Gap(8).
						Radius(8).
						Background(p.BannerBg).
						Border(1, p.SelectedBorder).
						AlignItems(ui.Center).
						Cursor(ui.CursorPointer).
						Role(ui.RoleButton).
						Label(copyLabel).
						Tooltip(copyLabel)
					if pill.Hovered() {
						pill.Background(p.Selected)
					}
					if pill.Clicked() {
						a.copyVerificationCode(codeCopyReader, readerCodeKey, "")
					}
					pill.Children(func() {
						ui.Text(c, "验证码").FontSize(12).TextColor(p.TextMuted)
						ui.Text(c, readerCode).FontSize(13.5).Bold().TextColor(p.Text)
						ui.Box(c).Width(1).Height(12).Background(p.SelectedBorder)
						if readerCodeCopy {
							ui.Icon(c, svgCheck).FontSize(13).TextColor(p.Accent)
							ui.Text(c, "已复制").FontSize(12).TextColor(p.Accent)
						} else {
							ui.Icon(c, svgCopy).FontSize(12.5).TextColor(p.Accent)
							ui.Text(c, "复制").FontSize(12).TextColor(p.Accent)
						}
					})
				})
			}

			// Remote image blocked pill banner
			if htmlMode && blockedRemote > 0 {
				ui.Row(c).Padding(8, 12).Radius(8).Background(p.BannerBg).Border(1, p.SelectedBorder).Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Icon(c, svgImageOff).FontSize(14).TextColor(p.Accent).Shrink(0)
					ui.Textf(c, "已阻止 %d 处远程图片，保护隐私与网络边界", blockedRemote).
						FontSize(12).TextColor(p.Text).Grow(1)
					if ui.Button(c, "加载图片").Disabled(paused || deleting || remoteImgLoading).Clicked() {
						a.loadRemoteImagesForCurrent()
					}
				})
			}

			// Sleek attachment pill chips
			if len(mAttachments) > 0 {
				ui.Row(c).Gap(8).Wrap().AlignItems(ui.Center).Children(func() {
					for _, att := range mAttachments {
						attCopy := att
						safeName := render.SanitizeFilename(attCopy.Filename)
						chip := ui.Row(c.Key("att-"+attCopy.ID)).
							Padding(6, 10).
							Gap(6).
							Radius(8).
							Background(p.Surface).
							Border(1, p.Divider).
							AlignItems(ui.Center)
						if !paused && !deleting {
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

		if deleting && !mBodyCached {
			ui.Column(c).Grow(1).AlignItems(ui.Center).Justify(ui.Center).Gap(10).Children(func() {
				ui.Text(c, "账户正在移除中，已停止联网加载正文").FontSize(14).TextColor(p.TextMuted)
			})
			return
		}

		if paused && !mBodyCached {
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

		ui.Box(c.Key("plain-body-host")).Grow(1).MinHeight(0).Clip().Children(func() {
			ui.Scroll(c.Key("plain-body")).Focusable().TrackScroll(&a.plainScroll).Fill().Padding(12, 26, 28, 26).Children(func() {
				ui.Text(c, plainText).FontSize(14).TextColor(p.Text).Selectable()
			})
			paintScrollEdgeFrost(c, "plain-edge", p.Content, a.plainScroll.Y, a.plainScroll.MaxY, true)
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
