package render

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"strings"
	"unicode/utf8"

	"github.com/emersion/go-message"
	"github.com/emersion/go-message/charset"
	gomail "github.com/emersion/go-message/mail"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/transform"
)

func init() {
	// Register Chinese and common legacy email charsets with go-message.
	registerCharset := func(enc encoding.Encoding, names ...string) {
		for _, name := range names {
			charset.RegisterEncoding(name, enc)
		}
	}
	registerCharset(simplifiedchinese.GB18030, "gb18030", "gbk", "gb2312", "cp936", "x-gbk", "csgb2312")
	registerCharset(simplifiedchinese.HZGB2312, "hz-gb-2312")
	registerCharset(traditionalchinese.Big5, "big5", "big5-hkscs", "csbig5")
	registerCharset(charmap.Windows1252, "windows-1252", "cp1252")
	registerCharset(charmap.ISO8859_1, "iso-8859-1", "latin1")
	registerCharset(japanese.ShiftJIS, "shift_jis", "sjis", "cp932")
	registerCharset(japanese.ISO2022JP, "iso-2022-jp")
	registerCharset(japanese.EUCJP, "euc-jp")
	registerCharset(korean.EUCKR, "euc-kr", "ks_c_5601-1987")
}

// DecodeHeader decodes RFC 2047 encoded words (supporting GB18030/GBK/Big5/UTF-8).
func DecodeHeader(raw string) string {
	if raw == "" {
		return ""
	}
	dec := &mime.WordDecoder{
		CharsetReader: func(cs string, input io.Reader) (io.Reader, error) {
			return charset.Reader(cs, input)
		},
	}
	decoded, err := dec.DecodeHeader(raw)
	if err != nil {
		return raw
	}
	return decoded
}

// ParsedInline holds an inline cid: resource extracted from a MIME message.
type ParsedInline struct {
	CID         string
	ContentType string
	Data        []byte
}

// ErrAttachmentTooLarge is returned when an attachment exceeds MaxMIMEPartBytes.
var ErrAttachmentTooLarge = errors.New("attachment exceeds maximum size limit")

// ParsedAttachment holds an attachment extracted from a MIME message.
type ParsedAttachment struct {
	ID          string
	Filename    string
	ContentType string
	Size        int64
	TooLarge    bool
	Data        []byte
}

// ParsedMessage is the structured output of parsing a raw RFC 5322 / MIME email.
type ParsedMessage struct {
	PlainText   string
	HTML        string
	Snippet     string
	Inlines     []ParsedInline
	Attachments []ParsedAttachment
}

// MaxAttachmentBytes is the per-part safety limit (25 MiB) enforced on decoded attachments.
const MaxAttachmentBytes = 25 * 1024 * 1024

const (
	maxMIMEPartBytes     = MaxAttachmentBytes // 25 MiB safety cap per part
	maxMIMETextPartBytes = 4 * 1024 * 1024    // 单个纯文本/HTML 正文上限
	maxMIMETotalBytes    = 50 * 1024 * 1024   // 单封邮件累计解码上限，防止多 part 叠加 OOM
	maxMIMEParts         = 128                // 单封邮件最多解析 part 数
)

