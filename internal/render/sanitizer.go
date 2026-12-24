package render

import (
	"bytes"
	"fmt"
	"html"
	"net/url"
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	xhtml "golang.org/x/net/html"
)

const (
	maxSanitizeHTMLBytes = 4 * 1024 * 1024 // 单封 HTML 净化输入上限，防止超大正文 OOM/卡顿
	maxSanitizeDOMDepth  = 256             // DOM 最大递归深度，防止恶意深度嵌套导致栈溢出
	maxFilenameBytes     = 200             // 附件名 UTF-8 字节上限（低于 macOS NAME_MAX=255）
)

// SanitizeOptions controls HTML email sanitization and resource rewriting.
type SanitizeOptions struct {
	// Token is the per-render secret host used in mailo-msg://<token>/... URLs.
	Token string
	// InlineCIDs is the set of Content-ID values (lowercased, angle brackets stripped)
	// present in THIS email.
	InlineCIDs map[string]bool
	// RemoteImageMap maps an authorized remote image URL to its local token-scoped
	// mailo-msg://<token>/remote/<id> URL. Empty when remote images are blocked.
	RemoteImageMap map[string]string
	// LightBackground forces a light paper background even in dark mode when true.
	LightBackground bool
	// DarkMode indicates the host app is currently in dark appearance.
	DarkMode bool
}

// SanitizeResult holds the sanitized HTML document and metadata discovered during cleaning.
type SanitizeResult struct {
	// Document is a complete, CSP-hardened HTML document safe to load in an Untrusted WebView.
	Document string
	// PlainText is the extracted plain text (tags/styles stripped) for snippets and search.
	PlainText string
	// RemoteImageURLs lists distinct blocked or discovered remote http(s) image URLs.
	RemoteImageURLs []string
	// BlockedRemoteCount is the number of remote image references currently blocked.
	BlockedRemoteCount int
}

