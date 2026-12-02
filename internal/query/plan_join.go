package query

import (
	"fmt"
	"math/bits"
	"strings"

	"github.com/wilfex81/DB_Engine/internal/catalog"
	"github.com/wilfex81/DB_Engine/internal/sql"
	"github.com/wilfex81/DB_Engine/internal/types"
)

// scanLabel is how a plan names a table: "emp", or "emap As e"
func scanLabel(name, alias string) string {
	if alias == "" || strings.EqualFold(alias, name) {
		return name
	}
	return name + " AS " + alias
}

func walkCols(e Expr, f func(*ColRef)) {
	switch e := e.(type) {
	case *ColRef:
		f(e)
	case *Cast:
		walkCols(e.X, f)
	case *Unary:
		walkCols(e.X, f)
	case *Binary:
		walkCols(e.L, f)
		walkCols(e.R, f)
	case *IsNull:
		walkCols(e.X, f)
	}
}

// shiftCols copies an expression with every column position moved by delta.
func shiftCols(e Expr, delta int) Expr {
	switch e := e.(type) {
	case *ColRef:
		c := *e
		c.Pos += delta
		return &c
	case *Cast:
		return &Cast{X: shiftCols(e.X, delta), To: e.To}
	case *Unary:
		return &Unary{At: e.At, Op: e.Op, X: shiftCols(e.X, delta)}
	case *Binary:
		return &Binary{At: e.At, Op: e.Op, L: shiftCols(e.L, delta), R: shiftCols(e.R, delta), Typ: e.Typ}
	case *IsNull:
		return &IsNull{X: shiftCols(e.X, delta), Negated: e.Negated}
	}
	return e
}

func indexOnColumn(t *catalog.Table, pos int) *catalog.Index {
	for _, ix := range t.Indexes() {
		if ix.ColumnPos == pos {
			return ix
		}
	}
	return nil
}

type joinCond struct {
	e    Expr
	last int // the highest table it uses: where it can be checked  first
}

// planJoins builds the plan of a query with joins. It returns the operator
// and the conditions that mention no table at all, which the caller checks on
// the joined rows.
func (p *planner) planJoins(cat *catalog.Catalog, sel *Select) (Operator, []Expr, error) {
	names := []string{sel.Table}
	aliases := []string{sel.Alias}
	for _, j := range sel.Joins {
		names = append(names, j.Table)
		aliases = append(aliases, j.Alias)
	}
	n := len(names)
	tbls := make([]*catalog.Table, n)
	labels := make([]string, n)
	offsets := make([]int, n)
	widths := make([]int, n)
	off := 0
	for i := range names {
		t, ok := cat.Table(names[i])
		if !ok {
			return nil, nil, fmt.Errorf("query: table %q does not exist", names[i])
		}
		tbls[i], labels[i], offsets[i], widths[i] = t, scanLabel(names[i], aliases[i]), off, t.Schema.Len()
		off += widths[i]
	}

	// the set of tables an expression reads,as a bit mask
	maskOf := func(e Expr) uint64 {
		var mask uint64
		walkCols(e, func(c *ColRef) {
			for i := range offsets {
				if c.Pos >= offsets[i] && c.Pos < offsets[i]+widths[i] {
					mask |= 1 << 1
				}
			}
		})
		return mask
	}

	// Every join is an inner join, so a condition of WHERE and one of ON
	// mean the same thing and can be treated alike.
	all := splitAnd(sel.Where)
	for _, j := range sel.Joins {
		all = append(all, splitAnd(j.On)...)
	}
	local := make([][]Expr, n) // conditions on one table, with positions inside that table
	var multi []joinCond       // conditions on several tables
	var constant []Expr        // conditions on none
	for _, e := range all {
		mask := maskOf(e)
		switch bits.OnesCount64(mask) {
		case 0:
			constant = append(constant, e)
		case 1:
			i := bits.TrailingZeros64(mask)
			local[i] = append(local[i], shiftCols(e, -offsets[i]))
		default:
			multi = append(multi, joinCond{e: e, last: bits.Len64(mask) - 1})
		}
	}

	root := p.source(tbls[0], labels[0], local[0])
	for j := 1; j < n; j++ {
		var here []Expr // the conditions that can be checked as soon as table j is in
		for _, c := range multi {
			if c.last == j {
				here = append(here, c.e)
			}
		}
		root = p.joinStep(root, j, tbls[j], labels[j], offsets[j], local[j], here, maskOf)
	}
	return root, constant, nil
}

