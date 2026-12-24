package render

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

var (
	hexColorRe      = regexp.MustCompile(`(?i)^#([0-9a-f]{3}|[0-9a-f]{4}|[0-9a-f]{6}|[0-9a-f]{8})$`)
	rgbColorRe      = regexp.MustCompile(`(?i)^rgba?\(\s*([0-9.]+%?)\s*[,\s]\s*([0-9.]+%?)\s*[,\s]\s*([0-9.]+%?)(?:\s*[,/]\s*([0-9.]+%?))?\s*\)$`)
	cssColorTokenRe = regexp.MustCompile(`(?i)(#[0-9a-f]{3,8}\b|rgba?\([^)]*\)|\b(?:white|black|snow|ivory|ghostwhite|whitesmoke|linen|aliceblue|beige|cornsilk|floralwhite|honeydew|lavenderblush|mintcream|oldlace|seashell|gainsboro|lightgray|lightgrey|silver|darkgray|darkgrey|gray|grey|dimgray|dimgrey|darkslategray|darkslategrey|charcoal|navy|midnightblue|darkblue|maroon|darkgreen)\b)`)
)

type rgbColor struct {
	r, g, b float64 // 0..1
	a       float64 // 0..1
	hasA    bool
}

var namedColors = map[string][3]uint8{
	"white":         {0xff, 0xff, 0xff},
	"snow":          {0xff, 0xfa, 0xfa},
	"ivory":         {0xff, 0xff, 0xf0},
	"ghostwhite":    {0xf8, 0xf8, 0xff},
	"whitesmoke":    {0xf5, 0xf5, 0xf5},
	"linen":         {0xfa, 0xf0, 0xe6},
	"aliceblue":     {0xf0, 0xf8, 0xff},
	"beige":         {0xf5, 0xf5, 0xdc},
	"cornsilk":      {0xff, 0xf8, 0xdc},
	"floralwhite":   {0xff, 0xfa, 0xf0},
	"honeydew":      {0xf0, 0xff, 0xf0},
	"lavenderblush": {0xff, 0xf0, 0xf5},
	"mintcream":     {0xf5, 0xff, 0xfa},
	"oldlace":       {0xfd, 0xf5, 0xe6},
	"seashell":      {0xff, 0xf5, 0xee},
	"gainsboro":     {0xdc, 0xdc, 0xdc},
	"lightgray":     {0xd3, 0xd3, 0xd3},
	"lightgrey":     {0xd3, 0xd3, 0xd3},
	"silver":        {0xc0, 0xc0, 0xc0},
	"darkgray":      {0xa9, 0xa9, 0xa9},
	"darkgrey":      {0xa9, 0xa9, 0xa9},
	"gray":          {0x80, 0x80, 0x80},
	"grey":          {0x80, 0x80, 0x80},
	"dimgray":       {0x69, 0x69, 0x69},
	"dimgrey":       {0x69, 0x69, 0x69},
	"darkslategray": {0x2f, 0x4f, 0x4f},
	"darkslategrey": {0x2f, 0x4f, 0x4f},
	"black":         {0x00, 0x00, 0x00},
	"navy":          {0x00, 0x00, 0x80},
	"midnightblue":  {0x19, 0x19, 0x70},
	"darkblue":      {0x00, 0x00, 0x8b},
	"maroon":        {0x80, 0x00, 0x00},
	"darkgreen":     {0x00, 0x64, 0x00},
}

