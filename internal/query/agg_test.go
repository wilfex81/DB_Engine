package query

import (
	"fmt"
	"math"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wilfex81/DB_Engine/internal/types"
)

func TestAggregateResults(t *testing.T) {
	cat, _ := newDB(t)
	seedPeople(t, cat) // id 1..100, name n<id>, age 1000+id or NULL for multiples of 10, score id/4

	var sumScore float64
	for i := 1; i <= 100; i++ {
		sumScore += float64(i) / 4
	}

	tests := []struct {
		src  string
		want [][]types.Value
	}{
		// one group
		{"SELECT COUNT(*) FROM people", [][]types.Value{{iv(100)}}},
		{"SELECT COUNT(age) FROM people", [][]types.Value{{iv(90)}}},
		{"SELECT COUNT(age + 1) FROM people", [][]types.Value{{iv(90)}}},
		{"SELECT SUM(id), MIN(id), MAX(id) FROM people", [][]types.Value{{iv(5050), iv(1), iv(100)}}},
		{"SELECT AVG(id) FROM people", [][]types.Value{{fv(50.5)}}},
		{"SELECT SUM(score) FROM people", [][]types.Value{{fv(sumScore)}}},
		{"SELECT MIN(name), MAX(name) FROM people", [][]types.Value{{sv("n1"), sv("n99")}}},
		{"SELECT COUNT(*) FROM people WHERE id > 90", [][]types.Value{{iv(10)}}},
		{"SELECT MAX(id) - MIN(id), COUNT(*) * 2 FROM people", [][]types.Value{{iv(99), iv(200)}}},
		{"SELECT AVG(score) FROM people WHERE id <= 4", [][]types.Value{{fv(0.625)}}},
		{"SELECT MAX(id > 50), MIN(id > 50) FROM people", [][]types.Value{{bv(true), bv(false)}}},

		// nothing to aggregate: still one row
		{"SELECT COUNT(*), SUM(id), MIN(id), AVG(id) FROM people WHERE id > 1000",
			[][]types.Value{{iv(0), nv(types.Int), nv(types.Int), nv(types.Float)}}},

		// no table
		{"SELECT COUNT(*)", [][]types.Value{{iv(1)}}},
		{"SELECT SUM(5)", [][]types.Value{{iv(5)}}},

		// groups
		{"SELECT id % 3, COUNT(*) FROM people GROUP BY id % 3 ORDER BY id % 3",
			[][]types.Value{{iv(0), iv(33)}, {iv(1), iv(34)}, {iv(2), iv(33)}}},
		{"SELECT age IS NULL, COUNT(*) FROM people GROUP BY age IS NULL ORDER BY 1",
			[][]types.Value{{bv(false), iv(90)}, {bv(true), iv(10)}}},
		{"SELECT age, COUNT(*) FROM people GROUP BY age ORDER BY age DESC LIMIT 1",
			[][]types.Value{{nv(types.Int), iv(10)}}}, // the NULLs are one group, and NULL sorts first when descending
		{"SELECT name, COUNT(*) AS n FROM people WHERE id <= 3 GROUP BY name ORDER BY name DESC",
			[][]types.Value{{sv("n3"), iv(1)}, {sv("n2"), iv(1)}, {sv("n1"), iv(1)}}},
		{"SELECT id % 2, COUNT(*) FROM people GROUP BY id % 2 ORDER BY COUNT(*) DESC, id % 2",
			[][]types.Value{{iv(0), iv(50)}, {iv(1), iv(50)}}},
		{"SELECT id % 10 AS d, SUM(id) FROM people GROUP BY 1 ORDER BY 2 DESC LIMIT 2",
			[][]types.Value{{iv(0), iv(550)}, {iv(9), iv(540)}}},
		{"SELECT COUNT(*) FROM people GROUP BY id % 4 ORDER BY 1",
			[][]types.Value{{iv(25)}, {iv(25)}, {iv(25)}, {iv(25)}}}, // a key that is not in the select list
		{"SELECT name FROM people WHERE id < 4 GROUP BY name ORDER BY name",
			[][]types.Value{{sv("n1")}, {sv("n2")}, {sv("n3")}}}, // GROUP BY alone removes repeats
	}
	for _, tc := range tests {
		t.Run(tc.src, func(t *testing.T) {
			assert.Equal(t, tc.want, rowsOf(t, cat, tc.src))
		})
	}
}

func TestAggregateColumns(t *testing.T) {
	cat, _ := newDB(t)
	seedPeople(t, cat)
	plan := planSQL(t, cat, "SELECT name, COUNT(*), SUM(id) AS total, AVG(id), MIN(score) FROM people GROUP BY name")
	assert.Equal(t, []Column{
		{Name: "name", Type: types.Text},
		{Name: "count", Type: types.Int},
		{Name: "total", Type: types.Int},
		{Name: "avg", Type: types.Float},
		{Name: "min", Type: types.Float},
	}, plan.Columns)
}

