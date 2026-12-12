package query

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/wilfex81/DB_Engine/internal/sql"
	"github.com/wilfex81/DB_Engine/internal/types"
)

// AggFunc is an aggregate function.
type AggFunc uint8

const (
	AggCount AggFunc = iota + 1
	AggSum
	AggAvg
	AggMin
	AggMax
)

var aggFuncs = map[string]AggFunc{"count": AggCount, "sum": AggSum, "avg": AggAvg, "min": AggMin, "max": AggMax}

func (f AggFunc) String() string {
	switch f {
	case AggCount:
		return "count"
	case AggSum:
		return "sum"
	case AggAvg:
		return "avg"
	case AggMin:
		return "min"
	case AggMax:
		return "max"
	}
	return "agg?"
}

// AggCall is a call of an aggregate function. It exists only while a query is
// being bound: the binder replaces every AggCall by a column of the rows that
// HashAggregate produces, so the evaluator never sees one.
type AggCall struct {
	At   sql.Pos
	Func AggFunc
	Arg  Expr
	Typ  types.Type
}

func (*AggCall) boundExpr()         {}
func (a *AggCall) Type() types.Type { return a.Typ }

func (a *AggCall) String() string {
	if a.Arg == nil {
		return a.Func.String() + "(*)"
	}
	return a.Func.String() + "(" + a.Arg.String() + ")"
}

// Aggregation says how a query groups it rows. Keys are expressions over
// the rows of the table. Aggs are computed for every group. The rows that
// HashAggregate hands on are the key values, then the aggregate results.
type Aggregation struct {
	Keys []Expr
	Aggs []*AggCall
}

// call binds an aggregate function call. Functions are all aggregates.
func (b *binder) call(e *sql.FuncCall, sc *scope) (Expr, error) {
	name := strings.ToLower(e.Name)
	if x, ok, err := b.constFunc(e, sc); ok {
		return x, err
	}
	fn, ok := aggFuncs[name]
	if !ok {
		return nil, errorf(e.Start(), "function %q does not exist", e.Name)
	}
	if b.noAgg != "" {
		return nil, errorf(e.Start(), "aggregate functions are not allowed in %s", b.noAgg)
	}
	if b.inAgg {
		return nil, errorf(e.Start(), "aggregate function calls cannot be nested")
	}

	call := &AggCall{At: e.Start(), Func: fn}
	switch {
	case e.Star:
		if fn != AggCount {
			return nil, errorf(e.Start(), "only count accepts *, as in count(*)")
		}
		call.Typ = types.Int
		return call, nil
	case len(e.Args) != 1:
		return nil, errorf(e.Start(), "function %s takes exactly one argument", name)
	}

	b.inAgg = true
	arg, err := b.expr(e.Args[0], sc)
	b.inAgg = false
	if err != nil {
		return nil, err
	}

	switch fn {
	case AggCount:
		call.Typ = types.Int
		arg = defaultNull(arg)
	case AggSum, AggAvg:
		if isUntypedNull(arg) {
			arg = typedNull(types.Int)
		}
		if !numeric(arg.Type()) {
			return nil, errorf(e.Args[0].Start(), "function %s needs a numeric argument, found %s", name, arg.Type())
		}
		call.Typ = arg.Type()
		if fn == AggAvg {
			call.Typ = types.Float
		}
	default: // min and max take any type
		arg = defaultNull(arg)
		call.Typ = arg.Type()
	}
	call.Arg = arg
	return call, nil
}
func hasAggregate(e Expr) bool {
	switch e := e.(type) {
	case *AggCall:
		return true
	case *Cast:
		return hasAggregate(e.X)
	case *Unary:
		return hasAggregate(e.X)
	case *Binary:
		return hasAggregate(e.L) || hasAggregate(e.R)
	case *IsNull:
		return hasAggregate(e.X)
	}
	return false
}

func anyAggregate(s *Select) bool {
	for _, it := range s.Items {
		if hasAggregate(it.Expr) {
			return true
		}
	}
	for _, o := range s.OrderBy {
		if hasAggregate(o.Expr) {
			return true
		}
	}
	return false
}

// groupSelect turns a bound select into a grouped one: the select list and
// ORDER BY are rewritten to read the rows that HashAggregate produces.
func groupSelect(s *Select, keys []Expr) error {
	g := newGroupCtx(keys)
	for i, it := range s.Items {
		x, err := g.rewrite(it.Expr)
		if err != nil {
			return err
		}
		s.Items[i].Expr = x
	}
	for i, o := range s.OrderBy {
		x, err := g.rewrite(o.Expr)
		if err != nil {
			return err
		}
		s.OrderBy[i].Expr = x
	}
	s.Agg = &Aggregation{Keys: g.keys, Aggs: g.aggs}
	return nil
}