func parseCSSColor(raw string) (rgbColor, bool) {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" || s == "transparent" || s == "inherit" || s == "initial" || s == "currentcolor" || s == "none" {
		return rgbColor{}, false
	}
	if named, ok := namedColors[s]; ok {
		return rgbColor{
			r: float64(named[0]) / 255.0,
			g: float64(named[1]) / 255.0,
			b: float64(named[2]) / 255.0,
			a: 1,
		}, true
	}
	if m := hexColorRe.FindStringSubmatch(s); m != nil {
		h := m[1]
		switch len(h) {
		case 3, 4:
			r, _ := strconv.ParseUint(strings.Repeat(h[0:1], 2), 16, 8)
			g, _ := strconv.ParseUint(strings.Repeat(h[1:2], 2), 16, 8)
			b, _ := strconv.ParseUint(strings.Repeat(h[2:3], 2), 16, 8)
			c := rgbColor{r: float64(r) / 255.0, g: float64(g) / 255.0, b: float64(b) / 255.0, a: 1}
			if len(h) == 4 {
				a, _ := strconv.ParseUint(strings.Repeat(h[3:4], 2), 16, 8)
				c.a = float64(a) / 255.0
				c.hasA = true
			}
			return c, true
		case 6, 8:
			r, _ := strconv.ParseUint(h[0:2], 16, 8)
			g, _ := strconv.ParseUint(h[2:4], 16, 8)
			b, _ := strconv.ParseUint(h[4:6], 16, 8)
			c := rgbColor{r: float64(r) / 255.0, g: float64(g) / 255.0, b: float64(b) / 255.0, a: 1}
			if len(h) == 8 {
				a, _ := strconv.ParseUint(h[6:8], 16, 8)
				c.a = float64(a) / 255.0
				c.hasA = true
			}
			return c, true
		}
	}
	if m := rgbColorRe.FindStringSubmatch(s); m != nil {
		parseComp := func(tok string) (float64, bool) {
			if strings.HasSuffix(tok, "%") {
				v, err := strconv.ParseFloat(strings.TrimSuffix(tok, "%"), 64)
				if err != nil {
					return 0, false
				}
				return clamp01(v / 100.0), true
			}
			v, err := strconv.ParseFloat(tok, 64)
			if err != nil {
				return 0, false
			}
			return clamp01(v / 255.0), true
		}
		r, ok1 := parseComp(m[1])
		g, ok2 := parseComp(m[2])
		b, ok3 := parseComp(m[3])
		if !ok1 || !ok2 || !ok3 {
			return rgbColor{}, false
		}
		c := rgbColor{r: r, g: g, b: b, a: 1}
		if m[4] != "" {
			tok := m[4]
			if strings.HasSuffix(tok, "%") {
				if v, err := strconv.ParseFloat(strings.TrimSuffix(tok, "%"), 64); err == nil {
					c.a = clamp01(v / 100.0)
					c.hasA = true
				}
			} else if v, err := strconv.ParseFloat(tok, 64); err == nil {
				c.a = clamp01(v)
				c.hasA = true
			}
		}
		return c, true
	}
	return rgbColor{}, false
}

func (c rgbColor) formatCSS() string {
	r := uint8(math.Round(clamp01(c.r) * 255))
	g := uint8(math.Round(clamp01(c.g) * 255))
	b := uint8(math.Round(clamp01(c.b) * 255))
	if c.hasA && c.a < 0.999 {
		return fmt.Sprintf("rgba(%d, %d, %d, %.3g)", r, g, b, clamp01(c.a))
	}
	return fmt.Sprintf("#%02x%02x%02x", r, g, b)
}

func (c rgbColor) toHSL() (h, s, l float64) {
	mx := math.Max(c.r, math.Max(c.g, c.b))
	mn := math.Min(c.r, math.Min(c.g, c.b))
	l = (mx + mn) / 2
	if mx == mn {
		return 0, 0, l
	}
	d := mx - mn
	if l > 0.5 {
		s = d / (2 - mx - mn)
	} else {
		s = d / (mx + mn)
	}
	switch mx {
	case c.r:
		h = (c.g - c.b) / d
		if c.g < c.b {
			h += 6
		}
	case c.g:
		h = (c.b-c.r)/d + 2
	default:
		h = (c.r-c.g)/d + 4
	}
	h /= 6
	return h, s, l
}

