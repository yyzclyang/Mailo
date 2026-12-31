package render

import (
	"strings"
	"testing"
	"time"
)

func TestExtractVerificationCodeDesignExamples(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		status VerificationCodeStatus
		code   string
	}{
		{
			name:   "中文提示语保留前导零",
			input:  "你的验证码是 038261，5 分钟内有效",
			status: VerificationCodeUnique,
			code:   "038261",
		},
		{
			name:   "英文前置六位空格分组去空格",
			input:  "839 261 is your verification code",
			status: VerificationCodeUnique,
			code:   "839261",
		},
		{
			name:   "字母数字混合码保留大小写",
			input:  "登录码为 A7b9K2",
			status: VerificationCodeUnique,
			code:   "A7b9K2",
		},
		{
			name:   "订单号在前验证码在后仅取验证码",
			input:  "订单 839261 的验证码是 1234",
			status: VerificationCodeUnique,
			code:   "1234",
		},
		{
			name:   "仅订单号不识别",
			input:  "你的订单号是 839261",
			status: VerificationCodeNone,
		},
		{
			name:   "仅登录链接不识别",
			input:  "点击链接获取验证码 https://example.com/123456",
			status: VerificationCodeNone,
		},
		{
			name:   "不同验证码并存判多码冲突",
			input:  "旧验证码 1234，新验证码 5678",
			status: VerificationCodeMultiple,
		},
		{
			name:   "同一验证码重复出现仍唯一",
			input:  "你的登录验证码是 038261。请尽快输入验证码 038261 完成登录。",
			status: VerificationCodeUnique,
			code:   "038261",
		},
		{
			name:   "单独写在提示语下一行",
			input:  "您的安全代码：\n049182\n请在 10 分钟内使用。",
			status: VerificationCodeUnique,
			code:   "049182",
		},
		{
			name:   "英文大小写不敏感与OTP",
			input:  "Your One-Time Password:\n998877",
			status: VerificationCodeUnique,
			code:   "998877",
		},
		{
			name:   "OTP缩写与八位数字",
			input:  "OTP: 00123456",
			status: VerificationCodeUnique,
			code:   "00123456",
		},
		{
			name:   "动态密码八位字母数字混合",
			input:  "动态密码：Ab12Cd34",
			status: VerificationCodeUnique,
			code:   "Ab12Cd34",
		},
		{
			name:   "长数字串不截取片段",
			input:  "你的验证码是 1234567890",
			status: VerificationCodeNone,
		},
		{
			name:   "过短数字不识别",
			input:  "你的验证码是 123",
			status: VerificationCodeNone,
		},
		{
			name:   "邮箱地址与金额与日期电话不误判",
			input:  "联系 user123456@example.com，日期 2026-12-31，金额 ¥1234.00，客服电话 010-12345678，获取验证码请登录。",
			status: VerificationCodeNone,
		},
		{
			name:   "仅含验证码字样不触发",
			input:  "你的登录验证码",
			status: VerificationCodeNone,
		},
		{
			name:   "普通英文单词不被当混合码",
			input:  "Your verification code please",
			status: VerificationCodeNone,
		},
		{
			name:   "纯文本旧邮件引用中的旧码被忽略",
			input:  "新的登录验证码是 567890\n\n-----Original Message-----\n旧验证码是 123456",
			status: VerificationCodeUnique,
			code:   "567890",
		},
		{
			name:   "仅引用含码时不识别",
			input:  "收到，谢谢。\n> 你的登录验证码是 123456",
			status: VerificationCodeNone,
		},
		{
			name:   "带括号与句末句号可识别",
			input:  "您的验证码为【038261】。Your verification code is 038261.",
			status: VerificationCodeUnique,
			code:   "038261",
		},
		{
			name:   "连字符编码和小数不截断",
			input:  "验证码相关编号 1234-5678-9012，版本 v1.2345，金额 1234.56",
			status: VerificationCodeNone,
		},
		{
			name:   "中文用验证码登录主题",
			input:  "用验证码 038261 登录",
			status: VerificationCodeUnique,
			code:   "038261",
		},
		{
			name:   "英文UseCodeToLogIn主题保留前导零",
			input:  "Use code 038261 to log in",
			status: VerificationCodeUnique,
			code:   "038261",
		},
		{
			name:   "不泛化为优惠码或任意code加数字",
			input:  "Use code 123456 to get 20% off; Error code 4040; Code: 567890",
			status: VerificationCodeNone,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractVerificationCodeFromText(tc.input)
			if got.Status != tc.status || got.Code != tc.code {
				t.Fatalf("ExtractVerificationCodeFromText(%q) = %+v, want status=%v code=%q", tc.input, got, tc.status, tc.code)
			}
		})
	}
}

