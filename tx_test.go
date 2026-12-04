package dbengine

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wilfex81/DB_Engine/internal/wal"
)

func mustS(tb testing.TB, s *Session, src string) *Result {
	tb.Helper()
	res, err := s.Exec(src)
	require.NoError(tb, err, src)
	return res
}

// copyFiles copies the data file and the log as they are at this moment,
// which is what a killed process leaves behind. It returns the new data path.
func copyFiles(tb testing.TB, path string) string {
	tb.Helper()
	to := filepath.Join(tb.TempDir(), "c.db")
	for _, p := range [][2]string{{path, to}, {path + ".wal", to + ".wal"}} {
		b, err := os.ReadFile(p[0])
		require.NoError(tb, err)
		require.NoError(tb, os.WriteFile(p[1], b, 0o644))
	}
	return to
}

func TestCommitMakesChangesVisible(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, v TEXT)")
	s := db.NewSession()
	defer s.Close()

	assert.Equal(t, "BEGIN", mustS(t, s, "BEGIN").Tag)
	assert.True(t, s.InTransaction())
	mustS(t, s, "INSERT INTO t VALUES (1, 'a'), (2, 'b')")
	assert.Equal(t, [][]Value{{iv(1)}, {iv(2)}}, mustS(t, s, "SELECT id FROM t ORDER BY id").Rows, "a transaction sees its own changes")
	assert.Equal(t, "COMMIT", mustS(t, s, "COMMIT").Tag)
	assert.False(t, s.InTransaction())

	assert.Equal(t, [][]Value{{iv(1)}, {iv(2)}}, mustExec(t, db, "SELECT id FROM t ORDER BY id").Rows)
	checkAll(t, db)
}

func TestRollbackUndoesEverything(t *testing.T) {
	db, _ := openTemp(t, WithPoolSize(8), WithoutAutoFlush())
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, v TEXT)")
	var values []string
	for i := 1; i <= 200; i++ {
		values = append(values, fmt.Sprintf("(%d, '%s')", i, strings.Repeat("x", 100)))
	}
	mustExec(t, db, "INSERT INTO t VALUES "+strings.Join(values, ", "))
	before := mustExec(t, db, "SELECT id, v FROM t ORDER BY id").Rows

	s := db.NewSession()
	defer s.Close()
	mustS(t, s, "BEGIN")
	mustS(t, s, "UPDATE t SET v = '"+strings.Repeat("y", 300)+"'") // rows grow and move, and with 8 frames pages are written out
	mustS(t, s, "DELETE FROM t WHERE id > 150")
	mustS(t, s, "INSERT INTO t VALUES (1000, 'new')")
	assert.Equal(t, "SELECT 151", mustS(t, s, "SELECT id FROM t").Tag)
	assert.Equal(t, "ROLLBACK", mustS(t, s, "ROLLBACK").Tag)

	assert.Equal(t, before, mustExec(t, db, "SELECT id, v FROM t ORDER BY id").Rows)
	checkAll(t, db)
	mustExec(t, db, "INSERT INTO t VALUES (1000, 'works again')")
}

func TestRollbackOfDDL(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	mustExec(t, db, "CREATE TABLE a (id INT PRIMARY KEY, n INT)")
	mustExec(t, db, "INSERT INTO a VALUES (1, 10), (2, 20)")
	before, err := db.Tables()
	require.NoError(t, err)

	s := db.NewSession()
	defer s.Close()
	mustS(t, s, "BEGIN")
	mustS(t, s, "CREATE TABLE b (x INT PRIMARY KEY)")
	mustS(t, s, "INSERT INTO b VALUES (1)")
	mustS(t, s, "CREATE UNIQUE INDEX a_n ON a (n)")
	tables, err := s.Tables()
	require.NoError(t, err)
	assert.Len(t, tables, 2, "the transaction sees its own tables")
	mustS(t, s, "DROP TABLE a")
	mustS(t, s, "ROLLBACK")

	after, err := db.Tables()
	require.NoError(t, err)
	assert.Equal(t, before, after)
	assert.Equal(t, [][]Value{{iv(1), iv(10)}, {iv(2), iv(20)}}, mustExec(t, db, "SELECT id, n FROM a ORDER BY id").Rows)
	plan, err := db.Explain("SELECT n FROM a WHERE id = 2")
	require.NoError(t, err)
	assert.Contains(t, plan, "a_pkey")
	checkAll(t, db)
}

