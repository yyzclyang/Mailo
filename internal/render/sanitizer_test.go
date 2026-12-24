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

func TestSecurityHardeningRegressions(t *testing.T) {
	// 1. Unicode İ (U+0130) 在 ToLower 后字节膨胀，暗黑模式不得越界 panic。
	unicodePanic := `<div style="color: İİİİİİİİİİİ!important">ok</div>`
	res := SanitizeHTML(unicodePanic, SanitizeOptions{DarkMode: true})
	if !strings.Contains(res.PlainText, "ok") {
		t.Fatalf("expected safe parse for unicode !important, got %q", res.PlainText)
	}

	// 2. 大量未闭合 '{' 的样式块必须在 O(N) 内快速返回，不触发 O(N^2) 阻塞。
	braceBomb := `<style>` + strings.Repeat("{", 100000) + `</style><p>hi</p>`
	_ = SanitizeHTML(braceBomb, SanitizeOptions{DarkMode: true})

	// 3. CSS 拼装、反斜杠转义、image-set、position:fixed 与 <svg><style> 均须拦截。
	cssBypass := `<html><head><style>
		.a { background: uexpression(rl(https://evil.example/1.png)); }
		.b { background: \75 rl(https://evil.example/2.png); }
		.c { background: image-set("https://evil.example/3.png" 1x); }
		.d { position: fixed; top: 0; }
	</style></head><body>
		<svg><style>.leak { color: red; }</style></svg>
		<p style="background: u@import;rl(https://evil.example/4.png); position: fixed">text</p>
	</body></html>`
	cssRes := SanitizeHTML(cssBypass, SanitizeOptions{Token: "tok"})
	for _, bad := range []string{"evil.example/1.png", "evil.example/2.png", "evil.example/3.png", "evil.example/4.png", "position: fixed", ".leak"} {
		if strings.Contains(cssRes.Document, bad) {
			t.Errorf("sanitized document leaked %q\n%s", bad, cssRes.Document)
		}
	}

	// 4. RTLO 双向控制符与零宽字符必须从附件名移除，超长名需截断且保留扩展名。
	if got := SanitizeFilename("invoice_\u202egnp.command"); got != "invoice_gnp.command" {
		t.Fatalf("expected RTLO stripped, got %q", got)
	}
	if got := SanitizeFilename("\u200b.."); got != "attachment" {
		t.Fatalf("expected zero-width dots fallback to attachment, got %q", got)
	}
	longName := strings.Repeat("中", 100) + ".pdf"
	if got := SanitizeFilename(longName); len(got) > maxFilenameBytes || !strings.HasSuffix(got, ".pdf") {
		t.Fatalf("expected long filename truncated preserving ext, got len=%d name=%q", len(got), got)
	}

	// 5. 空主机名外链必须被拦截；混合大小写 CID 与 '+' 保留；NormalizeCIDHeader 不二次解码 %xx。
	if IsAllowedExternalLink("https://:443/path") {
		t.Fatalf("expected empty hostname URL to be blocked")
	}
	if got := NormalizeCID("Cid:<a+b@example.com>"); got != "a+b@example.com" {
		t.Fatalf("expected mixed-case CID with '+' preserved, got %q", got)
	}
	if got := NormalizeCIDHeader("<a%2b@example.com>"); got != "a%2b@example.com" {
		t.Fatalf("NormalizeCIDHeader must not double-unescape %%xx, got %q", got)
	}

	// 6. 二审回归：\5c 二次转义复活、\2f 注释构造、未闭合 url(、9 层拼装 @import、-webkit-image-set 均须拦截。
	nestedImport := strings.Repeat("@imp", 9) + "@import;" + strings.Repeat("ort;", 9) + ` "https://evil.example/9.css";`
	advCSS := `<html><head><style>
		.r1 { background: \5c 75 rl(https://evil.example/r1.png); position: \5c 66 ixed; }
		.r2 { position: \2f *x*\2f fixed; background: -webkit-image-set("https://evil.example/r2.png" 1x); }
		` + nestedImport + `
	</style></head><body>
		<p style="background: url('https://evil.example/unclosed.png'">x</p>
	</body></html>`
	advRes := SanitizeHTML(advCSS, SanitizeOptions{Token: "tok"})
	for _, bad := range []string{"evil.example/r1.png", "evil.example/r2.png", "evil.example/9.css", "evil.example/unclosed.png", "fixed", "-webkit-none"} {
		if strings.Contains(advRes.Document, bad) {
			t.Errorf("sanitized document leaked %q\n%s", bad, advRes.Document)
		}
	}

	// 7. 超长 HTML 含非法 UTF-8 字节截断必须在 O(1) 完成且保留合法内容。
	hugeInvalid := "<p>hello</p>" + string([]byte{0xff}) + strings.Repeat("a", maxSanitizeHTMLBytes+100)
	hugeRes := SanitizeHTML(hugeInvalid, SanitizeOptions{})
	if !strings.Contains(hugeRes.PlainText, "hello") {
		t.Fatalf("expected prefix text preserved after truncation, got len=%d", len(hugeRes.PlainText))
	}
}
