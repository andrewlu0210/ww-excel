// Package depgraph indexes which formulas depend on which cells.
//
// Single-cell precedents live in a map. Range precedents are bucketed
// by the storage blocks they cover, so a changed cell only checks the
// ranges overlapping its block; ranges covering many blocks (A:A) are
// kept in a short list that is scanned.
//
// Formulas referencing the same area share one range, which is a node of
// the graph: N formulas over the same N cells need 2N links, not N².
package depgraph

import (
	"slices"

	"ww-excel/internal/model"
)

type Key struct{ Sheet, Row, Col int }

// ck is the compact form of Key used inside the graph: millions of
// entries are stored, so 12 bytes instead of 24 matter.
type ck struct{ s, r, c int32 }

func compact(k Key) ck { return ck{int32(k.Sheet), int32(k.Row), int32(k.Col)} }
func (k ck) key() Key  { return Key{int(k.s), int(k.r), int(k.c)} }

type Area struct {
	Sheet          int
	R0, C0, R1, C1 int
}

func (a Area) contains(k Key) bool {
	return k.Sheet == a.Sheet && k.Row >= a.R0 && k.Row <= a.R1 && k.Col >= a.C0 && k.Col <= a.C1
}

func (a Area) single() bool { return a.R0 == a.R1 && a.C0 == a.C1 }

// Ranges spanning more blocks than this go to the scanned list.
const maxBuckets = 64

type bucket struct {
	sheet  int
	br, bc int
}

type rangeDep struct {
	area    Area
	deps    depList
	buckets []bucket // nil when in the large list
	large   int      // position in the large list
}

// depList is a set of formulas. Most have one or two, kept in a plain
// slice; long lists get an index so adding and removing stays O(1).
type depList struct {
	list []ck
	pos  map[ck]int
}

const depIndexFrom = 64

func (l *depList) add(f ck) {
	if l.pos == nil && len(l.list) >= depIndexFrom {
		l.pos = make(map[ck]int, 2*len(l.list))
		for i, k := range l.list {
			l.pos[k] = i
		}
	}
	if l.find(f) >= 0 {
		return
	}
	if l.pos != nil {
		l.pos[f] = len(l.list)
	}
	l.list = append(l.list, f)
}

func (l *depList) find(f ck) int {
	if l.pos != nil {
		if i, ok := l.pos[f]; ok {
			return i
		}
		return -1
	}
	return slices.Index(l.list, f)
}

func (l *depList) remove(f ck) {
	i := l.find(f)
	if i < 0 {
		return
	}
	last := len(l.list) - 1
	l.list[i] = l.list[last]
	l.list = l.list[:last]
	if l.pos != nil {
		if i < last {
			l.pos[l.list[i]] = i
		}
		delete(l.pos, f)
	}
}

type registration struct {
	singles []ck
	ranges  []int
}

type Graph struct {
	// Formulas referencing each single cell.
	singles  map[ck]depList
	ranges   map[int]*rangeDep
	areas    map[Area]int // range ID of each referenced area
	buckets  map[bucket][]int
	large    []int
	regs     map[ck]registration
	volatile map[ck]struct{}
	nextID   int
}

func New() *Graph {
	return &Graph{
		singles:  map[ck]depList{},
		ranges:   map[int]*rangeDep{},
		areas:    map[Area]int{},
		buckets:  map[bucket][]int{},
		regs:     map[ck]registration{},
		volatile: map[ck]struct{}{},
	}
}

// Set registers formula f with its precedent areas, replacing any
// previous registration.
func (g *Graph) Set(fk Key, areas []Area, volatile bool) {
	g.Remove(fk)
	f := compact(fk)
	var reg registration
	for _, a := range areas {
		if a.single() {
			k := ck{int32(a.Sheet), int32(a.R0), int32(a.C0)}
			deps := g.singles[k]
			n := len(deps.list)
			if deps.add(f); len(deps.list) > n {
				g.singles[k] = deps
				reg.singles = append(reg.singles, k)
			}
			continue
		}
		id, ok := g.areas[a]
		if !ok {
			id = g.addRange(a)
		}
		rd := g.ranges[id]
		n := len(rd.deps.list)
		if rd.deps.add(f); len(rd.deps.list) > n {
			reg.ranges = append(reg.ranges, id)
		}
	}
	g.regs[f] = reg
	if volatile {
		g.volatile[f] = struct{}{}
	}
}