func TestExtractVerificationCodeFromSubjectReplyForward(t *testing.T) {
	ignored := []string{
		"Re: 你的登录验证码是 038261",
		"RE：你的登录验证码是 038261",
		"Fw: Your verification code is 123456",
		"FWD: 839 261 is your verification code",
		"回复：登录码为 A7b9K2",
		"回复: 验证码 1234",
		"转发：你的验证码是 5678",
		"转发: Your login code is 9988",
		"Re: Use code 038261 to log in",
	}
	for _, subj := range ignored {
		got := ExtractVerificationCodeFromSubject(subj)
		if got.Status != VerificationCodeNone {
			t.Fatalf("回复/转发主题 %q 不应识别，实际=%+v", subj, got)
		}
	}

	normal := ExtractVerificationCodeFromSubject("【示例服务】你的登录验证码是 038261")
	if normal.Status != VerificationCodeUnique || normal.Code != "038261" {
		t.Fatalf("正常主题识别异常: %+v", normal)
	}
	enUseCode := ExtractVerificationCodeFromSubject("Use code 038261 to log in")
	if enUseCode.Status != VerificationCodeUnique || enUseCode.Code != "038261" {
		t.Fatalf("英文 Use code 主题识别异常: %+v", enUseCode)
	}
	zhUseCode := ExtractVerificationCodeFromSubject("用验证码 038261 登录")
	if zhUseCode.Status != VerificationCodeUnique || zhUseCode.Code != "038261" {
		t.Fatalf("中文用验证码登录主题识别异常: %+v", zhUseCode)
	}
}

