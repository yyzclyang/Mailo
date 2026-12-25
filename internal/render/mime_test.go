package render

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/simplifiedchinese"
)

func TestParseMIMEChineseGBKInlineAndSanitizedAttachment(t *testing.T) {
	gbkText, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("你好，这是一封 GBK 中文正文。"))
	if err != nil {
		t.Fatal(err)
	}
	gbkSubjBytes, _ := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("中文主题测试"))
	encodedSubj := "=?GB18030?B?" + base64.StdEncoding.EncodeToString(gbkSubjBytes) + "?="

	if got := DecodeHeader(encodedSubj); got != "中文主题测试" {
		t.Fatalf("DecodeHeader GB18030 failed: got %q", got)
	}

	raw := fmt.Sprintf(
		"From: =?UTF-8?B?%s?= <sender@163.com>\r\n"+
			"To: user@qq.com\r\n"+
			"Subject: %s\r\n"+
			"MIME-Version: 1.0\r\n"+
			"Content-Type: multipart/mixed; boundary=\"mix\"\r\n\r\n"+
			"--mix\r\n"+
			"Content-Type: multipart/related; boundary=\"rel\"\r\n\r\n"+
			"--rel\r\n"+
			"Content-Type: text/plain; charset=gbk\r\n"+
			"Content-Transfer-Encoding: base64\r\n\r\n"+
			"%s\r\n"+
			"--rel\r\n"+
			"Content-Type: text/html; charset=utf-8\r\n\r\n"+
			"<p>HTML 中文正文</p><img src=\"cid:logo@163\">\r\n"+
			"--rel\r\n"+
			"Content-Type: image/png\r\n"+
			"Content-ID: <logo@163>\r\n"+
			"Content-Disposition: inline\r\n"+
			"Content-Transfer-Encoding: base64\r\n\r\n"+
			"%s\r\n"+
			"--rel--\r\n"+
			"--mix\r\n"+
			"Content-Type: application/pdf\r\n"+
			"Content-Disposition: attachment; filename=\"../../secret/报告.pdf\"\r\n"+
			"Content-Transfer-Encoding: base64\r\n\r\n"+
			"%s\r\n"+
			"--mix--\r\n",
		base64.StdEncoding.EncodeToString([]byte("张三")),
		encodedSubj,
		base64.StdEncoding.EncodeToString(gbkText),
		base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nFAKEPNG")),
		base64.StdEncoding.EncodeToString([]byte("%PDF-1.4 fake")),
	)

	parsed, err := ParseMIME([]byte(raw))
	if err != nil {
		t.Fatalf("ParseMIME: %v", err)
	}
	if !strings.Contains(parsed.PlainText, "你好，这是一封 GBK 中文正文。") {
		t.Fatalf("GBK plain text mismatch: %q", parsed.PlainText)
	}
	if !strings.Contains(parsed.HTML, "HTML 中文正文") {
		t.Fatalf("HTML mismatch: %q", parsed.HTML)
	}
	if len(parsed.Inlines) != 1 || parsed.Inlines[0].CID != "logo@163" || !bytes.HasPrefix(parsed.Inlines[0].Data, []byte("\x89PNG")) {
		t.Fatalf("inline resource mismatch: %+v", parsed.Inlines)
	}
	if len(parsed.Attachments) != 1 || parsed.Attachments[0].Filename != "报告.pdf" || string(parsed.Attachments[0].Data) != "%PDF-1.4 fake" {
		t.Fatalf("attachment mismatch: %+v", parsed.Attachments)
	}
	if parsed.Snippet == "" {
		t.Fatalf("expected non-empty snippet")
	}
}

func TestParseMIMEOversizedAttachmentFlaggedTooLarge(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteString("From: sender@example.com\r\n")
	buf.WriteString("To: user@example.com\r\n")
	buf.WriteString("Subject: Oversized Attachment\r\n")
	buf.WriteString("MIME-Version: 1.0\r\n")
	buf.WriteString("Content-Type: multipart/mixed; boundary=\"big\"\r\n\r\n")
	buf.WriteString("--big\r\n")
	buf.WriteString("Content-Type: text/plain; charset=utf-8\r\n\r\n")
	buf.WriteString("Body text\r\n")
	buf.WriteString("--big\r\n")
	buf.WriteString("Content-Type: application/octet-stream\r\n")
	buf.WriteString("Content-Disposition: attachment; filename=\"huge.bin\"\r\n")
	buf.WriteString("Content-Transfer-Encoding: binary\r\n\r\n")
	buf.Write(bytes.Repeat([]byte{'A'}, maxMIMEPartBytes+16))
	buf.WriteString("\r\n--big--\r\n")

	parsed, err := ParseMIME(buf.Bytes())
	if err != nil {
		t.Fatalf("ParseMIME: %v", err)
	}
	if len(parsed.Attachments) != 1 {
		t.Fatalf("expected 1 attachment, got %d", len(parsed.Attachments))
	}
	att := parsed.Attachments[0]
	if !att.TooLarge {
		t.Fatalf("expected oversized attachment to be flagged TooLarge=true")
	}
	if len(att.Data) != 0 {
		t.Fatalf("expected oversized attachment Data to be nil/empty instead of silently truncated, got %d bytes", len(att.Data))
	}
}