func hslToRGB(h, s, l, a float64, hasA bool) rgbColor {
	if s == 0 {
		return rgbColor{r: l, g: l, b: l, a: a, hasA: hasA}
	}
	var q float64
	if l < 0.5 {
		q = l * (1 + s)
	} else {
		q = l + s - l*s
	}
	p := 2*l - q
	hue2rgb := func(t float64) float64 {
		if t < 0 {
			t++
		}
		if t > 1 {
			t--
		}
		switch {
		case t < 1.0/6.0:
			return p + (q-p)*6*t
		case t < 0.5:
			return q
		case t < 2.0/3.0:
			return p + (q-p)*(2.0/3.0-t)*6
		default:
			return p
		}
	}
	return rgbColor{
		r:    hue2rgb(h + 1.0/3.0),
		g:    hue2rgb(h),
		b:    hue2rgb(h - 1.0/3.0),
		a:    a,
		hasA: hasA,
	}
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// adaptDarkBgColor converts hardcoded light email backgrounds (white, light grays, pale banners)
// into obsidian dark surfaces while preserving saturated brand CTA button colors.
func adaptDarkBgColor(raw string) (string, bool) {
	c, ok := parseCSSColor(raw)
	if !ok || (c.hasA && c.a < 0.08) {
		return raw, false
	}
	h, s, l := c.toHSL()
	// Keep dark surfaces and vibrant mid-tone brand CTA buttons (e.g. #1677ff, #007aff, #10b981, #e11d48) intact.
	if l <= 0.45 || (s > 0.45 && l <= 0.68) {
		return raw, false
	}
	// Pure/near white -> Mailo's obsidian card surface (#131417).
	if s < 0.12 && l >= 0.98 {
		return rgbColor{r: 0x13 / 255.0, g: 0x14 / 255.0, b: 0x17 / 255.0, a: c.a, hasA: c.hasA}.formatCSS(), true
	}
	// Light neutral gray cards (#f5f5f5, #f8f9fa, #eeeeee) -> elevated dark slate (#1b1d23..#252830).
	if s < 0.14 {
		t := (l - 0.45) / (0.98 - 0.45)
		newL := 0.22 - t*0.10
		return hslToRGB(0.62, 0.08, newL, c.a, c.hasA).formatCSS(), true
	}
	// Pale tinted callouts/banners -> deep muted tinted surface keeping the original hue.
	t := clamp01((l - 0.68) / 0.32)
	newL := 0.23 - t*0.09
	return hslToRGB(h, math.Min(s, 0.42), newL, c.a, c.hasA).formatCSS(), true
}

// adaptDarkTextColor lifts hardcoded dark text (#000, #333, #666, dark navy) to readable
// dark-mode luminance while keeping already-light text and vibrant accents intact.
func adaptDarkTextColor(raw string) (string, bool) {
	c, ok := parseCSSColor(raw)
	if !ok || (c.hasA && c.a < 0.08) {
		return raw, false
	}
	h, s, l := c.toHSL()
	if l >= 0.56 {
		return raw, false
	}
	// Neutral dark text -> crisp soft off-white / muted silver hierarchy.
	if s < 0.16 {
		// Map l in [0.0..0.56] -> light l in [0.93..0.64].
		t := l / 0.56
		newL := 0.93 - t*0.29
		return hslToRGB(0.62, 0.06, newL, c.a, c.hasA).formatCSS(), true
	}
	// Dark colored text (e.g. dark blue links, dark green status, dark red alerts) -> lift luminance, keep hue.
	newL := 0.66 + (0.56-l)*0.16
	return hslToRGB(h, math.Min(math.Max(s, 0.45), 0.85), clamp01(newL), c.a, c.hasA).formatCSS(), true
}

// adaptDarkBorderColor softens harsh light-mode table/card borders into subtle dark-mode hairlines.
func adaptDarkBorderColor(raw string) (string, bool) {
	c, ok := parseCSSColor(raw)
	if !ok || (c.hasA && c.a < 0.08) {
		return raw, false
	}
	h, s, l := c.toHSL()
	if l <= 0.45 {
		return raw, false
	}
	if s < 0.16 {
		return rgbColor{r: 0x2c / 255.0, g: 0x2f / 255.0, b: 0x38 / 255.0, a: c.a, hasA: c.hasA}.formatCSS(), true
	}
	return hslToRGB(h, math.Min(s, 0.45), 0.30, c.a, c.hasA).formatCSS(), true
}

var cssImportantSuffixRe = regexp.MustCompile(`(?i)\s*!\s*important\s*$`)

const maxDarkCSSBytes = 256 * 1024 // 单个 <style> 块暗黑改写上限，避免超大样式阻塞 UI 主线程

func adaptStyleDeclForDark(prop, val string) string {
	important := ""
	cleanVal := strings.TrimSpace(val)
	if loc := cssImportantSuffixRe.FindStringIndex(cleanVal); loc != nil {
		important = " !important"
		cleanVal = strings.TrimSpace(cleanVal[:loc[0]])
	}
	switch strings.ToLower(strings.TrimSpace(prop)) {
	case "color":
		if next, ok := adaptDarkTextColor(cleanVal); ok {
			return next + important
		}
	case "background-color":
		if next, ok := adaptDarkBgColor(cleanVal); ok {
			return next + important
		}
	case "background":
		// Rewrite simple solid color backgrounds or standalone color tokens inside shorthand background.
		if next, ok := adaptDarkBgColor(cleanVal); ok {
			return next + important
		}
		replaced := cssColorTokenRe.ReplaceAllStringFunc(cleanVal, func(tok string) string {
			if next, ok := adaptDarkBgColor(tok); ok {
				return next
			}
			return tok
		})
		if replaced != cleanVal {
			return replaced + important
		}
	case "border-color", "border-top-color", "border-right-color", "border-bottom-color", "border-left-color",
		"border", "border-top", "border-right", "border-bottom", "border-left":
		replaced := cssColorTokenRe.ReplaceAllStringFunc(cleanVal, func(tok string) string {
			if next, ok := adaptDarkBorderColor(tok); ok {
				return next
			}
			return tok
		})
		if replaced != cleanVal {
			return replaced + important
		}
	}
	return val
}

// adaptInlineStyleForDark rewrites color/background/border declarations inside an inline style attribute.
// 按词法单遍切分声明，正确跳过引号字符串与注释。
func adaptInlineStyleForDark(style string) string {
	var out []string
	start := 0
	var quote byte
	for i := 0; i < len(style); i++ {
		ch := style[i]
		if quote != 0 {
			if ch == '\\' && i+1 < len(style) {
				i++
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '\\' && i+1 < len(style) {
			i++
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			continue
		}
		if ch == '/' && i+1 < len(style) && style[i+1] == '*' {
			end := strings.Index(style[i+2:], "*/")
			if end < 0 {
				i = len(style) - 1
				break
			}
			i += 2 + end + 1
			continue
		}
		if ch == ';' {
			if decl := adaptSingleDecl(style[start:i]); decl != "" {
				out = append(out, decl)
			}
			start = i + 1
		}
	}
	if start < len(style) {
		if decl := adaptSingleDecl(style[start:]); decl != "" {
			out = append(out, decl)
		}
	}
	return strings.Join(out, "; ")
}

func adaptSingleDecl(part string) string {
	trimmed := strings.TrimSpace(part)
	if trimmed == "" {
		return ""
	}
	colon := strings.IndexByte(trimmed, ':')
	if colon <= 0 {
		return trimmed
	}
	prop := strings.TrimSpace(trimmed[:colon])
	val := strings.TrimSpace(trimmed[colon+1:])
	return prop + ": " + adaptStyleDeclForDark(prop, val)
}

// adaptCSSBlockForDark adapts hardcoded light colors inside <style> blocks while skipping
// author-authored @media (prefers-color-scheme: dark) blocks.
// 使用单遍 O(N) 词法扫描，防止恶意大量 `{` 退化为 O(N^2) 阻塞 UI 主线程。
func adaptCSSBlockForDark(css string) string {
	if len(css) == 0 || len(css) > maxDarkCSSBytes {
		return css
	}
	// Skip rewriting if the email already defines its own dark-mode media query rules.
	if strings.Contains(strings.ToLower(css), "prefers-color-scheme") {
		return css
	}
	var out strings.Builder
	out.Grow(len(css))

	segStart := 0
	inDeclCandidate := false
	var quote byte

	for i := 0; i < len(css); i++ {
		ch := css[i]
		if quote != 0 {
			if ch == '\\' && i+1 < len(css) {
				i++
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '\\' && i+1 < len(css) {
			i++
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			continue
		}
		if ch == '/' && i+1 < len(css) && css[i+1] == '*' {
			end := strings.Index(css[i+2:], "*/")
			if end < 0 {
				break
			}
			i += 2 + end + 1
			continue
		}
		switch ch {
		case '{':
			// 无论之前是否为候选声明块，遇到嵌套 '{' 都说明前段是选择器或 @media 头部，原样输出。
			out.WriteString(css[segStart : i+1])
			segStart = i + 1
			inDeclCandidate = true
		case '}':
			if inDeclCandidate {
				out.WriteString(adaptInlineStyleForDark(css[segStart:i]))
			} else {
				out.WriteString(css[segStart:i])
			}
			out.WriteByte('}')
			segStart = i + 1
			inDeclCandidate = false
		}
	}
	if segStart < len(css) {
		if inDeclCandidate {
			out.WriteString(adaptInlineStyleForDark(css[segStart:]))
		} else {
			out.WriteString(css[segStart:])
		}
	}
	return out.String()
}
