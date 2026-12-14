package render

import (
	"strings"
	"testing"
)

func TestSanitizeHTMLBlocksScriptsRedirectsExternalAndKeepsOwnCID(t *testing.T) {
	raw := `<html><head>
		<meta http-equiv="refresh" content="0;url=https://evil.example/phish">
		<link rel="stylesheet" href="https://evil.example/track.css">
		<style>
			@import url("https://evil.example/font.css");
			body { background-image: url(https://evil.example/bg.png); }
			.ok { color: #333; }
		</style>
	</head><body>
		<script>window.mygo && window.mygo.call("steal");</script>
		<iframe src="https://evil.example/frame"></iframe>
		<form action="https://evil.example/post"><input name="pw"></form>
		<p onclick="alert(1)" style="background:url('https://evil.example/pixel.gif');color:blue">你好，Mailo</p>
		<img src="cid:banner@mailo">
		<img src="cid:other-email-secret">
		<img src="https://cdn.example.com/photo.jpg">
		<img src="file:///etc/passwd">
		<a href="javascript:alert(1)">js</a>
		<a href="file:///etc/passwd">file</a>
		<a href="https://example.com/docs" target="_blank" download="evil.sh">合法链接</a>
	</body></html>`

	res := SanitizeHTML(raw, SanitizeOptions{
		Token:      "tok123",
		InlineCIDs: map[string]bool{"banner@mailo": true},
	})

	doc := res.Document
	for _, forbidden := range []string{
		"<script", "window.mygo", "<iframe", "<form", "<input",
		"http-equiv=\"refresh\"", "evil.example/track.css", "evil.example/font.css",
		"evil.example/bg.png", "evil.example/pixel.gif", "onclick=",
		"javascript:alert", "file:///etc/passwd", "other-email-secret",
		"cdn.example.com/photo.jpg", "target=\"_blank\"", "download=",
	} {
		if strings.Contains(doc, forbidden) {
			t.Errorf("sanitized document must not contain %q\ndoc:\n%s", forbidden, doc)
		}
	}

	if !strings.Contains(doc, "mailo-msg://tok123/cid/banner@mailo") {
		t.Errorf("expected own cid image to be rewritten with render token\ndoc:\n%s", doc)
	}
	if !strings.Contains(doc, `href="https://example.com/docs"`) {
		t.Errorf("expected safe https link to remain clickable\ndoc:\n%s", doc)
	}
	if !strings.Contains(doc, "default-src 'none'; img-src mailo-msg:") {
		t.Errorf("expected strict CSP in document")
	}
	if res.BlockedRemoteCount < 2 {
		t.Errorf("expected blocked remote resources (img + inline style), got %d", res.BlockedRemoteCount)
	}
	if !strings.Contains(res.PlainText, "你好，Mailo") {
		t.Errorf("expected Chinese plain text extracted, got %q", res.PlainText)
	}
}

func TestIsAllowedExternalLink(t *testing.T) {
	allowed := []string{
		"https://example.com/path?a=1",
		"http://example.com",
		"mailto:test@example.com",
	}
	for _, u := range allowed {
		if !IsAllowedExternalLink(u) {
			t.Errorf("expected %q to be allowed", u)
		}
	}

	blocked := []string{
		"",
		"javascript:alert(1)",
		"java\tscript:alert(1)",
		"file:///etc/passwd",
		"data:text/html,<script>alert(1)</script>",
		"smb://192.168.1.1/share",
		"mailo-msg://tok/body.html",
	}
	for _, u := range blocked {
		if IsAllowedExternalLink(u) {
			t.Errorf("expected %q to be blocked", u)
		}
	}
}

func TestSanitizeFilename(t *testing.T) {
	cases := map[string]string{
		"../../etc/passwd":    "passwd",
		`..\evil\report.pdf`:  "report.pdf",
		"发布计划 2026.pdf":       "发布计划 2026.pdf",
		"...":                 "attachment",
		"foo/bar/a:b\x00.txt": "ab.txt",
	}
	for in, want := range cases {
		if got := SanitizeFilename(in); got != want {
			t.Errorf("SanitizeFilename(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSmartDarkModeAdaptationAndLightPaperBypass(t *testing.T) {
	raw := `<html><head><style>.card { background-color: #ffffff; color: #333333; border: 1px solid #eeeeee; }</style></head>
<body>
  <table bgcolor="#ffffff"><tr><td>
    <div class="card" style="background:#f5f5f5; color:#222222; border-bottom:1px solid #dddddd;">
      <font color="#000000">验证码 123456</font>
      <a href="https://example.com" style="background-color:#1677ff; color:#ffffff;">立即验证</a>
    </div>
  </td></tr></table>
</body></html>`

	darkRes := SanitizeHTML(raw, SanitizeOptions{DarkMode: true, LightBackground: false})
	doc := darkRes.Document
	if !strings.Contains(doc, `<meta name="color-scheme" content="dark">`) {
		t.Errorf("expected dark color-scheme meta")
	}
	if strings.Contains(doc, `bgcolor="#ffffff"`) {
		t.Errorf("expected hardcoded white bgcolor to be adapted for dark mode\n%s", doc)
	}
	if !strings.Contains(doc, `bgcolor="#131417"`) {
		t.Errorf("expected white bgcolor remapped to obsidian #131417\n%s", doc)
	}
	if strings.Contains(doc, `#222222`) || strings.Contains(doc, `#333333`) || strings.Contains(doc, `color="#000000"`) {
		t.Errorf("expected dark text colors to be lifted in dark mode\n%s", doc)
	}
	if !strings.Contains(doc, `background-color: #1677ff`) {
		t.Errorf("expected vibrant brand CTA button color #1677ff preserved\n%s", doc)
	}
	if !strings.Contains(doc, `#2c2f38`) {
		t.Errorf("expected harsh light border #eeeeee/#dddddd softened to dark border\n%s", doc)
	}

	// Clicking the sun icon (LightBackground: true) must preserve original light colors completely.
	lightPaperRes := SanitizeHTML(raw, SanitizeOptions{DarkMode: true, LightBackground: true})
	lp := lightPaperRes.Document
	if !strings.Contains(lp, `<meta name="color-scheme" content="light">`) {
		t.Errorf("expected light color-scheme meta when LightBackground is enabled")
	}
	if !strings.Contains(lp, `bgcolor="#ffffff"`) || !strings.Contains(lp, `#222222`) {
		t.Errorf("expected original light colors preserved when LightBackground is enabled\n%s", lp)
	}

	// Emails that already ship @media (prefers-color-scheme: dark) keep their style block untouched.
	nativeDark := `<html><head><style>@media (prefers-color-scheme: dark) { .box { background: #101010; color: #fafafa; } } .box { background: #ffffff; }</style></head><body><div class="box">Native</div></body></html>`
	ndRes := SanitizeHTML(nativeDark, SanitizeOptions{DarkMode: true})
	if !strings.Contains(ndRes.Document, `prefers-color-scheme: dark`) || !strings.Contains(ndRes.Document, `.box { background: #ffffff; }`) {
		t.Errorf("expected author dark-mode stylesheet preserved verbatim\n%s", ndRes.Document)
	}
}