func TestAggregatePlans(t *testing.T) {
	cat, _ := newDB(t)
	seedPeople(t, cat)

	tests := []struct {
		src  string
		want []string
	}{
		{"SELECT COUNT(*) FROM people WHERE id > 90",
			[]string{"Project count(*)", "  HashAggregate: count(*)", "    IndexScan people using people_id (id >= 91)"}},
		{"SELECT name, COUNT(*) FROM people GROUP BY name",
			[]string{"Project name, count(*)", "  HashAggregate by name: count(*)", "    SeqScan people"}},
		{"SELECT name FROM people GROUP BY name",
			[]string{"Project name", "  HashAggregate by name", "    SeqScan people"}},
		{"SELECT name, COUNT(*) AS n FROM people GROUP BY name ORDER BY n DESC LIMIT 3",
			[]string{"Project name, count(*)", "  Limit 3", "    Sort count(*) DESC", "      HashAggregate by name: count(*)", "        SeqScan people"}},
		// ORDER BY and LIMIT apply to the groups, so the index order of the table does not help
		{"SELECT id, COUNT(*) FROM people GROUP BY id ORDER BY id LIMIT 3",
			[]string{"Project id, count(*)", "  Limit 3", "    Sort id", "      HashAggregate by id: count(*)", "        SeqScan people"}},
		{"SELECT COUNT(*)", []string{"Project count(*)", "  HashAggregate: count(*)", "    Dual"}},
	}
	for _, tc := range tests {
		t.Run(tc.src, func(t *testing.T) {
			assert.Equal(t, strings.Join(tc.want, "\n"), Explain(planSQL(t, cat, tc.src).Root))
		})
	}
}

func TestAggregateErrorsAtRunTime(t *testing.T) {
	cat, _ := newDB(t)
	mk := func(name string, typ types.Type, vals ...types.Value) {
		tbl, err := cat.CreateTable(name, []types.Column{{Name: "v", Type: typ}})
		require.NoError(t, err)
		for _, v := range vals {
			_, err := tbl.Heap.Insert([]types.Value{v})
			require.NoError(t, err)
		}
	}
	mk("big", types.Int, iv(math.MaxInt64), iv(1))
	mk("neg", types.Int, iv(math.MinInt64), iv(-1))
	mk("fl", types.Float, fv(1e308), fv(1e308))

	for _, tc := range []struct{ src, msg string }{
		{"SELECT SUM(v) FROM big", "integer overflow"},
		{"SELECT SUM(v) FROM neg", "integer overflow"},
		{"SELECT SUM(v) FROM fl", "FLOAT overflow"},
		{"SELECT AVG(v) FROM fl", "FLOAT overflow"},
	} {
		t.Run(tc.src, func(t *testing.T) {
			_, err := planSQL(t, cat, tc.src).Rows()
			var re *RuntimeError
			require.ErrorAs(t, err, &re)
			assert.Contains(t, re.Msg, tc.msg)
			assert.Equal(t, 8, re.Pos.Col, "it points at the function")
		})
	}

	// AVG adds in floating point, so the same big numbers do not overflow it
	rows := rowsOf(t, cat, "SELECT AVG(v) FROM big")
	assert.Equal(t, [][]types.Value{{fv((float64(math.MaxInt64) + 1.0) / 2)}}, rows)
}

// Aggregates must not change with the plan: with an index doing the filtering
// or without, the answers are the same.
func TestAggregatesMatchWithAndWithoutIndexes(t *testing.T) {
	cat, _ := newDB(t)
	seedPeople(t, cat)
	rng := rand.New(rand.NewSource(1))
	term := func() string {
		k := rng.Intn(125) - 5
		switch rng.Intn(7) {
		case 0:
			return fmt.Sprintf("id < %d", k)
		case 1:
			return fmt.Sprintf("id >= %d", k)
		case 2:
			return fmt.Sprintf("id = %d", k)
		case 3:
			return fmt.Sprintf("age > %d", 995+rng.Intn(120))
		case 4:
			return fmt.Sprintf("name = 'n%d'", rng.Intn(110))
		case 5:
			return fmt.Sprintf("NOT (id < %d)", k)
		}
		return fmt.Sprintf("age <= %d", 995+rng.Intn(120))
	}
	shapes := []string{
		"SELECT COUNT(*), SUM(id), MIN(age), MAX(age), AVG(score) FROM people%s",
		"SELECT id %% 4, COUNT(*), SUM(age), MAX(name) FROM people%s GROUP BY id %% 4 ORDER BY 1",
		"SELECT age IS NULL, COUNT(*), AVG(id) FROM people%s GROUP BY age IS NULL ORDER BY 1",
	}

	used := 0
	for i := 0; i < 600; i++ {
		where := ""
		if n := rng.Intn(4); n > 0 {
			terms := make([]string, n)
			for j := range terms {
				terms[j] = term()
			}
			where = " WHERE " + strings.Join(terms, " AND ")
		}
		q := fmt.Sprintf(shapes[rng.Intn(len(shapes))], where)

		withIndexes := planSQL(t, cat, q)
		if strings.Contains(Explain(withIndexes.Root), "IndexScan") {
			used++
		}
		got, err := withIndexes.Rows()
		require.NoError(t, err, q)
		require.Equal(t, rowsOf(t, cat, q, WithoutIndexes()), got, q)
	}
	assert.Greater(t, used, 100, "the test must really use index plans")
}

