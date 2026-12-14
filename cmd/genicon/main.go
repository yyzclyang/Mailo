package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
)

// Generates Mailo's original macOS AppIcon.icns directly (indigo squircle + crisp white envelope).
func main() {
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, "usage: genicon <output.icns>\n")
		os.Exit(1)
	}
	outPath := os.Args[1]
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "mkdir: %v\n", err)
		os.Exit(1)
	}

	entries := []struct {
		tag string
		px  int
	}{
		{"icp4", 16},
		{"icp5", 32},
		{"icp6", 64},
		{"ic07", 128},
		{"ic08", 256},
		{"ic09", 512},
		{"ic10", 1024},
	}

	var body bytes.Buffer
	for _, e := range entries {
		var pngBuf bytes.Buffer
		if err := png.Encode(&pngBuf, renderAppIcon(e.px)); err != nil {
			fmt.Fprintf(os.Stderr, "encode %d: %v\n", e.px, err)
			os.Exit(1)
		}
		chunkLen := uint32(8 + pngBuf.Len())
		body.WriteString(e.tag)
		_ = binary.Write(&body, binary.BigEndian, chunkLen)
		body.Write(pngBuf.Bytes())
	}

	var icns bytes.Buffer
	icns.WriteString("icns")
	_ = binary.Write(&icns, binary.BigEndian, uint32(8+body.Len()))
	icns.Write(body.Bytes())

	if err := os.WriteFile(outPath, icns.Bytes(), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "write %s: %v\n", outPath, err)
		os.Exit(1)
	}
}

func renderAppIcon(size int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	fSize := float64(size)
	margin := fSize * 0.08
	rad := fSize * 0.22

	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			fx, fy := float64(x)+0.5, float64(y)+0.5
			if !inRoundedRect(fx, fy, margin, margin, fSize-margin, fSize-margin, rad) {
				continue
			}
			// Subtle vertical Linear-inspired indigo gradient (#5E78F0 -> #425AD6)
			t := (fy - margin) / (fSize - 2*margin)
			r := uint8(94*(1-t) + 66*t)
			g := uint8(120*(1-t) + 90*t)
			b := uint8(240*(1-t) + 214*t)
			col := color.NRGBA{R: r, G: g, B: b, A: 255}

			// Crisp white envelope in the center
			ex0, ex1 := fSize*0.24, fSize*0.76
			ey0, ey1 := fSize*0.32, fSize*0.68
			stroke := math.Max(1.2, fSize*0.042)
			if inRoundedRect(fx, fy, ex0, ey0, ex1, ey1, fSize*0.045) {
				onBorder := fx-ex0 < stroke || ex1-fx < stroke || fy-ey0 < stroke || ey1-fy < stroke
				// V-flap line from top corners to center
				cx := fSize * 0.5
				cy := ey0 + (ey1-ey0)*0.56
				dLeft := distPointSegment(fx, fy, ex0+stroke*0.4, ey0+stroke*0.4, cx, cy)
				dRight := distPointSegment(fx, fy, ex1-stroke*0.4, ey0+stroke*0.4, cx, cy)
				if onBorder || dLeft < stroke*0.55 || dRight < stroke*0.55 {
					col = color.NRGBA{R: 255, G: 255, B: 255, A: 255}
				}
			}
			img.SetNRGBA(x, y, col)
		}
	}
	return img
}

func inRoundedRect(x, y, x0, y0, x1, y1, r float64) bool {
	if x < x0 || x > x1 || y < y0 || y > y1 {
		return false
	}
	if x < x0+r && y < y0+r {
		return math.Hypot(x-(x0+r), y-(y0+r)) <= r
	}
	if x > x1-r && y < y0+r {
		return math.Hypot(x-(x1-r), y-(y0+r)) <= r
	}
	if x < x0+r && y > y1-r {
		return math.Hypot(x-(x0+r), y-(y1-r)) <= r
	}
	if x > x1-r && y > y1-r {
		return math.Hypot(x-(x1-r), y-(y1-r)) <= r
	}
	return true
}

func distPointSegment(px, py, x1, y1, x2, y2 float64) float64 {
	dx, dy := x2-x1, y2-y1
	l2 := dx*dx + dy*dy
	if l2 == 0 {
		return math.Hypot(px-x1, py-y1)
	}
	t := ((px-x1)*dx + (py-y1)*dy) / l2
	if t < 0 {
		t = 0
	} else if t > 1 {
		t = 1
	}
	return math.Hypot(px-(x1+t*dx), py-(y1+t*dy))
}
