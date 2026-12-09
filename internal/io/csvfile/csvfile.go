// Package csvfile reads and writes a single sheet as CSV, in the dialect
// Excel produces and expects: UTF-8 with BOM, comma separated, CRLF.
package csvfile

import (
	"bufio"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"strings"

	"ww-excel/internal/importguard"
	"ww-excel/internal/model"
)

var bom = []byte{0xEF, 0xBB, 0xBF}

// Result is a loaded sheet; Truncated reports data beyond the grid limits
// that was dropped.
type Result struct {
	Sheet     *model.Sheet
	Truncated bool
}

const (
	// maxRecordBytes 限制單一 record（可跨多個實體行）的位元組數，
	// 避免 csv.Reader 為單一超長 record 配置大量記憶體。
	maxRecordBytes = 16 << 20
	// maxRecordFields 限制單一 record 的欄位數；超過 MaxCols 但未達此值時
	// 仍沿用截斷行為，超過此值則視為惡意或損壞檔案直接拒絕。
	maxRecordFields = 4 * model.MaxCols
)

// formulaLead 是試算表軟體會當成公式起始的字元（CWE-1236）。
const formulaLead = "=+-@\t\r"

func Read(r io.Reader, sheetName string) (Result, error) {
	return ReadContext(context.Background(), r, sheetName)
}

// ReadContext 讀取 CSV，並套用 importguard 的匯入預算：
// 總位元組數、單一 record 大小與欄位數、儲存格數，且可隨 ctx 取消。
func ReadContext(ctx context.Context, r io.Reader, sheetName string) (Result, error) {
	l := importguard.Policy(ctx)
	r = importguard.Reader(ctx, r, l.Compressed, "CSV 檔案大小")
	r = &recordGuard{r: r, fieldStart: true}

	br := bufio.NewReader(r)
	if head, err := br.Peek(3); err == nil && string(head) == string(bom) {
		_, _ = br.Discard(3)
	}

	cr := csv.NewReader(br)
	cr.FieldsPerRecord = -1
	cr.LazyQuotes = true
	cr.ReuseRecord = true

	res := Result{Sheet: model.NewSheet(sheetName)}
	cells := 0
	for row := 0; ; row++ {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			return res, nil
		}
		if err != nil {
			// 讓呼叫端可用 errors.As 辨識 LimitError 或取消
			var le *importguard.LimitError
			if errors.As(err, &le) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return res, err
			}
			return res, fmt.Errorf("csv row %d: %w", row+1, err)
		}
		if row >= model.MaxRows {
			res.Truncated = true
			return res, nil
		}
		if len(rec) > model.MaxCols {
			res.Truncated = true
			rec = rec[:model.MaxCols]
		}
		for col, field := range rec {
			if cell := parseField(field); !cell.IsEmpty() {
				cells++
				if cells > l.Cells {
					return res, importguard.Exceeded("儲存格數", int64(l.Cells))
				}
				res.Sheet.Set(row, col, cell)
			}
		}
	}
}

// parseField 與 Excel 相同地解析欄位，但會還原 Write 為了防範 CSV injection
// 而加上的單引號，讓本 App 的 CSV 存檔再開啟時內容不變。
func parseField(field string) model.Cell {
	if len(field) > 1 && field[0] == '\'' && strings.IndexByte(formulaLead, field[1]) >= 0 {
		return model.StringCell(field[1:])
	}
	return model.ParseValue(field)
}

// neutralize 在可能被試算表軟體當成公式的文字前加上單引號（OWASP 建議做法）。
func neutralize(c model.Cell, text string) string {
	if c.Kind == model.KindString && text != "" && strings.IndexByte(formulaLead, text[0]) >= 0 {
		return "'" + text
	}
	return text
}

// recordGuard 以與 encoding/csv（LazyQuotes）相同的引號規則追蹤 record 邊界，
// 在 csv.Reader 配置整個 record 之前就拒絕過長或欄位過多的 record。
type recordGuard struct {
	r          io.Reader
	err        error
	bytes      int
	fields     int
	fieldStart bool
	inQuotes   bool
	quote      bool // 引號欄位中剛讀到 '"'
	quoteCR    bool // 引號欄位中剛讀到 "\"\r"
}

func (g *recordGuard) Read(p []byte) (int, error) {
	if g.err != nil {
		return 0, g.err
	}
	n, err := g.r.Read(p)
	for _, b := range p[:n] {
		g.step(b)
		g.bytes++
		if g.bytes > maxRecordBytes {
			g.err = importguard.Exceeded("CSV 單列大小", maxRecordBytes)
		} else if g.fields > maxRecordFields {
			g.err = importguard.Exceeded("CSV 單列欄位數", maxRecordFields)
		}
		if g.err != nil {
			return 0, g.err
		}
	}
	return n, err
}

func (g *recordGuard) endRecord() {
	g.bytes, g.fields, g.fieldStart, g.inQuotes = 0, 0, true, false
}

func (g *recordGuard) step(b byte) {
	if g.inQuotes {
		switch {
		case g.quoteCR:
			// encoding/csv 會把行尾的 "\r\n" 視為 "\n"
			g.quote, g.quoteCR = false, false
			if b == '\n' {
				g.endRecord()
			}
		case g.quote:
			g.quote = false
			switch b {
			case '"': // 跳脫的 "" 仍在引號內
			case ',':
				g.inQuotes, g.fieldStart = false, true
				g.fields++
			case '\n':
				g.endRecord()
			case '\r':
				g.quote, g.quoteCR = true, true
			default: // LazyQuotes：視為字面上的引號，仍在引號內
			}
		case b == '"':
			g.quote = true
		}
		return
	}
	switch {
	case b == '\n':
		g.endRecord()
	case b == ',':
		g.fields++
		g.fieldStart = true
	case b == '"' && g.fieldStart:
		g.inQuotes, g.fieldStart = true, false
	default:
		g.fieldStart = false
	}
}

// Write emits every row up to the last non-empty one, each padded to the
// width of the data, like Excel's "CSV UTF-8" export.
func Write(w io.Writer, s *model.Sheet) error {
	type cell struct {
		row, col int
		text     string
	}
	var cells []cell
	rows, cols := 0, 0
	s.EachInRange(model.Range{R0: 0, C0: 0, R1: model.MaxRows - 1, C1: model.MaxCols - 1},
		func(row, col int, c model.Cell) {
			cells = append(cells, cell{row, col, neutralize(c, c.Display())})
			rows, cols = max(rows, row+1), max(cols, col+1)
		})

	bw := bufio.NewWriter(w)
	if _, err := bw.Write(bom); err != nil {
		return err
	}
	cw := csv.NewWriter(bw)
	cw.UseCRLF = true

	rec := make([]string, cols)
	next := 0
	for row := 0; row < rows; row++ {
		clear(rec)
		for next < len(cells) && cells[next].row == row {
			rec[cells[next].col] = cells[next].text
			next++
		}
		if cols == 1 && rec[0] == "" {
			// A bare empty line would be skipped by CSV readers and shift
			// every following row, so write an explicit empty field.
			cw.Flush()
			if _, err := bw.WriteString("\"\"\r\n"); err != nil {
				return err
			}
			continue
		}
		if err := cw.Write(rec); err != nil {
			return err
		}
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		return err
	}
	return bw.Flush()
}
