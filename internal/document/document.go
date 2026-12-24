// Package document ties a workbook to its file and edit history.
// It is not safe for concurrent use; callers serialize access.
package document

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"strings"
	"time"

	"github.com/xuri/excelize/v2"

	"ww-excel/internal/command"
	"ww-excel/internal/formula"
	"ww-excel/internal/i18n"
	"ww-excel/internal/importguard"
	"ww-excel/internal/io/csvfile"
	"ww-excel/internal/io/wwx"
	"ww-excel/internal/io/xlsxfile"
	"ww-excel/internal/model"
)

type Format string

const (
	FormatNative Format = "wwx"
	FormatCSV    Format = "csv"
	FormatXLSX   Format = "xlsx"
)

// UntitledName is shown for documents that were never saved.
const UntitledName = "未命名"

func FormatForPath(path string) Format {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".csv":
		return FormatCSV
	case ".xlsx", ".xlsm":
		return FormatXLSX
	}
	return FormatNative
}

type Document struct {
	wb      *model.Workbook
	history *command.History
	calc    *formula.Engine
	path    string
	// title replaces UntitledName for documents without a path, e.g.
	// recovered ones.
	title string
	// version increases on every change so the frontend can discard
	// block fetches that raced with an edit.
	version uint64
	// Warning from the last load, e.g. truncated CSV.
	warning string

	// The xlsx file the workbook came from (or was last saved to), kept
	// for in-place saves; with what changed since.
	xlsx           *excelize.File
	importedCharts map[*model.Sheet]map[int]bool
	changedCells   map[*model.Sheet]map[[2]int]bool
	layoutBase     map[*model.Sheet]model.Layout
	layoutDirty    map[*model.Sheet]bool
	// Row/column insertions and deletions since the last save, replayed
	// on the source file before writing changes.
	shifts map[*model.Sheet][]xlsxfile.Shift
	// Defined names changed since the last save.
	namesDirty bool

	// Now is injectable for tests (date input detection).
	Now func() time.Time
}

func New() *Document {
	wb := model.NewWorkbook()
	wb.Sheets[0].Name = i18n.T(DefaultSheetPrefix) + "1"
	return FromWorkbook(wb, "")
}

// FromWorkbook wraps a workbook and calculates all its formulas.
func FromWorkbook(wb *model.Workbook, path string) *Document {
	d := &Document{wb: wb, history: command.NewHistory(0), calc: formula.New(wb), path: path, Now: time.Now}
	d.calc.Rebuild()
	d.resetChanges()
	return d
}

// Recovered wraps a workbook restored from an autosave snapshot. It has
// no path (saving asks where) and stays dirty until saved.
func Recovered(wb *model.Workbook, title string) (d *Document, err error) {
	defer recoverLoad(&d, &err)
	d = FromWorkbook(wb, "")
	d.title = title
	d.history.MarkUnsaved()
	return d, nil
}

// recoverLoad 將解析或計算時的 panic 轉成錯誤：開檔與復原可能在沒有
// Wails recover 的 goroutine 執行，未處理的 panic 會結束整個 App。
func recoverLoad(d **Document, err *error) {
	if p := recover(); p != nil {
		log.Printf("load: panic: %v\n%s", p, debug.Stack())
		*d, *err = nil, fmt.Errorf("檔案內容異常，無法安全開啟：%v", p)
	}
}

// Load opens a .xlsx, .wwx or .csv file.
func Load(path string) (*Document, error) {
	return LoadContext(context.Background(), path)
}

