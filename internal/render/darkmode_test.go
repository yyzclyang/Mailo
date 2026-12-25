package render

import (
	"strings"
	"testing"
	"time"
)

func TestParseCSSColor(t *testing.T) {
	// 命名色与忽略关键字
	if c, ok := parseCSSColor("White"); !ok || c.formatCSS() != "#ffffff" {
		t.Fatalf("unexpected named white: %+v ok=%v", c, ok)
	}
	for _, skip := range []string{"", "transparent", "inherit", "initial", "currentColor", "none", "not-a-color"} {
		if _, ok := parseCSSColor(skip); ok {
			t.Errorf("expected %q to not parse as concrete color", skip)
		}
	}

	// 3/4/6/8 位十六进制
	cases := []struct {
		in   string
		want string
	}{
		{"#fff", "#ffffff"},
		{"#000", "#000000"},
		{"#f008", "rgba(255, 0, 0, 0.533)"},
		{"#112233", "#112233"},
		{"#11223380", "rgba(17, 34, 51, 0.502)"},
		{"rgb(255, 128, 0)", "#ff8000"},
		{"rgb(100%, 50%, 0%)", "#ff8000"},
		{"rgba(10, 20, 30, 0.5)", "rgba(10, 20, 30, 0.5)"},
		{"rgb(10 20 30 / 50%)", "rgba(10, 20, 30, 0.5)"},
		{"rgba(10, 20, 30, 1)", "#0a141e"},
	}
	for _, tc := range cases {
		c, ok := parseCSSColor(tc.in)
		if !ok {
			t.Fatalf("parseCSSColor(%q) failed", tc.in)
		}
		if got := c.formatCSS(); got != tc.want {
			t.Errorf("parseCSSColor(%q).formatCSS() = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDarkModeColorAdaptation(t *testing.T) {
	// 浅色背景反转，深色与饱和品牌按钮保留
	if got, ok := adaptDarkBgColor("#ffffff"); !ok || got != "#131417" {
		t.Fatalf("pure white bg expected #131417, got %q ok=%v", got, ok)
	}
	if got, ok := adaptDarkBgColor("#f5f5f5"); !ok || got == "#f5f5f5" {
		t.Fatalf("light gray bg should adapt, got %q ok=%v", got, ok)
	}
	if got, ok := adaptDarkBgColor("#e8f4ff"); !ok || got == "#e8f4ff" {
		t.Fatalf("pale blue banner bg should adapt, got %q ok=%v", got, ok)
	}
	if got, ok := adaptDarkBgColor("#1677ff"); ok || got != "#1677ff" {
		t.Fatalf("saturated CTA bg should stay intact, got %q ok=%v", got, ok)
	}
	if got, ok := adaptDarkBgColor("#121212"); ok || got != "#121212" {
		t.Fatalf("already dark bg should stay intact, got %q ok=%v", got, ok)
	}
	if got, ok := adaptDarkBgColor("rgba(255,255,255,0.02)"); ok || got != "rgba(255,255,255,0.02)" {
		t.Fatalf("nearly transparent bg should stay intact, got %q ok=%v", got, ok)
	}

	// 深色文字提亮，已浅色文字不变
	if got, ok := adaptDarkTextColor("#000000"); !ok || got == "#000000" {
		t.Fatalf("black text should lift, got %q ok=%v", got, ok)
	}
	if got, ok := adaptDarkTextColor("#003399"); !ok || got == "#003399" {
		t.Fatalf("dark blue text should lift, got %q ok=%v", got, ok)
	}
	if got, ok := adaptDarkTextColor("#e0e0e0"); ok || got != "#e0e0e0" {
		t.Fatalf("light text should stay intact, got %q ok=%v", got, ok)
	}

	// 浅色边框柔化，深色边框不变
	if got, ok := adaptDarkBorderColor("#dddddd"); !ok || got != "#2c2f38" {
		t.Fatalf("light gray border should soften to #2c2f38, got %q ok=%v", got, ok)
	}
	if got, ok := adaptDarkBorderColor("#cce5ff"); !ok || got == "#cce5ff" {
		t.Fatalf("pale colored border should soften, got %q ok=%v", got, ok)
	}
	if got, ok := adaptDarkBorderColor("#222222"); ok || got != "#222222" {
		t.Fatalf("dark border should stay intact, got %q ok=%v", got, ok)
	}
}

func TestAdaptStyleDeclUnicodeImportantAndCSSScanner(t *testing.T) {
	// Unicode İ (U+0130) 在 strings.ToLower 中字节长度膨胀（12 个 İ 膨胀 12 字节 > len("!important")），
	// 不得引发切片越界 panic，且颜色替换与 !important 保留均须准确。
	prefix := strings.Repeat("İ", 12)
	got := adaptStyleDeclForDark("background", prefix+" #ffffff !IMPORTANT")
	want := prefix + " #131417 !important"
	if got != want {
		t.Fatalf("unicode important decl mismatch: got %q, want %q", got, want)
	}
	if got := adaptStyleDeclForDark("background-color", "#ffffff !Important"); got != "#131417 !important" {
		t.Fatalf("expected !important preserved, got %q", got)
	}
	if got := adaptStyleDeclForDark("border", "1px solid #e5e5e5 !important"); !strings.Contains(got, "#2c2f38") || !strings.HasSuffix(got, "!important") {
		t.Fatalf("expected shorthand border adapted, got %q", got)
	}
	if got := adaptStyleDeclForDark("background", "url(a.png) no-repeat #ffffff"); !strings.Contains(got, "#131417") {
		t.Fatalf("expected shorthand background token adapted, got %q", got)
	}

	// 行内样式词法扫描：引号内分号、注释内分号均不破坏声明
	inline := `font-family: "A;B" /* ignore;semi */; background-color: white; color: #111; border-top: 1px solid #ddd`
	adaptedInline := adaptInlineStyleForDark(inline)
	if !strings.Contains(adaptedInline, `"A;B"`) {
		t.Fatalf("quoted semicolon was split incorrectly: %q", adaptedInline)
	}
	if !strings.Contains(adaptedInline, "background-color: #131417") {
		t.Fatalf("white background not adapted in inline style: %q", adaptedInline)
	}
	if strings.Contains(adaptedInline, "color: #111") {
		t.Fatalf("dark text not lifted in inline style: %q", adaptedInline)
	}

	// 端到端 SanitizeHTML 深色模式下，含注释的行内样式经清洗后也能正确反转颜色（避免命中 wrapDocument 的 body 背景 #131417）
	san := SanitizeHTML(`<div style="/* color: #000; */ background-color: white; color: #000">hi</div>`, SanitizeOptions{DarkMode: true})
	if !strings.Contains(san.Document, "background-color: #131417") ||
		strings.Contains(san.Document, "background-color: white") ||
		strings.Contains(san.Document, "color: #000") {
		t.Fatalf("SanitizeHTML DarkMode did not adapt commented inline style: %s", san.Document)
	}

	// 已自带 prefers-color-scheme 的样式块保持原样
	withMQ := `@media (prefers-color-scheme: dark) { body { background: #000; } } body { background: #fff; }`
	if got := adaptCSSBlockForDark(withMQ); got != withMQ {
		t.Fatalf("CSS with prefers-color-scheme should be skipped")
	}

	// @media 嵌套与注释内花括号正确处理
	css := `/* { */ @media screen { .card { background: #fff; color: #000; content: "}"; } } .line { border-color: #eee; }`
	adaptedCSS := adaptCSSBlockForDark(css)
	if !strings.Contains(adaptedCSS, "background: #131417") || !strings.Contains(adaptedCSS, "border-color: #2c2f38") {
		t.Fatalf("nested @media CSS not adapted properly: %q", adaptedCSS)
	}

	// 超过 maxDarkCSSBytes 的大块跳过改写，防止阻塞主线程
	oversized := strings.Repeat("a{color:#000}", maxDarkCSSBytes/10)
	if got := adaptCSSBlockForDark(oversized); got != oversized {
		t.Fatal("oversized CSS block should be returned verbatim without rewriting")
	}

	// 恶意大量嵌套 '{' 必须保持 O(N) 快速完成
	malicious := strings.Repeat("{", 60000) + "color:#000}"
	start := time.Now()
	_ = adaptCSSBlockForDark(malicious)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("adaptCSSBlockForDark took too long on pathological braces: %v", elapsed)
	}
}
