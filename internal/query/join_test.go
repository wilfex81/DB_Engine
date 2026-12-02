package query

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"math/rand"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wilfex81/DB_Engine/internal/catalog"
	"github.com/wilfex81/DB_Engine/internal/sql"
	"github.com/wilfex81/DB_Engine/internal/types"
)

// runScript runs statements of any kind, binding and executing each one.
func runScript(tb testing.TB, cat *catalog.Catalog, src string) {
	tb.Helper()
	stmts, err := sql.ParseScript(src)
	require.NoError(tb, err)
	for _, s := range stmts {
		b, err := Bind(NewCatalog(cat), s)
		require.NoError(tb, err, s.String())
		_, err = Exec(cat, b)
		require.NoError(tb, err, s.String())
	}
}

const companySetup = `
CREATE TABLE dept (id INT PRIMARY KEY, name TEXT NOT NULL);
CREATE TABLE emp (id INT PRIMARY KEY, name TEXT NOT NULL, dept_id INT, boss INT, salary FLOAT);
CREATE TABLE proj (id INT PRIMARY KEY, dept_id INT NOT NULL, title TEXT);
INSERT INTO dept VALUES (1, 'Eng'), (2, 'Ops'), (3, 'Sales');
INSERT INTO emp VALUES (1, 'Ann', 1, NULL, 100), (2, 'Bob', 1, 1, 80), (3, 'Cy', 2, 1, 70),
                       (4, 'Di', NULL, 2, 60), (5, 'Ed', 2, 3, 50), (6, 'Flo', 9, 1, 40);
INSERT INTO proj VALUES (1, 1, 'Alpha'), (2, 1, 'Beta'), (3, 2, 'Gamma'), (4, 3, 'Delta');
`

func newCompany(tb testing.TB) *catalog.Catalog {
	tb.Helper()
	cat, _ := newDB(tb)
	runScript(tb, cat, companySetup)
	return cat
}

func ss(vals ...string) []types.Value {
	out := make([]types.Value, len(vals))
	for i, v := range vals {
		out[i] = sv(v)
	}
	return out
}

func TestJoinResults(t *testing.T) {
	cat := newCompany(t)
	tests := []struct {
		name string
		src  string
		want [][]types.Value
	}{
		{"employees with their department (index lookup)",
			"SELECT e.name, d.name FROM emp e JOIN dept d ON e.dept_id = d.id ORDER BY e.id",
			[][]types.Value{ss("Ann", "Eng"), ss("Bob", "Eng"), ss("Cy", "Ops"), ss("Ed", "Ops")}}, // Di has no department, Flo has a missing one
		{"the same, the other way round (hash join)",
			"SELECT e.name, d.name FROM dept d JOIN emp e ON e.dept_id = d.id ORDER BY e.id",
			[][]types.Value{ss("Ann", "Eng"), ss("Bob", "Eng"), ss("Cy", "Ops"), ss("Ed", "Ops")}},
		{"a group by over a join",
			"SELECT d.name, COUNT(*) FROM dept d JOIN emp e ON e.dept_id = d.id GROUP BY d.name ORDER BY d.name",
			[][]types.Value{{sv("Eng"), iv(2)}, {sv("Ops"), iv(2)}}}, // Sales has nobody
		{"a table joined to itself",
			"SELECT e.name, m.name FROM emp e JOIN emp m ON e.boss = m.id ORDER BY e.id",
			[][]types.Value{ss("Bob", "Ann"), ss("Cy", "Ann"), ss("Di", "Bob"), ss("Ed", "Cy"), ss("Flo", "Ann")}},
		{"three tables",
			"SELECT e.name, p.title FROM emp e JOIN dept d ON e.dept_id = d.id JOIN proj p ON p.dept_id = d.id ORDER BY e.id, p.id",
			[][]types.Value{ss("Ann", "Alpha"), ss("Ann", "Beta"), ss("Bob", "Alpha"), ss("Bob", "Beta"), ss("Cy", "Gamma"), ss("Ed", "Gamma")}},
		{"conditions on each side of the join",
			"SELECT e.name FROM emp e JOIN dept d ON e.dept_id = d.id WHERE d.name = 'Ops' AND e.salary > 55 ORDER BY e.id",
			[][]types.Value{ss("Cy")}},
		{"a condition on the index of the first table",
			"SELECT COUNT(*) FROM emp e JOIN dept d ON e.dept_id = d.id WHERE e.id <= 3",
			[][]types.Value{{iv(3)}}},
		{"no equality, so a nested loop",
			"SELECT e.name, d.name FROM emp e JOIN dept d ON e.dept_id < d.id ORDER BY e.id, d.id",
			[][]types.Value{ss("Ann", "Ops"), ss("Ann", "Sales"), ss("Bob", "Ops"), ss("Bob", "Sales"), ss("Cy", "Sales"), ss("Ed", "Sales")}},
		{"an equality and another condition on both tables",
			"SELECT e.name FROM emp e JOIN dept d ON e.dept_id = d.id AND e.salary > d.id * 40 ORDER BY e.id",
			[][]types.Value{ss("Ann"), ss("Bob")}},
		{"a product",
			"SELECT COUNT(*) FROM emp JOIN dept ON TRUE",
			[][]types.Value{{iv(18)}}},
		{"NULL keys never match",
			"SELECT COUNT(*) FROM emp a JOIN emp b ON a.boss = b.boss",
			[][]types.Value{{iv(11)}}}, // boss 1 is shared by three, 2 and 3 by one each: 9 + 1 + 1
		{"all columns of both tables",
			"SELECT * FROM dept d JOIN proj p ON p.dept_id = d.id ORDER BY d.id, p.id",
			[][]types.Value{
				{iv(1), sv("Eng"), iv(1), iv(1), sv("Alpha")}, {iv(1), sv("Eng"), iv(2), iv(1), sv("Beta")},
				{iv(2), sv("Ops"), iv(3), iv(2), sv("Gamma")}, {iv(3), sv("Sales"), iv(4), iv(3), sv("Delta")}}},
		{"the columns of one table",
			"SELECT d.*, p.title FROM dept d JOIN proj p ON p.dept_id = d.id ORDER BY p.id",
			[][]types.Value{
				{iv(1), sv("Eng"), sv("Alpha")}, {iv(1), sv("Eng"), sv("Beta")},
				{iv(2), sv("Ops"), sv("Gamma")}, {iv(3), sv("Sales"), sv("Delta")}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, rowsOf(t, cat, tc.src))
			assert.Equal(t, tc.want, rowsOf(t, cat, tc.src, WithoutIndexes()), "without indexes")
		})
	}

	plan := planSQL(t, cat, "SELECT * FROM dept d JOIN proj p ON p.dept_id = d.id")
	var names []string
	for _, c := range plan.Columns {
		names = append(names, c.Name)
	}
	assert.Equal(t, []string{"id", "name", "id", "dept_id", "title"}, names)
}

