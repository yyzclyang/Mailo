package webview

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"mailo/internal/render"
)

const (
	// Scheme is the custom URL scheme served purely from Go memory (no local HTTP server).
	Scheme = "mailo-msg"

	blankHost = "blank"
	blankURL  = Scheme + "://" + blankHost + "/empty.html"
)

// Resource represents a binary asset (inline cid: image or Go-fetched remote image)
// scoped strictly to a single email render token.
type Resource struct {
	ContentType string
	Data        []byte
}

// RenderInput holds everything needed to display one sanitized HTML email.
type RenderInput struct {
	RawHTML         string
	InlineResources map[string]Resource // key: normalized CID
	RemoteResources map[string]Resource // key: remote URL (only when authorized & verified)
	DarkMode        bool
	LightBackground bool
}

// RenderSlot manages the single active per-email memory store behind mailo-msg://.
// Switching or clearing immediately revokes the previous token so stale or malicious
// pages cannot access another email's resources.
type RenderSlot struct {
	mu           sync.RWMutex
	activeToken  string
	documentHTML string
	inlineByCID  map[string]Resource
	remoteByID   map[string]Resource
	darkMode     bool
}

// NewRenderSlot creates an empty RenderSlot.
func NewRenderSlot() *RenderSlot {
	return &RenderSlot{}
}

// Activate sanitizes input, generates a fresh random token, swaps it in atomically
// (revoking any previous token), and returns the token-scoped URL and sanitize metadata.
func (s *RenderSlot) Activate(input RenderInput) (string, render.SanitizeResult) {
	token := randomToken()

	inlineCIDs := make(map[string]bool, len(input.InlineResources))
	inlineCopy := make(map[string]Resource, len(input.InlineResources))
	for k, res := range input.InlineResources {
		norm := render.NormalizeCIDHeader(k)
		if norm == "" || len(res.Data) == 0 {
			continue
		}
		// 仅放行通过魔数校验的安全光栅图像，阻断内联 SVG/HTML/XML 进入 WebView。
		safeCT, err := render.VerifySafeRasterImage(res.ContentType, res.Data)
		if err != nil {
			continue
		}
		inlineCIDs[norm] = true
		inlineCopy[norm] = Resource{ContentType: safeCT, Data: res.Data}
	}

	remoteMap := make(map[string]string, len(input.RemoteResources))
	remoteByID := make(map[string]Resource, len(input.RemoteResources))
	idx := 0
	for rawURL, res := range input.RemoteResources {
		if len(res.Data) == 0 {
			continue
		}
		safeCT, err := render.VerifySafeRasterImage(res.ContentType, res.Data)
		if err != nil {
			continue
		}
		idx++
		id := fmt.Sprintf("%d", idx)
		remoteMap[rawURL] = fmt.Sprintf("%s://%s/remote/%s", Scheme, token, id)
		remoteByID[id] = Resource{ContentType: safeCT, Data: res.Data}
	}

	sanitized := render.SanitizeHTML(input.RawHTML, render.SanitizeOptions{
		Token:           token,
		InlineCIDs:      inlineCIDs,
		RemoteImageMap:  remoteMap,
		DarkMode:        input.DarkMode,
		LightBackground: input.LightBackground,
	})

	s.mu.Lock()
	s.activeToken = token
	s.documentHTML = sanitized.Document
	s.inlineByCID = inlineCopy
	s.remoteByID = remoteByID
	s.darkMode = input.DarkMode
	s.mu.Unlock()

	return fmt.Sprintf("%s://%s/body.html", Scheme, token), sanitized
}

// Clear revokes the active token and frees all email resources immediately.
func (s *RenderSlot) Clear(darkMode bool) {
	s.mu.Lock()
	s.activeToken = ""
	s.documentHTML = ""
	s.inlineByCID = nil
	s.remoteByID = nil
	s.darkMode = darkMode
	s.mu.Unlock()
}

// ActiveBodyURL returns the exact URL allowed for the currently active render.
func (s *RenderSlot) ActiveBodyURL() string {
	s.mu.RLock()
	tok := s.activeToken
	s.mu.RUnlock()
	if tok == "" {
		return blankURL
	}
	return fmt.Sprintf("%s://%s/body.html", Scheme, tok)
}