func TestAFailedStatementOnlyTakesBackItself(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	mustExec(t, db, "CREATE TABLE d (id INT PRIMARY KEY, g INT)")
	s := db.NewSession()
	defer s.Close()

	mustS(t, s, "BEGIN")
	mustS(t, s, "INSERT INTO d VALUES (1, 7), (2, 7)")
	_, err := s.Exec("INSERT INTO d VALUES (3, 1), (1, 1)") // fails before writing
	assert.ErrorIs(t, err, ErrUniqueViolation)
	_, err = s.Exec("CREATE UNIQUE INDEX d_g ON d (g)") // fails after writing: the index is made, filled, and taken out again
	assert.ErrorIs(t, err, ErrUniqueViolation)
	assert.True(t, s.InTransaction())
	mustS(t, s, "INSERT INTO d VALUES (3, 8)")
	mustS(t, s, "COMMIT")

	assert.Equal(t, [][]Value{{iv(1)}, {iv(2)}, {iv(3)}}, mustExec(t, db, "SELECT id FROM d ORDER BY id").Rows)
	tables, err := db.Tables()
	require.NoError(t, err)
	assert.Equal(t, []IndexInfo{{Name: "d_pkey", Column: "id"}}, tables[0].Indexes)
	checkAll(t, db)
}

func TestAFailedAutocommitStatementChangesNothing(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	mustExec(t, db, "CREATE TABLE d (id INT PRIMARY KEY, g INT)")
	mustExec(t, db, "INSERT INTO d VALUES (1, 7), (2, 7)")
	_, err := db.Exec("CREATE UNIQUE INDEX d_g ON d (g)")
	assert.ErrorIs(t, err, ErrUniqueViolation)
	mustExec(t, db, "INSERT INTO d VALUES (3, 7)")
	mustExec(t, db, "CREATE UNIQUE INDEX d_id2 ON d (id)") // the catalog still works after the failure
	checkAll(t, db)
}

func TestTransactionControlErrors(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	s := db.NewSession()
	defer s.Close()

	_, err := s.Exec("COMMIT")
	assert.ErrorIs(t, err, ErrNoTransaction)
	_, err = s.Exec("ROLLBACK")
	assert.ErrorIs(t, err, ErrNoTransaction)

	mustS(t, s, "begin transaction")
	_, err = s.Exec("BEGIN")
	assert.ErrorIs(t, err, ErrInTransaction)
	assert.Equal(t, "ROLLBACK", mustS(t, s, "rollback work").Tag)

	for _, src := range []string{"BEGIN", "COMMIT", "ROLLBACK"} {
		_, err = db.Exec(src)
		assert.ErrorIs(t, err, ErrNeedSession, src)
	}

	require.NoError(t, s.Close())
	_, err = s.Exec("SELECT 1")
	assert.ErrorIs(t, err, ErrSessionClosed)
}

func TestScriptsCanUseTransactions(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	results, err := db.ExecScript(`
		CREATE TABLE s (id INT PRIMARY KEY);
		BEGIN;
		INSERT INTO s VALUES (1);
		INSERT INTO s VALUES (2);
		COMMIT;
		BEGIN;
		INSERT INTO s VALUES (3);
		ROLLBACK;
		SELECT id FROM s ORDER BY id;
	`)
	require.NoError(t, err)
	var tags []string
	for _, r := range results {
		tags = append(tags, r.Tag)
	}
	assert.Equal(t, []string{"CREATE TABLE", "BEGIN", "INSERT 1", "INSERT 1", "COMMIT", "BEGIN", "INSERT 1", "ROLLBACK", "SELECT 2"}, tags)

	_, err = db.ExecScript("BEGIN; INSERT INTO s VALUES (9)")
	assert.ErrorContains(t, err, "rolled back")
	_, err = db.ExecScript("BEGIN; INSERT INTO s VALUES (1)") // an error inside the script ends it, and the transaction too
	assert.ErrorIs(t, err, ErrUniqueViolation)

	assert.Equal(t, [][]Value{{iv(1)}, {iv(2)}}, mustExec(t, db, "SELECT id FROM s ORDER BY id").Rows, "and the database is free again")
	checkAll(t, db)
}

