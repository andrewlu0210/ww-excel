// Package formula ties the parser, evaluator and dependency graph into
// a recalculation engine for a workbook.
//
// Recalculation after an edit:
//  1. Starting from the changed cells, walk dependents (BFS) and mark
//     every affected formula dirty. Edges are not stored: they are read
//     from the graph again when needed, so memory stays proportional to
//     the number of formulas even when they all reference each other.
//  2. Evaluate the dirty formulas in topological order (Kahn), so each
//     formula sees up-to-date precedents. No recursion: chains of any
//     length are fine.
//  3. Whatever cannot be ordered is either part of a cycle or depends
//     on one. Strongly connected components identify the cycles; as in
//     Excel (without iterative calculation) circular cells show 0, and
//     the rest is evaluated afterwards.
package formula

import (
	"context"
	"fmt"
	"math/rand/v2"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ww-excel/internal/formula/ast"
	"ww-excel/internal/formula/depgraph"
	"ww-excel/internal/formula/eval"
	_ "ww-excel/internal/formula/functions" // register worksheet functions
	"ww-excel/internal/formula/parser"
	"ww-excel/internal/model"
)

type Key = depgraph.Key

type Engine struct {
	check func() error
	wb    *model.Workbook
	graph *depgraph.Graph
	// Now and Rand are injectable for tests.
	Now  func() time.Time
	Rand func() float64

	// Formula cells currently in a circular reference. Kept across
	// recalculations: a cycle stays reported until one of its cells is
	// recalculated without it.
	circular map[Key]bool

	// Parsed formulas of defined names, by formula text. Guarded by
	// namesMu: formulas are evaluated concurrently.
	names   map[string]ast.Node
	namesMu sync.Mutex
}

// compiled is stored in model.Formula.Compiled.
type compiled struct {
	node     ast.Node
	areas    []depgraph.Area
	volatile bool
	// unparsed: stored text this engine cannot parse (e.g. a structured
	// reference from an xlsx file). The cached value is kept as is.
	unparsed bool
}

func New(wb *model.Workbook) *Engine {
	return &Engine{wb: wb, graph: depgraph.New(), Now: time.Now, Rand: rand.Float64, circular: map[Key]bool{}, names: map[string]ast.Node{}}
}

// CompileError is a formula the user cannot enter, with a message for
// the user.
type CompileError struct{ Msg string }

func (e *CompileError) Error() string { return e.Msg }

// Compile parses formula text (without "=") typed into a cell on sheet
// and returns the canonical formula. Unknown functions are allowed and
// evaluate to #NAME?, as in Excel; wrong argument counts are rejected.
func (e *Engine) Compile(text string, sheet int) (*model.Formula, error) {
	node, err := parser.Parse(text)
	if err != nil {
		return nil, &CompileError{Msg: err.Error()}
	}
	if err := checkCalls(node); err != nil {
		return nil, err
	}
	return &model.Formula{Text: ast.Format(node), Compiled: e.compile(node, sheet)}, nil
}

// CompileNode builds a formula from an AST, e.g. a translated copy.
func (e *Engine) CompileNode(node ast.Node, sheet int) *model.Formula {
	return &model.Formula{Text: ast.Format(node), Compiled: e.compile(node, sheet)}
}

// Parsed returns the AST of a formula, parsing it if needed.
func (e *Engine) Parsed(f *model.Formula, sheet int) ast.Node {
	return e.ensure(f, sheet).node
}

func checkCalls(node ast.Node) error {
	var err error
	ast.Walk(node, func(n ast.Node) {
		c, ok := n.(ast.Call)
		if !ok || err != nil {
			return
		}
		d := eval.Lookup(c.Name)
		if d == nil {
			return
		}
		switch {
		case len(c.Args) < d.Min:
			err = &CompileError{Msg: fmt.Sprintf("函數 %s 的引數太少（至少需要 %d 個）", c.Name, d.Min)}
		case d.Max >= 0 && len(c.Args) > d.Max:
			err = &CompileError{Msg: fmt.Sprintf("函數 %s 的引數太多（最多 %d 個）", c.Name, d.Max)}
		}
	})
	return err
}