func TestExtractVerificationCodeFromHTMLHiddenAndQuotes(t *testing.T) {
	// 1. 隐藏 preheader 写旧码 1234，可见正文写新码 5678：应只返回 5678。
	rawInlineHidden := `<html><body>
		<div style="display:none;max-height:0;overflow:hidden;font-size:0">你的验证码是 1234</div>
		<span hidden>验证码 4321</span>
		<p style="opacity: 0">动态密码 8765</p>
		<table><tr><td>你的登录验证码是</td></tr><tr><td><strong>5678</strong></td></tr></table>
		<blockquote>旧验证码是 9999</blockquote>
		<div class="gmail_quote">您的验证码是 7777</div>
	</body></html>`
	got := ExtractVerificationCodeFromHTML(rawInlineHidden)
	if got.Status != VerificationCodeUnique || got.Code != "5678" {
		t.Fatalf("隐藏预览与引用干扰未正确排除: %+v", got)
	}

	// 2. <style> 块仅含普通布局样式（含 @media 排版）不影响可见正文识别。
	rawStyleNonHide := `<html><head><style>
		.card { font-size: 14px; color: #222; }
		@media (max-width: 600px) { .card { width: 100%; padding: 8px; } }
	</style></head><body>
		<div style="display:none">验证码：123456</div>
		<p class="card">你的登录验证码是 567890</p>
	</body></html>`
	got = ExtractVerificationCodeFromHTML(rawStyleNonHide)
	if got.Status != VerificationCodeUnique || got.Code != "567890" {
		t.Fatalf("非隐藏 <style> 与内联隐藏共存时应仅取 567890: %+v", got)
	}

	// 3. 链接 href 中含数字不干扰，图片 alt 不提取。
	rawLinkOnly := `<html><body>
		<p><a href="https://example.com/verify?code=123456">点击链接获取验证码</a></p>
		<img src="cid:code" alt="验证码 654321">
	</body></html>`
	got = ExtractVerificationCodeFromHTML(rawLinkOnly)
	if got.Status != VerificationCodeNone {
		t.Fatalf("仅含链接和图片的 HTML 不应识别: %+v", got)
	}

	// 4. 可见正文中两个不同码（含无法可靠识别为隐藏的旧码）应判为多码冲突，不显示按钮。
	rawConflict := `<html><body><p style="color:#fff">验证码 1234</p><p>验证码 5678</p></body></html>`
	got = ExtractVerificationCodeFromHTML(rawConflict)
	if got.Status != VerificationCodeMultiple {
		t.Fatalf("无法区分的旧码与新码并存应判为冲突: %+v", got)
	}

	// 5. <style> 块含隐藏样式（简单类、复合选择器、伪类或 @media 内隐藏）时不做 CSS 匹配：
	//    - 正文含单个候选码时保守返回 Uncertain（不回退主题码）；
	//    - 正文确实无码时返回 None（允许沿用主题码）；
	//    - 正文含两个不同候选码时返回 Multiple（同样不提供复制且触发冲突）。
	uncertainCases := []struct {
		name string
		html string
	}{
		{
			name: "style类隐藏旧码",
			html: `<html><head><style>.preheader { display: none; }</style></head><body><div class="preheader">你的验证码是 123456</div><p>普通通知</p></body></html>`,
		},
		{
			name: "style复合选择器隐藏旧码",
			html: `<html><head><style>div.preheader { display: none; }</style></head><body><div class="preheader">你的验证码是 123456</div><p>普通通知</p></body></html>`,
		},
		{
			name: "style伪类隐藏规则",
			html: `<html><head><style>div:first-child { display: none; }</style></head><body><div>你的验证码是 123456</div><p>普通通知</p></body></html>`,
		},
		{
			name: "media查询内隐藏规则",
			html: `<html><head><style>@media (max-width: 600px) { .pre { display: none; } }</style></head><body><div class="pre">你的验证码是 123456</div></body></html>`,
		},
	}
	for _, tc := range uncertainCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExtractVerificationCodeFromHTML(tc.html); got.Status != VerificationCodeUncertain {
				t.Fatalf("%s 应返回 VerificationCodeUncertain，实际=%+v", tc.name, got)
			}
		})
	}

	rawStyleHideNoCode := `<html><head><style>.preheader { display: none; } @media (max-width: 600px) { .banner { display: none; } }</style></head><body><div class="banner">欢迎使用</div><p>请及时完成验证。</p></body></html>`
	if got := ExtractVerificationCodeFromHTML(rawStyleHideNoCode); got.Status != VerificationCodeNone {
		t.Fatalf("存在样式表隐藏规则但正文确实无码时应返回 None，实际=%+v", got)
	}

	rawStyleHideBoth := `<html><head><style>div.preheader { display: none; }</style></head><body>
		<div class="preheader">你的验证码是 123456</div>
		<p>你的验证码是 789012</p>
	</body></html>`
	if got := ExtractVerificationCodeFromHTML(rawStyleHideBoth); got.Status != VerificationCodeMultiple {
		t.Fatalf("样式表隐藏旧码与可见新码并存时应判多码不提供复制: %+v", got)
	}

	// 6. 大写与混合大小写 !IMPORTANT 后缀：内联隐藏旧码不复制，样式表隐藏声明仍返 Uncertain。
	rawInlineImportantOnly := `<html><body>
		<div style="display: none !IMPORTANT">你的验证码是 123456</div>
		<span style="visibility: hidden !Important">验证码：654321</span>
		<p>欢迎登录。</p>
	</body></html>`
	if got := ExtractVerificationCodeFromHTML(rawInlineImportantOnly); got.Status != VerificationCodeNone {
		t.Fatalf("内联 !IMPORTANT 隐藏旧码不应被复制: %+v", got)
	}
	rawInlineImportantWithNew := `<html><body>
		<div style="display: none !IMPORTANT">你的验证码是 123456</div>
		<p>你的验证码是 889900</p>
	</body></html>`
	if got := ExtractVerificationCodeFromHTML(rawInlineImportantWithNew); got.Status != VerificationCodeUnique || got.Code != "889900" {
		t.Fatalf("内联 !IMPORTANT 隐藏旧码与可见新码并存应仅取 889900: %+v", got)
	}
	rawStyleImportant := `<html><head><style>.pre { display: none !Important; }</style></head><body>
		<div class="pre">你的验证码是 123456</div>
	</body></html>`
	if got := ExtractVerificationCodeFromHTML(rawStyleImportant); got.Status != VerificationCodeUncertain {
		t.Fatalf("样式表含混合大小写 !Important 隐藏声明且正文有码时应返回 Uncertain: %+v", got)
	}
}

