package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"

	"golang.org/x/image/draw"
)

// 从同一张透明底图生成应用包所需的各档 macOS 图标。
func generateICNS(srcPath, outPath string) error {
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return fmt.Errorf("读取图标失败: %w", err)
	}
	src, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("解析图标失败: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return fmt.Errorf("创建目录失败: %w", err)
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
		icon := image.NewRGBA(image.Rect(0, 0, e.px, e.px))
		draw.CatmullRom.Scale(icon, icon.Bounds(), src, src.Bounds(), draw.Src, nil)
		if err := png.Encode(&pngBuf, icon); err != nil {
			return fmt.Errorf("编码 %d 像素图标失败: %w", e.px, err)
		}
		body.WriteString(e.tag)
		_ = binary.Write(&body, binary.BigEndian, uint32(8+pngBuf.Len()))
		body.Write(pngBuf.Bytes())
	}

	var icns bytes.Buffer
	icns.WriteString("icns")
	_ = binary.Write(&icns, binary.BigEndian, uint32(8+body.Len()))
	icns.Write(body.Bytes())

	if err := os.WriteFile(outPath, icns.Bytes(), 0o644); err != nil {
		return fmt.Errorf("写入 %s 失败: %w", outPath, err)
	}
	return nil
}