func TestJoinPlans(t *testing.T) {
	cat := newCompany(t)
	tests := []struct {
		name string
		src  string
		want []string
	}{
		{"an index lookup on the second table",
			"SELECT e.name, d.name FROM emp e JOIN dept d ON e.dept_id = d.id",
			[]string{
				"Project e.name, d.name",
				"  IndexNestedLoopJoin: e.dept_id = d.id (dept AS d using dept_pkey)",
				"    SeqScan emp AS e"}},
		{"no index on the join column, so a hash join",
			"SELECT e.name FROM dept d JOIN emp e ON e.dept_id = d.id",
			[]string{
				"Project e.name",
				"  HashJoin: d.id = e.dept_id",
				"    SeqScan dept AS d",
				"    SeqScan emp AS e"}},
		{"conditions go down to their table",
			"SELECT e.name FROM emp e JOIN dept d ON e.dept_id = d.id WHERE d.name = 'Ops' AND e.salary > 55",
			[]string{
				"Project e.name",
				"  IndexNestedLoopJoin: e.dept_id = d.id (dept AS d using dept_pkey), filter (d.name = 'Ops')",
				"    Filter (e.salary > 55.0)",
				"      SeqScan emp AS e"}},
		{"and into an index of the first table",
			"SELECT e.name FROM emp e JOIN dept d ON e.dept_id = d.id WHERE e.id = 3",
			[]string{
				"Project e.name",
				"  IndexNestedLoopJoin: e.dept_id = d.id (dept AS d using dept_pkey)",
				"    IndexScan emp AS e using emp_pkey (id = 3)"}},
		{"no equality",
			"SELECT e.name FROM emp e JOIN dept d ON e.dept_id < d.id",
			[]string{
				"Project e.name",
				"  NestedLoopJoin: (e.dept_id < d.id)",
				"    SeqScan emp AS e",
				"    SeqScan dept AS d"}},
		{"three tables, left to right",
			"SELECT e.name, p.title FROM emp e JOIN dept d ON e.dept_id = d.id JOIN proj p ON p.dept_id = d.id",
			[]string{
				"Project e.name, p.title",
				"  HashJoin: d.id = p.dept_id",
				"    IndexNestedLoopJoin: e.dept_id = d.id (dept AS d using dept_pkey)",
				"      SeqScan emp AS e",
				"    SeqScan proj AS p"}},
		{"a condition on both tables is checked after the join",
			"SELECT e.name FROM emp e JOIN dept d ON e.dept_id = d.id AND e.salary > d.id * 40",
			[]string{
				"Project e.name",
				"  Filter (e.salary > CAST((d.id * 40) AS FLOAT))",
				"    IndexNestedLoopJoin: e.dept_id = d.id (dept AS d using dept_pkey)",
				"      SeqScan emp AS e"}},
		{"a product",
			"SELECT COUNT(*) FROM emp JOIN dept ON TRUE",
			[]string{
				"Project count(*)",
				"  HashAggregate: count(*)",
				"    Filter TRUE",
				"      NestedLoopJoin",
				"        SeqScan emp",
				"        SeqScan dept"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, strings.Join(tc.want, "\n"), Explain(planSQL(t, cat, tc.src).Root))
		})
	}

	t.Run("without indexes", func(t *testing.T) {
		got := Explain(planSQL(t, cat, "SELECT e.name FROM emp e JOIN dept d ON e.dept_id = d.id", WithoutIndexes()).Root)
		assert.Contains(t, got, "HashJoin: e.dept_id = d.id")
		assert.NotContains(t, got, "IndexNestedLoopJoin")
	})
}