func TestExtractVerificationCodeMultipleAfterSingleKeyword(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		status VerificationCodeStatus
		code   string
	}{
		{"顿号分隔两不同码", "验证码：123456、789012", VerificationCodeMultiple, ""},
		{"斜杠分隔两不同码", "验证码：123456 / 789012", VerificationCodeMultiple, ""},
		{"中文字或分隔两不同码", "你的登录验证码是 123456 或 789012", VerificationCodeMultiple, ""},
		{"英文and分隔两不同码", "Your verification code is 123456 and 789012", VerificationCodeMultiple, ""},
		{"换行并列两不同码", "您的验证码如下：\n123456\n789012", VerificationCodeMultiple, ""},
		{"前置顿号并列两不同码", "123456、789012 是您的验证码", VerificationCodeMultiple, ""},
		{"同一提示语后同码重复仍唯一", "验证码：123456、123456", VerificationCodeUnique, "123456"},
		{"验证码后接有效期数字仍正常", "你的验证码是 038261，1800 秒内有效", VerificationCodeUnique, "038261"},
		{"验证码后接订单号仍正常", "你的验证码是 038261，订单号 839261", VerificationCodeUnique, "038261"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractVerificationCodeFromText(tc.input)
			if got.Status != tc.status || got.Code != tc.code {
				t.Fatalf("ExtractVerificationCodeFromText(%q) = %+v, want status=%v code=%q", tc.input, got, tc.status, tc.code)
			}
		})
	}
}