func TestAnOpenTransactionHoldsTheDatabase(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	mustExec(t, db, "CREATE TABLE t (id INT)")
	s1, s2 := db.NewSession(), db.NewSession()
	defer s1.Close()
	defer s2.Close()

	mustS(t, s1, "BEGIN")
	assert.False(t, db.mu.TryRLock(), "even a reader waits, so nobody sees uncommitted rows")

	began := make(chan struct{})
	go func() {
		_, err := s2.Exec("BEGIN")
		assert.NoError(t, err)
		close(began)
	}()
	select {
	case <-began:
		t.Fatal("a second transaction began while the first was open")
	case <-time.After(50 * time.Millisecond):
	}

	mustS(t, s1, "COMMIT")
	select {
	case <-began:
	case <-time.After(5 * time.Second):
		t.Fatal("the second transaction never began")
	}
	mustS(t, s2, "ROLLBACK")
}

func TestCloseNeedsTheTransactionsToEnd(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	s := db.NewSession()
	mustS(t, s, "BEGIN")
	assert.ErrorIs(t, db.Close(), ErrTransactionOpen)
	assert.ErrorIs(t, db.Checkpoint(), ErrTransactionOpen)
	require.NoError(t, s.Close(), "closing the session rolls it back")
	require.NoError(t, db.Close())
}

func TestCommittedDataSurvivesCloseAndRolledBackDataDoesNot(t *testing.T) {
	db, path := openTemp(t, WithoutAutoFlush())
	s := db.NewSession()
	mustS(t, s, "CREATE TABLE t (id INT PRIMARY KEY)")
	mustS(t, s, "BEGIN")
	mustS(t, s, "INSERT INTO t VALUES (1)")
	mustS(t, s, "COMMIT")
	mustS(t, s, "BEGIN")
	mustS(t, s, "INSERT INTO t VALUES (2)")
	mustS(t, s, "ROLLBACK")
	require.NoError(t, s.Close())
	require.NoError(t, db.Close())

	st, err := os.Stat(path + ".wal")
	require.NoError(t, err)
	assert.Equal(t, int64(8), st.Size(), "a closed database has an empty log")

	db2 := openAt(t, path)
	defer db2.Close()
	assert.Equal(t, [][]Value{{iv(1)}}, mustExec(t, db2, "SELECT id FROM t").Rows)
	assert.Equal(t, wal.Stats{}, db2.recovered, "there was nothing to recover")
	checkAll(t, db2)
}

func TestKilledInTheMiddleOfATransaction(t *testing.T) {
	db, path := openTemp(t)
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, v TEXT)")
	mustExec(t, db, "INSERT INTO t VALUES (1, 'kept')")
	s := db.NewSession()
	defer s.Close()
	mustS(t, s, "BEGIN")
	mustS(t, s, "INSERT INTO t VALUES (2, 'lost')")
	mustS(t, s, "UPDATE t SET v = 'lost too' WHERE id = 1")

	killed := openAt(t, copyFiles(t, path))
	defer killed.Close()
	assert.Equal(t, 1, killed.recovered.Unfinished)
	assert.Equal(t, [][]Value{{iv(1), sv("kept")}}, mustExec(t, killed, "SELECT id, v FROM t").Rows)
	checkAll(t, killed)
	mustExec(t, killed, "INSERT INTO t VALUES (2, 'second try')")
}

func TestTheLogIsEmptiedWhenItGrows(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush(), WithCheckpointSize(1))
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY)")
	mustExec(t, db, "INSERT INTO t VALUES (1)")
	assert.Equal(t, int64(8), db.log.Size(), "a checkpoint ran after the commit")
	assert.Equal(t, [][]Value{{iv(1)}}, mustExec(t, db, "SELECT id FROM t").Rows)
}

// ---- crash points over a workload of SQL statements

// cmodel is the whole database, as plain Go: table t(id, v, g = id % 3) and,
// sometimes, table u(a).
type cmodel struct {
	rows map[int64]string
	hasU bool
	u    map[int64]bool
}

func newModel() cmodel { return cmodel{rows: map[int64]string{}, u: map[int64]bool{}} }

func (m cmodel) clone() cmodel {
	c := newModel()
	c.hasU = m.hasU
	for k, v := range m.rows {
		c.rows[k] = v
	}
	for k := range m.u {
		c.u[k] = true
	}
	return c
}

func sortedKeys[V any](m map[int64]V) []int64 {
	out := make([]int64, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(a, b int) bool { return out[a] < out[b] })
	return out
}

// dump prints what dumpDB must print for a database in this state.
func (m cmodel) dump() string {
	var b strings.Builder
	b.WriteString("index t_pkey\n")
	for _, id := range sortedKeys(m.rows) {
		fmt.Fprintf(&b, "t %d %s %d\n", id, m.rows[id], id%3)
	}
	if m.hasU {
		b.WriteString("index u_pkey\n")
		for _, a := range sortedKeys(m.u) {
			fmt.Fprintf(&b, "u %d\n", a)
		}
	}
	return b.String()
}

