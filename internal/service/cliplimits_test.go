package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"ww-excel/internal/document"
	"ww-excel/internal/model"
)

func limitsSheet() (*document.Document, *SheetService) {
	d := document.New()
	return d, NewSheetService(NewSession(d, nil))
}

// 整欄範圍；欄數刻意不大，功能退化時測試會失敗而不是耗盡記憶體。
func columns(n int) RangeDTO { return RangeDTO{R1: model.MaxRows - 1, C1: n - 1} }

func TestCopyLargeRangeOutputsOnlyUsedCells(t *testing.T) {
	bg := context.Background()
	d, s := limitsSheet()
	res, err := s.Copy(bg, 0, columns(8), false)
	if err != nil || len(res.HTML) > 1000 || len(res.Text) > 10 {
		t.Fatalf("blank: err=%v text=%d html=%d", err, len(res.Text), len(res.HTML))
	}
	s.SetCell(bg, 0, 1, 2, "x")
	if res, err = s.Copy(bg, 0, columns(8), false); err != nil || res.Text != "\t\t\n\t\tx\n" {
		t.Fatalf("used cells: err=%v text=%q", err, res.Text)
	}
	// 內部剪貼簿仍保留整個範圍
	if _, err = s.Paste(bg, 0, RangeDTO{C0: 10, C1: 10}, &res.Text); err != nil {
		t.Fatal(err)
	}
	if got := d.Workbook().Sheets[0].Get(1, 12).Str; got != "x" {
		t.Fatalf("pasted %q", got)
	}
}

func TestCopySmallRangeKeepsBlankEdges(t *testing.T) {
	_, s := limitsSheet()
	res, err := s.Copy(context.Background(), 0, RangeDTO{R1: 1, C1: 2}, false)
	if err != nil || res.Text != "\t\t\n\t\t\n" || strings.Count(res.HTML, "<td") != 6 {
		t.Fatalf("err=%v text=%q html=%q", err, res.Text, res.HTML)
	}
}

func TestCopySparseHugeRangeIsRejected(t *testing.T) {
	bg := context.Background()
	_, s := limitsSheet()
	s.SetCell(bg, 0, 0, 0, "keep")
	if _, err := s.Copy(bg, 0, RangeDTO{}, false); err != nil {
		t.Fatal(err)
	}
	s.SetCell(bg, 0, model.MaxRows-1, 7, "far")
	if _, err := s.Copy(bg, 0, columns(8), false); !errors.Is(err, document.ErrClipTooLarge) {
		t.Fatalf("err = %v", err)
	}
	if s.clip.clip == nil || s.clip.text != "keep" {
		t.Fatal("a refused copy replaced the clipboard")
	}
}

func TestPasteTextLimitsTiledArea(t *testing.T) {
	bg := context.Background()
	d, s := limitsSheet()
	text := "x"
	if _, err := s.Paste(bg, 0, columns(2), &text); !errors.Is(err, document.ErrPasteTooLarge) {
		t.Fatalf("err = %v", err)
	}
	if d.Dirty() || d.Workbook().Sheets[0].BlockCount() != 0 {
		t.Fatal("a refused paste changed the document")
	}
	if _, err := s.Paste(bg, 0, RangeDTO{R1: 2, C1: 1}, &text); err != nil {
		t.Fatal(err)
	}
	if got := d.Workbook().Sheets[0].Get(2, 1).Str; got != "x" {
		t.Fatalf("tiled cell = %q", got)
	}
}

func TestPasteBlankCellOverWholeSheet(t *testing.T) {
	bg := context.Background()
	d, s := limitsSheet()
	s.SetCell(bg, 0, 3, 3, "old")
	if _, err := s.Copy(bg, 0, RangeDTO{R0: 9, C0: 9, R1: 9, C1: 9}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PasteSpecial(bg, 0, columns(model.MaxCols), "all", false, false); err != nil {
		t.Fatal(err)
	}
	if d.Workbook().Sheets[0].Get(3, 3).HasContent() {
		t.Fatal("blank paste kept the old value")
	}
	s.Undo(bg)
	if got := d.Workbook().Sheets[0].Get(3, 3).Str; got != "old" {
		t.Fatalf("after undo = %q", got)
	}
}