func (e *Engine) compile(node ast.Node, sheet int) *compiled {
	c := &compiled{node: node, volatile: eval.IsVolatile(node)}
	// 每個名稱只展開一次：名稱互相或自我參照時，逐一展開會呈指數成長。
	seen := map[string]bool{}
	for pending := []ast.Node{node}; len(pending) > 0; {
		next := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		e.collectAreas(next, sheet, c, func(name string) {
			key := strings.ToLower(name)
			if seen[key] {
				return
			}
			seen[key] = true
			if target, ok := e.name(name, sheet); ok {
				c.volatile = c.volatile || eval.IsVolatile(target)
				pending = append(pending, target)
			}
		})
	}
	return c
}

// collectAreas records the areas a formula depends on, and reports the
// defined names it uses to onName.
func (e *Engine) collectAreas(node ast.Node, sheet int, c *compiled, onName func(string)) {
	ast.Walk(node, func(n ast.Node) {
		if e.check != nil {
			if err := e.check(); err != nil {
				panic(err)
			}
		}
		switch r := n.(type) {
		case ast.Ref:
			s := sheet
			if r.Sheet != "" {
				idx, ok := e.sheetIndex(r.Sheet)
				if !ok {
					return // evaluates to #REF!
				}
				s = idx
			}
			a := r.Area
			c.areas = append(c.areas, depgraph.Area{Sheet: s, R0: a.R0, C0: a.C0, R1: a.R1, C1: a.C1})
		case ast.TableRef:
			if r.Table == "" {
				// [@Col] inside a table: the position is not known here,
				// so depend on that column of every table on the sheet
				// (not the whole table, which would include the formula).
				if sheet >= 0 && sheet < len(e.wb.Sheets) {
					for _, t := range e.wb.Sheets[sheet].Layout.Tables {
						if ref, code := e.table(ast.TableRef{Table: t.Name, Spec: r.Spec}, sheet, -1, -1); code == "" {
							c.areas = append(c.areas, depgraph.Area{Sheet: ref.Sheet, R0: ref.R0, C0: ref.C0, R1: ref.R1, C1: ref.C1})
						}
					}
				}
				return
			}
			if ref, code := e.table(r, sheet, -1, -1); code == "" {
				c.areas = append(c.areas, depgraph.Area{Sheet: ref.Sheet, R0: ref.R0, C0: ref.C0, R1: ref.R1, C1: ref.C1})
			}
		case ast.Name:
			onName(r.Name)
		}
	})
}

// Table resolves a structured reference in a formula at a position.
func (e *Engine) Table(ref ast.TableRef, sheet, row, col int) (eval.Ref, string) {
	return e.table(ref, sheet, row, col)
}

// table resolves a structured reference. row < 0 means the formula's
// position is unknown (dependency tracking): "this row" then covers
// all data rows.
func (e *Engine) table(ref ast.TableRef, sheet, row, col int) (eval.Ref, string) {
	var t *model.Table
	var sh *model.Sheet
	if ref.Table == "" {
		if sheet < 0 || sheet >= len(e.wb.Sheets) {
			return eval.Ref{}, model.ErrRef
		}
		sh = e.wb.Sheets[sheet]
		t = sh.Layout.TableAt(row, col)
	} else {
		t, sh = e.wb.FindTable(ref.Table)
	}
	if t == nil {
		return eval.Ref{}, model.ErrRef
	}
	spec, err := ast.ParseTableSpec(ref.Spec)
	if err != nil {
		return eval.Ref{}, model.ErrRef
	}
	si, _ := e.sheetIndex(sh.Name)
	out := eval.Ref{Sheet: si, C0: t.Range.C0, C1: t.Range.C1}
	if spec.Col0 != "" {
		c0, ok := t.ColumnIndex(sh, spec.Col0)
		if !ok {
			return eval.Ref{}, model.ErrRef
		}
		c1 := c0
		if spec.Col1 != "" {
			if c1, ok = t.ColumnIndex(sh, spec.Col1); !ok {
				return eval.Ref{}, model.ErrRef
			}
		}
		out.C0, out.C1 = min(c0, c1), max(c0, c1)
	}
	data := t.DataRows()
	switch {
	case spec.ThisRow:
		if row < 0 {
			out.R0, out.R1 = data.R0, max(data.R0, data.R1)
		} else if row < data.R0 || row > data.R1 {
			return eval.Ref{}, model.ErrValue
		} else {
			out.R0, out.R1 = row, row
		}
	default:
		headers, rows, totals := spec.Headers, spec.Data, spec.Totals
		if !headers && !rows && !totals {
			rows = true
		}
		if totals && !t.TotalsRow && !rows && !headers {
			return eval.Ref{}, model.ErrRef
		}
		out.R0, out.R1 = data.R0, data.R1
		if headers {
			out.R0 = t.Range.R0
			if !rows {
				out.R1 = t.Range.R0
			}
		}
		if totals && t.TotalsRow {
			out.R1 = t.Range.R1
			if !rows && !headers {
				out.R0 = t.Range.R1
			}
		}
		if out.R1 < out.R0 {
			return eval.Ref{}, model.ErrRef
		}
	}
	return out, ""
}