// dumpDB reads the tables, their indexes and their rows, in the same format.
func dumpDB(tb testing.TB, db *DB) string {
	tb.Helper()
	tables, err := db.Tables()
	require.NoError(tb, err)
	var b strings.Builder
	for _, tbl := range tables {
		for _, ix := range tbl.Indexes {
			fmt.Fprintf(&b, "index %s\n", ix.Name)
		}
		switch tbl.Name {
		case "t":
			for _, r := range mustExec(tb, db, "SELECT id, v, g FROM t ORDER BY id").Rows {
				fmt.Fprintf(&b, "t %d %s %d\n", r[0].Int(), r[1].Text(), r[2].Int())
			}
		case "u":
			for _, r := range mustExec(tb, db, "SELECT a FROM u ORDER BY a").Rows {
				fmt.Fprintf(&b, "u %d\n", r[0].Int())
			}
		default:
			tb.Fatalf("unexpected table %q", tbl.Name)
		}
	}
	return b.String()
}

type step struct {
	sql   string
	apply func(*cmodel)    // what a success does to the model
	want  func(error) bool // set when the statement must fail
}

func isUnique(err error) bool { return errors.Is(err, ErrUniqueViolation) }

func isRuntime(err error) bool {
	var re *RuntimeError
	return errors.As(err, &re)
}

func genStep(rng *rand.Rand, m cmodel) step {
	ids := sortedKeys(m.rows)
	text := func() string { return strings.Repeat(string(rune('a'+rng.Intn(26))), rng.Intn(900)) }
	fresh := func() int64 {
		for {
			id := int64(1 + rng.Intn(120))
			if _, taken := m.rows[id]; !taken {
				return id
			}
		}
	}
	insert := func() step {
		id, v := fresh(), text()
		return step{
			sql:   fmt.Sprintf("INSERT INTO t VALUES (%d, '%s', %d %% 3)", id, v, id),
			apply: func(c *cmodel) { c.rows[id] = v },
		}
	}

	k := rng.Intn(16)
	if len(ids) == 0 && k >= 4 && k <= 11 {
		k = 0 // these need a row to work on
	}
	pick := func() int64 { return ids[rng.Intn(len(ids))] }

	switch k {
	case 4: // a repeated key, which fails before anything is written
		id := pick()
		return step{sql: fmt.Sprintf("INSERT INTO t VALUES (%d, 'dup', %d %% 3)", id, id), want: isUnique}
	case 5: // the second row repeats a key, so the first must not stay
		n, id := fresh(), pick()
		return step{
			sql:  fmt.Sprintf("INSERT INTO t VALUES (%d, 'new', %d %% 3), (%d, 'dup', %d %% 3)", n, n, id, id),
			want: isUnique,
		}
	case 6, 7:
		id, v := pick(), text()
		return step{
			sql:   fmt.Sprintf("UPDATE t SET v = '%s' WHERE id = %d", v, id),
			apply: func(c *cmodel) { c.rows[id] = v },
		}
	case 8: // the key changes, so the row moves in the index
		id := pick()
		src := fmt.Sprintf("UPDATE t SET id = id + 1000, g = (id + 1000) %% 3 WHERE id = %d", id)
		if _, taken := m.rows[id+1000]; taken {
			return step{sql: src, want: isUnique}
		}
		return step{sql: src, apply: func(c *cmodel) { c.rows[id+1000] = c.rows[id]; delete(c.rows, id) }}
	case 9:
		id := pick()
		return step{sql: fmt.Sprintf("DELETE FROM t WHERE id = %d", id), apply: func(c *cmodel) { delete(c.rows, id) }}
	case 10:
		cut := int64(1 + rng.Intn(120))
		return step{sql: fmt.Sprintf("DELETE FROM t WHERE id < %d", cut), apply: func(c *cmodel) {
			for id := range c.rows {
				if id < cut {
					delete(c.rows, id)
				}
			}
		}}
	case 11: // fails while computing, before anything is written
		return step{sql: "UPDATE t SET g = 1 / (id - id)", want: isRuntime}
	case 12, 13: // the second table
		if !m.hasU {
			return step{sql: "CREATE TABLE u (a INT PRIMARY KEY)", apply: func(c *cmodel) { c.hasU = true }}
		}
		n := int64(1 + rng.Intn(30))
		switch rng.Intn(4) {
		case 0:
			return step{sql: "DROP TABLE u", apply: func(c *cmodel) { c.hasU = false; c.u = map[int64]bool{} }}
		case 1:
			return step{sql: fmt.Sprintf("DELETE FROM u WHERE a = %d", n), apply: func(c *cmodel) { delete(c.u, n) }}
		}
		if m.u[n] {
			return step{sql: fmt.Sprintf("INSERT INTO u VALUES (%d)", n), want: isUnique}
		}
		return step{sql: fmt.Sprintf("INSERT INTO u VALUES (%d)", n), apply: func(c *cmodel) { c.u[n] = true }}
	case 14: // fails after it has written: the index is made, filled, and taken out again
		seen, dup := map[int64]bool{}, false
		for id := range m.rows {
			if seen[id%3] {
				dup = true
			}
			seen[id%3] = true
		}
		if dup {
			return step{sql: "CREATE UNIQUE INDEX t_g ON t (g)", want: isUnique}
		}
	}
	return insert()
}

