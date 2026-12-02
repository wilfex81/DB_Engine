package query

import (
	"fmt"
	"strings"

	"github.com/wilfex81/DB_Engine/internal/catalog"
	"github.com/wilfex81/DB_Engine/internal/table"
	"github.com/wilfex81/DB_Engine/internal/types"
)

// concat makes the joined row of a left row and a right row.
func concat(a, b []types.Value) []types.Value {
	out := make([]types.Value, 0, len(a)+len(b))
	out = append(out, a...)
	return append(out, b...)
}

// evalKey evaluates join key expressions for one row. A NULL anywhere means
// the row can never match, because NULL = NULL is not true.
func evalKey(keys []Expr, row []types.Value) (key string, null bool, err error) {
	vals := make([]types.Value, len(keys))
	for i, k := range keys {
		v, err := Eval(k, row)
		if err != nil {
			return "", false, err
		}
		if v.IsNull() {
			return "", true, nil
		}
		vals[i] = v
	}
	return groupKey(vals), false, nil
}

// HashJoin reads all of its right child into a hash table on the first call,
// then reads the left child one row at a time and looks each one up. The left
// rows come out in their own order, each followed by its matches in the order
// the right side produced them. The right side is the one that is held in
// memory, so it is better to write the smaller table second.
type HashJoin struct {
	left, right         Operator
	leftKeys, rightKeys []Expr // equal in number, and of equal types two by two
	built               bool
	table               map[string][][]types.Value
	cur                 []types.Value   // the left row being matched
	matches             [][]types.Value // the right rows that go with it
	next                int
}

func (j *HashJoin) build() error {
	j.table = map[string][][]types.Value{}
	for {
		r, ok, err := j.right.Next()
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		key, null, err := evalKey(j.rightKeys, r.Values)
		if err != nil {
			return err
		}
		if !null {
			j.table[key] = append(j.table[key], r.Values)
		}
	}
}

func (j *HashJoin) Next() (Row, bool, error) {
	if !j.built {
		if err := j.build(); err != nil {
			return Row{}, false, err
		}
		j.built = true
	}
	for {
		if j.next < len(j.matches) {
			out := concat(j.cur, j.matches[j.next])
			j.next++
			return Row{Values: out}, true, nil
		}
		l, ok, err := j.left.Next()
		if err != nil || !ok {
			return Row{}, false, err
		}
		key, null, err := evalKey(j.leftKeys, l.Values)
		if err != nil {
			return Row{}, false, err
		}
		if null {
			continue
		}
		j.cur, j.matches, j.next = l.Values, j.table[key], 0
	}
}

func (j *HashJoin) describe() (string, []Operator) {
	parts := make([]string, len(j.leftKeys))
	for i := range parts {
		parts[i] = j.leftKeys[i].String() + " = " + j.rightKeys[i].String()
	}
	return "HashJoin: " + strings.Join(parts, " AND "), []Operator{j.left, j.right}
}

// IndexNestedLoopJoin looks up each left row in a unique index of the right
// table: one lookup and at most one match. It never reads the right table
// as a whole. rightFilter, if there is one, is a condition on the right row
// alone, checked before the rows are joined.
type IndexNestedLoopJoin struct {
	left        Operator
	heap        *table.Heap
	ix          *catalog.Index
	leftKey     Expr // over the left row
	rightKey    Expr // only for describe: the indexed column of the right table
	rightFilter Expr // over the right row, or nill
	label       string
}

func (j *IndexNestedLoopJoin) Next() (Row, bool, error) {
	for {
		l, ok, err := j.left.Next()
		if err != nil || !ok {
			return Row{}, false, err
		}
		k, err := Eval(j.leftKey, l.Values)
		if err != nil {
			return Row{}, false, err
		}
		if k.IsNull() {
			continue
		}
		rid, found, err := j.ix.Tree.Search(k.Int())
		if err != nil {
			return Row{}, false, err
		}
		if !found {
			continue
		}
		vals, err := j.heap.Get(rid)
		if err != nil {
			return Row{}, false, fmt.Errorf("query: the index %s points at a missing row: %w", j.ix.Name, err)
		}
		keep, err := Matches(j.rightFilter, vals)
		if err != nil {
			return Row{}, false, err
		}
		if keep {
			return Row{Values: concat(l.Values, vals)}, true, nil
		}
	}
}

func (j *IndexNestedLoopJoin) describe() (string, []Operator) {
	line := fmt.Sprintf("IndexNestedLoopJoin: %s = %s (%s using %s)", j.leftKey, j.rightKey, j.label, j.ix.Name)
	if j.rightFilter != nil {
		line += ", filter " + j.rightFilter.String()
	}
	return line, []Operator{j.left}
}

// NestedLoopJoin compares every left row with every right row. It is the
// fallback for a join with no equality to look up, such as ON a.x < b.y, and
// for ON TRUE, which is a product. The right side is read into memory once.
type NestedLoopJoin struct {
	left, right Operator
	cond        Expr // over the joined row, or nil
	rows        [][]types.Value
	loaded      bool
	cur         []types.Value
	haveCur     bool
	i           int
}

func (j *NestedLoopJoin) Next() (Row, bool, error) {
	if !j.loaded {
		for {
			r, ok, err := j.right.Next()
			if err != nil {
				return Row{}, false, err
			}
			if !ok {
				break
			}
			j.rows = append(j.rows, r.Values)
		}
		j.loaded = true
	}
	for {
		if !j.haveCur {
			l, ok, err := j.left.Next()
			if err != nil || !ok {
				return Row{}, false, err
			}
			j.cur, j.haveCur, j.i = l.Values, true, 0
		}
		for j.i < len(j.rows) {
			joined := concat(j.cur, j.rows[j.i])
			j.i++
			keep, err := Matches(j.cond, joined)
			if err != nil {
				return Row{}, false, err
			}
			if keep {
				return Row{Values: joined}, true, nil
			}
		}
		j.haveCur = false
	}
}

func (j *NestedLoopJoin) describe() (string, []Operator) {
	line := "NestedLoopJoin"
	if j.cond != nil {
		line += ": " + j.cond.String()
	}
	return line, []Operator{j.left, j.right}
}