func (g *Graph) addRange(a Area) int {
	g.nextID++ // IDs start at 1: Node.Range 0 means a cell
	id := g.nextID
	rd := &rangeDep{area: a}
	g.ranges[id], g.areas[a] = rd, id
	br0, br1 := a.R0/model.BlockRows, a.R1/model.BlockRows
	bc0, bc1 := a.C0/model.BlockCols, a.C1/model.BlockCols
	if (br1-br0+1)*(bc1-bc0+1) > maxBuckets {
		rd.large = len(g.large)
		g.large = append(g.large, id)
		return id
	}
	for br := br0; br <= br1; br++ {
		for bc := bc0; bc <= bc1; bc++ {
			b := bucket{a.Sheet, br, bc}
			g.buckets[b] = append(g.buckets[b], id)
			rd.buckets = append(rd.buckets, b)
		}
	}
	return id
}

func (g *Graph) removeRange(id int) {
	rd := g.ranges[id]
	delete(g.ranges, id)
	delete(g.areas, rd.area)
	if rd.buckets == nil {
		last := len(g.large) - 1
		moved := g.large[last]
		g.large[rd.large] = moved
		g.large = g.large[:last]
		if moved != id {
			g.ranges[moved].large = rd.large
		}
		return
	}
	for _, b := range rd.buckets {
		ids := g.buckets[b]
		if i := slices.Index(ids, id); i >= 0 {
			ids[i] = ids[len(ids)-1]
			ids = ids[:len(ids)-1]
		}
		if len(ids) == 0 {
			delete(g.buckets, b)
		} else {
			g.buckets[b] = ids
		}
	}
}

// Remove unregisters formula f.
func (g *Graph) Remove(fk Key) {
	f := compact(fk)
	reg, ok := g.regs[f]
	if !ok {
		return
	}
	for _, k := range reg.singles {
		deps := g.singles[k]
		deps.remove(f)
		if len(deps.list) == 0 {
			delete(g.singles, k)
		} else {
			g.singles[k] = deps
		}
	}
	for _, id := range reg.ranges {
		rd := g.ranges[id]
		if rd.deps.remove(f); len(rd.deps.list) == 0 {
			g.removeRange(id)
		}
	}
	delete(g.regs, f)
	delete(g.volatile, f)
}

func (g *Graph) Has(f Key) bool { _, ok := g.regs[compact(f)]; return ok }

// Len is the number of registered formulas.
func (g *Graph) Len() int { return len(g.regs) }

// Node is a cell, or a referenced range when Range is not 0. A cell
// leads to the formulas referencing it directly and to the ranges
// containing it; a range leads to the formulas referencing it.
type Node struct {
	Key   Key
	Range int
}

// Iter steps through the successors of a node without copying them. The
// graph must not change meanwhile.
type Iter struct {
	g      *Graph
	cell   Key
	deps   []ck
	ranges [2][]int
}

func (g *Graph) Successors(n Node) Iter {
	if n.Range != 0 {
		return Iter{deps: g.ranges[n.Range].deps.list}
	}
	c := n.Key
	b := bucket{c.Sheet, c.Row / model.BlockRows, c.Col / model.BlockCols}
	return Iter{g: g, cell: c, deps: g.singles[compact(c)].list, ranges: [2][]int{g.buckets[b], g.large}}
}

func (it *Iter) Next() (Node, bool) {
	if len(it.deps) > 0 {
		f := it.deps[0]
		it.deps = it.deps[1:]
		return Node{Key: f.key()}, true
	}
	for i := range it.ranges {
		for len(it.ranges[i]) > 0 {
			id := it.ranges[i][0]
			it.ranges[i] = it.ranges[i][1:]
			if it.g.ranges[id].area.contains(it.cell) {
				return Node{Range: id}, true
			}
		}
	}
	return Node{}, false
}

// Dependents calls fn for every formula that references cell c. A
// formula referencing c through several areas may be reported more
// than once.
func (g *Graph) Dependents(c Key, fn func(Key)) {
	for it := g.Successors(Node{Key: c}); ; {
		n, ok := it.Next()
		if !ok {
			return
		}
		if n.Range == 0 {
			fn(n.Key)
			continue
		}
		for _, f := range g.ranges[n.Range].deps.list {
			fn(f.key())
		}
	}
}

// Volatile calls fn for every volatile formula.
func (g *Graph) Volatile(fn func(Key)) {
	for f := range g.volatile {
		fn(f.key())
	}
}

// Each calls fn for every registered formula.
func (g *Graph) Each(fn func(Key)) {
	for f := range g.regs {
		fn(f.key())
	}
}