// source reads one table with the conditions that only concern it.
func (p *planner) source(t *catalog.Table, label string, conjuncts []Expr) Operator {
	op, residual, _ := p.access(t, label, conjuncts, &Select{})
	if cond := andAll(residual); cond != nil {
		op = &Filter{child: op, cond: cond}
	}
	return op
}

// equiSides recognizes "left expression = right expression", where the left
// one reads only tables that are already joined and the right one reads only
// the new table. Either order in the text is fine.
func equiSides(e Expr, leftMask, rightBit uint64, maskOf func(Expr) uint64) (l, r Expr, ok bool) {
	b, isBin := e.(*Binary)
	if !isBin || b.Op != sql.OpEq {
		return nil, nil, false
	}
	ml, mr := maskOf(b.L), maskOf(b.R)
	switch {
	case ml != 0 && ml&^leftMask == 0 && mr == rightBit:
		return b.L, b.R, true
	case mr != 0 && mr&^leftMask == 0 && ml == rightBit:
		return b.R, b.L, true
	}
	return nil, nil, false
}

// joinStep adds table j to the rows on the left. local are the conditions on
// table j alone, and here the conditions that become checkable with it.
func (p *planner) joinStep(left Operator, j int, tbl *catalog.Table, label string, offset int,
	local, here []Expr, maskOf func(Expr) uint64) Operator {

	leftMask := uint64(1)<<j - 1
	rightBit := uint64(1) << j

	type pair struct{ conj, l, r Expr }
	var pairs []pair
	var rest []Expr
	for _, e := range here {
		if l, r, ok := equiSides(e, leftMask, rightBit, maskOf); ok {
			pairs = append(pairs, pair{e, l, r})
		} else {
			rest = append(rest, e)
		}
	}
	checked := func(op Operator, extra []Expr) Operator {
		if cond := andAll(append(append([]Expr(nil), rest...), extra...)); cond != nil {
			return &Filter{child: op, cond: cond}
		}
		return op
	}

	// One lookup per left row, if the new table has an index on its side of an equality.
	if p.useIndexes {
		for k, pr := range pairs {
			ref, ok := pr.r.(*ColRef)
			if !ok || ref.Typ != types.Int || pr.l.Type() != types.Int {
				continue
			}
			ix := indexOnColumn(tbl, ref.Pos-offset)
			if ix == nil {
				continue
			}
			var extra []Expr // the other equalities are checked on the joined rows
			for k2, other := range pairs {
				if k2 != k {
					extra = append(extra, other.conj)
				}
			}
			join := &IndexNestedLoopJoin{
				left: left, heap: tbl.Heap, ix: ix,
				leftKey: pr.l, rightKey: pr.r, rightFilter: andAll(local), label: label,
			}
			return checked(join, extra)
		}
	}

	right := p.source(tbl, label, local)
	if len(pairs) == 0 {
		return &NestedLoopJoin{left: left, right: right, cond: andAll(rest)}
	}
	lk := make([]Expr, len(pairs))
	rk := make([]Expr, len(pairs))
	for i, pr := range pairs {
		lk[i] = pr.l
		rk[i] = shiftCols(pr.r, -offset) // the right key reads the right row on its own
	}
	return checked(&HashJoin{left: left, right: right, leftKeys: lk, rightKeys: rk}, nil)
}
