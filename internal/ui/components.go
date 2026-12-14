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

	btn := ui.Row(c.Key(key)).
		Height(h).
		Padding(0, padX).
		Radius(7).
		Background(bg).
		AlignItems(ui.Center).
		Justify(ui.Center).
		Shrink(0)
	if borderW > 0 {
		btn.Border(borderW, borderCol)
	}
	if !disabled {
		btn.Cursor(ui.CursorPointer)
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

// toggleSwitch renders a compact macOS-style pill toggle switch with an inline label.
func toggleSwitch(c *ui.Context, key, label string, on bool, p Palette) bool {
	row := ui.Row(c.Key(key)).Gap(7).AlignItems(ui.Center).Cursor(ui.CursorPointer).Shrink(0)
	clicked := row.Clicked()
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

// iconChip renders a compact 24x24 frameless icon button for card header actions.
func iconChip(c *ui.Context, key string, icon *ui.SVG, tip string, danger, disabled bool, p Palette) bool {
	fg := p.TextMuted
	if danger {
		fg = p.Danger
	}
	if disabled {
		fg = p.TextSub.Alpha(0.38)
	}
	btn := ui.Row(c.Key(key)).
		Width(24).Height(24).Radius(6).
		AlignItems(ui.Center).Justify(ui.Center).
		Tooltip(tip).Shrink(0)
	if !disabled {
		btn.Cursor(ui.CursorPointer)
		if btn.Hovered() {
			if danger {
				btn.Background(p.Danger.Alpha(0.11))
			} else {
				btn.Background(p.Hover)
				fg = p.Text
			}
		}
	}
	clicked := !disabled && btn.Clicked()
	btn.Children(func() {
		ui.Icon(c, icon).FontSize(13).TextColor(fg)
	})
	return clicked
}

type segOption struct {
	id    string
	label string
}

// segmentedControl renders a rounded pill segmented switcher.
func segmentedControl(c *ui.Context, key string, opts []segOption, current string, p Palette) (string, bool) {
	segShadow := ui.RGBA(0, 0, 0, 0.06)
	if p.Dark {
		segShadow = ui.RGBA(0, 0, 0, 0.24)
	}
	chosen := current
	changed := false
	ui.Row(c.Key(key)).Padding(3).Radius(9).Background(p.Surface).Border(1, p.Divider).Gap(2).AlignItems(ui.Center).Children(func() {
		for _, opt := range opts {
			o := opt
			active := o.id == current
			pill := ui.Row(c.Key(key+"-"+o.id)).
				Padding(4, 11).
				Radius(6.5).
				AlignItems(ui.Center).
				Justify(ui.Center).
				Cursor(ui.CursorPointer)
			fg := p.TextMuted
			if active {
				pill.Background(p.Content).Shadow(0, 1, 2, 0, segShadow)
				fg = p.Text
			} else if pill.Hovered() {
				fg = p.Text
			}
			if pill.Clicked() && !active {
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
