package dbengine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wilfex81/DB_Engine/internal/query"
	"github.com/wilfex81/DB_Engine/internal/types"
)

func iv(n int64) Value  { return types.NewInt(n) }
func sv(s string) Value { return types.NewText(s) }
func nullInt() Value    { return types.Null(types.Int) }

func openAt(tb testing.TB, path string, opts ...Option) *DB {
	tb.Helper()
	db, err := Open(path, opts...)
	require.NoError(tb, err)
	return db
}

func openTemp(tb testing.TB, opts ...Option) (*DB, string) {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "test.db")
	db := openAt(tb, path, opts...)
	tb.Cleanup(func() { _ = db.Close() })
	return db, path
}

func mustExec(tb testing.TB, db *DB, src string) *Result {
	tb.Helper()
	res, err := db.Exec(src)
	require.NoError(tb, err, src)
	return res
}

// checkAll verifies every index of every table against its rows.
func checkAll(tb testing.TB, db *DB) {
	tb.Helper()
	for _, name := range db.cat.Tables() {
		t, ok := db.cat.Table(name)
		require.True(tb, ok)
		require.NoError(tb, query.CheckTable(t), name)
	}
}

func TestScript(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	results, err := db.ExecScript(`
		CREATE TABLE people (id INT PRIMARY KEY, name TEXT NOT NULL, age INT);
		INSERT INTO people VALUES (1, 'Ann', 30), (2, 'Bob', NULL), (3, 'Cy', 25);
		SELECT name FROM people WHERE id = 2;
		UPDATE people SET age = age + 1;
		SELECT id, age FROM people ORDER BY age;
		DELETE FROM people WHERE age IS NULL;
		SELECT id FROM people ORDER BY id DESC;
	`)
	require.NoError(t, err)

	var tags []string
	for _, r := range results {
		tags = append(tags, r.Tag)
	}
	assert.Equal(t, []string{"CREATE TABLE", "INSERT 3", "SELECT 1", "UPDATE 3", "SELECT 3", "DELETE 1", "SELECT 2"}, tags)

	assert.Equal(t, [][]Value{{sv("Bob")}}, results[2].Rows)
	assert.Equal(t, []Column{{Name: "id", Type: Int}, {Name: "age", Type: Int}}, results[4].Columns)
	assert.Equal(t, [][]Value{{iv(3), iv(26)}, {iv(1), iv(31)}, {iv(2), nullInt()}}, results[4].Rows, "NULL sorts last")
	assert.Equal(t, [][]Value{{iv(3)}, {iv(1)}}, results[6].Rows)
	assert.Equal(t, int64(2), results[6].RowsAffected)
	checkAll(t, db)
}

func TestEmptySelectHasEmptyRowsNotNil(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	mustExec(t, db, "CREATE TABLE t (a INT)")
	res := mustExec(t, db, "SELECT a FROM t")
	assert.NotNil(t, res.Rows)
	assert.Empty(t, res.Rows)
	assert.Equal(t, "SELECT 0", res.Tag)
}

func TestSelectWithoutFrom(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	res := mustExec(t, db, "SELECT 1 + 2 AS three, 'a' = 'a'")
	assert.Equal(t, [][]Value{{iv(3), types.NewBool(true)}}, res.Rows)
	assert.Equal(t, []Column{{Name: "three", Type: Int}, {Name: "?column?", Type: Bool}}, res.Columns)
}

func TestPrimaryKey(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	mustExec(t, db, "CREATE TABLE p (id INT PRIMARY KEY, name TEXT)")
	mustExec(t, db, "INSERT INTO p VALUES (1, 'a')")

	_, err := db.Exec("INSERT INTO p VALUES (1, 'b')")
	assert.ErrorIs(t, err, ErrUniqueViolation)

	var be *BindError
	_, err = db.Exec("INSERT INTO p (name) VALUES ('c')")
	require.ErrorAs(t, err, &be)
	assert.Contains(t, be.Msg, "NOT NULL and needs a value", "PRIMARY KEY implies NOT NULL")
	_, err = db.Exec("INSERT INTO p VALUES (NULL, 'c')")
	require.ErrorAs(t, err, &be)
	assert.Contains(t, be.Msg, "cannot be NULL")

	plan, err := db.Explain("SELECT * FROM p WHERE id = 1")
	require.NoError(t, err)
	assert.Contains(t, plan, "IndexScan p using p_pkey (id = 1)")

	tables, err := db.Tables()
	require.NoError(t, err)
	require.Len(t, tables, 1)
	assert.Equal(t, []IndexInfo{{Name: "p_pkey", Column: "id"}}, tables[0].Indexes)
	assert.Equal(t, []ColumnInfo{{Name: "id", Type: Int, NotNull: true}, {Name: "name", Type: Text}}, tables[0].Columns)
	checkAll(t, db)
}