// LoadContext publishes no document until parsing and calculation succeed.
func LoadContext(ctx context.Context, path string) (doc *Document, err error) {
	defer recoverLoad(&doc, &err)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch FormatForPath(path) {
	case FormatXLSX:
		wb, src, err := xlsxfile.ReadContext(ctx, path)
		if err != nil {
			return nil, err
		}
		d, err := fromImportedWorkbook(ctx, wb, path)
		if err != nil {
			src.Close()
			return nil, err
		}
		d.xlsx = src
		d.importedCharts = map[*model.Sheet]map[int]bool{}
		for _, sh := range wb.Sheets {
			for _, obj := range sh.Layout.Objects {
				if obj.Chart != nil {
					if d.importedCharts[sh] == nil {
						d.importedCharts[sh] = map[int]bool{}
					}
					d.importedCharts[sh][obj.ID] = true
				}
			}
		}
		return d, nil
	case FormatCSV:
		return loadCSV(ctx, path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	wb, err := wwx.ReadContext(ctx, f)
	if err != nil {
		return nil, err
	}
	return fromImportedWorkbook(ctx, wb, path)
}

func loadCSV(ctx context.Context, path string) (*Document, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	name := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	res, err := csvfile.ReadContext(ctx, f, name)
	if err != nil {
		return nil, err
	}
	wb := model.NewWorkbook()
	wb.Sheets = []*model.Sheet{res.Sheet}
	// 與 XLSX／WWX 相同，在編譯與計算公式前檢查文字長度與公式資源
	if err := importguard.Workbook(ctx, wb); err != nil {
		return nil, err
	}
	// Excel opens "=..." fields as formulas; invalid ones stay text.
	calc := formula.New(wb)
	res.Sheet.EachInRange(model.Range{R1: model.MaxRows - 1, C1: model.MaxCols - 1}, func(row, col int, c model.Cell) {
		if c.F == nil || err != nil {
			return
		}
		if err = ctx.Err(); err != nil {
			return
		}
		if f, cerr := calc.Compile(c.F.Text, 0); cerr == nil {
			res.Sheet.Set(row, col, model.Cell{F: f})
		} else {
			res.Sheet.Set(row, col, model.StringCell("="+c.F.Text))
		}
	})
	if err != nil {
		return nil, err
	}
	d, err := fromImportedWorkbook(ctx, wb, path)
	if err != nil {
		return nil, err
	}
	if res.Truncated {
		d.warning = "檔案超出工作表上限（1,048,576 列 × 16,384 欄），超出的資料未載入。"
	}
	return d, nil
}

// Close releases the xlsx source file, if any.
func (d *Document) Close() {
	if d.xlsx != nil {
		d.xlsx.Close()
		d.xlsx = nil
	}
}

// SaveAs writes the document to path in the format implied by its
// extension. Files are written to a temp file and renamed, so a failed
// save never leaves a half-written file behind.
func (d *Document) SaveAs(path string) error {
	var err error
	switch FormatForPath(path) {
	case FormatXLSX:
		err = d.saveXLSX(path)
	case FormatCSV:
		err = writeAtomic(path, func(f *os.File) error { return csvfile.Write(f, d.wb.Sheets[0]) })
	default:
		err = writeAtomic(path, func(f *os.File) error { return wwx.Write(f, d.wb) })
	}
	if err != nil {
		return fmt.Errorf("save %s: %w", filepath.Base(path), err)
	}
	d.path = path
	d.history.MarkSaved()
	return nil
}

func (d *Document) saveXLSX(path string) error {
	ch := xlsxfile.Changes{Cells: d.changedCells, OldLayouts: map[*model.Sheet]model.Layout{}, Shifts: d.shifts, Names: d.namesDirty}
	for sh := range d.layoutDirty {
		ch.OldLayouts[sh] = d.layoutBase[sh]
	}
	// Structural edits can rewrite a pivot source on a different sheet.
	for _, sh := range d.wb.Sheets {
		if base, ok := d.layoutBase[sh]; ok && (len(base.Pivots) > 0 || len(sh.Layout.Pivots) > 0) && !reflect.DeepEqual(base.Pivots, sh.Layout.Pivots) {
			ch.OldLayouts[sh] = base
		}
	}
	f, err := xlsxfile.Save(path, d.wb, d.xlsx, ch)
	if err != nil {
		return err
	}
	if d.xlsx != nil && d.xlsx != f {
		d.xlsx.Close()
	}
	d.xlsx = f
	// Drop identities of deleted imported charts before IDs can be reused.
	for sh, ids := range d.importedCharts {
		for id := range ids {
			if obj := sh.Layout.ObjectByID(id); obj == nil || obj.Chart == nil {
				delete(ids, id)
			}
		}
	}
	d.resetChanges()
	return nil
}

// resetChanges marks the current state as the state of the xlsx source.
func (d *Document) resetChanges() {
	d.changedCells = map[*model.Sheet]map[[2]int]bool{}
	d.layoutDirty = map[*model.Sheet]bool{}
	d.shifts = map[*model.Sheet][]xlsxfile.Shift{}
	d.namesDirty = false
	d.layoutBase = map[*model.Sheet]model.Layout{}
	for _, sh := range d.wb.Sheets {
		d.layoutBase[sh] = sh.Layout.Clone()
	}
}

func writeAtomic(path string, write func(*os.File) error) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	err = write(tmp)
	if err == nil {
		// CreateTemp uses 0600; keep the existing file's mode or use 0644.
		mode := os.FileMode(0o644)
		if fi, statErr := os.Stat(path); statErr == nil {
			mode = fi.Mode().Perm()
		}
		err = tmp.Chmod(mode)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func (d *Document) Workbook() *model.Workbook { return d.wb }
func (d *Document) History() *command.History { return d.history }
func (d *Document) Path() string              { return d.path }
func (d *Document) Version() uint64           { return d.version }
func (d *Document) Dirty() bool               { return d.history.Dirty() }

// TakeWarning returns and clears the load warning.
func (d *Document) TakeWarning() string {
	w := d.warning
	d.warning = ""
	return w
}

// Name is the file name shown in the title bar.
func (d *Document) Name() string {
	if d.path == "" {
		if d.title != "" {
			return d.title
		}
		return UntitledName
	}
	return filepath.Base(d.path)
}

// Change is the result of an edit, undo or redo: the edited cells plus
// the formula cells recalculated because of it.
type Change struct {
	command.Effect
	Recalc []formula.Key
}

// Exec runs cmd; a nil cmd (a no-op edit) reports false.
func (d *Document) Exec(cmd command.Command) (Change, bool) {
	if cmd == nil {
		return Change{}, false
	}
	d.version++
	return d.apply(d.history.Exec(d.wb, cmd)), true
}

func (d *Document) Undo() (Change, bool) {
	eff, ok := d.history.Undo(d.wb)
	if !ok {
		return Change{}, false
	}
	d.version++
	return d.apply(eff), true
}

func (d *Document) Redo() (Change, bool) {
	eff, ok := d.history.Redo(d.wb)
	if !ok {
		return Change{}, false
	}
	d.version++
	return d.apply(eff), true
}

// apply records what changed (for in-place xlsx saves) and recalculates.
func (d *Document) apply(eff command.Effect) Change {
	mark := func(sheet int, cells []command.CellRef) {
		if sheet < 0 || sheet >= len(d.wb.Sheets) {
			return
		}
		sh := d.wb.Sheets[sheet]
		set := d.changedCells[sh]
		if set == nil {
			set = map[[2]int]bool{}
			d.changedCells[sh] = set
		}
		for _, c := range cells {
			set[[2]int{c.Row, c.Col}] = true
		}
	}
	if eff.Shift == nil {
		mark(eff.Sheet, eff.Cells)
	}
	for sheet, cells := range eff.Others {
		mark(sheet, cells)
	}
	if eff.Shift != nil && eff.Sheet < len(d.wb.Sheets) {
		// Earlier edits moved with the cells.
		sh := d.wb.Sheets[eff.Sheet]
		d.changedCells[sh] = shiftPositions(d.changedCells[sh], *eff.Shift)
		mark(eff.Sheet, eff.Cells)
	}
	if eff.LayoutChanged && eff.Sheet < len(d.wb.Sheets) {
		sh := d.wb.Sheets[eff.Sheet]
		if _, ok := d.layoutBase[sh]; ok {
			d.layoutDirty[sh] = true
		}
	}

	if eff.Shift != nil && eff.Sheet < len(d.wb.Sheets) {
		d.recordShift(d.wb.Sheets[eff.Sheet], *eff.Shift)
	}
	if eff.Names {
		d.namesDirty = true
	}
	if eff.Structure || eff.Shift != nil || eff.Names {
		// Sheets or positions changed: resolve every reference again.
		return Change{Effect: eff, Recalc: d.calc.Rebuild()}
	}
	keys := make([]formula.Key, 0, len(eff.Cells))
	for _, c := range eff.Cells {
		keys = append(keys, formula.Key{Sheet: eff.Sheet, Row: c.Row, Col: c.Col})
	}
	for sheet, cells := range eff.Others {
		for _, c := range cells {
			keys = append(keys, formula.Key{Sheet: sheet, Row: c.Row, Col: c.Col})
		}
	}
	return Change{Effect: eff, Recalc: d.calc.Update(keys)}
}

// Circular returns the address of the first cell in a circular
// reference ("A1" or "Sheet2!A1"), or "".
func (d *Document) Circular() string {
	keys := d.calc.Circular()
	if len(keys) == 0 {
		return ""
	}
	k := keys[0]
	return d.address(k.Sheet, k.Row, k.Col, k.Sheet != 0)
}

// recordShift remembers a structural edit for the next in-place save and
// keeps the saved-layout baseline aligned with the file after replay.
func (d *Document) recordShift(sh *model.Sheet, s command.Shift) {
	d.shifts[sh] = append(d.shifts[sh], xlsxfile.Shift{Rows: s.Rows, At: s.At, Count: s.Count})
	if base, ok := d.layoutBase[sh]; ok {
		base = base.Clone()
		base.Shift(s.Rows, s.At, s.Count)
		d.layoutBase[sh] = base
	}
}

func shiftPositions(set map[[2]int]bool, s command.Shift) map[[2]int]bool {
	out := make(map[[2]int]bool, len(set))
	for pos := range set {
		i := pos[1]
		if s.Rows {
			i = pos[0]
		}
		ni, keep := model.ShiftIndex(i, s.At, s.Count)
		if !keep {
			continue
		}
		if s.Rows {
			out[[2]int{ni, pos[1]}] = true
		} else {
			out[[2]int{pos[0], ni}] = true
		}
	}
	return out
}

func fromImportedWorkbook(ctx context.Context, wb *model.Workbook, path string) (*Document, error) {
	d := &Document{wb: wb, history: command.NewHistory(0), calc: formula.New(wb), path: path, Now: time.Now}
	if err := d.calc.RebuildContext(ctx); err != nil {
		return nil, err
	}
	d.resetChanges()
	return d, nil
}