func TestExtractVerificationCodeLongTextLinearAndLimits(t *testing.T) {
	// 1. 接近上限（约 200 KiB）含大量无码关键词与无关数字的长文本，验证准确且无平方退化。
	var b strings.Builder
	for i := 0; i < 1800; i++ {
		b.WriteString("这是一段普通说明文字，提及验证码说明但此处不含号码。编号记录 456789 结束。\n")
	}
	b.WriteString("最终登录验证码是 038261，请妥善保管。\n")
	longText := b.String()
	if len(longText) > maxVerificationCodeTextBytes {
		t.Fatalf("测试样例意外超出上限: len=%d", len(longText))
	}

	start := time.Now()
	got := ExtractVerificationCodeFromText(longText)
	elapsed := time.Since(start)
	if got.Status != VerificationCodeUnique || got.Code != "038261" {
		t.Fatalf("上限内长文本应准确识别末尾唯一验证码 038261，实际=%+v", got)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("长文本识别耗时过长，疑似退化为平方复杂度: %v", elapsed)
	}

	// 2. 提取后正文超过 256 KiB：直接放弃识别返回 Uncertain，绝不截取前半段判为唯一码。
	overPlain := "你的验证码是 123456\n" + strings.Repeat("a", maxVerificationCodeTextBytes+128) + "\n你的验证码是 789012\n"
	if got := ExtractVerificationCodeFromText(overPlain); got.Status != VerificationCodeUncertain {
		t.Fatalf("超 256 KiB 纯文本应返回 Uncertain 而不是截断判唯一码，实际=%+v", got)
	}

	// 3. HTML 提取后的可见文本超过 256 KiB：同样直接返回 Uncertain。
	overHTMLText := "<html><body><p>你的验证码是 123456</p><p>" + strings.Repeat("b", maxVerificationCodeTextBytes+128) + "</p></body></html>"
	if got := ExtractVerificationCodeFromHTML(overHTMLText); got.Status != VerificationCodeUncertain {
		t.Fatalf("HTML 提取文本超 256 KiB 应返回 Uncertain，实际=%+v", got)
	}

	// 4. 原始 HTML 超过上游 4 MiB 安全上限：直接返回 Uncertain，避免因上游截断漏掉后文冲突。
	overRawHTML := "<html><body><p>你的验证码是 123456</p><!--" + strings.Repeat("x", maxSanitizeHTMLBytes+64) + "--><p>你的验证码是 789012</p></body></html>"
	if got := ExtractVerificationCodeFromHTML(overRawHTML); got.Status != VerificationCodeUncertain {
		t.Fatalf("原始 HTML 超过 4 MiB 上限时应返回 Uncertain，实际=%+v", got)
	}

	// 5. 原始 HTML 含大量空白缩进或标签但提取后可见文字远小于 256 KiB：仍应正常识别。
	paddedHTML := "<html><body>" + strings.Repeat("   \n\t  ", 60000) + "<p>你的验证码是 038261</p></body></html>"
	if got := ExtractVerificationCodeFromHTML(paddedHTML); got.Status != VerificationCodeUnique || got.Code != "038261" {
		t.Fatalf("仅空白多的 HTML 提取后未超 256 KiB，应正常识别 038261，实际=%+v", got)
	}
}

func TestMergeVerificationCodeTruthTable(t *testing.T) {
	none := VerificationCodeResult{Status: VerificationCodeNone}
	c1 := VerificationCodeResult{Status: VerificationCodeUnique, Code: "038261"}
	c2 := VerificationCodeResult{Status: VerificationCodeUnique, Code: "5678"}
	multi := VerificationCodeResult{Status: VerificationCodeMultiple}
	uncertainOverLimit := VerificationCodeResult{Status: VerificationCodeUncertain}
	uncertainStyleSame := VerificationCodeResult{Status: VerificationCodeUncertain, Code: "038261", StyleHideUncertain: true}
	uncertainStyleDiff := VerificationCodeResult{Status: VerificationCodeUncertain, Code: "5678", StyleHideUncertain: true}

	cases := []struct {
		name         string
		subj         VerificationCodeResult
		body         VerificationCodeResult
		wantStatus   VerificationCodeStatus
		wantCode     string
		wantConflict bool
	}{
		{"主题有码正文未找到沿用主题", c1, none, VerificationCodeUnique, "038261", false},
		{"主题与正文同码", c1, c1, VerificationCodeUnique, "038261", false},
		{"仅正文有码", none, c1, VerificationCodeUnique, "038261", false},
		{"主题与正文不同码触发冲突", c1, c2, VerificationCodeMultiple, "", true},
		{"主题单码正文多码触发冲突", c1, multi, VerificationCodeMultiple, "", true},
		{"主题单码正文仅样式表隐藏不确定且同码允许复制", c1, uncertainStyleSame, VerificationCodeUnique, "038261", false},
		{"主题单码正文样式表隐藏不确定但不同码隐藏两处", c1, uncertainStyleDiff, VerificationCodeUncertain, "", true},
		{"主题单码正文超限不确定不回退主题且隐藏列表", c1, uncertainOverLimit, VerificationCodeUncertain, "", true},
		{"无主题码正文仅样式表隐藏不确定不提供复制", none, uncertainStyleSame, VerificationCodeUncertain, "", false},
		{"无主题码正文超限不确定不提供复制", none, uncertainOverLimit, VerificationCodeUncertain, "", false},
		{"主题多码正文任意", multi, c1, VerificationCodeMultiple, "", false},
		{"无主题码正文多码", none, multi, VerificationCodeMultiple, "", false},
		{"均无码", none, none, VerificationCodeNone, "", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, conflict := MergeVerificationCode(tc.subj, tc.body)
			if got.Status != tc.wantStatus || got.Code != tc.wantCode || conflict != tc.wantConflict {
				t.Fatalf("MergeVerificationCode(%+v, %+v) = (%+v, %v), want (%v %q, %v)",
					tc.subj, tc.body, got, conflict, tc.wantStatus, tc.wantCode, tc.wantConflict)
			}
		})
	}
}