// ServeHTTP serves mailo-msg:// requests strictly scoped to the active token.
func (s *RenderSlot) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host := strings.ToLower(r.URL.Host)
	p := r.URL.Path

	s.mu.RLock()
	activeToken := s.activeToken
	docHTML := s.documentHTML
	inlineMap := s.inlineByCID
	remoteMap := s.remoteByID
	darkMode := s.darkMode
	s.mu.RUnlock()

	imgSrc := Scheme + ":"
	if activeToken != "" {
		imgSrc = Scheme + "://" + activeToken
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy",
		fmt.Sprintf("default-src 'none'; img-src %s; style-src 'unsafe-inline'; font-src 'none'; script-src 'none'; connect-src 'none'; frame-src 'none'; object-src 'none'; media-src 'none'; form-action 'none'; base-uri 'none';", imgSrc))

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if host == blankHost && p == "/empty.html" {
		bg := "#ffffff"
		if darkMode {
			bg = "#131417"
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><style>html,body{margin:0;padding:0;background:%s;}</style></head><body></body></html>`, bg)
		return
	}

	if activeToken == "" || host != activeToken {
		http.NotFound(w, r)
		return
	}

	switch {
	case p == "/body.html":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(docHTML))
		return

	case strings.HasPrefix(p, "/cid/"):
		// r.URL.Path 已由 net/url 解码过一次，使用 NormalizeCIDHeader 避免对字面 %xx 二次解码。
		rawCID := strings.TrimPrefix(p, "/cid/")
		cid := render.NormalizeCIDHeader(rawCID)
		res, ok := inlineMap[cid]
		if !ok || len(res.Data) == 0 {
			http.NotFound(w, r)
			return
		}
		safeCT, err := render.VerifySafeRasterImage(res.ContentType, res.Data)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", safeCT)
		_, _ = w.Write(res.Data)
		return

	case strings.HasPrefix(p, "/remote/"):
		id := strings.TrimPrefix(p, "/remote/")
		res, ok := remoteMap[id]
		if !ok || len(res.Data) == 0 {
			http.NotFound(w, r)
			return
		}
		safeCT, err := render.VerifySafeRasterImage(res.ContentType, res.Data)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", safeCT)
		_, _ = w.Write(res.Data)
		return

	default:
		http.NotFound(w, r)
	}
}

// webKitBlockRemoteRules 采用默认拒绝并仅放行 mailo-msg:// 与 about:blank 的白名单内容拦截策略。
const webKitBlockRemoteRules = `[
  {"trigger": {"url-filter": ".*"}, "action": {"type": "block"}},
  {"trigger": {"url-filter": "^mailo-msg://"}, "action": {"type": "ignore-previous-rules"}},
  {"trigger": {"url-filter": "^about:blank"}, "action": {"type": "ignore-previous-rules"}}
]`

var (
	protocolOnce sync.Once
	sharedSlot   = NewRenderSlot()
)

// RegisterScheme registers the mailo-msg:// custom protocol handler with MyGo.
// Must be called before creating any WebView.
func RegisterScheme() error {
	var regErr error
	protocolOnce.Do(func() {
		regErr = mygo.Protocol.Handle(Scheme, sharedSlot)
	})
	return regErr
}

// Reader wraps an Untrusted MyGo WebView configured for isolated HTML email rendering.
type Reader struct {
	onLoaded      func(bool)
	view          *mygo.WebView
	slot          *RenderSlot
	onLinkBlocked func(rawURL string)
	onLinkOpened  func(rawURL string)
}

// NewReader creates a hardened Untrusted WebView attached to win.
func NewReader(win *mygo.Window, onLinkOpened func(string), onLinkBlocked func(string)) (*Reader, error) {
	if err := RegisterScheme(); err != nil {
		return nil, fmt.Errorf("register scheme: %w", err)
	}

	var rules []*mygo.ContentRules
	if compiled, err := mygo.CompileContentRules("mailo-block-remote", webKitBlockRemoteRules); err == nil && compiled != nil {
		rules = append(rules, compiled)
	} else {
		// WebKit 规则存储异常时记录告警并由 Untrusted + 严格 CSP + OnWillNavigate 兜底，避免静默导致整个阅读器不可用。
		log.Printf("mailo/webview: compile content rules failed (falling back to CSP/navigation isolation): %v", err)
	}

	wv, err := win.NewWebView(mygo.WebViewOptions{
		URL:             blankURL,
		BackgroundColor: "light-dark(#ffffff, #131417)",
		Page: mygo.PageOptions{
			Untrusted:    true,
			DevTools:     mygo.DevToolsDisabled,
			ContentRules: rules,
			Session:      mygo.NewEphemeralSession(),
		},
	})
	if err != nil {
		return nil, err
	}

	r := &Reader{
		view:          wv,
		slot:          sharedSlot,
		onLinkOpened:  onLinkOpened,
		onLinkBlocked: onLinkBlocked,
	}

	page := wv.Page()
	page.OnDidFinishLoad(func() {
		if !page.IsLoading() {
			r.finishLoad(page.URL(), true)
		}
	})
	page.OnDidFailLoad(func(err *mygo.LoadError) {
		r.finishLoad(err.URL, false)
	})
	page.OnRenderProcessGone(func(string) {
		r.finishLoad(r.slot.ActiveBodyURL(), false)
	})
	page.SetPermissionHandler(func(mygo.PermissionRequest) bool {
		return false
	})
	page.OnWillDownload(func(e *mygo.DownloadEvent) {
		e.PreventDefault()
		if r.onLinkBlocked != nil {
			r.onLinkBlocked(e.URL)
		}
	})
	page.SetWindowOpenHandler(func(req mygo.WindowOpenRequest) *mygo.WindowOptions {
		// Never open a new WebView window from untrusted email content.
		if req.UserInitiated && render.IsAllowedExternalLink(req.URL) {
			_ = mygo.Shell.OpenExternal(req.URL)
			if r.onLinkOpened != nil {
				r.onLinkOpened(req.URL)
			}
		} else if r.onLinkBlocked != nil && req.URL != "" {
			r.onLinkBlocked(req.URL)
		}
		return nil
	})
	page.OnWillNavigate(func(e *mygo.NavigateEvent) {
		if e.URL == blankURL || e.URL == r.slot.ActiveBodyURL() {
			return
		}
		// Allow same-document anchor jumps inside the active email body.
		if strings.HasPrefix(e.URL, r.slot.ActiveBodyURL()+"#") {
			return
		}
		e.PreventDefault()
		if e.UserInitiated && render.IsAllowedExternalLink(e.URL) {
			_ = mygo.Shell.OpenExternal(e.URL)
			if r.onLinkOpened != nil {
				r.onLinkOpened(e.URL)
			}
			return
		}
		if r.onLinkBlocked != nil && e.URL != "" {
			r.onLinkBlocked(e.URL)
		}
	})

	return r, nil
}

// WebView returns the underlying *mygo.WebView for placement via ui.WebView.
func (r *Reader) WebView() *mygo.WebView {
	if r == nil {
		return nil
	}
	return r.view
}

// 每次展示都有独立地址，忽略旧导航和空白页的迟到事件。
func (r *Reader) finishLoad(url string, ok bool) {
	if r.onLoaded == nil || url != r.slot.ActiveBodyURL() {
		return
	}
	done := r.onLoaded
	r.onLoaded = nil
	done(ok)
}

func (r *Reader) Show(input RenderInput, done func(bool)) render.SanitizeResult {
	bodyURL, res := r.slot.Activate(input)
	r.onLoaded = done
	if err := r.view.Page().LoadURL(bodyURL); err != nil {
		r.finishLoad(bodyURL, false)
	}
	return res
}

// Clear revokes the previous email's token and resets the WebView to a blank document.
func (r *Reader) Clear(darkMode bool) {
	if r == nil {
		return
	}
	r.onLoaded = nil
	r.slot.Clear(darkMode)
	if r.view != nil {
		_ = r.view.Page().LoadURL(blankURL)
	}
}

// PageDown scrolls the isolated HTML body down by one page without exposing any Go API to the page.
func (r *Reader) PageDown() {
	if r == nil || r.view == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _ = r.view.Page().EvalContext(ctx, `window.scrollBy({top: Math.max(120, Math.round(window.innerHeight * 0.85)), behavior: 'smooth'})`)
	}()
}

// Destroy releases the underlying WebView.
func (r *Reader) Destroy() {
	if r == nil {
		return
	}
	r.onLoaded = nil
	r.slot.Clear(false)
	if r.view != nil {
		r.view.Destroy()
	}
}

func randomToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("webview: crypto/rand failed: %v", err))
	}
	return hex.EncodeToString(b[:])
}