// name parses the formula of a defined name visible from sheet.
func (e *Engine) name(name string, sheet int) (ast.Node, bool) {
	var sh *model.Sheet
	if sheet >= 0 && sheet < len(e.wb.Sheets) {
		sh = e.wb.Sheets[sheet]
	}
	d := e.wb.LookupName(name, sh)
	if d == nil {
		return nil, false
	}
	e.namesMu.Lock()
	defer e.namesMu.Unlock()
	if n, ok := e.names[d.Formula]; ok {
		return n, true
	}
	n, err := parser.Parse(d.Formula)
	if err != nil {
		n = ast.Error{Code: model.ErrName}
	}
	e.names[d.Formula] = n
	return n, true
}

// ensure returns the compiled form of f, compiling stored text (e.g.
// from a loaded file). Text that cannot be parsed keeps its cached value.
func (e *Engine) ensure(f *model.Formula, sheet int) *compiled {
	if c, ok := f.Compiled.(*compiled); ok {
		return c
	}
	node, err := parser.Parse(f.Text)
	if err != nil {
		c := &compiled{node: ast.Error{Code: model.ErrName}, unparsed: true}
		f.Compiled = c
		return c
	}
	c := e.compile(node, sheet)
	f.Compiled = c
	return c
}

func (e *Engine) sheetIndex(name string) (int, bool) {
	for i, s := range e.wb.Sheets {
		if strings.EqualFold(s.Name, name) {
			return i, true
		}
	}
	return 0, false
}

// Rebuild registers every formula in the workbook and recalculates all
// of them. Returns the formula cells whose values changed.
func (e *Engine) Rebuild() []Key {
	e.graph = depgraph.New()
	e.circular = map[Key]bool{}
	var all []Key
	for si, sh := range e.wb.Sheets {
		sh.EachInRange(model.Range{R1: model.MaxRows - 1, C1: model.MaxCols - 1}, func(row, col int, c model.Cell) {
			if e.check != nil {
				if err := e.check(); err != nil {
					panic(err)
				}
			}
			if c.F == nil {
				return
			}
			// Sheets may have been added, removed or moved: resolve sheet
			// references again.
			if old, ok := c.F.Compiled.(*compiled); ok && !old.unparsed {
				c.F.Compiled = e.compile(old.node, si)
			}
			all = append(all, Key{Sheet: si, Row: row, Col: col})
		})
	}
	return e.Update(all)
}

// Update is called after the given cells changed (values or formulas).
// It re-registers formulas among them and recalculates everything that
// depends on them, plus volatile formulas. Returns the formula cells
// whose values changed.
func (e *Engine) Update(changed []Key) []Key {
	for _, k := range changed {
		if e.check != nil {
			if err := e.check(); err != nil {
				panic(err)
			}
		}
		c := e.cell(k)
		if c.F != nil {
			comp := e.ensure(c.F, k.Sheet)
			e.graph.Set(k, comp.areas, comp.volatile)
		} else if e.graph.Has(k) {
			e.graph.Remove(k)
			delete(e.circular, k)
		}
	}
	return e.recalc(changed)
}

// Circular returns the formula cells in circular references, sorted.
func (e *Engine) Circular() []Key {
	out := make([]Key, 0, len(e.circular))
	for k := range e.circular {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return lessKey(out[i], out[j]) })
	return out
}

// Formulas returns the number of registered formulas.
func (e *Engine) Formulas() int { return e.graph.Len() }

func (e *Engine) cell(k Key) model.Cell {
	if k.Sheet < 0 || k.Sheet >= len(e.wb.Sheets) {
		return model.Cell{}
	}
	return e.wb.Sheets[k.Sheet].Get(k.Row, k.Col)
}