type groupCtx struct {
	keys   []Expr
	keyIdx map[string]int // the text of a key expression -> its position
	aggs   []*AggCall
	aggIdx map[string]int // the text of an aggregate call -> its number
}

func newGroupCtx(keys []Expr) *groupCtx {
	g := &groupCtx{keyIdx: map[string]int{}, aggIdx: map[string]int{}}
	for _, k := range keys {
		s := k.String()
		if _, dup := g.keyIdx[s]; !dup {
			g.keyIdx[s] = len(g.keys)
			g.keys = append(g.keys, k)
		}
	}
	return g
}

// rewrite changes an expression over table rows int one over group rows. A
// piece that is a group expression becomes its key column, an aggregate call
// becomes its result column, and a constant stays. A column of the table
// that is neither is an error: it has no single value in a group.
func (g *groupCtx) rewrite(e Expr) (Expr, error) {
	if i, ok := g.keyIdx[e.String()]; ok {
		return &ColRef{Pos: i, Name: e.String(), Typ: e.Type()}, nil
	}
	switch e := e.(type) {
	case *AggCall:
		s := e.String()
		j, ok := g.aggIdx[s]
		if !ok { // the same aggregate twice is computed once
			j = len(g.aggs)
			g.aggIdx[s] = j
			g.aggs = append(g.aggs, e)
		}
		return &ColRef{Pos: len(g.keys) + j, Name: s, Typ: e.Typ}, nil
	case *Const:
		return e, nil
	case *ColRef:
		return nil, errorf(e.At, "column %q must appear in the GROUP BY clause or be used in an aggregate function", e.Name)
	case *Cast:
		x, err := g.rewrite(e.X)
		if err != nil {
			return nil, err
		}
		return &Cast{X: x, To: e.To}, nil
	case *Unary:
		x, err := g.rewrite(e.X)
		if err != nil {
			return nil, err
		}
		return &Unary{At: e.At, Op: e.Op, X: x}, nil
	case *Binary:
		l, err := g.rewrite(e.L)
		if err != nil {
			return nil, err
		}
		r, err := g.rewrite(e.R)
		if err != nil {
			return nil, err
		}
		return &Binary{At: e.At, Op: e.Op, L: l, R: r, Typ: e.Typ}, nil
	case *IsNull:
		x, err := g.rewrite(e.X)
		if err != nil {
			return nil, err
		}
		return &IsNull{X: x, Negated: e.Negated}, nil
	}
	return nil, fmt.Errorf("query: internal error: cannot group a %T", e)
}

// ---- the operator

// HashAggregate reads all of its child on the first call, puts the rows into
// groups with a hash table, and hands out one row per group: the key values,
// then aggregate results. Groups come out in the order they first
// appeared, which is not a promise, so use ORDER BY when order matters.
// With no keys there is one group, even when there are no rows at all.
type HashAggregate struct {
	child Operator
	keys  []Expr
	aggs  []*AggCall
	rows  [][]types.Value
	next  int
	built bool
}

func (h *HashAggregate) Next() (Row, bool, error) {
	if !h.built {
		if err := h.build(); err != nil {
			return Row{}, false, err
		}
		h.built = true
	}
	if h.next >= len(h.rows) {
		return Row{}, false, nil
	}
	r := h.rows[h.next]
	h.next++
	return Row{Values: r}, true, nil
}

type group struct {
	keys []types.Value
	accs []accumulator
}

func (h *HashAggregate) newGroup(keys []types.Value) *group {
	g := &group{keys: keys, accs: make([]accumulator, len(h.aggs))}
	for i, a := range h.aggs {
		g.accs[i] = newAccumulator(a)
	}
	return g
}

func (h *HashAggregate) build() error {
	index := map[string]*group{}
	var order []*group

	for {
		r, ok, err := h.child.Next()
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		keys := make([]types.Value, len(h.keys))
		for i, k := range h.keys {
			if keys[i], err = Eval(k, r.Values); err != nil {
				return err
			}
		}
		ks := groupKey(keys)
		g := index[ks]
		if g == nil {
			g = h.newGroup(keys)
			index[ks] = g
			order = append(order, g)
		}
		for i, a := range h.aggs {
			var v types.Value // count(*) takes no argument
			if a.Arg != nil {
				if v, err = Eval(a.Arg, r.Values); err != nil {
					return err
				}
			}
			if err := g.accs[i].add(v); err != nil {
				return err
			}
		}
	}
	if len(h.keys) == 0 && len(order) == 0 {
		order = append(order, h.newGroup(nil))
	}
	for _, g := range order {
		row := append([]types.Value(nil), g.keys...)
		for _, acc := range g.accs {
			row = append(row, acc.result())
		}
		h.rows = append(h.rows, row)
	}
	return nil
}

