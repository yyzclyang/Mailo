package ui

import "github.com/egoist/mygo/ui"

// Palette defines the exact Light and Dark colors from design 0002.
type Palette struct {
	Dark      bool
	Sidebar   ui.Color
	Content   ui.Color
	Selected  ui.Color
	Text      ui.Color
	TextMuted ui.Color
	Divider   ui.Color
	Accent    ui.Color
	Hover     ui.Color
	Danger    ui.Color
	BannerBg  ui.Color
}

var (
	LightPalette = Palette{
		Dark:      false,
		Sidebar:   ui.RGB(0xF7, 0xF8, 0xFA), // #F7F8FA
		Content:   ui.RGB(0xFF, 0xFF, 0xFF), // #FFFFFF
		Selected:  ui.RGB(0xE8, 0xEE, 0xFC), // #E8EEFC
		Text:      ui.RGB(0x20, 0x21, 0x24), // #202124
		TextMuted: ui.RGB(0x78, 0x7B, 0x84), // #787B84
		Divider:   ui.RGB(0xEB, 0xEC, 0xF0), // #EBECF0
		Accent:    ui.RGB(0x52, 0x6D, 0xE8), // #526DE8
		Hover:     ui.RGB(0xF1, 0xF3, 0xF7),
		Danger:    ui.RGB(0xD9, 0x30, 0x25),
		BannerBg:  ui.RGB(0xF3, 0xF5, 0xFD),
	}

	DarkPalette = Palette{
		Dark:      true,
		Sidebar:   ui.RGB(0x18, 0x19, 0x1C), // #18191C
		Content:   ui.RGB(0x1D, 0x1E, 0x21), // #1D1E21
		Selected:  ui.RGB(0x29, 0x33, 0x4D), // #29334D
		Text:      ui.RGB(0xF0, 0xF0, 0xF2), // #F0F0F2
		TextMuted: ui.RGB(0x96, 0x99, 0xA3), // #9699A3
		Divider:   ui.RGB(0x2C, 0x2D, 0x31), // #2C2D31
		Accent:    ui.RGB(0x82, 0x95, 0xFF), // #8295FF
		Hover:     ui.RGB(0x24, 0x26, 0x2B),
		Danger:    ui.RGB(0xF2, 0x8B, 0x82),
		BannerBg:  ui.RGB(0x24, 0x2B, 0x3F),
	}
)

// PaletteFor returns the Light or Dark Mailo palette matching the system theme.
func PaletteFor(t *ui.Theme) Palette {
	if t != nil && t.Dark {
		return DarkPalette
	}
	return LightPalette
}
