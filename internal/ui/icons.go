package ui

import (
	"bytes"
	_ "embed"
	"image/png"
	"strings"

	"github.com/egoist/mygo/ui"
)

// 内嵌邮箱服务商标识图标（各服务商名称与标识商标归各自所有者，仅用于标识对应邮箱服务商）。
var (
	//go:embed assets/providers/gmail.svg
	providerGmailBytes []byte
	//go:embed assets/providers/outlook.svg
	providerOutlookBytes []byte
	//go:embed assets/providers/qqmail.svg
	providerQQBytes []byte
	//go:embed assets/providers/netease-163.svg
	provider163Bytes []byte

	providerIconGmail   = mustDecodeImage(providerGmailBytes)
	providerIconOutlook = mustDecodeImage(providerOutlookBytes)
	providerIconQQ      = mustDecodeImage(providerQQBytes)
	providerIcon163     = mustDecodeImage(provider163Bytes)
)

func mustDecodeImage(raw []byte) ui.ImageSource {
	src, err := ui.DecodeImage(raw)
	if err != nil {
		panic("invalid embedded provider icon: " + err.Error())
	}
	return src
}

// ProviderIcon returns the embedded brand icon for supported email providers, or nil for unknown providers.
func ProviderIcon(provider string) ui.ImageSource {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "gmail":
		return providerIconGmail
	case "outlook":
		return providerIconOutlook
	case "qq":
		return providerIconQQ
	case "163":
		return providerIcon163
	default:
		return nil
	}
}

// renderProviderIcon renders the embedded provider icon at the given DIP size,
// falling back to a monogram badge for unrecognized providers.
func renderProviderIcon(c *ui.Context, provider string, size float32) {
	if src := ProviderIcon(provider); src != nil {
		ui.Image(c, src).Width(size).Height(size).Shrink(0)
		return
	}
	glyph, col := ProviderBadge(provider)
	radius := size * 0.28
	fontSize := size * 0.56
	ui.Row(c).Width(size).Height(size).Radius(radius).
		Background(ui.RGB(col.R, col.G, col.B)).
		AlignItems(ui.Center).Justify(ui.Center).Shrink(0).Children(func() {
		ui.Text(c, glyph).FontSize(fontSize).Bold().TextColor(ui.RGB(255, 255, 255))
	})
}

// 实心圆角轮廓在小尺寸下保留辨识度，交由系统按菜单栏背景着色。
func trayMonogramPNG() []byte {
	mark := mustSVG(`<svg viewBox="0 0 36 36" fill="currentColor" xmlns="http://www.w3.org/2000/svg">
		<path d="M3 28V10C3 5 8.5 4 11.5 7.4L18 15L24.5 7.4C27.5 4 33 5 33 10V28
			Q33 30 31 30H27Q25 30 25 28V18L19.6 24Q18 25.8 16.4 24L11 18V28
			Q11 30 9 30H5Q3 30 3 28Z"/>
	</svg>`)
	var buf bytes.Buffer
	_ = png.Encode(&buf, mark.Image(36, 36, nil))
	return buf.Bytes()
}

// ProviderBadge returns a compact ASCII/label badge and accent color for a provider.
func ProviderBadge(provider string) (string, uiColor) {
	switch provider {
	case "gmail":
		return "G", uiColor{0xEA, 0x43, 0x35}
	case "outlook":
		return "M", uiColor{0x00, 0x78, 0xD4}
	case "qq":
		return "Q", uiColor{0x12, 0xB7, 0xF5}
	case "163":
		return "1", uiColor{0xD4, 0x3C, 0x33}
	default:
		return "@", uiColor{0x52, 0x6D, 0xE8}
	}
}

type uiColor struct {
	R, G, B uint8
}