func (e *Engine) recalc(seeds []Key) []Key {
	dirty := map[Key]bool{}
	var queue []Key
	mark := func(k Key) {
		if !dirty[k] {
			dirty[k] = true
			queue = append(queue, k)
		}
	}
	// Changed formulas are dirty themselves; changed values only seed.
	seen := map[Key]bool{}
	for _, k := range seeds {
		if seen[k] {
			continue
		}
		seen[k] = true
		if e.graph.Has(k) {
			mark(k)
		} else {
			queue = append(queue, k)
		}
	}
	e.graph.Volatile(mark)

	// BFS over dependents. Each range is expanded once.
	step := func() {
		if e.check != nil {
			if err := e.check(); err != nil {
				panic(err)
			}
		}
	}
	expanded := map[int]bool{}
	for i := 0; i < len(queue); i++ {
		step()
		for it := e.graph.Successors(depgraph.Node{Key: queue[i]}); ; {
			n, ok := it.Next()
			if !ok {
				break
			}
			step()
			if n.Range == 0 {
				mark(n.Key)
				continue
			}
			if expanded[n.Range] {
				continue
			}
			expanded[n.Range] = true
			for deps := e.graph.Successors(n); ; {
				d, ok := deps.Next()
				if !ok {
					break
				}
				step()
				mark(d.Key)
			}
		}
	}

	// Dirty formulas in discovery order, for deterministic evaluation.
	var order []Key
	for _, k := range queue {
		if dirty[k] {
			order = append(order, k)
		}
	}

	var changed []Key
	done := map[Key]bool{}
	evaluate := func(k Key) {
		done[k] = true
		delete(e.circular, k)
		if e.evalCell(k) {
			changed = append(changed, k)
		}
	}
	// Kahn's algorithm, one wave of ready formulas at a time. A wave's
	// formulas do not depend on each other, so large waves are computed
	// in parallel (reads only) and their values written afterwards.
	kahn := func(nodes []Key) {
		indeg := e.indegrees(nodes)
		var ready []Key
		for _, k := range nodes {
			if indeg[depgraph.Node{Key: k}] == 0 {
				ready = append(ready, k)
			}
		}
		// release counts off one evaluated precedent of n.
		release := func(n depgraph.Node) bool {
			left, tracked := indeg[n]
			if !tracked {
				return false
			}
			indeg[n] = left - 1
			if left == 1 && n.Range == 0 {
				ready = append(ready, n.Key)
			}
			return left == 1
		}
		for len(ready) > 0 {
			if e.check != nil {
				if err := e.check(); err != nil {
					panic(err)
				}
			}
			wave := ready
			ready = nil
			if len(wave) >= parallelWave {
				values := e.computeParallel(wave)
				for i, k := range wave {
					done[k] = true
					delete(e.circular, k)
					if values[i].ok && e.setValue(k, values[i].cell) {
						changed = append(changed, k)
					}
				}
			} else {
				for _, k := range wave {
					evaluate(k)
				}
			}
			for _, k := range wave {
				for it := e.graph.Successors(depgraph.Node{Key: k}); ; {
					n, ok := it.Next()
					if !ok {
						break
					}
					if !release(n) || n.Range == 0 {
						continue
					}
					// Every cell of the range is up to date.
					for deps := e.graph.Successors(n); ; {
						d, ok := deps.Next()
						if !ok {
							break
						}
						release(d)
					}
				}
			}
		}
	}
	kahn(order)

	var rest []Key
	for _, k := range order {
		if !done[k] {
			rest = append(rest, k)
		}
	}
	if len(rest) == 0 {
		return changed
	}

	// Cycles: cells in a strongly connected component (or with a self
	// reference) show 0; the cells downstream are evaluated after.
	inCycle := e.cycleMembers(rest)
	for _, k := range rest {
		if inCycle[k] {
			done[k] = true
			e.circular[k] = true
			if e.setValue(k, model.NumberCell(0)) {
				changed = append(changed, k)
			}
		}
	}

	var downstream []Key
	for _, k := range rest {
		if !inCycle[k] {
			downstream = append(downstream, k)
		}
	}
	kahn(downstream)
	return changed
}

