package render

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	xhtml "golang.org/x/net/html"
)

// VerificationCodeStatus 表示单次验证码识别的结果状态。
type VerificationCodeStatus int

const (
	VerificationCodeNone VerificationCodeStatus = iota
	VerificationCodeUnique
	VerificationCodeMultiple
	VerificationCodeUncertain // 存在无法判定的隐藏样式或正文超限截断，放弃识别且不回退主题码
)

const (
	// 提取后的正文超过 256 KiB 直接放弃识别，避免截取前半段误判为唯一码。
	maxVerificationCodeTextBytes = 256 * 1024

	maxAfterBridgeRunes     = 20
	maxBeforeBridgeRunes    = 16
	maxMixedBridgeRunes     = 12
	maxPromptColonTailRunes = 40
	maxPromptLineTailRunes  = 48
	maxPromptPrefixScan     = 256
	maxStandaloneLineBytes  = 128
	maxListSepBytes         = 24
)

// VerificationCodeResult 保存一次验证码识别的状态与标准化后的验证码。
type VerificationCodeResult struct {
	Status VerificationCodeStatus
	Code   string
	// StyleHideUncertain 仅在正文未超限、排除内联隐藏与旧引用后只识别到唯一码，
	// 且仅因 <style> 存在隐藏声明而标记为 Uncertain 时为 true。
	StyleHideUncertain bool
}