// ParseMIME parses a raw RFC 5322 email into plain text, HTML, inline cid: resources,
// attachments (with sanitized filenames), and a clean snippet.
func ParseMIME(raw []byte) (*ParsedMessage, error) {
	mr, err := gomail.CreateReader(bytes.NewReader(raw))
	if err != nil {
		// Fallback for non-standard/unknown top-level charset or plain text messages.
		if message.IsUnknownCharset(err) && mr != nil {
			// Continue reading with fallback bytes.
		} else {
			fallback := raw
			if len(fallback) > maxMIMETextPartBytes {
				fallback = fallback[:maxMIMETextPartBytes]
			}
			plain := strings.TrimSpace(string(fallback))
			return &ParsedMessage{
				PlainText: plain,
				Snippet:   makeSnippet(plain, 80),
			}, nil
		}
	}
	defer mr.Close()

	out := &ParsedMessage{}
	var plainParts []string
	var htmlParts []string
	attIdx := 0
	partCount := 0
	var totalBytes int64

	for partCount < maxMIMEParts && totalBytes < maxMIMETotalBytes {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			if message.IsUnknownCharset(err) && p != nil {
				// Best-effort continue with raw bytes.
			} else {
				break
			}
		}
		partCount++
		remaining := maxMIMETotalBytes - totalBytes
		if remaining <= 0 {
			break
		}

		switch h := p.Header.(type) {
		case *gomail.InlineHeader:
			ct, params, _ := h.ContentType()
			ct = strings.ToLower(strings.TrimSpace(ct))
			cid := NormalizeCIDHeader(h.Get("Content-ID"))
			disp, dispParams, _ := h.ContentDisposition()

			partLimit := min(int64(maxMIMEPartBytes), remaining)
			isTextPart := cid == "" && disp != "attachment" && (ct == "text/plain" || ct == "" || ct == "text/html")
			if isTextPart {
				partLimit = min(int64(maxMIMETextPartBytes), remaining)
			}
			data, exceeded, rErr := readLimited(p.Body, partLimit)
			if rErr != nil && len(data) == 0 {
				continue
			}
			// 无论是否超限都计入累计读取量，防止大量超限 part 反复分配内存。
			totalBytes += int64(len(data))
			exceededPartCap := exceeded && partLimit == maxMIMEPartBytes

			// Inline image or CID-referenced asset.
			if cid != "" && !strings.HasPrefix(ct, "text/") {
				if !exceeded {
					out.Inlines = append(out.Inlines, ParsedInline{
						CID:         cid,
						ContentType: ct,
						Data:        data,
					})
				}
				continue
			}
			if disp == "attachment" {
				attIdx++
				name := dispParams["filename"]
				if name == "" {
					name = params["name"]
				}
				att := ParsedAttachment{
					ID:          fmt.Sprintf("att-%d", attIdx),
					Filename:    SanitizeFilename(DecodeHeader(name)),
					ContentType: ct,
					Size:        int64(len(data)),
					TooLarge:    exceeded,
				}
				if !exceeded {
					att.Data = data
				} else if exceededPartCap {
					att.Size = maxMIMEPartBytes + 1
				}
				out.Attachments = append(out.Attachments, att)
				continue
			}

			text := decodeCharsetIfNeeded(data, params["charset"], false)
			switch ct {
			case "text/plain", "":
				plainParts = append(plainParts, text)
			case "text/html":
				htmlParts = append(htmlParts, text)
			default:
				// Non-text inline without CID (e.g. inline PDF/image): expose as attachment.
				attIdx++
				name := dispParams["filename"]
				if name == "" {
					name = params["name"]
				}
				att := ParsedAttachment{
					ID:          fmt.Sprintf("att-%d", attIdx),
					Filename:    SanitizeFilename(DecodeHeader(name)),
					ContentType: ct,
					Size:        int64(len(data)),
					TooLarge:    exceeded,
				}
				if !exceeded {
					att.Data = data
				} else if exceededPartCap {
					att.Size = maxMIMEPartBytes + 1
				}
				out.Attachments = append(out.Attachments, att)
			}

		case *gomail.AttachmentHeader:
			ct, params, _ := h.ContentType()
			name, _ := h.Filename()
			if name == "" {
				name = params["name"]
			}
			cid := NormalizeCIDHeader(h.Get("Content-ID"))
			partLimit := min(int64(maxMIMEPartBytes), remaining)
			data, exceeded, rErr := readLimited(p.Body, partLimit)
			if rErr != nil && len(data) == 0 {
				continue
			}
			totalBytes += int64(len(data))
			exceededPartCap := exceeded && partLimit == maxMIMEPartBytes
			if cid != "" && strings.HasPrefix(strings.ToLower(ct), "image/") && !exceeded {
				out.Inlines = append(out.Inlines, ParsedInline{
					CID:         cid,
					ContentType: strings.ToLower(strings.TrimSpace(ct)),
					Data:        data,
				})
			}
			attIdx++
			att := ParsedAttachment{
				ID:          fmt.Sprintf("att-%d", attIdx),
				Filename:    SanitizeFilename(DecodeHeader(name)),
				ContentType: strings.ToLower(strings.TrimSpace(ct)),
				Size:        int64(len(data)),
				TooLarge:    exceeded,
			}
			if !exceeded {
				att.Data = data
			} else if exceededPartCap {
				att.Size = maxMIMEPartBytes + 1
			}
			out.Attachments = append(out.Attachments, att)
		}
	}

	out.PlainText = strings.TrimSpace(strings.Join(plainParts, "\n\n"))
	out.HTML = strings.TrimSpace(strings.Join(htmlParts, "\n"))

	// If no text/plain part was provided, derive searchable plain text from sanitized HTML.
	if out.PlainText == "" && out.HTML != "" {
		san := SanitizeHTML(out.HTML, SanitizeOptions{})
		out.PlainText = san.PlainText
	}
	out.Snippet = makeSnippet(out.PlainText, 80)
	return out, nil
}

