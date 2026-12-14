package render

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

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