var (
	droppedSubtreeTags = map[string]bool{
		"script":   true,
		"iframe":   true,
		"frame":    true,
		"frameset": true,
		"object":   true,
		"embed":    true,
		"applet":   true,
		"svg":      true,
		"math":     true,
		"form":     true,
		"input":    true,
		"button":   true,
		"select":   true,
		"textarea": true,
		"option":   true,
		"optgroup": true,
		"datalist": true,
		"audio":    true,
		"video":    true,
		"source":   true,
		"track":    true,
		"canvas":   true,
		"noscript": true,
		"template": true,
		"link":     true,
		"meta":     true,
		"base":     true,
		"title":    true,
		"head":     true,
	}

	allowedTags = map[string]bool{
		"a": true, "abbr": true, "address": true, "article": true, "aside": true,
		"b": true, "bdi": true, "bdo": true, "blockquote": true, "body": true, "br": true,
		"caption": true, "center": true, "cite": true, "code": true, "col": true, "colgroup": true,
		"dd": true, "del": true, "details": true, "dfn": true, "div": true, "dl": true, "dt": true,
		"em": true, "figcaption": true, "figure": true, "font": true, "footer": true,
		"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true, "header": true, "hr": true,
		"html": true, "i": true, "img": true, "ins": true, "kbd": true,
		"li": true, "main": true, "mark": true, "nav": true, "ol": true, "p": true, "pre": true,
		"q": true, "s": true, "samp": true, "section": true, "small": true, "span": true, "strike": true,
		"strong": true, "sub": true, "summary": true, "sup": true,
		"table": true, "tbody": true, "td": true, "tfoot": true, "th": true, "thead": true, "time": true, "tr": true,
		"u": true, "ul": true, "wbr": true,
	}

	allowedAttrs = map[string]bool{
		"align": true, "alt": true, "bgcolor": true, "border": true,
		"cellpadding": true, "cellspacing": true, "class": true, "color": true,
		"colspan": true, "dir": true, "face": true, "height": true, "id": true,
		"lang": true, "rowspan": true, "size": true, "style": true, "title": true,
		"valign": true, "width": true,
		// Handled specially: href, src, background
	}

	cssURLRe        = regexp.MustCompile(`(?i)\burl\s*\([^)]*\)?`)
	cssImageSetRe   = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_-])(?:-webkit-)?image-set\s*\([^)]*\)?`)
	cssSrcFuncRe    = regexp.MustCompile(`(?i)\bsrc\s*\([^)]*\)?`)
	cssImportRe     = regexp.MustCompile(`(?i)@import\b[^;]*;?`)
	cssFontFaceRe   = regexp.MustCompile(`(?i)@font-face\s*\{[^}]*\}?`)
	cssExpressionRe = regexp.MustCompile(`(?i)(expression\s*\(|javascript\s*:|vbscript\s*:|-moz-binding|behavior\s*:)`)
	cssPosFixedRe   = regexp.MustCompile(`(?i)\bposition\s*:\s*fixed\b`)
	cssCommentRe    = regexp.MustCompile(`/\*[\s\S]*?(?:\*/|$)`)
)

// NormalizeCID normalizes a cid: URL reference (performing single PathUnescape if percent-encoded).
func NormalizeCID(cid string) string {
	s := strings.TrimSpace(cid)
	if len(s) >= 4 && strings.EqualFold(s[:4], "cid:") {
		s = s[4:]
	}
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "<")
	s = strings.TrimSuffix(s, ">")
	// 仅对 HTML 中的 cid: URL 引用做一次 PathUnescape，避免把合法 '+' 误转为空格。
	if strings.Contains(s, "%") {
		if unescaped, err := url.PathUnescape(s); err == nil {
			s = unescaped
		}
	}
	return strings.ToLower(strings.TrimSpace(s))
}

// NormalizeCIDHeader normalizes a MIME Content-ID header or an already URL-decoded path
// without running URL unescape again (preventing double-decoding of literal %xx sequences).
func NormalizeCIDHeader(cid string) string {
	s := strings.TrimSpace(cid)
	if len(s) >= 4 && strings.EqualFold(s[:4], "cid:") {
		s = s[4:]
	}
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "<")
	s = strings.TrimSuffix(s, ">")
	return strings.ToLower(strings.TrimSpace(s))
}

// IsAllowedExternalLink reports whether rawURL is a safe external link that may be
// handed to the system browser upon explicit user click.
func IsAllowedExternalLink(rawURL string) bool {
	s := strings.TrimSpace(rawURL)
	if s == "" {
		return false
	}
	// Reject control characters or whitespace tricks like "java\tscript:".
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return u.Hostname() != ""
	case "mailto":
		return u.Opaque != "" || u.Path != ""
	default:
		return false
	}
}

// SanitizeFilename removes directory traversal, Bidi spoofing controls, and unsafe characters from an attachment filename.
func SanitizeFilename(name string) string {
	s := strings.ReplaceAll(strings.TrimSpace(name), `\`, "/")
	s = path.Base("/" + s)
	s = strings.Map(func(r rune) rune {
		// 过滤路径分隔符、C0/C1 控制字符以及全部 Unicode 格式字符（含 RTLO U+202E 与零宽字符）。
		if r < 0x20 || r == 0x7f || r == '/' || r == ':' || unicode.IsControl(r) || unicode.In(r, unicode.Cf) {
			return -1
		}
		return r
	}, s)
	s = strings.Trim(s, ". ")
	if s == "" || s == "." || s == ".." {
		return "attachment"
	}
	if len(s) > maxFilenameBytes {
		s = truncateFilenameUTF8(s, maxFilenameBytes)
	}
	return s
}

func truncateFilenameUTF8(name string, maxBytes int) string {
	ext := path.Ext(name)
	if len(ext) > 32 || len(ext) >= maxBytes {
		ext = ""
	}
	stem := name[:len(name)-len(ext)]
	budget := maxBytes - len(ext)
	var b strings.Builder
	b.Grow(maxBytes)
	for _, r := range stem {
		rl := utf8.RuneLen(r)
		if rl < 0 || b.Len()+rl > budget {
			break
		}
		b.WriteRune(r)
	}
	res := strings.TrimRight(b.String(), ". ") + ext
	if res == "" || res == "." || res == ".." {
		return "attachment"
	}
	return res
}

// SanitizeHTML cleans untrusted email HTML, removes scripts/forms/iframes/redirects/
// dangerous links/external resource references, rewrites allowed cid: and pre-fetched
// remote images to token-scoped mailo-msg:// URLs, and wraps the output with a strict CSP.
func SanitizeHTML(rawHTML string, opts SanitizeOptions) SanitizeResult {
	if len(rawHTML) > maxSanitizeHTMLBytes {
		// 仅在截断点最多回退 3 字节以对齐多字节 UTF-8 字符起点，避免非法字节触发 O(N^2) 扫描。
		cut := maxSanitizeHTMLBytes
		for cut > 0 && cut > maxSanitizeHTMLBytes-utf8.UTFMax && !utf8.RuneStart(rawHTML[cut]) {
			cut--
		}
		rawHTML = rawHTML[:cut]
	}
	doc, err := xhtml.Parse(strings.NewReader(rawHTML))
	if err != nil {
		escaped := html.EscapeString(rawHTML)
		return SanitizeResult{
			Document:  wrapDocument("<pre>"+escaped+"</pre>", opts),
			PlainText: strings.TrimSpace(rawHTML),
		}
	}

	var styles []string
	var remoteSeen = map[string]bool{}
	var remoteList []string
	blockedCount := 0

	recordRemote := func(u string) {
		if !remoteSeen[u] {
			remoteSeen[u] = true
			remoteList = append(remoteList, u)
		}
	}

	applyDark := opts.DarkMode && !opts.LightBackground

	// Collect safe <style> blocks first (stripped of @import/url()/expression),
	// skipping dropped subtrees (svg/math/template/noscript 等) and enforcing depth cap.
	var collectStyles func(*xhtml.Node, int)
	collectStyles = func(n *xhtml.Node, depth int) {
		if depth > maxSanitizeDOMDepth {
			return
		}
		if n.Type == xhtml.ElementNode {
			tag := strings.ToLower(n.Data)
			if tag == "style" {
				var sb strings.Builder
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					if c.Type == xhtml.TextNode {
						sb.WriteString(c.Data)
					}
				}
				if cleaned := sanitizeCSS(sb.String()); cleaned != "" {
					if applyDark {
						cleaned = adaptCSSBlockForDark(cleaned)
					}
					styles = append(styles, cleaned)
				}
				return
			}
			// head 内的 <style> 允许保留，其余被丢弃子树内的样式块一律剪枝跳过。
			if tag != "head" && droppedSubtreeTags[tag] {
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			collectStyles(c, depth+1)
		}
	}
	collectStyles(doc, 0)

	body := findElement(doc, "body", 0)
	if body == nil {
		body = doc
	}

	var plainBuf strings.Builder
	var sanitizeNode func(*xhtml.Node, int) *xhtml.Node
	sanitizeNode = func(n *xhtml.Node, depth int) *xhtml.Node {
		if depth > maxSanitizeDOMDepth {
			return nil
		}
		switch n.Type {
		case xhtml.TextNode:
			if t := n.Data; t != "" {
				plainBuf.WriteString(t)
			}
			return &xhtml.Node{Type: xhtml.TextNode, Data: n.Data}

		case xhtml.ElementNode:
			tag := strings.ToLower(n.Data)
			if tag == "style" || droppedSubtreeTags[tag] {
				return nil
			}
			if tag == "br" || tag == "p" || tag == "div" || tag == "tr" || tag == "li" ||
				(len(tag) == 2 && tag[0] == 'h' && tag[1] >= '1' && tag[1] <= '6') {
				plainBuf.WriteByte('\n')
			}

			// Unknown tags: unwrap children instead of dropping readable text.
			if !allowedTags[tag] {
				frag := &xhtml.Node{Type: xhtml.ElementNode, Data: "span"}
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					if child := sanitizeNode(c, depth+1); child != nil {
						frag.AppendChild(child)
					}
				}
				return frag
			}

			out := &xhtml.Node{Type: xhtml.ElementNode, Data: tag}
			// <body> 自身属性不会被渲染到最终 innerHTML，避免把不可渲染的 body 属性计入远图拦截计数。
			if tag != "body" {
				for _, a := range n.Attr {
					key := strings.ToLower(strings.TrimSpace(a.Key))
					val := strings.TrimSpace(a.Val)
					if strings.HasPrefix(key, "on") || key == "download" || key == "target" || key == "srcset" || key == "ping" || key == "formaction" {
						continue
					}

					switch key {
					case "href":
						if tag != "a" {
							continue
						}
						if strings.HasPrefix(val, "#") {
							out.Attr = append(out.Attr, xhtml.Attribute{Key: "href", Val: val})
						} else if IsAllowedExternalLink(val) {
							out.Attr = append(out.Attr, xhtml.Attribute{Key: "href", Val: val})
							out.Attr = append(out.Attr, xhtml.Attribute{Key: "rel", Val: "noopener noreferrer"})
						} else {
							out.Attr = append(out.Attr, xhtml.Attribute{Key: "data-blocked-href", Val: "1"})
						}

					case "src":
						if tag != "img" {
							continue
						}
						rewritten, isBlocked := rewriteImageURL(val, opts, recordRemote)
						if rewritten != "" {
							out.Attr = append(out.Attr, xhtml.Attribute{Key: "src", Val: rewritten})
						} else if isBlocked {
							blockedCount++
							out.Attr = append(out.Attr, xhtml.Attribute{Key: "data-remote-blocked", Val: "1"})
						}

					case "background":
						rewritten, isBlocked := rewriteImageURL(val, opts, recordRemote)
						if rewritten != "" {
							out.Attr = append(out.Attr, xhtml.Attribute{Key: "background", Val: rewritten})
						} else if isBlocked {
							blockedCount++
						}

					case "style":
						cleaned := sanitizeInlineStyle(val, &blockedCount, recordRemote)
						if applyDark && cleaned != "" {
							cleaned = adaptInlineStyleForDark(cleaned)
						}
						if cleaned != "" {
							out.Attr = append(out.Attr, xhtml.Attribute{Key: "style", Val: cleaned})
						}

					case "bgcolor":
						if applyDark {
							if adapted, ok := adaptDarkBgColor(val); ok {
								val = adapted
							}
						}
						out.Attr = append(out.Attr, xhtml.Attribute{Key: "bgcolor", Val: val})

					case "color":
						if applyDark {
							if adapted, ok := adaptDarkTextColor(val); ok {
								val = adapted
							}
						}
						out.Attr = append(out.Attr, xhtml.Attribute{Key: "color", Val: val})

					default:
						if allowedAttrs[key] {
							out.Attr = append(out.Attr, xhtml.Attribute{Key: key, Val: val})
						}
					}
				}
			}

			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if child := sanitizeNode(c, depth+1); child != nil {
					out.AppendChild(child)
				}
			}
			return out

		case xhtml.DocumentNode:
			out := &xhtml.Node{Type: xhtml.ElementNode, Data: "div"}
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if child := sanitizeNode(c, depth+1); child != nil {
					out.AppendChild(child)
				}
			}
			return out

		default:
			return nil
		}
	}

	cleanedBody := sanitizeNode(body, 0)
	var bodyHTML bytes.Buffer
	if cleanedBody != nil {
		for c := cleanedBody.FirstChild; c != nil; c = c.NextSibling {
			_ = xhtml.Render(&bodyHTML, c)
		}
	}

	var styleBlock string
	if len(styles) > 0 {
		styleBlock = "<style>\n" + strings.Join(styles, "\n") + "\n</style>\n"
	}

	return SanitizeResult{
		Document:           wrapDocument(styleBlock+bodyHTML.String(), opts),
		PlainText:          normalizePlainText(plainBuf.String()),
		RemoteImageURLs:    remoteList,
		BlockedRemoteCount: blockedCount,
	}
}

func rewriteImageURL(raw string, opts SanitizeOptions, recordRemote func(string)) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "cid:") {
		cid := NormalizeCID(s)
		if cid != "" && opts.Token != "" && opts.InlineCIDs[cid] {
			return fmt.Sprintf("mailo-msg://%s/cid/%s", opts.Token, url.PathEscape(cid)), false
		}
		return "", false
	}
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		recordRemote(s)
		if opts.RemoteImageMap != nil {
			if localURL, ok := opts.RemoteImageMap[s]; ok && localURL != "" {
				return localURL, false
			}
		}
		return "", true
	}
	// Block file:, javascript:, data: (including data:image/svg+xml), and any other scheme.
	return "", false
}

// decodeCSSEscapes 解码 CSS 反斜杠转义（含十六进制转义）并剥离注释（含未闭合尾部注释）。
// 仅用于剥除潜在的混淆转义；调用方在循环中调用至完全收敛以防 \5c 75 rl(...) 或 \2f *...*\2f 复活绕过。
func decodeCSSEscapes(raw string) string {
	s := cssCommentRe.ReplaceAllString(raw, "")
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		if isHexByte(s[i]) {
			var code rune
			digits := 0
			for i < len(s) && digits < 6 && isHexByte(s[i]) {
				code = code*16 + hexVal(s[i])
				i++
				digits++
			}
			// CSS 规范：十六进制转义后可选单个空白符作为分隔符。
			if i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n' || s[i] == '\f') {
				if s[i] == '\r' && i+1 < len(s) && s[i+1] == '\n' {
					i++
				}
			} else {
				i--
			}
			if code > 0 && code <= unicode.MaxRune && !unicode.IsControl(code) {
				b.WriteRune(code)
			}
			continue
		}
		if s[i] == '\n' || s[i] == '\r' {
			continue
		}
		// 保留反斜杠后面的非十六进制普通转义仅在不会构成引号/反斜杠复活时输出原字符；
		// 对 '\\' 或引号直接丢弃，防止 \5c 复活或 content: "\\" 吃掉后续闭合引号。
		if s[i] == '\\' || s[i] == '"' || s[i] == '\'' {
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isHexByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func hexVal(c byte) rune {
	switch {
	case c >= '0' && c <= '9':
		return rune(c - '0')
	case c >= 'a' && c <= 'f':
		return rune(c - 'a' + 10)
	default:
		return rune(c - 'A' + 10)
	}
}

func normalizeCSSForScan(raw string) (string, bool) {
	s := raw
	for range 8 {
		next := decodeCSSEscapes(s)
		if next == s {
			return s, true
		}
		s = next
	}
	return "", false
}

func stripDangerousCSS(raw string) string {
	s := raw
	// 循环清洗注释、反斜杠转义与危险规则直至收敛；若 8 轮仍未收敛（恶意多层拼装），直接整段丢弃。
	converged := false
	for range 8 {
		prev := s
		s = decodeCSSEscapes(s)
		s = cssFontFaceRe.ReplaceAllString(s, "")
		s = cssImportRe.ReplaceAllString(s, "")
		s = cssURLRe.ReplaceAllString(s, "none")
		s = cssImageSetRe.ReplaceAllStringFunc(s, func(m string) string {
			if len(m) > 0 && (m[0] == ' ' || m[0] == ':' || m[0] == ',' || m[0] == ';') {
				return m[:1] + "none"
			}
			return "none"
		})
		s = cssSrcFuncRe.ReplaceAllString(s, "none")
		s = cssExpressionRe.ReplaceAllString(s, "")
		s = cssPosFixedRe.ReplaceAllString(s, "position: static")
		if s == prev {
			converged = true
			break
		}
	}
	if !converged {
		return ""
	}
	return s
}

func sanitizeCSS(css string) string {
	s := stripDangerousCSS(css)
	// Prevent closing </style> breakout inside style blocks.
	s = strings.ReplaceAll(s, "</", "<\\/")
	return strings.TrimSpace(s)
}

func sanitizeInlineStyle(style string, blockedCount *int, recordRemote func(string)) string {
	normalized, ok := normalizeCSSForScan(style)
	if !ok {
		return ""
	}
	// Detect any remote url(http...) inside inline style before stripping.
	for _, match := range cssURLRe.FindAllString(normalized, -1) {
		openIdx := strings.IndexByte(match, '(')
		if openIdx < 0 {
			continue
		}
		inner := match[openIdx+1:]
		inner = strings.TrimSuffix(inner, ")")
		inner = strings.Trim(strings.TrimSpace(inner), `"' `)
		lower := strings.ToLower(inner)
		if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
			recordRemote(inner)
			*blockedCount++
		}
	}
	return strings.TrimSpace(stripDangerousCSS(normalized))
}