func TestJoinKeepsNoPinsBetweenRows(t *testing.T) {
	cat, pool := newDB(t)
	runScript(t, cat, companySetup)
	for _, q := range []string{
		"SELECT e.name FROM emp e JOIN dept d ON e.dept_id = d.id",
		"SELECT e.name FROM dept d JOIN emp e ON e.dept_id = d.id",
		"SELECT e.name FROM emp e JOIN dept d ON e.dept_id < d.id",
	} {
		plan := planSQL(t, cat, q)
		_, ok, err := plan.Root.Next()
		require.NoError(t, err, q)
		require.True(t, ok, q)
		for _, fi := range pool.Frames() {
			assert.Zero(t, fi.Pins, "%s: frame %d", q, fi.Frame)
		}
	}
}

// ---- against a model written in Go

type jrow struct {
	id int64
	k  *int64 // may be NULL
	n  int64
}

func TestJoinsAgainstAModel(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	cat, _ := newDB(t)
	runScript(t, cat, "CREATE TABLE a (id INT PRIMARY KEY, k INT, n INT); CREATE TABLE b (id INT PRIMARY KEY, k INT, n INT);")

	gen := func(name string) []jrow {
		var rows []jrow
		var values []string
		for i := int64(1); i <= 60; i++ {
			r := jrow{id: i, n: int64(rng.Intn(50))}
			k := "NULL"
			if rng.Intn(5) > 0 {
				x := int64(rng.Intn(21))
				r.k, k = &x, strconv.FormatInt(x, 10)
			}
			rows = append(rows, r)
			values = append(values, fmt.Sprintf("(%d, %s, %d)", i, k, r.n))
		}
		runScript(t, cat, fmt.Sprintf("INSERT INTO %s VALUES %s", name, strings.Join(values, ", ")))
		return rows
	}
	as, bs := gen("a"), gen("b")

	equal := func(x, y *int64) bool { return x != nil && y != nil && *x == *y }
	kIsID := func(a, b jrow) bool { return a.k != nil && *a.k == b.id }
	variants := []struct {
		on    string
		match func(a, b jrow) bool
		algo  string
	}{
		{"a.k = b.k", func(a, b jrow) bool { return equal(a.k, b.k) }, "HashJoin"},
		{"b.k = a.k", func(a, b jrow) bool { return equal(a.k, b.k) }, "HashJoin"},
		{"a.k = b.id", kIsID, "IndexNestedLoopJoin"},
		{"b.id = a.k", kIsID, "IndexNestedLoopJoin"},
		{"a.n < b.n", func(a, b jrow) bool { return a.n < b.n }, "NestedLoopJoin"},
		{"a.k = b.k AND a.n <> b.n", func(a, b jrow) bool { return equal(a.k, b.k) && a.n != b.n }, "HashJoin"},
	}
	filters := []struct {
		where string
		keep  func(a, b jrow) bool
	}{
		{"", func(a, b jrow) bool { return true }},
		{" WHERE a.id < 30", func(a, b jrow) bool { return a.id < 30 }},
		{" WHERE b.n > 10 AND a.n < 40", func(a, b jrow) bool { return b.n > 10 && a.n < 40 }},
		{" WHERE a.id % 3 = 0", func(a, b jrow) bool { return a.id%3 == 0 }},
	}

	for _, v := range variants {
		for _, f := range filters {
			q := "SELECT a.id, b.id FROM a JOIN b ON " + v.on + f.where + " ORDER BY a.id, b.id"
			var want [][]types.Value
			for _, a := range as {
				for _, b := range bs {
					if v.match(a, b) && f.keep(a, b) {
						want = append(want, []types.Value{iv(a.id), iv(b.id)})
					}
				}
			}

			plan := planSQL(t, cat, q)
			assert.Regexp(t, "(?m)^\\s*"+v.algo+":", Explain(plan.Root), q)
			got, err := plan.Rows()
			require.NoError(t, err, q)
			require.Equal(t, want, got, q)
			require.Equal(t, want, rowsOf(t, cat, q, WithoutIndexes()), q+" (without indexes)")

			// aggregates over the same join must not depend on the plan either
			for _, shape := range []string{
				"SELECT COUNT(*), SUM(a.n), MAX(b.n) FROM a JOIN b ON %s%s",
				"SELECT a.k, COUNT(*) FROM a JOIN b ON %s%s GROUP BY a.k ORDER BY a.k",
			} {
				agg := fmt.Sprintf(shape, v.on, f.where)
				require.Equal(t, rowsOf(t, cat, agg, WithoutIndexes()), rowsOf(t, cat, agg), agg)
			}
		}
	}
}
