package ui

import (
	"bytes"
	"image/png"
)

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