// ---- against a model written in Go

type mrec struct {
	g, v *int64
	f    *float64
	s    *string
}

type stats struct {
	n, nv      int64
	sumV       int64
	minV, maxV int64
	sumF       float64
	anyF       bool
	minS, maxS string
	anyS       bool
}

func (st *stats) add(r mrec) {
	st.n++
	if r.v != nil {
		if st.nv == 0 {
			st.minV, st.maxV = *r.v, *r.v
		}
		st.minV, st.maxV = min(st.minV, *r.v), max(st.maxV, *r.v)
		st.nv++
		st.sumV += *r.v
	}
	if r.f != nil {
		st.sumF += *r.f
		st.anyF = true
	}
	if r.s != nil {
		if !st.anyS {
			st.minS, st.maxS = *r.s, *r.s
		}
		st.minS, st.maxS = min(st.minS, *r.s), max(st.maxS, *r.s)
		st.anyS = true
	}
}

// row is what COUNT(*), COUNT(v), SUM(v), MIN(v), MAX(v), AVG(v), SUM(f), MIN(s), MAX(s) must give.
func (st *stats) row(prefix ...types.Value) []types.Value {
	out := append([]types.Value(nil), prefix...)
	out = append(out, iv(st.n), iv(st.nv))
	if st.nv == 0 {
		out = append(out, nv(types.Int), nv(types.Int), nv(types.Int), nv(types.Float))
	} else {
		out = append(out, iv(st.sumV), iv(st.minV), iv(st.maxV), fv(float64(st.sumV)/float64(st.nv)))
	}
	if st.anyF {
		out = append(out, fv(st.sumF))
	} else {
		out = append(out, nv(types.Float))
	}
	if st.anyS {
		out = append(out, sv(st.minS), sv(st.maxS))
	} else {
		out = append(out, nv(types.Text), nv(types.Text))
	}
	return out
}

func TestAggregatesAgainstAModel(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	cat, _ := newDB(t)
	_, err := cat.CreateTable("m", []types.Column{
		{Name: "g", Type: types.Int}, {Name: "v", Type: types.Int}, {Name: "f", Type: types.Float}, {Name: "s", Type: types.Text},
	})
	require.NoError(t, err)

	words := []string{"apple", "Banana", "cherry", "date", "élan", ""}
	var recs []mrec
	var values []string
	for i := 0; i < 400; i++ {
		var r mrec
		g, v, f, s := "NULL", "NULL", "NULL", "NULL"
		if rng.Intn(10) > 0 {
			x := int64(1 + rng.Intn(8))
			r.g, g = &x, strconv.FormatInt(x, 10)
		}
		if rng.Intn(5) > 0 {
			x := int64(rng.Intn(101) - 50)
			r.v, v = &x, strconv.FormatInt(x, 10)
		}
		if rng.Intn(10) > 3 {
			x := float64(rng.Intn(80)-40) / 8
			r.f, f = &x, strconv.FormatFloat(x, 'g', -1, 64)
		}
		if rng.Intn(5) > 0 {
			x := words[rng.Intn(len(words))]
			r.s, s = &x, "'"+x+"'"
		}
		recs = append(recs, r)
		values = append(values, fmt.Sprintf("(%s, %s, %s, %s)", g, v, f, s))
	}
	_, err = execSQL(t, cat, "INSERT INTO m VALUES "+strings.Join(values, ", "))
	require.NoError(t, err)

	const aggs = "COUNT(*), COUNT(v), SUM(v), MIN(v), MAX(v), AVG(v), SUM(f), MIN(s), MAX(s)"

	// one group for the whole table
	var all stats
	for _, r := range recs {
		all.add(r)
	}
	assert.Equal(t, [][]types.Value{all.row()}, rowsOf(t, cat, "SELECT "+aggs+" FROM m"))

	// one group per value of g, and one for NULL, which sorts last
	byG := map[int64]*stats{}
	var nullG stats
	for _, r := range recs {
		if r.g == nil {
			nullG.add(r)
			continue
		}
		if byG[*r.g] == nil {
			byG[*r.g] = &stats{}
		}
		byG[*r.g].add(r)
	}
	var gs []int64
	for g := range byG {
		gs = append(gs, g)
	}
	sort.Slice(gs, func(a, b int) bool { return gs[a] < gs[b] })
	var want [][]types.Value
	for _, g := range gs {
		want = append(want, byG[g].row(iv(g)))
	}
	want = append(want, nullG.row(nv(types.Int)))
	assert.Equal(t, want, rowsOf(t, cat, "SELECT g, "+aggs+" FROM m GROUP BY g ORDER BY g"))
}