// run executes a step through exec and applies it to the model if it worked.
func runStep(tb testing.TB, exec func(string) (*Result, error), st step, m *cmodel) {
	tb.Helper()
	_, err := exec(st.sql)
	if st.want != nil {
		require.True(tb, st.want(err), "%s: got %v", st.sql, err)
		return
	}
	require.NoError(tb, err, st.sql)
	if st.apply != nil {
		st.apply(m)
	}
}

func TestCrashAtEveryPointOfASQLWorkload(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	path := filepath.Join(t.TempDir(), "live.db")
	// few frames, so that pages of an open transaction are written out all the
	// time, and a small log, so that checkpoints happen during the run
	db := openAt(t, path, WithPoolSize(8), WithoutAutoFlush(), WithCheckpointSize(48<<10))
	defer db.Close()
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, v TEXT, g INT)")
	require.NoError(t, db.Checkpoint())

	// every few records, and at every end of a transaction, copy both files
	type snap struct {
		path     string
		finished int
	}
	var snaps []snap
	finished, appends := 0, 0
	db.log.SetAppendHook(func(r wal.Record, _ wal.LSN) {
		appends++
		end := r.Type == wal.TypeCommit || r.Type == wal.TypeAbort
		if end {
			finished++
		}
		if appends%4 == 0 || end {
			snaps = append(snaps, snap{copyFiles(t, path), finished})
		}
	})

	model := newModel()
	states := []cmodel{model.clone()} // after 0, 1, 2 ... finished transactions
	for round := 0; round < 30; round++ {
		if rng.Intn(10) < 4 { // one statement, a transaction of its own
			local := model.clone()
			runStep(t, db.Exec, genStep(rng, model), &local)
			model = local
		} else {
			s := db.NewSession()
			mustS(t, s, "BEGIN")
			local := model.clone()
			for i, n := 0, 2+rng.Intn(4); i < n; i++ {
				runStep(t, s.Exec, genStep(rng, local), &local)
			}
			if rng.Intn(10) < 7 {
				mustS(t, s, "COMMIT")
				model = local
			} else {
				mustS(t, s, "ROLLBACK")
			}
			require.NoError(t, s.Close())
		}
		require.Equal(t, model.dump(), dumpDB(t, db), "the live database after round %d", round)
		for len(states) <= finished {
			states = append(states, model.clone())
		}
		if rng.Intn(6) == 0 {
			require.NoError(t, db.Checkpoint())
		}
	}
	require.Greater(t, len(snaps), 60, "the workload must give many crash points")

	unfinished := 0
	for i, sn := range snaps {
		rec := openAt(t, sn.path, WithPoolSize(8), WithoutAutoFlush())
		require.Equal(t, states[sn.finished].dump(), dumpDB(t, rec), "crash point %d, with %d finished transactions", i, sn.finished)
		checkAll(t, rec)
		if rec.recovered.Unfinished > 0 {
			unfinished++
		}
		if i%5 == 0 { // the recovered database takes new work
			mustExec(t, rec, "INSERT INTO t VALUES (5000, 'after the crash', 5000 % 3)")
			assert.Equal(t, [][]Value{{sv("after the crash")}}, mustExec(t, rec, "SELECT v FROM t WHERE id = 5000").Rows)
		}
		require.NoError(t, rec.Close())
	}
	assert.Greater(t, unfinished, 10, "many crash points must fall in the middle of a transaction")
}
