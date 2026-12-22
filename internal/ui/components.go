package ui

import (
	"github.com/egoist/mygo/ui"
)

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

// pillButton renders a refined rounded action button.
// variant: "primary" | "secondary" | "ghost" | "danger" | "danger-solid".
func pillButton(c *ui.Context, key, label, variant string, disabled bool, p Palette) bool {
	return renderPillButton(c, key, label, variant, disabled, false, false, p)
}

// focusablePillButton 渲染支持键盘聚焦与 Enter/Space 激活的圆角按钮，用于模态确认气泡。
func focusablePillButton(c *ui.Context, key, label, variant string, autoFocus, disabled bool, p Palette) bool {
	return renderPillButton(c, key, label, variant, disabled, true, autoFocus, p)
}

func renderPillButton(c *ui.Context, key, label, variant string, disabled, focusable, autoFocus bool, p Palette) bool {
	var bg, fg, borderCol ui.Color
	var borderW float32
	var h float32 = 28
	var padX float32 = 12
	var fs float32 = 12

	switch variant {
	case "primary":
		bg = p.SidebarActiveBg
		fg = p.SidebarActiveText
		h = 30
		padX = 14
		fs = 12.5
	case "danger-solid":
		bg = p.Danger
		fg = ui.RGB(255, 255, 255)
		h = 30
		padX = 14
		fs = 12.5
	case "secondary":
		bg = p.Content
		if p.Dark {
			bg = p.SurfaceStrong
		}
		fg = p.Text
		borderCol = p.CardBorder
		borderW = 1
	case "danger":
		bg = ui.Transparent
		fg = p.Danger
		h = 26
		padX = 9
	default: // "ghost"
		bg = ui.Transparent
		fg = p.TextMuted
		h = 26
		padX = 9
	}

	if disabled {
		fg = p.TextSub.Alpha(0.55)
		if variant == "primary" || variant == "danger-solid" {
			bg = p.SurfaceStrong
		}
	}

	var btn ui.Element
	if focusable {
		btn = ui.ButtonBase(c.Key(key))
	} else {
		btn = ui.Row(c.Key(key)).AlignItems(ui.Center).Justify(ui.Center).Shrink(0)
	}
	btn.Height(h).Padding(0, padX).Radius(7).Background(bg)
	if borderW > 0 {
		btn.Border(borderW, borderCol)
	}
	if disabled {
		if focusable {
			btn.Disabled(true)
		}
	} else {
		btn.Cursor(ui.CursorPointer)
		if focusable && autoFocus {
			btn.AutoFocus()
		}
		if btn.Hovered() {
			switch variant {
			case "primary":
				btn.Background(p.SidebarActiveBg.Alpha(0.86))
			case "danger-solid":
				btn.Background(p.Danger.Alpha(0.86))
			case "danger":
				btn.Background(p.Danger.Alpha(0.11))
			case "secondary":
				btn.Background(p.SurfaceStrong)
			default:
				btn.Background(p.Hover)
				fg = p.Text
			}
		}
	}
	clicked := !disabled && btn.Clicked()
	btn.Children(func() {
		t := ui.Text(c, label).FontSize(fs).TextColor(fg)
		if variant == "primary" || variant == "danger-solid" {
			t.Bold()
		}
	})
	return clicked
}

// compactSwitch 渲染不带文字标签的紧凑开关，用于设置页单行邮箱条目。
func compactSwitch(c *ui.Context, key string, on, disabled bool, tip string, p Palette) bool {
	trackBg := p.SurfaceStrong
	if on {
		trackBg = p.Accent
	}
	sw := ui.Row(c.Key(key)).
		Width(28).Height(16).Radius(8).Padding(2).
		Background(trackBg).
		AlignItems(ui.Center).
		Shrink(0)
	if disabled {
		sw.Disabled(true)
	} else {
		sw.Cursor(ui.CursorPointer)
		if tip != "" {
			sw.Tooltip(tip)
		}
	}
	if on {
		sw.Justify(ui.End)
	} else {
		sw.Justify(ui.Start)
	}
	clicked := !disabled && sw.Clicked()
	sw.Children(func() {
		ui.Box(c).Width(12).Height(12).Radius(6).Background(ui.RGB(255, 255, 255)).
			Shadow(0, 1, 2, 0, ui.RGBA(0, 0, 0, 0.18))
	})
	return clicked
}

// toggleSwitch renders a compact macOS-style pill toggle switch with an inline label.
func toggleSwitch(c *ui.Context, key, label string, on, disabled bool, p Palette) bool {
	row := ui.Row(c.Key(key)).Gap(7).AlignItems(ui.Center).Shrink(0)
	if disabled {
		row.Disabled(true)
	} else {
		row.Cursor(ui.CursorPointer)
	}
	clicked := !disabled && row.Clicked()
	row.Children(func() {
		trackBg := p.SurfaceStrong
		if on {
			trackBg = p.Accent
		}
		track := ui.Row(c).Width(28).Height(16).Radius(8).Padding(2).Background(trackBg).AlignItems(ui.Center)
		if on {
			track.Justify(ui.End)
		} else {
			track.Justify(ui.Start)
		}
		track.Children(func() {
			ui.Box(c).Width(12).Height(12).Radius(6).Background(ui.RGB(255, 255, 255)).
				Shadow(0, 1, 2, 0, ui.RGBA(0, 0, 0, 0.18))
		})
		ui.Text(c, label).FontSize(12).TextColor(p.Text)
	})
	return clicked
}

type segOption struct {
	id    string
	label string
}

// segmentedControl renders a rounded pill segmented switcher.
func segmentedControl(c *ui.Context, key string, opts []segOption, current string, disabled bool, p Palette) (string, bool) {
	segShadow := ui.RGBA(0, 0, 0, 0.06)
	if p.Dark {
		segShadow = ui.RGBA(0, 0, 0, 0.24)
	}
	chosen := current
	changed := false
	bar := ui.Row(c.Key(key)).Padding(3).Radius(9).Background(p.Surface).Border(1, p.Divider).Gap(2).AlignItems(ui.Center)
	if disabled {
		bar.Disabled(true)
	}
	bar.Children(func() {
		for _, opt := range opts {
			o := opt
			active := o.id == current
			pill := ui.Row(c.Key(key+"-"+o.id)).
				Padding(4, 11).
				Radius(6.5).
				AlignItems(ui.Center).
				Justify(ui.Center)
			if !disabled {
				pill.Cursor(ui.CursorPointer)
			}
			fg := p.TextMuted
			if active {
				pill.Background(p.Content).Shadow(0, 1, 2, 0, segShadow)
				fg = p.Text
			} else if !disabled && pill.Hovered() {
				fg = p.Text
			}
			if !disabled && pill.Clicked() && !active {
				chosen = o.id
				changed = true
			}
			pill.Children(func() {
				t := ui.Text(c, o.label).FontSize(12).TextColor(fg)
				if active {
					t.Bold()
				}
			})
		}
	})
	return chosen, changed
}
