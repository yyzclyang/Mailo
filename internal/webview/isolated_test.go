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
