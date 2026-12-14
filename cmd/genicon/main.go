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

// 从同一张透明底图生成应用包所需的各档图标。
func main() {
	if len(os.Args) != 3 {
		fmt.Fprintf(os.Stderr, "用法：genicon 输入.png 输出.icns\n")
		os.Exit(1)
	}
	data, err := os.ReadFile(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "读取图标失败：", err)
		os.Exit(1)
	}
	src, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		fmt.Fprintln(os.Stderr, "解析图标失败：", err)
		os.Exit(1)
	}
	outPath := os.Args[2]
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "创建目录失败： %v\n", err)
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
		icon := image.NewRGBA(image.Rect(0, 0, e.px, e.px))
		draw.CatmullRom.Scale(icon, icon.Bounds(), src, src.Bounds(), draw.Src, nil)
		if err := png.Encode(&pngBuf, icon); err != nil {
			fmt.Fprintf(os.Stderr, "编码 %d 像素图标失败： %v\n", e.px, err)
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
		fmt.Fprintf(os.Stderr, "写入 %s 失败： %v\n", outPath, err)
		os.Exit(1)
	}
}
