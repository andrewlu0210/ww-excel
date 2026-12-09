package service

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func withFontSource(t *testing.T, src func(string) ([]byte, error)) *int {
	t.Helper()
	calls := 0
	oldSrc, oldCache := FontSource, fonts
	FontSource = func(f string) ([]byte, error) { calls++; return src(f) }
	fonts = newFontCache()
	t.Cleanup(func() { FontSource, fonts = oldSrc, oldCache })
	return &calls
}

func serveFont(path string) *httptest.ResponseRecorder {
	h := FontHandler(http.NotFoundHandler())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestFontHandlerRejectsBadFamilies(t *testing.T) {
	calls := withFontSource(t, func(string) ([]byte, error) { return []byte("font"), nil })
	for _, p := range []string{
		"/fonts/" + strings.Repeat("a", maxFontFamilyRunes+1) + ".ttf",
		"/fonts/a%00b.ttf",
		"/fonts/a%0Ab.ttf",
		"/fonts/a%2Fb.ttf",
		"/fonts/%ff.ttf",
		"/fonts/.ttf",
		"/fonts/Arial",
	} {
		if rec := serveFont(p); rec.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", p, rec.Code)
		}
	}
	if *calls != 0 {
		t.Fatalf("FontSource called %d times for invalid names", *calls)
	}
	if rec := serveFont("/fonts/" + "%E6%A8%99%E6%A5%B7%E9%AB%94" + ".ttf"); rec.Code != http.StatusOK || rec.Body.String() != "font" {
		t.Fatalf("valid CJK family: %d %q", rec.Code, rec.Body.String())
	}
}

func TestFontCacheIsBounded(t *testing.T) {
	big := make([]byte, maxFontCacheBytes/4+1)
	calls := withFontSource(t, func(f string) ([]byte, error) {
		if strings.HasPrefix(f, "missing") {
			return nil, errors.New("not installed")
		}
		return big, nil
	})
	for _, f := range []string{"A", "B", "C", "D", "E"} {
		serveFont("/fonts/" + f + ".ttf")
	}
	if fonts.bytes > maxFontCacheBytes || len(fonts.fonts) != 3 {
		t.Fatalf("cache holds %d fonts / %d bytes", len(fonts.fonts), fonts.bytes)
	}
	if _, ok := fonts.fonts["A"]; ok {
		t.Fatal("oldest font should be evicted")
	}
	n := *calls
	serveFont("/fonts/E.ttf")
	if *calls != n {
		t.Fatal("cached font should not reload")
	}

	for i := 0; i < maxFontMisses*3; i++ {
		serveFont("/fonts/missing" + strings.Repeat("x", i%50) + string(rune('a'+i%26)) + ".ttf")
	}
	if len(fonts.misses) > maxFontMisses {
		t.Fatalf("miss cache grew to %d", len(fonts.misses))
	}
	if rec := serveFont("/fonts/missing1.ttf"); rec.Code != http.StatusNotFound {
		t.Fatalf("missing font status %d", rec.Code)
	}
}