func TestCreateUniqueIndex(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	mustExec(t, db, "CREATE TABLE t (id INT, k INT)")
	mustExec(t, db, "INSERT INTO t VALUES (1, 10), (2, 20), (3, NULL), (4, NULL), (5, 50)")

	res := mustExec(t, db, "CREATE UNIQUE INDEX t_k ON t (k)")
	assert.Equal(t, "CREATE INDEX", res.Tag)
	plan, err := db.Explain("SELECT id FROM t WHERE k = 20")
	require.NoError(t, err)
	assert.Contains(t, plan, "using t_k (k = 20)")
	assert.Equal(t, [][]Value{{iv(2)}}, mustExec(t, db, "SELECT id FROM t WHERE k = 20").Rows, "found through the index")
	checkAll(t, db)

	mustExec(t, db, "INSERT INTO t VALUES (6, NULL)") // NULL keys never clash
	_, err = db.Exec("INSERT INTO t VALUES (7, 10)")
	assert.ErrorIs(t, err, ErrUniqueViolation)
	checkAll(t, db)
}

func TestCreateUniqueIndexOnRepeatedValuesFailsCleanly(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	mustExec(t, db, "CREATE TABLE d (x INT)")
	mustExec(t, db, "INSERT INTO d VALUES (1), (2), (1)")

	_, err := db.Exec("CREATE UNIQUE INDEX d_x ON d (x)")
	assert.ErrorIs(t, err, ErrUniqueViolation)
	assert.ErrorContains(t, err, "more than once")

	tables, err := db.Tables()
	require.NoError(t, err)
	assert.Empty(t, tables[0].Indexes, "no half made index is left")

	mustExec(t, db, "DELETE FROM d WHERE x = 1")
	mustExec(t, db, "INSERT INTO d VALUES (1)")
	mustExec(t, db, "CREATE UNIQUE INDEX d_x ON d (x)") // the name is free, and the data is fine now
	checkAll(t, db)
}

func TestDrop(t *testing.T) {
	db, path := openTemp(t, WithoutAutoFlush())
	mustExec(t, db, "CREATE TABLE a (id INT PRIMARY KEY)")
	mustExec(t, db, "INSERT INTO a VALUES (1)")
	mustExec(t, db, "DROP TABLE a")

	var be *BindError
	_, err := db.Exec("SELECT * FROM a")
	require.ErrorAs(t, err, &be)
	assert.Contains(t, be.Msg, "does not exist")

	mustExec(t, db, "CREATE TABLE a (x TEXT)") // the name can be used again, with another shape
	mustExec(t, db, "CREATE TABLE c (n INT)")
	mustExec(t, db, "CREATE UNIQUE INDEX a_pkey ON c (n)") // and so can the name of its index
	mustExec(t, db, "DROP INDEX a_pkey")
	plan, err := db.Explain("SELECT * FROM c WHERE n = 1")
	require.NoError(t, err)
	assert.Contains(t, plan, "SeqScan c")

	require.NoError(t, db.Close())
	db2 := openAt(t, path)
	defer db2.Close()
	tables, err := db2.Tables()
	require.NoError(t, err)
	require.Len(t, tables, 2)
	assert.Equal(t, "a", tables[0].Name)
	assert.Equal(t, []ColumnInfo{{Name: "x", Type: Text}}, tables[0].Columns)
	assert.Empty(t, tables[1].Indexes)
}

func TestErrorsAreTyped(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY)")

	var se *SyntaxError
	_, err := db.Exec("SELEC 1")
	require.ErrorAs(t, err, &se)
	assert.Equal(t, 1, se.Pos.Line)

	var be *BindError
	_, err = db.Exec("SELECT nope FROM t")
	require.ErrorAs(t, err, &be)
	assert.Equal(t, 8, be.Pos.Col)

	var re *RuntimeError
	_, err = db.Exec("SELECT 1 / 0")
	require.ErrorAs(t, err, &re)

	_, err = db.Exec("SELECT 1; SELECT 2")
	assert.ErrorContains(t, err, "expected one statement")
	_, err = db.Exec("")
	assert.ErrorContains(t, err, "expected a statement")
}