func readLimited(r io.Reader, limit int64) ([]byte, bool, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(b)) > limit {
		return b[:limit], true, err
	}
	return b, false, err
}

// DecodeTransferEncoding decodes a raw IMAP BODY.PEEK[part] payload according to its
// Content-Transfer-Encoding while enforcing maxBytes without silent truncation.
func DecodeTransferEncoding(raw []byte, encoding string, maxBytes int64) ([]byte, bool, error) {
	if maxBytes <= 0 {
		maxBytes = MaxAttachmentBytes
	}
	var reader io.Reader = bytes.NewReader(raw)
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		reader = base64.NewDecoder(base64.StdEncoding, bytes.NewReader(raw))
	case "quoted-printable":
		reader = quotedprintable.NewReader(bytes.NewReader(raw))
	}
	data, exceeded, err := readLimited(reader, maxBytes)
	if exceeded {
		return nil, true, nil
	}
	if err != nil && strings.EqualFold(strings.TrimSpace(encoding), "base64") {
		// Retry with non-padded base64 for lenient senders.
		r2 := base64.NewDecoder(base64.RawStdEncoding, bytes.NewReader(bytes.TrimRight(bytes.ReplaceAll(bytes.ReplaceAll(raw, []byte("\r"), nil), []byte("\n"), nil), "=")))
		if d2, ex2, err2 := readLimited(r2, maxBytes); err2 == nil {
			if ex2 {
				return nil, true, nil
			}
			return d2, false, nil
		}
	}
	return data, false, err
}

// DecodeTextCharset decodes raw part bytes into UTF-8 using the declared MIME charset.
func DecodeTextCharset(data []byte, cs string) string {
	return decodeCharsetIfNeeded(data, cs, true)
}

// MakeSnippet creates a normalized short plain-text preview up to maxRunes runes.
func MakeSnippet(plain string, maxRunes int) string {
	return makeSnippet(plain, maxRunes)
}

func decodeCharsetIfNeeded(data []byte, cs string, rawStream bool) string {
	normCS := strings.ToLower(strings.TrimSpace(cs))
	if normCS == "utf-8" || normCS == "utf8" || normCS == "us-ascii" {
		return string(data)
	}
	if normCS == "" {
		if isValidUTF8Bytes(data) {
			return string(data)
		}
		// 无字符集声明且非合法 UTF-8 时兜底尝试 GB18030。
		if b, err := io.ReadAll(io.LimitReader(transform.NewReader(bytes.NewReader(data), simplifiedchinese.GB18030.NewDecoder()), maxMIMETextPartBytes)); err == nil {
			return string(b)
		}
		return string(data)
	}
	// go-message/mail 已对已注册字符集自动解码，仅在非原始流且已是合法 UTF-8 时跳过二次转码；
	// 原始字节流需兼容 iso-2022-jp / hz-gb-2312 等 7-bit 编码（其字节本身满足 ASCII/UTF-8）。
	if !rawStream && isValidUTF8Bytes(data) {
		return string(data)
	}
	reader, err := charset.Reader(normCS, bytes.NewReader(data))
	if err != nil {
		if !isValidUTF8Bytes(data) {
			if b, err2 := io.ReadAll(io.LimitReader(transform.NewReader(bytes.NewReader(data), simplifiedchinese.GB18030.NewDecoder()), maxMIMETextPartBytes)); err2 == nil {
				return string(b)
			}
		}
		return string(data)
	}
	if b, err := io.ReadAll(io.LimitReader(reader, maxMIMETextPartBytes)); err == nil {
		return string(b)
	}
	return string(data)
}

func isValidUTF8Bytes(b []byte) bool {
	return utf8.Valid(b) && !bytes.ContainsRune(b, '\uFFFD')
}

func makeSnippet(plain string, maxRunes int) string {
	norm := normalizePlainText(plain)
	r := []rune(norm)
	if len(r) <= maxRunes {
		return norm
	}
	return string(r[:maxRunes]) + "…"
}
