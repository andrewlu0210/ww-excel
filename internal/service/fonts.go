package service

import (
	"net/http"
	"net/url"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// FontSource returns an installed font as a font file (set by main on
// macOS). Pages cannot use macOS's downloadable fonts directly; the
// frontend loads them from /fonts/<family>.ttf instead.
var FontSource func(family string) ([]byte, error)

const (
	// maxFontFamilyRunes 限制字型名稱長度；Excel 的字型名稱上限為 31 字元，保留餘裕。
	maxFontFamilyRunes = 64
	// maxFontCacheBytes 限制已快取字型的總大小，超過時淘汰最久未使用的字型。
	maxFontCacheBytes = 128 << 20
	// maxFontMisses 限制「未安裝」結果的快取筆數，滿了就清空重來。
	maxFontMisses = 1024
)

// fontCache 快取 FontSource 的結果，總量有上限，避免未信任的活頁簿
// 以大量字型名稱讓記憶體無限成長。
type fontCache struct {
	mu     sync.Mutex
	load   sync.Mutex // 一次只讓一個請求呼叫 CoreText
	fonts  map[string][]byte
	order  []string // 由舊到新的使用順序
	bytes  int
	misses map[string]struct{}
}

var fonts = newFontCache()

func newFontCache() *fontCache {
	return &fontCache{fonts: map[string][]byte{}, misses: map[string]struct{}{}}
}

// lookup 回傳快取結果；known 為 false 表示尚未查過。
func (c *fontCache) lookup(family string) (data []byte, known bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if data, ok := c.fonts[family]; ok {
		c.touch(family)
		return data, true
	}
	_, miss := c.misses[family]
	return nil, miss
}

func (c *fontCache) touch(family string) {
	for i, f := range c.order {
		if f == family {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
	c.order = append(c.order, family)
}

func (c *fontCache) store(family string, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if data == nil {
		if len(c.misses) >= maxFontMisses {
			clear(c.misses)
		}
		c.misses[family] = struct{}{}
		return
	}
	if len(data) > maxFontCacheBytes {
		return // 單一字型超過預算：照常回應但不快取
	}
	if old, ok := c.fonts[family]; ok {
		c.bytes -= len(old)
	}
	c.fonts[family] = data
	c.bytes += len(data)
	c.touch(family)
	for c.bytes > maxFontCacheBytes && len(c.order) > 0 {
		oldest := c.order[0]
		c.order = c.order[1:]
		c.bytes -= len(c.fonts[oldest])
		delete(c.fonts, oldest)
	}
}

func (c *fontCache) get(family string) []byte {
	if data, known := c.lookup(family); known {
		return data
	}
	c.load.Lock()
	defer c.load.Unlock()
	// 等待期間其他請求可能已載入同一字型
	if data, known := c.lookup(family); known {
		return data
	}
	data, err := FontSource(family)
	if err != nil || len(data) == 0 {
		data = nil
	}
	c.store(family, data)
	return data
}

// validFontFamily 拒絕過長、非 UTF-8 或含控制字元（含 NUL，會截斷 C 字串）的名稱。
func validFontFamily(family string) bool {
	if family == "" || !utf8.ValidString(family) || utf8.RuneCountInString(family) > maxFontFamilyRunes {
		return false
	}
	for _, r := range family {
		if unicode.IsControl(r) || r == '/' || r == '\\' {
			return false
		}
	}
	return true
}

// FontHandler serves fonts at /fonts/<family>.ttf; other requests go on
// to next.
func FontHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/fonts/") {
			next.ServeHTTP(w, r)
			return
		}
		name, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/fonts/"), ".ttf")
		if !ok || r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.NotFound(w, r)
			return
		}
		family, err := url.PathUnescape(name)
		if err != nil || FontSource == nil || !validFontFamily(family) {
			http.NotFound(w, r)
			return
		}
		data := fonts.get(family)
		if data == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "font/ttf")
		w.Header().Set("Cache-Control", "max-age=86400")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(data)
	})
}