func TestScriptStopsAtTheFirstError(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	results, err := db.ExecScript(`
		CREATE TABLE s (id INT PRIMARY KEY);
		INSERT INTO s VALUES (1);
		INSERT INTO s VALUES (1);
		INSERT INTO s VALUES (2);
	`)
	assert.ErrorIs(t, err, ErrUniqueViolation)
	assert.ErrorContains(t, err, "statement 3")
	assert.Len(t, results, 2, "the results before the failure are returned")
	assert.Equal(t, [][]Value{{iv(1)}}, mustExec(t, db, "SELECT id FROM s").Rows, "and the statement after it never ran")

	// a script with a syntax error runs nothing at all
	_, err = db.ExecScript("CREATE TABLE z (a INT); SELECT FROM")
	var se *SyntaxError
	require.ErrorAs(t, err, &se)
	tables, err := db.Tables()
	require.NoError(t, err)
	assert.Len(t, tables, 1)

	// an error position is a position in the script
	_, err = db.ExecScript("SELECT 1;\nSELECT nope FROM s")
	var be *BindError
	require.ErrorAs(t, err, &be)
	assert.Equal(t, 2, be.Pos.Line)
}

func TestDataSurvivesReopen(t *testing.T) {
	db, path := openTemp(t)
	mustExec(t, db, "CREATE TABLE people (id INT PRIMARY KEY, name TEXT NOT NULL, age INT)")
	var values []string
	for i := 1; i <= 300; i++ {
		values = append(values, fmt.Sprintf("(%d, 'person %d', %d)", i, i, 20+i%50))
	}
	mustExec(t, db, "INSERT INTO people VALUES "+strings.Join(values, ", "))
	_, err := db.Exec("CREATE UNIQUE INDEX people_age ON people (age)")
	require.ErrorIs(t, err, ErrUniqueViolation) // ages repeat, and the failed index must not survive the restart
	require.NoError(t, db.Close())

	db2 := openAt(t, path)
	defer db2.Close()
	assert.Equal(t, [][]Value{{sv("person 150")}}, mustExec(t, db2, "SELECT name FROM people WHERE id = 150").Rows)
	assert.Equal(t, "SELECT 300", mustExec(t, db2, "SELECT id FROM people").Tag)
	plan, err := db2.Explain("SELECT * FROM people WHERE id = 5")
	require.NoError(t, err)
	assert.Contains(t, plan, "people_pkey")
	checkAll(t, db2)

	_, err = db2.Exec("INSERT INTO people VALUES (150, 'again', 1)")
	assert.ErrorIs(t, err, ErrUniqueViolation, "the key survived the restart")
}

func TestEveryStatementSurvivesAKill(t *testing.T) {
	db, path := openTemp(t) // the log is synced at every commit
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, v TEXT)")
	mustExec(t, db, "INSERT INTO t VALUES (1, 'a'), (2, 'b')")
	mustExec(t, db, "UPDATE t SET v = 'changed' WHERE id = 2")
	mustExec(t, db, "DELETE FROM t WHERE id = 1")

	killed := openAt(t, copyFiles(t, path)) // the pages were never written, only the log has them
	defer killed.Close()
	assert.Equal(t, [][]Value{{iv(2), sv("changed")}}, mustExec(t, killed, "SELECT id, v FROM t").Rows)
	checkAll(t, killed)
}

func TestClosedDatabase(t *testing.T) {
	db, _ := openTemp(t)
	require.NoError(t, db.Close())
	_, err := db.Exec("SELECT 1")
	assert.ErrorIs(t, err, ErrClosed)
	_, err = db.ExecScript("SELECT 1")
	assert.ErrorIs(t, err, ErrClosed)
	_, err = db.Explain("SELECT 1")
	assert.ErrorIs(t, err, ErrClosed)
	_, err = db.Tables()
	assert.ErrorIs(t, err, ErrClosed)
	assert.ErrorIs(t, db.Close(), ErrClosed)
}

func TestOpenRejectsBadArgumentsAndFiles(t *testing.T) {
	dir := t.TempDir()

	_, err := Open(filepath.Join(dir, "a.db"), WithPoolSize(2))
	assert.ErrorContains(t, err, "too small")

	zeros := filepath.Join(dir, "zeros.db")
	require.NoError(t, os.WriteFile(zeros, make([]byte, 4096), 0o644))
	_, err = Open(zeros)
	assert.Error(t, err, "a page of zeros is not a catalog")

	cut := filepath.Join(dir, "cut.db")
	require.NoError(t, os.WriteFile(cut, make([]byte, 100), 0o644))
	db, err := Open(cut)
	require.NoError(t, err, "a partial page at the end is an extension that a crash cut short")
	tables, err := db.Tables()
	require.NoError(t, err)
	assert.Empty(t, tables)
	require.NoError(t, db.Close())
}

func TestExplainOnlyForSelect(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	_, err := db.Explain("DELETE FROM t")
	assert.ErrorContains(t, err, "SELECT")
}

