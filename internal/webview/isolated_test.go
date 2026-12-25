package webview

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func makeTestPNG(r, g, b uint8) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.NRGBA{R: r, G: g, B: b, A: 255})
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func TestRenderSlotPerEmailTokenIsolation(t *testing.T) {
	slot := NewRenderSlot()
	pngA := makeTestPNG(10, 20, 30)
	remoteA := makeTestPNG(40, 50, 60)

	urlA, _ := slot.Activate(RenderInput{
		RawHTML: `<p>Mail A</p><img src="cid:logo@a"><img src="cid:evil@svg">`,
		InlineResources: map[string]Resource{
			"logo@a":   {ContentType: "image/png", Data: pngA},
			"evil@svg": {ContentType: "image/svg+xml", Data: []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)},
		},
		RemoteResources: map[string]Resource{
			"https://cdn.example.com/a.png": {ContentType: "image/png", Data: remoteA},
		},
	})

	// Active email A body & own CID should succeed with strict CSP + nosniff.
	rec := httptest.NewRecorder()
	slot.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, urlA, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for active body A, got %d", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "script-src 'none'") {
		t.Fatalf("missing strict CSP header: %q", rec.Header().Get("Content-Security-Policy"))
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff header")
	}

	tokenA := strings.TrimSuffix(strings.TrimPrefix(urlA, Scheme+"://"), "/body.html")
	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "img-src mailo-msg://"+tokenA) {
		t.Fatalf("expected token-scoped img-src in CSP, got %q", rec.Header().Get("Content-Security-Policy"))
	}

	cidAURL := Scheme + "://" + tokenA + "/cid/logo@a"
	recCID := httptest.NewRecorder()
	slot.ServeHTTP(recCID, httptest.NewRequest(http.MethodGet, cidAURL, nil))
	if recCID.Code != http.StatusOK || !bytes.Equal(recCID.Body.Bytes(), pngA) {
		t.Fatalf("expected own CID A to load, got status=%d len=%d", recCID.Code, recCID.Body.Len())
	}

	// 内联 SVG 必须被拒绝加载。
	recSVG := httptest.NewRecorder()
	slot.ServeHTTP(recSVG, httptest.NewRequest(http.MethodGet, Scheme+"://"+tokenA+"/cid/evil@svg", nil))
	if recSVG.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for inline SVG CID, got %d", recSVG.Code)
	}

	// Switch to email B: email A's token and CID must immediately become 404!
	urlB, _ := slot.Activate(RenderInput{
		RawHTML: `<p>Mail B</p>`,
	})
	if urlB == urlA {
		t.Fatalf("expected distinct render tokens per email")
	}

	recOldBody := httptest.NewRecorder()
	slot.ServeHTTP(recOldBody, httptest.NewRequest(http.MethodGet, urlA, nil))
	if recOldBody.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for revoked body A, got %d", recOldBody.Code)
	}

	recOldCID := httptest.NewRecorder()
	slot.ServeHTTP(recOldCID, httptest.NewRequest(http.MethodGet, cidAURL, nil))
	if recOldCID.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for revoked CID A, got %d", recOldCID.Code)
	}

	// Email B trying to guess email A's CID under token B must also fail.
	tokenB := strings.TrimSuffix(strings.TrimPrefix(urlB, Scheme+"://"), "/body.html")
	recCrossCID := httptest.NewRecorder()
	slot.ServeHTTP(recCrossCID, httptest.NewRequest(http.MethodGet, Scheme+"://"+tokenB+"/cid/logo@a", nil))
	if recCrossCID.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-email CID guess, got %d", recCrossCID.Code)
	}

	// Clear revokes token B; blank page still serves cleanly.
	slot.Clear(true)
	recAfterClear := httptest.NewRecorder()
	slot.ServeHTTP(recAfterClear, httptest.NewRequest(http.MethodGet, urlB, nil))
	if recAfterClear.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after Clear, got %d", recAfterClear.Code)
	}

	recBlank := httptest.NewRecorder()
	slot.ServeHTTP(recBlank, httptest.NewRequest(http.MethodGet, blankURL, nil))
	if recBlank.Code != http.StatusOK {
		t.Fatalf("expected 200 for blank page, got %d", recBlank.Code)
	}
}

func TestRenderSlotRemoteMethodRestrictionsAndFinishLoad(t *testing.T) {
	slot := NewRenderSlot()
	if got := slot.ActiveBodyURL(); got != blankURL {
		t.Fatalf("empty slot ActiveBodyURL = %q, want %q", got, blankURL)
	}

	remotePNG := makeTestPNG(1, 2, 3)
	bodyURL, _ := slot.Activate(RenderInput{
		RawHTML: `<img src="https://cdn.example.com/ok.png"><img src="https://cdn.example.com/bad.svg">`,
		RemoteResources: map[string]Resource{
			"https://cdn.example.com/ok.png":  {ContentType: "image/png", Data: remotePNG},
			"https://cdn.example.com/bad.svg": {ContentType: "image/svg+xml", Data: []byte(`<svg></svg>`)},
		},
	})
	if got := slot.ActiveBodyURL(); got != bodyURL {
		t.Fatalf("active slot ActiveBodyURL = %q, want %q", got, bodyURL)
	}
	token := strings.TrimSuffix(strings.TrimPrefix(bodyURL, Scheme+"://"), "/body.html")

	// 非 GET/HEAD 方法必须返回 405
	recPost := httptest.NewRecorder()
	slot.ServeHTTP(recPost, httptest.NewRequest(http.MethodPost, bodyURL, nil))
	if recPost.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for POST, got %d", recPost.Code)
	}

	// 合法远图通过 /remote/1 访问成功，非光栅远图已被过滤不分配槽位
	recRem := httptest.NewRecorder()
	slot.ServeHTTP(recRem, httptest.NewRequest(http.MethodGet, Scheme+"://"+token+"/remote/1", nil))
	if recRem.Code != http.StatusOK || !bytes.Equal(recRem.Body.Bytes(), remotePNG) {
		t.Fatalf("expected /remote/1 200 with PNG, got status=%d len=%d", recRem.Code, recRem.Body.Len())
	}
	recRem2 := httptest.NewRecorder()
	slot.ServeHTTP(recRem2, httptest.NewRequest(http.MethodGet, Scheme+"://"+token+"/remote/2", nil))
	if recRem2.Code != http.StatusNotFound {
		t.Fatalf("expected /remote/2 (filtered SVG) 404, got %d", recRem2.Code)
	}

	// 未知子路径返回 404
	recUnknown := httptest.NewRecorder()
	slot.ServeHTTP(recUnknown, httptest.NewRequest(http.MethodGet, Scheme+"://"+token+"/other", nil))
	if recUnknown.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown path, got %d", recUnknown.Code)
	}

	// Reader.finishLoad 仅响应当前 ActiveBodyURL 且只回调一次
	calls := 0
	lastOK := false
	r := &Reader{
		slot: slot,
		onLoaded: func(ok bool) {
			calls++
			lastOK = ok
		},
	}
	r.finishLoad(blankURL, true)
	r.finishLoad(Scheme+"://stale/body.html", true)
	if calls != 0 {
		t.Fatalf("stale/blank finishLoad should be ignored, calls=%d", calls)
	}
	r.finishLoad(bodyURL, true)
	r.finishLoad(bodyURL, false)
	if calls != 1 || !lastOK {
		t.Fatalf("expected finishLoad once with ok=true, got calls=%d lastOK=%v", calls, lastOK)
	}
}