var (
	replyForwardPrefixRe = regexp.MustCompile(`(?i)^\s*(?:re|fw|fwd|回复|答复|转发)\s*[:：]`)

	// 常见纯文本旧邮件引用分隔行，命中后忽略该行及后续引用内容。
	plainQuoteDividerRe = regexp.MustCompile(`^\s*(?:-{2,}\s*(?:(?i:original message|forwarded message)|原始邮件|转发邮件)\s*-{2,}|_{5,}|(?i:on\s+.+\s+wrote)\s*[:：]\s*$|在\s+.+\s*写道\s*[:：]\s*$|(?i:from)\s*:\s*.+@.+|发件人\s*[:：]\s*.+)`)

	// 屏蔽明显非验证码的片段，避免截断或误识别。
	vcURLRe    = regexp.MustCompile(`(?i)https?://[^\s<>()]+`)
	vcWWWRe    = regexp.MustCompile(`(?i)\bwww\.[^\s<>()]+`)
	vcEmailRe  = regexp.MustCompile(`(?i)[a-z0-9._%+\-]+@[a-z0-9.\-]+\.[a-z]{2,}`)
	vcDateRe   = regexp.MustCompile(`(?:19|20)\d{2}\s*[-/.年]\s*\d{1,2}\s*[-/.月]\s*\d{1,2}\s*日?`)
	vcTimeRe   = regexp.MustCompile(`\b\d{1,2}:\d{2}(?::\d{2})?\b`)
	vcMoneyPre = regexp.MustCompile(`[¥￥$€£]\s*\d[\d,]*(?:\.\d+)?`)
	vcMoneySuf = regexp.MustCompile(`\d[\d,]*(?:\.\d+)?\s*(?:元|美元|人民币|(?i:RMB|USD|CNY|EUR|GBP))\b`)
	vcPhoneRe  = regexp.MustCompile(`(?:\+?\d{1,3}[-\s])?(?:\(\d{2,4}\)|\d{2,4})[-\s]\d{3,4}[-\s]\d{4}`)

	// 明确表示验证码用途的中英文高频关键词（仅英文部分启用大小写折叠）。
	vcKeywordRe = regexp.MustCompile(`(?:一次性验证码|一次性密码|验证码|验证代码|校验码|登录代码|登录码|动态密码|动态码|安全代码|安全码|确认代码|确认码|(?i:verification\s+code|login\s+code|sign[- ]in\s+code|security\s+code|confirmation\s+code|one[- ]time\s+(?:password|passcode|code)|passcode|\botp\b))`)

	// 仅匹配英文登录用码句式（如 "Use code 038261 to log in"），不泛化为任意 "code + 数字"。
	vcUseCodeLoginRe = regexp.MustCompile(`(?i)\buse\s+code\s+([0-9]{3}[ \x{00a0}][0-9]{3}|[A-Za-z0-9]{4,8})\s+to\s+log\s+in\b`)

	// 候选验证码：6位空格分组数字、4-8位纯数字、6-8位字母数字混合码。
	vcCandidateRe = regexp.MustCompile(`[0-9]{3}[ \x{00a0}][0-9]{3}|[A-Za-z0-9]{4,8}`)

	// 紧跟在干扰语后的数字或编码不应被当成验证码。
	vcNoiseBeforeRe = regexp.MustCompile(`(?:订单号|订单|运单号|快递单号|账单号|发票号|账号|卡号|尾号|手机号|电话|热线|邮编|编号|有效期至|有效至|截止至|截至|日期|(?i:order|invoice|tracking|account|phone|tel|zip|postal|promo|coupon|error|status)(?:\s*(?:id|no\.?|number|code|#))?|(?i:valid\s+until|expires\s+on))\s*(?:是|为|[:：#\-])?\s*$`)

	// 连接桥中如果出现干扰词或链接提示，拒绝匹配。
	vcBridgeNoiseRe = regexp.MustCompile(`(?:订单|运单|快递|账单|发票|尾号|电话|手机|客服|邮编|金额|链接|网址|点击|(?i:order|invoice|tracking|phone|tel|zip|postal|promo|coupon|error|status|link|click|http))`)

	// 紧跟在候选码后的单位词表明该数字是时长、金额或日期。
	vcNoiseAfterRe = regexp.MustCompile(`^\s*(?:分钟|小时|秒|天|日|月|年|元|块|%|(?i:minutes?|mins?|hours?|hrs?|seconds?|secs?|days?|months?|years?))`)

	// 提示语与候选码之间的紧凑连接桥。
	vcBeforeBridgeRe = regexp.MustCompile(`(?i)^(?:\s*[-:：—–|]\s*(?:your|the|您的|你的)?\s*|\s+is\s+(?:your\s+|the\s+)?|\s*(?:是|为)\s*(?:您的|你的)?\s*|\s*)$`)
	vcAfterBridgeRe  = regexp.MustCompile(`(?i)^(?:[\s:：=—–\-()（）【】\[\]「」"'“”‘’*]|是|为|如下|is|are|below|your|the)+$`)

	// 同一提示语前后并列多个验证码时允许的纯分隔符（不跨空行或句子）。
	vcListSepRe = regexp.MustCompile(`(?i)^(?:[ \t]*[、,，/|&][ \t]*|[ \t]+(?:和|或|and|or)[ \t]+|[ \t]*\n[ \t]*|[ \t]+)$`)

	cssBlockBodyRe = regexp.MustCompile(`\{([^{}]*)\}`)

	quoteAttrTokens = []string{
		"gmail_quote", "gmail_extra", "yahoo_quoted", "moz-cite-prefix",
		"mail_quote", "apple-mail-quote", "outlook-quote", "quoted-text",
	}

	htmlBlockTags = map[string]bool{
		"address": true, "article": true, "aside": true, "br": true,
		"caption": true, "center": true, "dd": true, "details": true,
		"div": true, "dl": true, "dt": true, "figcaption": true,
		"figure": true, "footer": true, "h1": true, "h2": true,
		"h3": true, "h4": true, "h5": true, "h6": true,
		"header": true, "hr": true, "li": true, "main": true,
		"nav": true, "ol": true, "p": true, "pre": true,
		"section": true, "summary": true, "table": true, "tbody": true,
		"td": true, "tfoot": true, "th": true, "thead": true,
		"tr": true, "ul": true,
	}
)

// ExtractVerificationCodeFromSubject 从邮件主题提取验证码；回复与转发主题直接跳过。
func ExtractVerificationCodeFromSubject(subject string) VerificationCodeResult {
	trimmed := strings.TrimSpace(subject)
	if trimmed == "" || replyForwardPrefixRe.MatchString(trimmed) {
		return VerificationCodeResult{Status: VerificationCodeNone}
	}
	if len(trimmed) > maxVerificationCodeTextBytes {
		return VerificationCodeResult{Status: VerificationCodeUncertain}
	}
	return extractVerificationCodeFromCleanText(trimmed)
}