// indegrees counts, for each of the formulas and the ranges containing
// any of them, how many precedents are among the formulas.
func (e *Engine) indegrees(formulas []Key) map[depgraph.Node]int {
	indeg := make(map[depgraph.Node]int, len(formulas))
	for _, k := range formulas {
		indeg[depgraph.Node{Key: k}] = 0
	}
	var ranges []depgraph.Node
	count := func(from depgraph.Node) {
		for it := e.graph.Successors(from); ; {
			n, ok := it.Next()
			if !ok {
				return
			}
			old, tracked := indeg[n]
			if n.Range != 0 && !tracked {
				ranges = append(ranges, n)
			} else if !tracked {
				continue
			}
			indeg[n] = old + 1
		}
	}
	for _, k := range formulas {
		count(depgraph.Node{Key: k})
	}
	for _, r := range ranges {
		count(r)
	}
	return indeg
}

func lessKey(a, b Key) bool {
	if a.Sheet != b.Sheet {
		return a.Sheet < b.Sheet
	}
	if a.Row != b.Row {
		return a.Row < b.Row
	}
	return a.Col < b.Col
}

// cycleMembers finds the formulas on cycles among formulas (iterative
// Tarjan over cells and ranges).
func (e *Engine) cycleMembers(formulas []Key) map[Key]bool {
	in := make(map[Key]bool, len(formulas))
	for _, k := range formulas {
		in[k] = true
	}
	index := map[depgraph.Node]int{}
	low := map[depgraph.Node]int{}
	onStack := map[depgraph.Node]bool{}
	var stack []depgraph.Node
	members := map[Key]bool{}

	type frame struct {
		n    depgraph.Node
		next depgraph.Iter
	}
	var call []frame
	visit := func(n depgraph.Node) {
		index[n], low[n] = len(index), len(index)
		stack = append(stack, n)
		onStack[n] = true
		call = append(call, frame{n, e.graph.Successors(n)})
	}
	for _, root := range formulas {
		if _, seen := index[depgraph.Node{Key: root}]; seen {
			continue
		}
		visit(depgraph.Node{Key: root})
		for len(call) > 0 {
			f := &call[len(call)-1]
			if w, ok := f.next.Next(); ok {
				if w.Range == 0 && !in[w.Key] {
					continue
				}
				if w == f.n {
					members[w.Key] = true // direct self reference
				}
				if _, seen := index[w]; !seen {
					visit(w)
				} else if onStack[w] {
					low[f.n] = min(low[f.n], index[w])
				}
				continue
			}
			// All successors of n visited.
			n := f.n
			if low[n] == index[n] {
				at := len(stack) - 1
				for stack[at] != n {
					at--
				}
				comp := stack[at:]
				for _, w := range comp {
					onStack[w] = false
					// A cell and a range containing it are a cycle too.
					if w.Range == 0 && len(comp) > 1 {
						members[w.Key] = true
					}
				}
				stack = stack[:at]
			}
			call = call[:len(call)-1]
			if len(call) > 0 {
				parent := call[len(call)-1].n
				low[parent] = min(low[parent], low[n])
			}
		}
	}
	return members
}

// evalCell recalculates one formula cell; reports whether its value
// changed.
func (e *Engine) evalCell(k Key) bool {
	v, ok := e.compute(k)
	return ok && e.setValue(k, v)
}

// compute evaluates a formula without storing the result. It only reads
// the workbook, so it may run concurrently with other computes.
func (e *Engine) compute(k Key) (model.Cell, bool) {
	c := e.cell(k)
	if c.F == nil {
		return model.Cell{}, false
	}
	comp := e.ensure(c.F, k.Sheet)
	if comp.unparsed {
		return model.Cell{}, false
	}
	ev := eval.Evaluator{Check: e.check, R: reader{e}, Sheet: k.Sheet, Row: k.Row, Col: k.Col, Now: e.Now(), Rand: e.Rand}
	return ev.Eval(comp.node).ToCell(), true
}

// Waves of at least this many independent formulas are computed in
// parallel.
const parallelWave = 512

type computed struct {
	cell model.Cell
	ok   bool
}

// computeParallel evaluates independent formulas on all CPUs.
func (e *Engine) computeParallel(keys []Key) []computed {
	out := make([]computed, len(keys))
	workers := min(runtime.GOMAXPROCS(0), len(keys)/64+1)
	var wg sync.WaitGroup
	chunk := (len(keys) + workers - 1) / workers
	for w := 0; w < workers; w++ {
		lo, hi := w*chunk, min(len(keys), (w+1)*chunk)
		if lo >= hi {
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := lo; i < hi; i++ {
				out[i].cell, out[i].ok = e.compute(keys[i])
			}
		}()
	}
	wg.Wait()
	return out
}

