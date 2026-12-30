package ui

import (
	"hash/fnv"
	"image"
	"image/color"
	"math"
	"strings"
	"sync"
	"unicode"

	"github.com/egoist/mygo/ui"
)

// Palette defines Mailo's Light and Dark visual tokens.
type Palette struct {
	Dark bool

	// Outer window shell fallback when macOS vibrancy is unavailable (e.g. offscreen render).
	Shell ui.Color

	// Floating right content card (list + reader) and its hairline border.
	Content    ui.Color
	CardBorder ui.Color

	// Controls & subtle elevated pills (search bar, segmented switch, attachment chips).
	Surface       ui.Color
	SurfaceStrong ui.Color
	Hover         ui.Color

	// Sidebar active pill (high-contrast charcoal in Light, crisp off-white in Dark).
	SidebarActiveBg   ui.Color
	SidebarActiveText ui.Color
	SidebarSubActive  ui.Color

	// List selected email row (soft sky-indigo floating card in Light, cool slate in Dark).
	Selected       ui.Color
	SelectedBorder ui.Color

	// Typography & lines.
	Text      ui.Color
	TextMuted ui.Color
	TextSub   ui.Color
	Divider   ui.Color

	// Accents & semantic colors.
	Accent   ui.Color
	Danger   ui.Color
	BannerBg ui.Color
}

var (
	LightPalette = Palette{
		Dark:              false,
		Shell:             ui.RGB(0xEC, 0xF1, 0xF4), // Cool translucent frost fallback
		Content:           ui.RGB(0xFF, 0xFF, 0xFF), // Crisp floating white card
		CardBorder:        ui.RGBA(0x18, 0x20, 0x2C, 0.09),
		Surface:           ui.RGB(0xF3, 0xF5, 0xF8),
		SurfaceStrong:     ui.RGB(0xE8, 0xEC, 0xF2),
		Hover:             ui.RGBA(0x18, 0x20, 0x2C, 0.05),
		SidebarActiveBg:   ui.RGB(0x19, 0x1A, 0x1E), // Crisp charcoal pill
		SidebarActiveText: ui.RGB(0xFF, 0xFF, 0xFF),
		SidebarSubActive:  ui.RGBA(0x19, 0x1A, 0x1E, 0.07),
		Selected:          ui.RGB(0xE2, 0xEB, 0xFC), // Soft sky-indigo card
		SelectedBorder:    ui.RGB(0xC9, 0xDA, 0xF8),
		Text:              ui.RGB(0x1C, 0x1D, 0x21),
		TextMuted:         ui.RGB(0x6E, 0x73, 0x7D),
		TextSub:           ui.RGB(0x8C, 0x91, 0x9C),
		Divider:           ui.RGB(0xEC, 0xEE, 0xF2),
		Accent:            ui.RGB(0x45, 0x6F, 0xE8),
		Danger:            ui.RGB(0xD9, 0x30, 0x25),
		BannerBg:          ui.RGB(0xF2, 0xF5, 0xFD),
	}

	DarkPalette = Palette{
		Dark:              true,
		Shell:             ui.RGB(0x21, 0x1E, 0x21), // Warm dark glass fallback
		Content:           ui.RGB(0x13, 0x14, 0x17), // Deep obsidian floating card
		CardBorder:        ui.RGBA(0xFF, 0xFF, 0xFF, 0.10),
		Surface:           ui.RGB(0x1D, 0x1F, 0x24),
		SurfaceStrong:     ui.RGB(0x27, 0x2A, 0x31),
		Hover:             ui.RGBA(0xFF, 0xFF, 0xFF, 0.06),
		SidebarActiveBg:   ui.RGB(0xED, 0xEE, 0xF1), // Crisp off-white pill
		SidebarActiveText: ui.RGB(0x14, 0x15, 0x18),
		SidebarSubActive:  ui.RGBA(0xFF, 0xFF, 0xFF, 0.08),
		Selected:          ui.RGB(0x23, 0x2B, 0x38), // Cool slate floating card
		SelectedBorder:    ui.RGB(0x32, 0x3E, 0x52),
		Text:              ui.RGB(0xF0, 0xF1, 0xF4),
		TextMuted:         ui.RGB(0x95, 0x9A, 0xA6),
		TextSub:           ui.RGB(0x6E, 0x73, 0x80),
		Divider:           ui.RGB(0x23, 0x25, 0x2B),
		Accent:            ui.RGB(0x6C, 0x8E, 0xFF),
		Danger:            ui.RGB(0xF2, 0x8B, 0x82),
		BannerBg:          ui.RGB(0x1D, 0x24, 0x35),
	}
)

// PaletteFor returns the Light or Dark Mailo palette matching the system theme.
func PaletteFor(t *ui.Theme) Palette {
	if t != nil && t.Dark {
		return DarkPalette
	}
	return LightPalette
}