// ExtractVerificationCodeFromText 从纯文本正文提取验证码，自动跳过可辨认的旧邮件引用；超限放弃识别。
func ExtractVerificationCodeFromText(text string) VerificationCodeResult {
	cleaned := stripPlainTextQuotes(text)
	if cleaned == "" {
		return VerificationCodeResult{Status: VerificationCodeNone}
	}
	if len(cleaned) > maxVerificationCodeTextBytes {
		return VerificationCodeResult{Status: VerificationCodeUncertain}
	}
	return extractVerificationCodeFromCleanText(cleaned)
}

// ExtractVerificationCodeFromHTML 从实际展示的 HTML 中提取可见非引用文本并识别验证码。
func ExtractVerificationCodeFromHTML(rawHTML string) VerificationCodeResult {
	visible, hasStyleHide, overLimit := extractVisibleHTMLText(rawHTML)
	if overLimit {
		return VerificationCodeResult{Status: VerificationCodeUncertain}
	}
	if visible == "" {
		return VerificationCodeResult{Status: VerificationCodeNone}
	}
	res := ExtractVerificationCodeFromText(visible)
	// 样式表含隐藏规则时不做 CSS 选择器匹配，只要正文抽出了唯一候选码就保守返回 Uncertain，
	// 并标记仅由样式表隐藏引起，供合并阶段在主题独立识别出同一码时放行。
	if hasStyleHide && res.Status == VerificationCodeUnique {
		return VerificationCodeResult{
			Status:             VerificationCodeUncertain,
			Code:               res.Code,
			StyleHideUncertain: true,
		}
	}
	return res
}

// MergeVerificationCode 按设计真值表合并主题与正文结果，并回报是否因冲突或不确定需隐藏列表原按钮。
func MergeVerificationCode(subjectRes, bodyRes VerificationCodeResult) (VerificationCodeResult, bool) {
	if subjectRes.Status == VerificationCodeMultiple || subjectRes.Status == VerificationCodeUncertain {
		return VerificationCodeResult{Status: subjectRes.Status}, false
	}
	if bodyRes.Status == VerificationCodeUncertain {
		// 仅当主题独立识别出唯一码、正文未超限且排除内联隐藏和旧引用后也只识别到同一码，
		// 仅因样式表存在隐藏声明才不确定时，允许列表与阅读区复制。
		if bodyRes.StyleHideUncertain && subjectRes.Status == VerificationCodeUnique && subjectRes.Code == bodyRes.Code {
			return subjectRes, false
		}
		return VerificationCodeResult{Status: VerificationCodeUncertain}, subjectRes.Status == VerificationCodeUnique
	}
	if bodyRes.Status == VerificationCodeMultiple {
		return VerificationCodeResult{Status: VerificationCodeMultiple}, subjectRes.Status == VerificationCodeUnique
	}
	switch {
	case subjectRes.Status == VerificationCodeUnique && bodyRes.Status == VerificationCodeUnique:
		if subjectRes.Code == bodyRes.Code {
			return subjectRes, false
		}
		return VerificationCodeResult{Status: VerificationCodeMultiple}, true
	case bodyRes.Status == VerificationCodeUnique:
		return bodyRes, false
	case subjectRes.Status == VerificationCodeUnique:
		return subjectRes, false
	default:
		return VerificationCodeResult{Status: VerificationCodeNone}, false
	}
}