func TestDecodeTransferEncodingCharsetAndSnippet(t *testing.T) {
	// 1. Base64 标准与无 padding 宽松解码 + quoted-printable + 7bit + 超限拦截
	b64, exceeded, err := DecodeTransferEncoding([]byte(base64.StdEncoding.EncodeToString([]byte("hello world"))), "base64", 64)
	if err != nil || exceeded || string(b64) != "hello world" {
		t.Fatalf("base64 decode failed: %q ex=%v err=%v", b64, exceeded, err)
	}
	unpadded, exceeded, err := DecodeTransferEncoding([]byte(base64.RawStdEncoding.EncodeToString([]byte("lenient"))), "BASE64", 64)
	if err != nil || exceeded || string(unpadded) != "lenient" {
		t.Fatalf("unpadded base64 decode failed: %q ex=%v err=%v", unpadded, exceeded, err)
	}
	qp, exceeded, err := DecodeTransferEncoding([]byte("hello=20=E4=B8=AD=E6=96=87"), "quoted-printable", 64)
	if err != nil || exceeded || string(qp) != "hello 中文" {
		t.Fatalf("quoted-printable decode failed: %q ex=%v err=%v", qp, exceeded, err)
	}
	plain, exceeded, err := DecodeTransferEncoding([]byte("raw-bytes"), "7bit", 64)
	if err != nil || exceeded || string(plain) != "raw-bytes" {
		t.Fatalf("7bit decode failed: %q ex=%v err=%v", plain, exceeded, err)
	}
	over, exceeded, err := DecodeTransferEncoding([]byte(base64.StdEncoding.EncodeToString([]byte("1234567890"))), "base64", 5)
	if err != nil || !exceeded || over != nil {
		t.Fatalf("expected exceeded=true with nil data, got %q ex=%v err=%v", over, exceeded, err)
	}

	// 2. DecodeTextCharset：无声明 GB18030 自动兜底 & 7-bit ISO-2022-JP / HZ-GB-2312 原始字节流解码
	gbBytes, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("未标注编码的中文内容"))
	if err != nil {
		t.Fatal(err)
	}
	if got := DecodeTextCharset(gbBytes, ""); got != "未标注编码的中文内容" {
		t.Fatalf("GB18030 fallback failed: got %q", got)
	}
	if got := DecodeTextCharset(gbBytes, "x-unknown-charset"); got != "未标注编码的中文内容" {
		t.Fatalf("unknown charset GB18030 fallback failed: got %q", got)
	}
	iso2022Bytes, err := japanese.ISO2022JP.NewEncoder().Bytes([]byte("こんにちは"))
	if err != nil {
		t.Fatal(err)
	}
	if got := DecodeTextCharset(iso2022Bytes, "iso-2022-jp"); got != "こんにちは" {
		t.Fatalf("ISO-2022-JP 7-bit decode failed: got %q", got)
	}
	if got := DecodeTextCharset([]byte("纯UTF8"), "utf-8"); got != "纯UTF8" {
		t.Fatalf("UTF-8 passthrough failed: got %q", got)
	}

	// 3. MakeSnippet 空白折叠与按 rune 截断
	if got := MakeSnippet("  第一行\r\n\t  第二行  ", 20); got != "第一行 第二行" {
		t.Fatalf("MakeSnippet normalization mismatch: %q", got)
	}
	if got := MakeSnippet("一二三四五六七八九十", 5); got != "一二三四五…" {
		t.Fatalf("MakeSnippet rune truncation mismatch: %q", got)
	}
}

func TestParseMIMEPartCapAndHTMLFallback(t *testing.T) {
	// 1. 仅含 text/html 时自动从清洗结果派生 PlainText 与 Snippet
	htmlOnly := "From: a@example.com\r\nSubject: HTML\r\nMIME-Version: 1.0\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<style>p{color:red}</style><p>你好 <b>世界</b></p>"
	parsed, err := ParseMIME([]byte(htmlOnly))
	if err != nil {
		t.Fatalf("ParseMIME html-only failed: %v", err)
	}
	if !strings.Contains(parsed.PlainText, "你好") || !strings.Contains(parsed.Snippet, "世界") {
		t.Fatalf("expected derived PlainText/Snippet from HTML, got plain=%q snippet=%q", parsed.PlainText, parsed.Snippet)
	}

	// 2. 超过 maxMIMEParts (128) 的邮件必须截停防止资源耗尽
	var many bytes.Buffer
	many.WriteString("From: a@example.com\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=\"m\"\r\n\r\n")
	for i := 0; i < maxMIMEParts+20; i++ {
		many.WriteString("--m\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=\"f.bin\"\r\n\r\nx\r\n")
	}
	many.WriteString("--m--\r\n")
	parsedMany, err := ParseMIME(many.Bytes())
	if err != nil {
		t.Fatalf("ParseMIME many parts failed: %v", err)
	}
	if len(parsedMany.Attachments) != maxMIMEParts {
		t.Fatalf("expected exactly %d parts parsed before cap, got %d", maxMIMEParts, len(parsedMany.Attachments))
	}
}