func TestExtractVerificationCodePromptLineAndColon(t *testing.T) {
	textCases := []struct {
		name   string
		input  string
		status VerificationCodeStatus
		code   string
	}{
		{"提示行冒号下一行六位纯数字", "输入此临时验证码以继续：\n038261", VerificationCodeUnique, "038261"},
		{"提示行冒号隔一空行六位纯数字", "输入此临时验证码以继续：\n\n038261", VerificationCodeUnique, "038261"},
		{"提示行隔两空行不识别", "输入此临时验证码以继续：\n\n\n038261", VerificationCodeNone, ""},
		{"同行冒号紧贴纯数字", "输入此临时验证码以继续：038261", VerificationCodeUnique, "038261"},
		{"同行冒号后接安全提醒不误拦", "输入此临时验证码以继续：038261，请勿点击陌生链接。", VerificationCodeUnique, "038261"},
		{"同行冒号三加三分组数字", "Enter this temporary sign in code to continue: 839 261", VerificationCodeUnique, "839261"},
		{"提示行后四位与八位边界", "请输入验证代码以继续：\n00123456", VerificationCodeUnique, "00123456"},
		{"新增关键词登录代码", "你的登录代码是 038261", VerificationCodeUnique, "038261"},
		{"新增关键词验证代码与确认代码", "验证代码：038261\n请尽快输入确认代码：038261", VerificationCodeUnique, "038261"},
		{"新增英文空格sign in code", "Your sign in code is 038261", VerificationCodeUnique, "038261"},
		{"不放宽到泛词代码或密码", "代码：038261；code: 567890；密码：123456", VerificationCodeNone, ""},
		{"独立行字母数字混合码不放宽", "输入此临时验证码以继续：\nA7b9K2", VerificationCodeNone, ""},
		{"同行冒号字母数字混合码不放宽", "输入此临时验证码以继续：A7b9K2", VerificationCodeNone, ""},
		{"无冒号同行散落数字不放宽", "输入此临时验证码以继续 038261", VerificationCodeNone, ""},
		{"疑问句下一行数字不识别", "没有收到验证码？\n400800", VerificationCodeNone, ""},
		{"严格匹配与独立行同码重复仍唯一", "你的验证码是 038261。\n输入此临时验证码以继续：\n038261", VerificationCodeUnique, "038261"},
		{"严格匹配在前独立行不同码在后判多码", "旧验证码是 1234。输入此临时验证码以继续：\n038261", VerificationCodeMultiple, ""},
		{"独立行在前严格匹配不同码在后判多码", "输入此临时验证码以继续：\n038261\n备用登录码是 5678", VerificationCodeMultiple, ""},
		{"提示行下连续两行不同独立数字判多码", "输入此临时验证码以继续：\n038261\n789012", VerificationCodeMultiple, ""},
		{"提示行下同行并列两数字判多码", "输入此临时验证码以继续：\n038261、789012", VerificationCodeMultiple, ""},
		{"同行冒号并列两数字判多码", "输入此临时验证码以继续：038261、789012", VerificationCodeMultiple, ""},
		{"同关键词前码与冒号后独立行不同码判多码", "839 261 is your verification code:\n567890", VerificationCodeMultiple, ""},
		{"同关键词前码与严格后码不同码判多码", "1234 验证码：5678", VerificationCodeMultiple, ""},
		{"前码句号后隔行年份不误判冲突", "839 261 is your verification code.\n2026", VerificationCodeUnique, "839261"},
		{"提示行后紧邻订单号行不误抓", "输入此临时验证码以继续：\n订单号\n839261", VerificationCodeNone, ""},
		{"页脚邮编不误触发冲突", "输入此临时验证码以继续：\n038261\n\nSan Francisco, CA\n94107", VerificationCodeUnique, "038261"},
		{"链接提示加订单与页脚邮编反例", "请点击下方链接获取验证码。\n订单号\n839261\nSan Francisco, CA\n94107", VerificationCodeNone, ""},
		{"尾号下一行独立四位数字反例", "验证码已发送至尾号\n1234", VerificationCodeNone, ""},
		{"有效期至同行冒号八位日期反例", "验证码有效期至：20261231", VerificationCodeNone, ""},
		{"有效期至下一行八位日期反例", "验证码有效期至：\n20261231", VerificationCodeNone, ""},
		{"正常八位验证码不被日期语义误杀", "你的验证码是 20261231", VerificationCodeUnique, "20261231"},
	}
	for _, tc := range textCases {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractVerificationCodeFromText(tc.input)
			if got.Status != tc.status || got.Code != tc.code {
				t.Fatalf("ExtractVerificationCodeFromText(%q) = %+v, want status=%v code=%q", tc.input, got, tc.status, tc.code)
			}
		})
	}

	htmlCases := []struct {
		name   string
		html   string
		status VerificationCodeStatus
		code   string
	}{
		{
			name:   "HTML分段独立六位纯数字",
			html:   `<html><body><p>输入此临时验证码以继续：</p><p><strong>038261</strong></p></body></html>`,
			status: VerificationCodeUnique,
			code:   "038261",
		},
		{
			name:   "HTML同行冒号内联加粗纯数字",
			html:   `<html><body><p>输入此临时验证码以继续：<strong>038261</strong></p></body></html>`,
			status: VerificationCodeUnique,
			code:   "038261",
		},
		{
			name:   "HTML表格订单号与页脚邮编反例",
			html:   `<html><body><p>请点击下方链接获取验证码。</p><table><tr><td>订单号</td><td>839261</td></tr></table><div>San Francisco, CA</div><div>94107</div></body></html>`,
			status: VerificationCodeNone,
		},
	}
	for _, tc := range htmlCases {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractVerificationCodeFromHTML(tc.html)
			if got.Status != tc.status || got.Code != tc.code {
				t.Fatalf("ExtractVerificationCodeFromHTML(%q) = %+v, want status=%v code=%q", tc.name, got, tc.status, tc.code)
			}
		})
	}

	// 主题仅含明确验证词但不含数字时，不提取码，也不会替代正文判断。
	if got := ExtractVerificationCodeFromSubject("你的临时登录代码"); got.Status != VerificationCodeNone {
		t.Fatalf("无数字的登录代码主题不应识别出码: %+v", got)
	}
}