func (e *Engine) setValue(k Key, v model.Cell) bool {
	sh := e.wb.Sheets[k.Sheet]
	old := sh.Get(k.Row, k.Col)
	v.F, v.S = old.F, old.S // keep the formula and the cell's format
	if v.SameValue(old) {
		return false
	}
	sh.Set(k.Row, k.Col, v)
	return true
}

// EvalAt evaluates a formula as if it were in (sheet, row, col), e.g.
// a validation or conditional format rule. References are read as
// values.
func (e *Engine) EvalAt(node ast.Node, sheet, row, col int) eval.Value {
	ev := eval.Evaluator{Check: e.check, R: reader{e}, Sheet: sheet, Row: row, Col: col, Now: e.Now(), Rand: e.Rand}
	return ev.Eval(node)
}

// ReferenceAt evaluates a formula without reading references, so a
// list source such as $H$1:$H$5 stays a range.
func (e *Engine) ReferenceAt(node ast.Node, sheet, row, col int) eval.Value {
	ev := eval.Evaluator{Check: e.check, R: reader{e}, Sheet: sheet, Row: row, Col: col, Now: e.Now(), Rand: e.Rand}
	return ev.Reference(node)
}

// reader adapts the workbook to eval.Reader.
type reader struct{ e *Engine }

func (r reader) Cell(sheet, row, col int) model.Cell {
	if r.e.check != nil {
		if err := r.e.check(); err != nil {
			panic(err)
		}
	}
	if row < 0 || row >= model.MaxRows || col < 0 || col >= model.MaxCols {
		return model.Cell{}
	}
	return r.e.cell(Key{Sheet: sheet, Row: row, Col: col})
}

func (r reader) SheetIndex(name string) (int, bool) { return r.e.sheetIndex(name) }
func (r reader) SheetCount() int                    { return len(r.e.wb.Sheets) }
func (r reader) Table(ref ast.TableRef, sheet, row, col int) (eval.Ref, string) {
	return r.e.table(ref, sheet, row, col)
}

func (r reader) Name(name string, sheet int) (ast.Node, bool) {
	return r.e.name(name, sheet)
}

func (r reader) Each(sheet int, rg model.Range, fn func(row, col int, c model.Cell)) {
	if sheet < 0 || sheet >= len(r.e.wb.Sheets) {
		return
	}
	if r.e.check == nil {
		r.e.wb.Sheets[sheet].EachInRange(rg, fn)
		return
	}
	r.e.wb.Sheets[sheet].EachInRange(rg, func(row, col int, c model.Cell) {
		if err := r.e.check(); err != nil {
			panic(err)
		}
		fn(row, col, c)
	})
}

func (r reader) Used(sheet int) (int, int) {
	if sheet < 0 || sheet >= len(r.e.wb.Sheets) {
		return 0, 0
	}
	return r.e.wb.Sheets[sheet].UsedRange()
}

// FuncInfo describes a function for autocomplete and parameter hints.
type FuncInfo struct {
	Name     string `json:"name"`
	Sig      string `json:"sig"`
	Desc     string `json:"desc"`
	Category string `json:"category"`
}

func Functions() []FuncInfo {
	defs := eval.Functions()
	out := make([]FuncInfo, len(defs))
	for i, d := range defs {
		out[i] = FuncInfo{Name: d.Name, Sig: d.Sig, Desc: d.Desc, Category: d.Category}
	}
	return out
}

// RebuildContext applies an import-only calculation budget. Ordinary edits do
// not pay for atomic accounting. Evaluator recovery keeps worker panics local;
// the final check rejects the entire import instead of publishing cached errors.
func (e *Engine) RebuildContext(ctx context.Context) (err error) {
	var steps atomic.Int64
	var exhausted atomic.Bool
	e.check = func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if exhausted.Load() || steps.Add(1) > 50_000_000 {
			exhausted.Store(true)
			return fmt.Errorf("匯入公式計算超過安全限制（50000000 steps）")
		}
		return nil
	}
	defer func() {
		e.check = nil
		if p := recover(); p != nil {
			if x, ok := p.(error); ok {
				err = x
			} else {
				panic(p)
			}
		}
	}()
	e.Rebuild()
	return e.check()
}
