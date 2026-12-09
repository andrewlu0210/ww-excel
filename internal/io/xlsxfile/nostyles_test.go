package xlsxfile

import (
	"path/filepath"
	"testing"

	"github.com/xuri/excelize/v2"
	"ww-excel/internal/model"
)

// 某些工具輸出的極簡 xlsx 只有 workbook 與 sheet，沒有 styles.xml 和 [Content_Types].xml，
// 以前讀檔時會在 readCellFill 存取 nil 的 CellXfs 而 panic。
func TestReadAndSaveWorkbookWithoutStyles(t *testing.T) {
	file := importFixture(t, map[string]string{
		"_rels/.rels": `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/></Relationships>`,
		"xl/workbook.xml": `<?xml version="1.0" encoding="UTF-8"?><workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="samples" sheetId="1" r:id="rId1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/></Relationships>`,
		"xl/worksheets/sheet1.xml": `<?xml version="1.0" encoding="UTF-8" standalone="yes"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>system_prompt</t></is></c><c r="B1"><v>42</v></c></row></sheetData></worksheet>`,
	})
	wb, src, err := Read(file)
	if err != nil {
		t.Fatal(err)
	}
	s := wb.Sheets[0]
	if s.Name != "samples" {
		t.Fatalf("sheet = %q", s.Name)
	}
	if c := s.Get(0, 0); c.Str != "system_prompt" {
		t.Fatalf("A1 = %+v", c)
	}
	if c := s.Get(0, 1); c.Kind != model.KindNumber || c.Num != 42 {
		t.Fatalf("B1 = %+v", c)
	}

	s.Set(0, 2, model.StringCell("新增"))
	out := filepath.Join(t.TempDir(), "out.xlsx")
	if _, err := Save(out, wb, src, Changes{Cells: map[*model.Sheet]map[[2]int]bool{s: {{0, 2}: true}}}); err != nil {
		t.Fatal(err)
	}
	src.Close()
	y, err := excelize.OpenFile(out)
	if err != nil {
		t.Fatal(err)
	}
	defer y.Close()
	if v, _ := y.GetCellValue("samples", "C1"); v != "新增" {
		t.Fatalf("C1 = %q", v)
	}
	if v, _ := y.GetCellValue("samples", "A1"); v != "system_prompt" {
		t.Fatalf("A1 = %q", v)
	}
}
