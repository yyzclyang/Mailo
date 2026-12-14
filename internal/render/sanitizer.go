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

	xhtml "golang.org/x/net/html"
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

	cssURLRe        = regexp.MustCompile(`(?i)url\s*\([^)]*\)`)
	cssImportRe     = regexp.MustCompile(`(?i)@import\b[^;]*;?`)
	cssExpressionRe = regexp.MustCompile(`(?i)(expression\s*\(|javascript\s*:|vbscript\s*:|-moz-binding|behavior\s*:)`)
)

// NormalizeCID normalizes a Content-ID header or cid: reference.
func NormalizeCID(cid string) string {
	s := strings.TrimSpace(cid)
	s = strings.TrimPrefix(s, "cid:")
	s = strings.TrimPrefix(s, "CID:")
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "<")
	s = strings.TrimSuffix(s, ">")
	if unescaped, err := url.QueryUnescape(s); err == nil {
		s = unescaped
	}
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
		return u.Host != ""
	case "mailto":
		return u.Opaque != "" || u.Path != ""
	default:
		return false
	}
}

// SanitizeFilename removes directory traversal and unsafe characters from an attachment filename.
func SanitizeFilename(name string) string {
	s := strings.ReplaceAll(strings.TrimSpace(name), `\`, "/")
	s = path.Base("/" + s)
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '/' || r == ':' {
			return -1
		}
		return r
	}, s)
	s = strings.Trim(s, ". ")
	if s == "" || s == "." || s == ".." {
		return "attachment"
	}
	return s
}

// SanitizeHTML cleans untrusted email HTML, removes scripts/forms/iframes/redirects/
// dangerous links/external resource references, rewrites allowed cid: and pre-fetched
// remote images to token-scoped mailo-msg:// URLs, and wraps the output with a strict CSP.
func SanitizeHTML(rawHTML string, opts SanitizeOptions) SanitizeResult {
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
	// then sanitize the body subtree.
	var collectStyles func(*xhtml.Node)
	collectStyles = func(n *xhtml.Node) {
		if n.Type == xhtml.ElementNode && strings.EqualFold(n.Data, "style") {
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
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			collectStyles(c)
		}
	}
	collectStyles(doc)

	body := findElement(doc, "body")
	if body == nil {
		body = doc
	}

	var plainBuf strings.Builder
	var sanitizeNode func(*xhtml.Node) *xhtml.Node
	sanitizeNode = func(n *xhtml.Node) *xhtml.Node {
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
					if child := sanitizeNode(c); child != nil {
						frag.AppendChild(child)
					}
				}
				return frag
			}

			out := &xhtml.Node{Type: xhtml.ElementNode, Data: tag}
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

			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if child := sanitizeNode(c); child != nil {
					out.AppendChild(child)
				}
			}
			return out

		case xhtml.DocumentNode:
			out := &xhtml.Node{Type: xhtml.ElementNode, Data: "div"}
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if child := sanitizeNode(c); child != nil {
					out.AppendChild(child)
				}
			}
			return out

		default:
			return nil
		}
	}

	cleanedBody := sanitizeNode(body)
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

func sanitizeCSS(css string) string {
	s := cssImportRe.ReplaceAllString(css, "")
	s = cssURLRe.ReplaceAllString(s, "none")
	s = cssExpressionRe.ReplaceAllString(s, "")
	// Prevent closing </style> breakout inside style blocks.
	s = strings.ReplaceAll(s, "</", "<\\/")
	return strings.TrimSpace(s)
}

func sanitizeInlineStyle(style string, blockedCount *int, recordRemote func(string)) string {
	// Detect any remote url(http...) inside inline style before stripping.
	for _, match := range cssURLRe.FindAllString(style, -1) {
		inner := strings.TrimSpace(match[strings.IndexByte(match, '(')+1 : len(match)-1])
		inner = strings.Trim(inner, `"' `)
		lower := strings.ToLower(inner)
		if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
			recordRemote(inner)
			*blockedCount++
		}
	}
	s := cssURLRe.ReplaceAllString(style, "none")
	s = cssImportRe.ReplaceAllString(s, "")
	s = cssExpressionRe.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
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
	return fmt.Sprintf(`<!doctype html>
<html>
<head>
<meta charset="utf-8">
<meta name="color-scheme" content="%s">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; img-src mailo-msg:; style-src 'unsafe-inline'; font-src 'none'; script-src 'none'; connect-src 'none'; frame-src 'none'; object-src 'none'; media-src 'none'; form-action 'none'; base-uri 'none';">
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
  img[data-remote-blocked="1"] {
    display: inline-block;
    min-width: 18px;
    min-height: 18px;
    border: 1px dashed #9699a3;
    border-radius: 3px;
    background: rgba(150, 153, 163, 0.1);
  }
  pre { white-space: pre-wrap; overflow-x: auto; }
  blockquote {
    margin: 8px 0;
    padding-left: 12px;
    border-left: 3px solid %s;
    opacity: 0.85;
  }
  a { color: %s; }
  a[data-blocked-href="1"] { color: inherit; text-decoration: line-through; cursor: not-allowed; }
</style>
</head>
<body>%s</body>
</html>`, scheme, scheme, bg, fg, quoteBorder, linkCol, innerHTML)
}

func findElement(n *xhtml.Node, tag string) *xhtml.Node {
	if n.Type == xhtml.ElementNode && strings.EqualFold(n.Data, tag) {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if found := findElement(c, tag); found != nil {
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
