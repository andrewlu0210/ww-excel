package csvfile

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"strings"
	"testing"

	"ww-excel/internal/importguard"
	"ww-excel/internal/model"
)

func TestReadExcelDialect(t *testing.T) {
	in := "\xEF\xBB\xBFName,Qty,Note\r\n台北,12.5,\"a, b\"\r\n,,\"line1\nline2\"\r\n"
	res, err := Read(strings.NewReader(in), "S")
	if err != nil {
		t.Fatal(err)
	}
	s := res.Sheet
	checks := []struct {
		row, col int
		want     model.Cell
	}{
		{0, 0, model.StringCell("Name")}, // BOM stripped
		{1, 0, model.StringCell("台北")},
		{1, 1, model.NumberCell(12.5)},
		{1, 2, model.StringCell("a, b")},
		{2, 0, model.Cell{}},
		{2, 2, model.StringCell("line1\nline2")},
	}
	for _, c := range checks {
		if got := s.Get(c.row, c.col); got != c.want {
			t.Errorf("(%d,%d) = %+v, want %+v", c.row, c.col, got, c.want)
		}
	}
	if res.Truncated {
		t.Error("unexpected truncation")
	}
}

func TestRoundTrip(t *testing.T) {
	s := model.NewSheet("S")
	s.Set(0, 0, model.StringCell("x"))
	s.Set(0, 3, model.NumberCell(-1.25))
	s.Set(4, 1, model.StringCell(`quote " and, comma`))
	s.Set(4, 2, model.StringCell("多行\n文字"))

	var buf bytes.Buffer
	if err := Write(&buf, s); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(buf.Bytes(), bom) {
		t.Fatal("missing BOM")
	}
	if !strings.Contains(buf.String(), "x,,,-1.25\r\n") {
		t.Fatalf("unexpected output:\n%q", buf.String())
	}

	res, err := Read(&buf, "S")
	if err != nil {
		t.Fatal(err)
	}
	for _, rc := range [][2]int{{0, 0}, {0, 3}, {4, 1}, {4, 2}, {2, 0}} {
		if got, want := res.Sheet.Get(rc[0], rc[1]), s.Get(rc[0], rc[1]); got != want {
			t.Errorf("(%d,%d) = %+v, want %+v", rc[0], rc[1], got, want)
		}
	}
}

func TestSingleColumnGapsSurvive(t *testing.T) {
	s := model.NewSheet("S")
	s.Set(0, 0, model.NumberCell(1))
	s.Set(3, 0, model.NumberCell(4))

	var buf bytes.Buffer
	if err := Write(&buf, s); err != nil {
		t.Fatal(err)
	}
	res, err := Read(&buf, "S")
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Sheet.Get(3, 0); got != model.NumberCell(4) {
		t.Fatalf("row 4 = %+v; empty rows collapsed", got)
	}
}

func TestEmptySheet(t *testing.T) {
	var buf bytes.Buffer
	if err := Write(&buf, model.NewSheet("S")); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), bom) {
		t.Fatalf("empty sheet wrote %q", buf.String())
	}
}

func TestWriteNeutralizesFormulaText(t *testing.T) {
	s := model.NewSheet("S")
	payloads := []string{"=cmd|' /C calc'!A0", "+1+1", "-2+3", "@SUM(1)", "\tx"}
	for i, p := range payloads {
		s.Set(i, 0, model.StringCell(p))
	}
	s.Set(len(payloads), 0, model.NumberCell(-5))      // 數字不可加引號
	s.Set(len(payloads)+1, 0, model.StringCell("a=b")) // 非開頭字元不處理

	var buf bytes.Buffer
	if err := Write(&buf, s); err != nil {
		t.Fatal(err)
	}
	r := csv.NewReader(bytes.NewReader(buf.Bytes()[len(bom):]))
	recs, err := r.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	for i, p := range payloads {
		if got := recs[i][0]; got != "'"+p {
			t.Errorf("row %d = %q, want %q", i, got, "'"+p)
		}
	}
	if got := recs[len(payloads)][0]; got != "-5" {
		t.Errorf("number = %q, want -5", got)
	}
	if got := recs[len(payloads)+1][0]; got != "a=b" {
		t.Errorf("plain text = %q", got)
	}

	// 本 App 再開啟時應還原為原本的文字，而不是公式
	res, err := Read(&buf, "S")
	if err != nil {
		t.Fatal(err)
	}
	for i, p := range payloads {
		if got := res.Sheet.Get(i, 0); got != model.StringCell(p) {
			t.Errorf("reopen row %d = %+v, want text %q", i, got, p)
		}
	}
	if got := res.Sheet.Get(len(payloads), 0); got != model.NumberCell(-5) {
		t.Errorf("reopen number = %+v", got)
	}
}

