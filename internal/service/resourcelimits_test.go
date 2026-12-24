package service

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ww-excel/internal/model"
	"ww-excel/internal/recovery"
)

func TestSparseSheetPreviewIsRefused(t *testing.T) {
	_, s := limitsSheet()
	s.SetCell(bg, 0, 20_000, 255, "1") // 10,842 頁
	if _, err := s.PrintPreview(bg, 0, nil); err == nil || !strings.Contains(err.Error(), "頁數太多") {
		t.Fatalf("err = %v", err)
	}
	// 設定列印範圍後仍可列印
	p := s.PageSetup(bg, 0)
	p.PrintArea = &RangeDTO{R1: 9, C1: 3}
	if err := s.SetPageSetup(bg, 0, p); err != nil {
		t.Fatal(err)
	}
	if res, err := s.PrintPreview(bg, 0, nil); err != nil && strings.Contains(err.Error(), "頁數太多") || err == nil && res.Pages != 1 {
		t.Fatalf("pages=%d err=%v", res.Pages, err)
	}
}

func TestChartRangeLimit(t *testing.T) {
	_, s := limitsSheet()
	s.SetCell(bg, 0, 9_999, 199, "1")
	big := ChartDTO{Type: "line", Series: []ChartSeriesDTO{{Values: "A1:GR10000"}}} // 200 萬格
	if got := s.ChartPreview(bg, 0, big); len(got.Series) != 1 || len(got.Series[0].Values) != 0 || len(got.Categories) != 0 {
		t.Fatalf("preview expanded %d values", len(got.Series[0].Values))
	}
	if _, err := s.AddChart(bg, 0, 0, 0, 300, 200, big); err == nil || !strings.Contains(err.Error(), "範圍太大") {
		t.Fatalf("add err = %v", err)
	}
	ok := ChartDTO{Type: "line", Series: []ChartSeriesDTO{{Values: "A1:A100"}}}
	id, err := s.AddChart(bg, 0, 0, 0, 300, 200, ok)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(s.ChartData(bg, 0, id).Series[0].Values); n != 100 {
		t.Fatalf("values = %d", n)
	}
	if err := s.UpdateObject(bg, 0, ObjectDTO{ID: id, W: 300, H: 200, Chart: &big}, ""); err == nil {
		t.Fatal("update accepted a huge range")
	}
}

func writePNG(t *testing.T, w, h int) string {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewPaletted(image.Rect(0, 0, w, h), color.Palette{color.Black})); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "p.png")
	if err := os.WriteFile(p, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestInsertPicturePixelLimits(t *testing.T) {
	sess, _ := newTestSession(false)
	ds := NewDocumentService(sess, &fakeDialogs{})
	if err := ds.AddPictureFile(bg, 0, 0, 0, writePNG(t, 9000, 9000)); !errors.Is(err, errPictureTooLarge) {
		t.Fatalf("81 MP: %v", err)
	}
	p := writePNG(t, 6000, 6000)
	if err := ds.AddPictureFile(bg, 0, 0, 0, p); err != nil {
		t.Fatal(err)
	}
	if err := ds.AddPictureFile(bg, 0, 0, 0, p); !errors.Is(err, errPicturesTooLarge) {
		t.Fatalf("72 MP in total: %v", err)
	}
}

func TestRecoverHandler(t *testing.T) {
	h := RecoverHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			panic("injected handler failure")
		}
		w.Write([]byte("ok"))
	}))
	for path, want := range map[string]int{"/bad": 500, "/good": 200} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != want {
			t.Errorf("%s = %d, want %d", path, w.Code, want)
		}
	}
}

// 內容異常的快照只能回報錯誤，不能結束 App，也不影響其他快照。
func TestRecoverDamagedSnapshot(t *testing.T) {
	store := recovery.New(t.TempDir())
	store.PID = -1
	bad := model.NewWorkbook()
	bad.Sheets[0].Layout.Tables = []model.Table{{Name: "T", Range: model.Range{R0: 5, C0: 5, R1: 1, C1: 1}}}
	bad.Sheets[0].Set(0, 0, model.FormulaCell("SUM(T[x])"))
	good := model.NewWorkbook()
	good.Sheets[0].Set(0, 0, model.NumberCell(7))
	for id, wb := range map[string]*model.Workbook{"bad": bad, "good": good} {
		data, err := recovery.Encode(wb)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Save(recovery.Entry{ID: id, Title: id}, data); err != nil {
			t.Fatal(err)
		}
	}
	next := recovery.New(store.Dir)
	next.Alive = func(int) bool { return false }
	sess, _ := newTestSession(false)
	Recover(NewDocumentService(sess, &fakeDialogs{}), bg, next)
	if v := NewSheetService(sess).EditText(bg, 0, 0, 0); v != "7" {
		t.Fatalf("healthy snapshot not restored: %q", v)
	}
	if left := next.Orphans(); len(left) != 1 || left[0].ID != "bad" {
		t.Fatalf("left = %v, want the damaged snapshot kept", left)
	}
}