// stripPlainTextQuotes 移除常见邮件引用块和以 > 开头的引用行，只保留当前新写内容。
func stripPlainTextQuotes(text string) string {
	norm := strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(norm, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if trim == "" {
			kept = append(kept, line)
			continue
		}
		if trim[0] == '>' {
			continue
		}
		if mightBeQuoteDivider(trim) && plainQuoteDividerRe.MatchString(trim) {
			break
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

func mightBeQuoteDivider(trim string) bool {
	switch trim[0] {
	case '-', '_', 'O', 'o', 'F', 'f':
		return true
	}
	return strings.HasPrefix(trim, "在") || strings.HasPrefix(trim, "发件人")
}

// extractVisibleHTMLText 仅保留用户可见且非引用的 HTML 正文文字；不截断超大 HTML 或超长文本。
func extractVisibleHTMLText(rawHTML string) (visible string, hasStyleHide bool, overLimit bool) {
	if strings.TrimSpace(rawHTML) == "" {
		return "", false, false
	}
	if len(rawHTML) > maxSanitizeHTMLBytes {
		return "", false, true
	}
	doc, err := xhtml.Parse(strings.NewReader(rawHTML))
	if err != nil {
		return "", false, false
	}

	hasStyleHide = docHasStyleHideDecl(doc)
	body := findElement(doc, "body", 0)
	if body == nil {
		body = doc
	}

	var (
		out      strings.Builder
		lineBuf  strings.Builder
		hasLine  bool
		lastNL   bool
		exceeded bool
	)
	flushLine := func() {
		if lineBuf.Len() == 0 {
			if hasLine && !lastNL {
				out.WriteByte('\n')
				lastNL = true
			}
			return
		}
		clean := collapseInlineSpaces(lineBuf.String())
		lineBuf.Reset()
		if clean == "" {
			if hasLine && !lastNL {
				out.WriteByte('\n')
				lastNL = true
			}
			return
		}
		if out.Len() > 0 && !lastNL {
			out.WriteByte('\n')
		}
		if out.Len()+len(clean) > maxVerificationCodeTextBytes {
			exceeded = true
			return
		}
		out.WriteString(clean)
		hasLine = true
		lastNL = false
	}

	var walk func(*xhtml.Node, int)
	walk = func(n *xhtml.Node, depth int) {
		if exceeded {
			return
		}
		if depth > maxSanitizeDOMDepth {
			exceeded = true
			return
		}
		switch n.Type {
		case xhtml.TextNode:
			if n.Data != "" {
				lineBuf.WriteString(n.Data)
				if lineBuf.Len() > maxVerificationCodeTextBytes*2 {
					clean := collapseInlineSpaces(lineBuf.String())
					lineBuf.Reset()
					lineBuf.WriteString(clean)
					if lineBuf.Len() > maxVerificationCodeTextBytes {
						exceeded = true
						return
					}
				}
			}
		case xhtml.ElementNode:
			tag := strings.ToLower(n.Data)
			if tag == "style" || tag == "blockquote" || droppedSubtreeTags[tag] || isHiddenOrQuotedElement(n) {
				return
			}
			isBlock := htmlBlockTags[tag]
			if isBlock {
				flushLine()
				if exceeded {
					return
				}
			}
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				walk(c, depth+1)
				if exceeded {
					return
				}
			}
			if isBlock {
				flushLine()
			}
		case xhtml.DocumentNode:
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				walk(c, depth+1)
				if exceeded {
					return
				}
			}
		}
	}
	walk(body, 0)
	if !exceeded {
		flushLine()
	}
	if exceeded {
		return "", hasStyleHide, true
	}
	res := strings.TrimSpace(out.String())
	if len(res) > maxVerificationCodeTextBytes {
		return "", hasStyleHide, true
	}
	return res, hasStyleHide, false
}

// docHasStyleHideDecl 检查文档 <style> 块内是否存在任何隐藏声明（含 @media 等条件块）。
func docHasStyleHideDecl(doc *xhtml.Node) bool {
	found := false
	var visit func(*xhtml.Node, int)
	visit = func(n *xhtml.Node, depth int) {
		if found {
			return
		}
		if depth > maxSanitizeDOMDepth {
			found = true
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
				clean := cssCommentRe.ReplaceAllString(sb.String(), "")
				for _, m := range cssBlockBodyRe.FindAllStringSubmatch(clean, -1) {
					if len(m) >= 2 && styleDeclHidesContent(m[1]) {
						found = true
						return
					}
				}
				return
			}
			if tag != "head" && droppedSubtreeTags[tag] {
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			visit(c, depth+1)
		}
	}
	visit(doc, 0)
	return found
}

func collapseInlineSpaces(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inSpace := false
	for _, r := range s {
		if r == '\u200b' || r == '\u200c' || r == '\u200d' || r == '\ufeff' || r == '\u034f' {
			continue
		}
		if unicode.IsSpace(r) {
			if b.Len() > 0 && !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		b.WriteRune(r)
		inSpace = false
	}
	return strings.TrimSpace(b.String())
}

func isHiddenOrQuotedElement(n *xhtml.Node) bool {
	for _, a := range n.Attr {
		k := strings.ToLower(strings.TrimSpace(a.Key))
		v := strings.TrimSpace(a.Val)
		switch k {
		case "hidden":
			return true
		case "aria-hidden":
			if strings.EqualFold(v, "true") {
				return true
			}
		case "style":
			if styleDeclHidesContent(v) {
				return true
			}
		case "class":
			for _, cls := range strings.Fields(strings.ToLower(v)) {
				if isQuoteToken(cls) {
					return true
				}
			}
		case "id":
			if isQuoteToken(strings.ToLower(v)) {
				return true
			}
		}
	}
	return false
}

func isQuoteToken(tok string) bool {
	for _, q := range quoteAttrTokens {
		if tok == q || strings.Contains(tok, q) {
			return true
		}
	}
	return false
}

func styleDeclHidesContent(decl string) bool {
	clean := cssCommentRe.ReplaceAllString(decl, "")
	var zeroHeight, zeroWidth, overflowHidden bool
	for _, part := range strings.Split(clean, ";") {
		prop, val, ok := strings.Cut(part, ":")
		if !ok {
			continue
		}
		prop = strings.ToLower(strings.TrimSpace(prop))
		val = strings.ToLower(strings.TrimSpace(val))
		val = strings.TrimSpace(strings.TrimSuffix(val, "!important"))
		switch prop {
		case "display":
			if val == "none" {
				return true
			}
		case "visibility":
			if val == "hidden" || val == "collapse" {
				return true
			}
		case "mso-hide":
			if val == "all" {
				return true
			}
		case "opacity", "font-size", "max-height", "max-width":
			if isCSSZero(val) {
				return true
			}
		case "height":
			if isCSSZero(val) {
				zeroHeight = true
			}
		case "width":
			if isCSSZero(val) {
				zeroWidth = true
			}
		case "overflow", "overflow-y", "overflow-x":
			if val == "hidden" {
				overflowHidden = true
			}
		case "color":
			if val == "transparent" {
				return true
			}
		}
	}
	return (zeroHeight || zeroWidth) && overflowHidden
}

func isCSSZero(val string) bool {
	val = strings.TrimSpace(val)
	i := 0
	for i < len(val) && ((val[i] >= '0' && val[i] <= '9') || val[i] == '.') {
		i++
	}
	if i == 0 {
		return false
	}
	num, err := strconv.ParseFloat(val[:i], 64)
	if err != nil || num != 0 {
		return false
	}
	unit := strings.TrimSpace(val[i:])
	return unit == "" || unit == "px" || unit == "pt" || unit == "em" || unit == "rem" || unit == "%"
}

type vcCand struct {
	start int
	end   int
	code  string
	mixed bool
}

func extractVerificationCodeFromCleanText(text string) VerificationCodeResult {
	masked := maskNonCodeSpans(text)
	kwLocs := vcKeywordRe.FindAllStringIndex(masked, -1)
	useLocs := vcUseCodeLoginRe.FindAllStringSubmatchIndex(masked, -1)
	if len(kwLocs) == 0 && len(useLocs) == 0 {
		return VerificationCodeResult{Status: VerificationCodeNone}
	}

	found := make(map[string]bool, 2)
	var unique string
	add := func(code string) {
		if !found[code] {
			found[code] = true
			unique = code
		}
	}

	for _, loc := range useLocs {
		if len(loc) < 4 {
			continue
		}
		s, e := loc[2], loc[3]
		if !hasCleanCodeBoundary(masked, s, e) {
			continue
		}
		code, _, ok := normalizeCandidate(masked[s:e])
		if !ok {
			continue
		}
		add(code)
		if len(found) > 1 {
			return VerificationCodeResult{Status: VerificationCodeMultiple}
		}
	}

	var cands []vcCand
	if len(kwLocs) > 0 {
		cands = findValidCandidates(masked)
	}

	addAfterList := func(startIdx int) bool {
		add(cands[startIdx].code)
		if len(found) > 1 {
			return true
		}
		for j := startIdx + 1; j < len(cands); j++ {
			if !isValidCodeListSep(masked[cands[j-1].end:cands[j].start]) {
				break
			}
			add(cands[j].code)
			if len(found) > 1 {
				return true
			}
		}
		return false
	}

	for _, kw := range kwLocs {
		if len(cands) == 0 {
			break
		}
		ks, ke := kw[0], kw[1]
		// 1. 二分定位紧跟在提示语后的候选，命中后向后顺延检查并列码。
		afterIdx := sort.Search(len(cands), func(i int) bool { return cands[i].start >= ke })
		matchedAfterStrict := false
		if afterIdx < len(cands) {
			cand := cands[afterIdx]
			if isValidAfterBridge(masked[ke:cand.start], cand.mixed) {
				matchedAfterStrict = true
				if addAfterList(afterIdx) {
					return VerificationCodeResult{Status: VerificationCodeMultiple}
				}
			}
		}

		// 2. 二分定位紧邻提示语前的候选（不因后向命中跳过，确保同关键词前后多码触发冲突）。
		beforeIdx := sort.Search(len(cands), func(i int) bool { return cands[i].end > ks }) - 1
		matchedBefore := false
		if beforeIdx >= 0 {
			cand := cands[beforeIdx]
			if isValidBeforeBridge(masked[cand.end:ks], cand.mixed) {
				matchedBefore = true
				add(cand.code)
				for j := beforeIdx - 1; j >= 0; j-- {
					if !isValidCodeListSep(masked[cands[j].end:cands[j+1].start]) {
						break
					}
					add(cands[j].code)
					if len(found) > 1 {
						return VerificationCodeResult{Status: VerificationCodeMultiple}
					}
				}
			}
		}
		if len(found) > 1 {
			return VerificationCodeResult{Status: VerificationCodeMultiple}
		}

		// 3. 严格后桥未命中时，补充干净验证提示行后的同行冒号紧贴纯数字或紧接独立行纯数字。
		if !matchedAfterStrict && afterIdx < len(cands) && !cands[afterIdx].mixed {
			if isValidSameLineColonAfter(masked, ks, ke, cands[afterIdx]) {
				if addAfterList(afterIdx) {
					return VerificationCodeResult{Status: VerificationCodeMultiple}
				}
			} else if lastIdx, ok := matchStandaloneLineAfterPrompt(masked, ks, ke, cands, afterIdx, matchedBefore); ok {
				for j := afterIdx; j < lastIdx; j++ {
					add(cands[j].code)
					if len(found) > 1 {
						return VerificationCodeResult{Status: VerificationCodeMultiple}
					}
				}
				if addAfterList(lastIdx) {
					return VerificationCodeResult{Status: VerificationCodeMultiple}
				}
			}
		}
	}

	switch len(found) {
	case 0:
		return VerificationCodeResult{Status: VerificationCodeNone}
	case 1:
		return VerificationCodeResult{Status: VerificationCodeUnique, Code: unique}
	default:
		return VerificationCodeResult{Status: VerificationCodeMultiple}
	}
}

func maskNonCodeSpans(text string) string {
	buf := []byte(text)
	apply := func(re *regexp.Regexp) {
		for _, loc := range re.FindAllIndex(buf, -1) {
			for i := loc[0]; i < loc[1]; i++ {
				if buf[i] != '\n' {
					buf[i] = ' '
				}
			}
		}
	}
	if strings.Contains(text, "://") {
		apply(vcURLRe)
	}
	if strings.Contains(text, "www.") || strings.Contains(text, "WWW.") {
		apply(vcWWWRe)
	}
	if strings.IndexByte(text, '@') >= 0 {
		apply(vcEmailRe)
	}
	apply(vcDateRe)
	if strings.IndexByte(text, ':') >= 0 {
		apply(vcTimeRe)
	}
	if strings.ContainsAny(text, "¥￥$€£") {
		apply(vcMoneyPre)
	}
	apply(vcMoneySuf)
	if strings.ContainsAny(text, "- ") {
		apply(vcPhoneRe)
	}
	return string(buf)
}

func findValidCandidates(text string) []vcCand {
	locs := vcCandidateRe.FindAllStringIndex(text, -1)
	out := make([]vcCand, 0, len(locs))
	for _, loc := range locs {
		s, e := loc[0], loc[1]
		if !hasCleanCodeBoundary(text, s, e) {
			continue
		}
		code, mixed, ok := normalizeCandidate(text[s:e])
		if !ok {
			continue
		}
		beforeCtx := text[max(0, s-48):s]
		if idx := strings.LastIndexByte(beforeCtx, '\n'); idx >= 0 {
			beforeCtx = beforeCtx[idx+1:]
		}
		if vcNoiseBeforeRe.MatchString(beforeCtx) {
			continue
		}
		if vcNoiseAfterRe.MatchString(text[e:min(len(text), e+24)]) {
			continue
		}
		out = append(out, vcCand{start: s, end: e, code: code, mixed: mixed})
	}
	return out
}

func hasCleanCodeBoundary(text string, start, end int) bool {
	if start > 0 {
		r, sz := utf8.DecodeLastRuneInString(text[:start])
		if isCodeNeighborBlocked(r) {
			return false
		}
		if (r == '.' || r == '-') && start-sz > 0 {
			prev, _ := utf8.DecodeLastRuneInString(text[:start-sz])
			if (r == '.' && isASCIIDigit(prev)) || (r == '-' && isASCIIAlnum(prev)) {
				return false
			}
		}
	}
	if end < len(text) {
		r, sz := utf8.DecodeRuneInString(text[end:])
		if isCodeNeighborBlocked(r) {
			return false
		}
		if (r == '.' || r == '-') && end+sz < len(text) {
			next, _ := utf8.DecodeRuneInString(text[end+sz:])
			if (r == '.' && isASCIIDigit(next)) || (r == '-' && isASCIIAlnum(next)) {
				return false
			}
		}
	}
	return true
}

func isASCIIDigit(r rune) bool { return r >= '0' && r <= '9' }

func isASCIIAlnum(r rune) bool {
	return isASCIIDigit(r) || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

func isCodeNeighborBlocked(r rune) bool {
	return isASCIIAlnum(r) || r == '_' || r == '/' || r == '@'
}

func normalizeCandidate(raw string) (code string, mixed bool, ok bool) {
	if len(raw) == 7 && raw[3] == ' ' {
		if isAllDigits(raw[:3]) && isAllDigits(raw[4:]) {
			return raw[:3] + raw[4:], false, true
		}
		return "", false, false
	}
	if strings.ContainsRune(raw, '\u00a0') {
		parts := strings.Split(raw, "\u00a0")
		if len(parts) == 2 && len(parts[0]) == 3 && len(parts[1]) == 3 && isAllDigits(parts[0]) && isAllDigits(parts[1]) {
			return parts[0] + parts[1], false, true
		}
		return "", false, false
	}
	if isAllDigits(raw) {
		return raw, false, len(raw) >= 4 && len(raw) <= 8
	}
	if len(raw) < 6 || len(raw) > 8 {
		return "", false, false
	}
	hasLetter, hasDigit := false, false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
			hasLetter = true
		default:
			return "", false, false
		}
	}
	return raw, true, hasLetter && hasDigit
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isValidCodeListSep(sep string) bool {
	if len(sep) == 0 || len(sep) > maxListSepBytes {
		return false
	}
	return vcListSepRe.MatchString(sep)
}

func isValidAfterBridge(bridge string, mixed bool) bool {
	if len(bridge) == 0 {
		return true
	}
	maxRunes := maxAfterBridgeRunes
	if mixed {
		maxRunes = maxMixedBridgeRunes
	}
	if len(bridge) > maxRunes*utf8.UTFMax || utf8.RuneCountInString(bridge) > maxRunes {
		return false
	}
	if strings.Count(bridge, "\n") > 2 || strings.ContainsAny(bridge, "。.!！?？;；") || vcBridgeNoiseRe.MatchString(bridge) {
		return false
	}
	if mixed {
		return !strings.ContainsAny(bridge, ",，") && (strings.TrimSpace(bridge) == "" || vcAfterBridgeRe.MatchString(bridge))
	}
	return vcAfterBridgeRe.MatchString(bridge)
}

func isValidBeforeBridge(bridge string, mixed bool) bool {
	maxRunes := maxBeforeBridgeRunes
	if mixed {
		maxRunes = maxMixedBridgeRunes
	}
	if len(bridge) > maxRunes*utf8.UTFMax || utf8.RuneCountInString(bridge) > maxRunes {
		return false
	}
	if strings.Count(bridge, "\n") > 1 || strings.ContainsAny(bridge, "。.!！?？;；,，") || vcBridgeNoiseRe.MatchString(bridge) {
		return false
	}
	return vcBeforeBridgeRe.MatchString(bridge)
}

const vcLineDecorCutset = " \t\u00a0()（）【】[]「」\"'“”‘’*`"

func promptPrefixStart(text string, ks int) int {
	lo := max(0, ks-maxPromptPrefixScan)
	if idx := strings.LastIndexByte(text[lo:ks], '\n'); idx >= 0 {
		return lo + idx + 1
	}
	return lo
}

// isValidSameLineColonAfter 检查关键词同行冒号后紧贴纯数字的引导句（如「输入此临时验证码以继续：038261」）。
func isValidSameLineColonAfter(text string, ks, ke int, cand vcCand) bool {
	bridge := text[ke:cand.start]
	if len(bridge) > maxPromptColonTailRunes*utf8.UTFMax || utf8.RuneCountInString(bridge) > maxPromptColonTailRunes {
		return false
	}
	if strings.ContainsAny(bridge, "\n。.!！?？;；,，、") || vcBridgeNoiseRe.MatchString(text[promptPrefixStart(text, ks):cand.start]) {
		return false
	}
	trimmed := strings.TrimRight(bridge, vcLineDecorCutset)
	return strings.HasSuffix(trimmed, ":") || strings.HasSuffix(trimmed, "：")
}

// matchStandaloneLineAfterPrompt 检查干净验证提示行后紧接（最多隔 1 空行）的独立纯数字行。
func matchStandaloneLineAfterPrompt(text string, ks, ke int, cands []vcCand, afterIdx int, matchedBefore bool) (int, bool) {
	tailLimit := min(len(text), ke+maxPromptLineTailRunes*utf8.UTFMax+1)
	nlRel := strings.IndexByte(text[ke:tailLimit], '\n')
	if nlRel < 0 {
		return -1, false
	}
	lineEnd := ke + nlRel
	lineStart := promptPrefixStart(text, ks)
	line := text[lineStart:lineEnd]
	if vcBridgeNoiseRe.MatchString(line) || vcNoiseBeforeRe.MatchString(line) {
		return -1, false
	}
	tail := strings.TrimSpace(text[ke:lineEnd])
	if utf8.RuneCountInString(tail) > maxPromptLineTailRunes {
		return -1, false
	}
	hasColon := strings.HasSuffix(tail, ":") || strings.HasSuffix(tail, "：")
	if matchedBefore && !hasColon {
		return -1, false
	}
	tailCore := strings.TrimRight(tail, ":：。.!！")
	if strings.ContainsAny(tailCore, "。.!！?？;；") {
		return -1, false
	}

	pos := lineEnd + 1
	blankLines := 0
	nextStart, nextEnd := -1, -1
	for pos < len(text) {
		scanEnd := min(len(text), pos+maxStandaloneLineBytes)
		nl := strings.IndexByte(text[pos:scanEnd], '\n')
		end := scanEnd
		if nl >= 0 {
			end = pos + nl
		} else if scanEnd < len(text) {
			// 该行明显超过独立验证码行长度，不可能是独立纯数字行。
			return -1, false
		}
		if strings.TrimSpace(text[pos:end]) != "" {
			nextStart, nextEnd = pos, end
			break
		}
		blankLines++
		if blankLines > 1 || nl < 0 {
			return -1, false
		}
		pos = end + 1
	}
	if nextStart < 0 {
		return -1, false
	}

	first := cands[afterIdx]
	if first.start < nextStart || first.end > nextEnd {
		return -1, false
	}
	if strings.Trim(text[nextStart:first.start], vcLineDecorCutset) != "" {
		return -1, false
	}
	lastIdx := afterIdx
	for j := afterIdx + 1; j < len(cands) && cands[j].end <= nextEnd; j++ {
		if cands[j].mixed || !isValidCodeListSep(text[cands[j-1].end:cands[j].start]) {
			return -1, false
		}
		lastIdx = j
	}
	if strings.Trim(text[cands[lastIdx].end:nextEnd], vcLineDecorCutset) != "" {
		return -1, false
	}
	return lastIdx, true
}