func TestStyleHideMergeAndLoginPhraseNegatives(t *testing.T) {
	styleBlock := `<style>*[class].mb_hide{display:none!important}.d_mb_show{display:none}.d_mb_hide{display:none!important}</style>`
	zhHTML := `<html><head>` + styleBlock + `</head><body>
		<div style="font-size:0px">隐藏预览文本</div>
		<table><tr><td>登录码</td></tr><tr><td>038261</td></tr></table>
	</body></html>`
	enHTML := `<html><head>` + styleBlock + `</head><body>
		<div style="font-size:0px">Hidden preview text</div>
		<table><tr><td>Login code</td></tr><tr><td>038261</td></tr></table>
	</body></html>`

	// 1. 中文主题与正文同码 + 样式表含未使用隐藏声明 -> 合并后允许复制 038261。
	zhSubj := ExtractVerificationCodeFromSubject("用验证码 038261 登录")
	zhBody := ExtractVerificationCodeFromHTML(zhHTML)
	if !zhBody.StyleHideUncertain || zhBody.Status != VerificationCodeUncertain || zhBody.Code != "038261" {
		t.Fatalf("中文正文应标记为仅样式表隐藏不确定且含 038261: %+v", zhBody)
	}
	if merged, conflict := MergeVerificationCode(zhSubj, zhBody); merged.Status != VerificationCodeUnique || merged.Code != "038261" || conflict {
		t.Fatalf("中文同码场景合并应放行 038261: merged=%+v conflict=%v", merged, conflict)
	}

	// 2. 英文 Use code ... to log in 句式 + 正文同码 + 样式表隐藏声明 -> 合并后允许复制 038261。
	enSubj := ExtractVerificationCodeFromSubject("Use code 038261 to log in")
	enBody := ExtractVerificationCodeFromHTML(enHTML)
	if !enBody.StyleHideUncertain || enBody.Status != VerificationCodeUncertain || enBody.Code != "038261" {
		t.Fatalf("英文正文应标记为仅样式表隐藏不确定且含 038261: %+v", enBody)
	}
	if merged, conflict := MergeVerificationCode(enSubj, enBody); merged.Status != VerificationCodeUnique || merged.Code != "038261" || conflict {
		t.Fatalf("英文同码场景合并应放行 038261: merged=%+v conflict=%v", merged, conflict)
	}

	// 3. 负例：主题无码、正文单独含码且样式表含隐藏声明 -> 保持 Uncertain，不提供复制。
	if merged, conflict := MergeVerificationCode(ExtractVerificationCodeFromSubject("登录通知"), enBody); merged.Status != VerificationCodeUncertain || conflict {
		t.Fatalf("无主题码时正文可见性不确定不得提供复制: merged=%+v conflict=%v", merged, conflict)
	}

	// 4. 负例：主题与正文不同码 -> 保持 Uncertain 且触发冲突隐藏两处。
	diffBody := ExtractVerificationCodeFromHTML(`<html><head>` + styleBlock + `</head><body><table><tr><td>Login code</td></tr><tr><td>567890</td></tr></table></body></html>`)
	if merged, conflict := MergeVerificationCode(enSubj, diffBody); merged.Status != VerificationCodeUncertain || !conflict {
		t.Fatalf("不同码时不得放行且应隐藏列表按钮: merged=%+v conflict=%v", merged, conflict)
	}

	// 5. 负例：正文多码 -> 返回 Multiple 且隐藏两处。
	multiBody := ExtractVerificationCodeFromHTML(`<html><head>` + styleBlock + `</head><body><p>登录码：038261、789012</p></body></html>`)
	if merged, conflict := MergeVerificationCode(zhSubj, multiBody); merged.Status != VerificationCodeMultiple || !conflict {
		t.Fatalf("正文多码时不得放行且应隐藏列表按钮: merged=%+v conflict=%v", merged, conflict)
	}

	// 6. 负例：正文超 256 KiB -> 超限 Uncertain 绝不回退主题。
	overBody := ExtractVerificationCodeFromHTML(`<html><head>` + styleBlock + `</head><body><p>登录码</p><p>038261</p><p>` + strings.Repeat("a", maxVerificationCodeTextBytes+128) + `</p></body></html>`)
	if merged, conflict := MergeVerificationCode(zhSubj, overBody); merged.Status != VerificationCodeUncertain || !conflict {
		t.Fatalf("正文超限时不得回退主题且应隐藏列表按钮: merged=%+v conflict=%v", merged, conflict)
	}
}