func TestReadKeepsUnrelatedApostrophe(t *testing.T) {
	res, err := Read(strings.NewReader("'abc,'\n"), "S")
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Sheet.Get(0, 0); got != model.StringCell("'abc") {
		t.Errorf("got %+v", got)
	}
	if got := res.Sheet.Get(0, 1); got != model.StringCell("'") {
		t.Errorf("got %+v", got)
	}
}

func isLimit(err error) bool {
	var le *importguard.LimitError
	return errors.As(err, &le)
}

func TestReadRejectsTooManyFields(t *testing.T) {
	in := strings.Repeat(",", maxRecordFields+1) + "\n"
	if _, err := Read(strings.NewReader(in), "S"); !isLimit(err) {
		t.Fatalf("err = %v, want LimitError", err)
	}
}

func TestReadRejectsFieldsAcrossQuotedLines(t *testing.T) {
	// 引號內換行讓 record 跨越許多實體行，仍須計入同一 record
	in := strings.Repeat("\"\n\",", maxRecordFields+1) + "\n"
	if _, err := Read(strings.NewReader(in), "S"); !isLimit(err) {
		t.Fatalf("err = %v, want LimitError", err)
	}
}

func TestReadRejectsHugeRecord(t *testing.T) {
	in := "\"" + strings.Repeat("x", maxRecordBytes) + "\"\n"
	if _, err := Read(strings.NewReader(in), "S"); !isLimit(err) {
		t.Fatalf("err = %v, want LimitError", err)
	}
}

func TestReadTruncatesWideRowWithinGuard(t *testing.T) {
	in := strings.Repeat("1,", model.MaxCols+10) + "1\n"
	res, err := Read(strings.NewReader(in), "S")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated {
		t.Fatal("want truncation")
	}
}

func TestReadGuardResetsPerRecord(t *testing.T) {
	// 總量超過單一 record 上限，但每列都很短，且含跳脫引號、LazyQuotes 與 CRLF
	row := "\"a\"\"b\",c\"d,\"e\"f\",\"g\"\r\n"
	n := maxRecordBytes/len(row) + 10
	l := importguard.DefaultLimits()
	l.Cells = 4 * n
	ctx := importguard.WithLimits(context.Background(), l)
	res, err := ReadContext(ctx, strings.NewReader(strings.Repeat(row, n)), "S")
	if err != nil {
		t.Fatal(err)
	}
	want := []model.Cell{model.StringCell(`a"b`), model.StringCell(`c"d`), model.StringCell(`e"f`), model.StringCell("g")}
	for col, w := range want {
		if got := res.Sheet.Get(n-1, col); got != w {
			t.Errorf("col %d = %+v, want %+v", col, got, w)
		}
	}
}

func TestReadContextLimits(t *testing.T) {
	l := importguard.DefaultLimits()
	l.Compressed = 64
	ctx := importguard.WithLimits(context.Background(), l)
	if _, err := ReadContext(ctx, strings.NewReader(strings.Repeat("a\n", 100)), "S"); !isLimit(err) {
		t.Fatalf("size: err = %v, want LimitError", err)
	}

	l = importguard.DefaultLimits()
	l.Cells = 3
	ctx = importguard.WithLimits(context.Background(), l)
	if _, err := ReadContext(ctx, strings.NewReader("1,2\n3,4\n"), "S"); !isLimit(err) {
		t.Fatalf("cells: err = %v, want LimitError", err)
	}
}

func TestReadContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ReadContext(ctx, strings.NewReader("1\n"), "S"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