// Low-saturation circular sender avatar palette (readable white initials on both Light & Dark).
var avatarPalette = []ui.Color{
	ui.RGB(0x5F, 0x94, 0x3A), // Leaf green
	ui.RGB(0x52, 0x96, 0x45), // Meadow green
	ui.RGB(0x99, 0x45, 0x42), // Terracotta red
	ui.RGB(0x8C, 0x3D, 0x3C), // Deep crimson
	ui.RGB(0x8F, 0x8E, 0x3E), // Warm olive
	ui.RGB(0x59, 0x48, 0xA8), // Indigo plum
	ui.RGB(0x3B, 0x7A, 0xB8), // Ocean blue
	ui.RGB(0x7B, 0x4B, 0x94), // Muted violet
	ui.RGB(0x2F, 0x85, 0x7C), // Pine teal
	ui.RGB(0xB3, 0x6A, 0x32), // Warm ochre
}

// SenderAvatar returns a crisp 1-rune initial and deterministic muted background color for a sender.
func SenderAvatar(name, addr string) (string, ui.Color) {
	seed := strings.TrimSpace(addr)
	if seed == "" {
		seed = strings.TrimSpace(name)
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(strings.ToLower(seed)))
	col := avatarPalette[int(h.Sum32())%len(avatarPalette)]

	display := strings.TrimSpace(name)
	if display == "" {
		display = strings.TrimSpace(addr)
	}
	for _, r := range display {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Han, r) {
			return strings.ToUpper(string(r)), col
		}
	}
	return "@", col
}

type shellBackdropSet struct {
	lightOpaque, lightGlass *ui.Bitmap
	darkOpaque, darkGlass   *ui.Bitmap
}

var (
	shellBackdropOnce sync.Once
	shellBackdrops    shellBackdropSet
)

// ShellBackdropBitmap 返回预渲染的多角柔和氛围渐变位图，单次生成全局复用，兼顾毛玻璃通透感与 120Hz 渲染性能。
func ShellBackdropBitmap(dark, translucent bool) *ui.Bitmap {
	shellBackdropOnce.Do(func() {
		shellBackdrops = shellBackdropSet{
			lightOpaque: buildShellBackdropBitmap(false, 1.0),
			lightGlass:  buildShellBackdropBitmap(false, 0.62),
			darkOpaque:  buildShellBackdropBitmap(true, 1.0),
			darkGlass:   buildShellBackdropBitmap(true, 0.68),
		}
	})
	if dark {
		if translucent {
			return shellBackdrops.darkGlass
		}
		return shellBackdrops.darkOpaque
	}
	if translucent {
		return shellBackdrops.lightGlass
	}
	return shellBackdrops.lightOpaque
}

type ambientOrb struct {
	x, y, radius float64
	r, g, b      float64
	strength     float64
}

func buildShellBackdropBitmap(dark bool, alpha float64) *ui.Bitmap {
	const w, h = 96, 64
	img := image.NewNRGBA(image.Rect(0, 0, w, h))

	var base0, base1 [3]float64
	var orbs []ambientOrb
	if dark {
		base0 = [3]float64{0x3A, 0x30, 0x2B}
		base1 = [3]float64{0x21, 0x1E, 0x2D}
		orbs = []ambientOrb{
			{x: 0.06, y: 0.14, radius: 0.65, r: 0x72, g: 0x56, b: 0x43, strength: 0.42},
			{x: 0.10, y: 0.90, radius: 0.72, r: 0x73, g: 0x42, b: 0x5F, strength: 0.45},
			{x: 0.94, y: 0.84, radius: 0.66, r: 0x4F, g: 0x56, b: 0x8E, strength: 0.40},
		}
	} else {
		base0 = [3]float64{0xD2, 0xEB, 0xEE}
		base1 = [3]float64{0xF1, 0xEA, 0xE4}
		orbs = []ambientOrb{
			{x: 0.08, y: 0.76, radius: 0.75, r: 0x8F, g: 0xCF, b: 0xDC, strength: 0.40},
			{x: 0.95, y: 0.85, radius: 0.68, r: 0xA0, g: 0xAA, b: 0xF2, strength: 0.42},
			{x: 0.90, y: 0.08, radius: 0.56, r: 0xF5, g: 0xE1, b: 0xCC, strength: 0.30},
		}
	}

	aByte := uint8(math.Round(min(max(alpha, 0), 1) * 255))
	for y := range h {
		ny := float64(y) / float64(h-1)
		for x := range w {
			nx := float64(x) / float64(w-1)
			t := min(max(0.65*nx+0.35*ny, 0), 1)
			r := base0[0] + (base1[0]-base0[0])*t
			g := base0[1] + (base1[1]-base0[1])*t
			b := base0[2] + (base1[2]-base0[2])*t
			for _, o := range orbs {
				dx, dy := nx-o.x, ny-o.y
				d2 := (dx*dx + dy*dy) / (o.radius * o.radius)
				wOrb := o.strength * math.Exp(-2.2*d2)
				r += (o.r - r) * wOrb
				g += (o.g - g) * wOrb
				b += (o.b - b) * wOrb
			}
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8(min(max(math.Round(r), 0), 255)),
				G: uint8(min(max(math.Round(g), 0), 255)),
				B: uint8(min(max(math.Round(b), 0), 255)),
				A: aByte,
			})
		}
	}
	return ui.NewBitmap(img)
}