func TestManyRowsInOneStatement(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	mustExec(t, db, "CREATE TABLE big (id INT PRIMARY KEY, n INT)")
	var values []string
	for i := 1; i <= 3000; i++ {
		values = append(values, fmt.Sprintf("(%d, %d)", i, i*i%1000))
	}
	res := mustExec(t, db, "INSERT INTO big VALUES "+strings.Join(values, ", "))
	assert.Equal(t, int64(3000), res.RowsAffected)
	assert.Equal(t, [][]Value{{iv(1500)}}, mustExec(t, db, "SELECT id FROM big WHERE id = 1500").Rows)
	assert.Equal(t, [][]Value{{iv(2999)}, {iv(3000)}}, mustExec(t, db, "SELECT id FROM big WHERE id > 2998").Rows)
	checkAll(t, db)
}

// run with -race: writers insert while readers select
func TestConcurrentUse(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	mustExec(t, db, "CREATE TABLE c (id INT PRIMARY KEY, w INT)")

	stop := make(chan struct{})
	var rwg sync.WaitGroup
	for r := 0; r < 3; r++ {
		rwg.Add(1)
		go func() {
			defer rwg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				res, err := db.Exec("SELECT id FROM c WHERE id >= 1000 AND id < 1100")
				if !assert.NoError(t, err) {
					return
				}
				prev := int64(-1)
				for _, row := range res.Rows {
					assert.Greater(t, row[0].Int(), prev, "an index range comes out in order")
					prev = row[0].Int()
				}
			}
		}()
	}

	const writers, each = 4, 100
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				_, err := db.Exec(fmt.Sprintf("INSERT INTO c VALUES (%d, %d)", w*1000+i, w))
				assert.NoError(t, err)
			}
		}(w)
	}
	wg.Wait()
	close(stop)
	rwg.Wait()

	assert.Equal(t, "SELECT 400", mustExec(t, db, "SELECT id FROM c").Tag)
	checkAll(t, db)
}

func TestUnusedImportGuard(t *testing.T) { _ = errors.New }

func TestAggregates(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	mustExec(t, db, "CREATE TABLE sales (id INT PRIMARY KEY, region TEXT NOT NULL, amount FLOAT)")
	mustExec(t, db, "INSERT INTO sales VALUES (1, 'east', 10.5), (2, 'west', 20), (3, 'east', 4.5), (4, 'west', NULL), (5, 'north', 7)")

	q := "SELECT region, COUNT(*) AS orders, SUM(amount) AS total FROM sales GROUP BY region ORDER BY total DESC"
	res := mustExec(t, db, q)
	assert.Equal(t, []Column{{Name: "region", Type: Text}, {Name: "orders", Type: Int}, {Name: "total", Type: Float}}, res.Columns)
	assert.Equal(t, [][]Value{
		{sv("west"), iv(2), types.NewFloat(20)},
		{sv("east"), iv(2), types.NewFloat(15)},
		{sv("north"), iv(1), types.NewFloat(7)},
	}, res.Rows)

	plan, err := db.Explain(q)
	require.NoError(t, err)
	assert.Contains(t, plan, "HashAggregate by region: count(*), sum(amount)")

	assert.Equal(t, [][]Value{{iv(5), types.NewFloat(42)}},
		mustExec(t, db, "SELECT COUNT(*), SUM(amount) FROM sales").Rows)
}

func TestJoins(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	_, err := db.ExecScript(`
		CREATE TABLE dept (id INT PRIMARY KEY, name TEXT NOT NULL);
		CREATE TABLE emp (id INT PRIMARY KEY, name TEXT NOT NULL, dept_id INT);
		INSERT INTO dept VALUES (1, 'Eng'), (2, 'Ops');
		INSERT INTO emp VALUES (1, 'Ann', 1), (2, 'Bob', 2), (3, 'Cy', NULL);
	`)
	require.NoError(t, err)

	q := "SELECT e.name, d.name AS dept FROM emp e JOIN dept d ON e.dept_id = d.id ORDER BY e.id"
	res := mustExec(t, db, q)
	assert.Equal(t, []Column{{Name: "name", Type: Text}, {Name: "dept", Type: Text}}, res.Columns)
	assert.Equal(t, [][]Value{{sv("Ann"), sv("Eng")}, {sv("Bob"), sv("Ops")}}, res.Rows)

	plan, err := db.Explain(q)
	require.NoError(t, err)
	assert.Contains(t, plan, "IndexNestedLoopJoin: e.dept_id = d.id (dept AS d using dept_pkey)")

	var be *BindError
	_, err = db.Exec("SELECT name FROM emp e JOIN dept d ON e.dept_id = d.id")
	require.ErrorAs(t, err, &be)
	assert.Contains(t, be.Msg, `column "name" is ambiguous (it exists in e and d)`)
}
