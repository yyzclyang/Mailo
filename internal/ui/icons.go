package ui

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
)

// TrayEnvelopePNG renders a crisp 36x36 monochrome template envelope icon
// (black on transparent) that macOS automatically tints for light/dark menu bars.
func TrayEnvelopePNG() []byte {
	const size = 36
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	black := color.NRGBA{R: 0, G: 0, B: 0, A: 255}

	// Envelope outer border: x=[4..31], y=[8..27], stroke=2px
	for x := 4; x <= 31; x++ {
		for t := 0; t < 2; t++ {
			img.SetNRGBA(x, 8+t, black)
			img.SetNRGBA(x, 26+t, black)
		}
	}
	for y := 8; y <= 27; y++ {
		for t := 0; t < 2; t++ {
			img.SetNRGBA(4+t, y, black)
			img.SetNRGBA(30+t, y, black)
		}
	}
	// Envelope V flap from (5,9) -> (18,19) -> (30,9)
	for i := 0; i <= 13; i++ {
		y := 9 + (i*10)/13
		for t := 0; t < 2; t++ {
			img.SetNRGBA(5+i, y+t, black)
			img.SetNRGBA(30-i, y+t, black)
		}
	}

	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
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