func wrapDocument(innerHTML string, opts SanitizeOptions) string {
	bg := "#ffffff"
	fg := "#1c1d21"
	linkCol := "#456fe8"
	quoteBorder := "#d0d3da"
	scheme := "light"
	if opts.DarkMode && !opts.LightBackground {
		bg = "#131417"
		fg = "#f0f1f4"
		linkCol = "#7aa2ff"
		quoteBorder = "#323640"
		scheme = "dark"
	}
	imgSrc := "mailo-msg:"
	if tok := strings.TrimSpace(opts.Token); tok != "" {
		imgSrc = "mailo-msg://" + tok
	}
	return fmt.Sprintf(`<!doctype html>
<html>
<head>
<meta charset="utf-8">
<meta name="color-scheme" content="%s">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; img-src %s; style-src 'unsafe-inline'; font-src 'none'; script-src 'none'; connect-src 'none'; frame-src 'none'; object-src 'none'; media-src 'none'; form-action 'none'; base-uri 'none';">
<style>
  :root { color-scheme: %s; }
  html, body {
    margin: 0;
    padding: 0;
    background: %s;
    color: %s;
    font-family: -apple-system, BlinkMacSystemFont, "PingFang SC", "Helvetica Neue", sans-serif;
    font-size: 14px;
    line-height: 1.65;
    word-wrap: break-word;
    overflow-wrap: anywhere;
  }
  body {
    padding: 16px 24px 32px 24px;
    box-sizing: border-box;
  }
  img { max-width: 100%%; height: auto; }
  pre { white-space: pre-wrap; overflow-x: auto; }
  blockquote {
    margin: 8px 0;
    padding-left: 12px;
    border-left: 3px solid %s;
    opacity: 0.85;
  }
  a { color: %s; }
</style>
</head>
<body>%s<style>
  img[data-remote-blocked="1"] {
    display: inline-block !important;
    min-width: 18px !important;
    min-height: 18px !important;
    border: 1px dashed #9699a3 !important;
    border-radius: 3px !important;
    background: rgba(150, 153, 163, 0.1) !important;
  }
  a[data-blocked-href="1"] {
    color: inherit !important;
    text-decoration: line-through !important;
    cursor: not-allowed !important;
  }
</style></body>
</html>`, scheme, imgSrc, scheme, bg, fg, quoteBorder, linkCol, innerHTML)
}

func findElement(n *xhtml.Node, tag string, depth int) *xhtml.Node {
	if depth > maxSanitizeDOMDepth {
		return nil
	}
	if n.Type == xhtml.ElementNode && strings.EqualFold(n.Data, tag) {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if found := findElement(c, tag, depth+1); found != nil {
			return found
		}
	}
	return nil
}

func normalizePlainText(s string) string {
	var b strings.Builder
	lastSpace := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		b.WriteRune(r)
		lastSpace = false
	}
	return strings.TrimSpace(b.String())
}