func (h *HashAggregate) describe() (string, []Operator) {
	line := "HashAggregate"
	if len(h.keys) > 0 {
		parts := make([]string, len(h.keys))
		for i, k := range h.keys {
			parts[i] = k.String()
		}
		line += " by " + strings.Join(parts, ", ")
	}
	if len(h.aggs) > 0 {
		parts := make([]string, len(h.aggs))
		for i, a := range h.aggs {
			parts[i] = a.String()
		}
		line += ": " + strings.Join(parts, ", ")
	}
	return line, []Operator{h.child}
}

// groupKey turns key values into a string that is equal exactly when the
// values count as the same group: NULLs are equal to each other, and 0.0 is
// equal to -0.0.
func groupKey(vals []types.Value) string {
	var b strings.Builder
	for _, v := range vals {
		if v.IsNull() {
			b.WriteString("N;")
			continue
		}
		switch v.Type() {
		case types.Int:
			b.WriteString("i" + strconv.FormatInt(v.Int(), 10) + ";")
		case types.Float:
			f := v.Float()
			if f == 0 {
				f = 0 // turns -0 into +0
			}
			b.WriteString("f" + strconv.FormatUint(math.Float64bits(f), 16) + ";")
		case types.Text:
			b.WriteString("t" + strconv.Itoa(len(v.Text())) + ":" + v.Text() + ";") // the length keeps "a;" apart from "a" and ";"
		case types.Bool:
			if v.Bool() {
				b.WriteString("b1;")
			} else {
				b.WriteString("b0;")
			}
		}
	}
	return b.String()
}

// ---- accumulators

type accumulator interface {
	add(v types.Value) error
	result() types.Value
}

func newAccumulator(a *AggCall) accumulator {
	switch a.Func {
	case AggCount:
		return &countAcc{star: a.Arg == nil}
	case AggSum:
		if a.Typ == types.Int {
			return &sumIntAcc{at: a.At}
		}
		return &sumFloatAcc{at: a.At}
	case AggAvg:
		return &avgAcc{at: a.At, isInt: a.Arg.Type() == types.Int}
	}
	return &minMaxAcc{max: a.Func == AggMax, typ: a.Typ}
}

type countAcc struct {
	n    int64
	star bool
}

func (a *countAcc) add(v types.Value) error {
	if a.star || !v.IsNull() {
		a.n++
	}
	return nil
}

func (a *countAcc) result() types.Value { return types.NewInt(a.n) }

type sumIntAcc struct {
	sum int64
	any bool
	at  sql.Pos
}

func (a *sumIntAcc) add(v types.Value) error {
	if v.IsNull() {
		return nil
	}
	x := v.Int()
	c := a.sum + x
	if (x > 0 && c < a.sum) || (x < 0 && c > a.sum) {
		return runtimeErrorf(a.at, "integer overflow")
	}
	a.sum, a.any = c, true
	return nil
}

func (a *sumIntAcc) result() types.Value {
	if !a.any {
		return types.Null(types.Int)
	}
	return types.NewInt(a.sum)
}

type sumFloatAcc struct {
	sum float64
	any bool
	at  sql.Pos
}

func (a *sumFloatAcc) add(v types.Value) error {
	if v.IsNull() {
		return nil
	}
	s := a.sum + v.Float()
	if math.IsInf(s, 0) || math.IsNaN(s) {
		return runtimeErrorf(a.at, "FLOAT overflow")
	}
	a.sum, a.any = s, true
	return nil
}

func (a *sumFloatAcc) result() types.Value {
	if !a.any {
		return types.Null(types.Float)
	}
	return types.NewFloat(a.sum)
}

// avgAcc adds in floating point, also for INT values. The sum of intergers
// above 2^53 is therefore not exact.
type avgAcc struct {
	sum   float64
	n     int64
	isInt bool
	at    sql.Pos
}

func (a *avgAcc) add(v types.Value) error {
	if v.IsNull() {
		return nil
	}
	var f float64
	if a.isInt {
		f = float64(v.Int())
	} else {
		f = v.Float()
	}
	s := a.sum + f
	if math.IsInf(s, 0) || math.IsNaN(s) {
		return runtimeErrorf(a.at, "FLOAT overflow")
	}
	a.sum = s
	a.n++
	return nil
}

func (a *avgAcc) result() types.Value {
	if a.n == 0 {
		return types.Null(types.Float)
	}
	return types.NewFloat(a.sum / float64(a.n))
}

type minMaxAcc struct {
	cur types.Value
	has bool
	max bool
	typ types.Type
}

func (a *minMaxAcc) add(v types.Value) error {
	if v.IsNull() {
		return nil
	}
	if !a.has {
		a.cur, a.has = v, true
		return nil
	}
	c := compareNonNull(v, a.cur)
	if (a.max && c > 0) || (!a.max && c < 0) {
		a.cur = v
	}
	return nil
}

func (a *minMaxAcc) result() types.Value {
	if !a.has {
		return types.Null(a.typ)
	}
	return a.cur
}
