package txn

import (
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wilfex81/DB_Engine/internal/buffer"
	"github.com/wilfex81/DB_Engine/internal/index"
	"github.com/wilfex81/DB_Engine/internal/storage"
	"github.com/wilfex81/DB_Engine/internal/table"
	"github.com/wilfex81/DB_Engine/internal/types"
	"github.com/wilfex81/DB_Engine/internal/wal"
)

type env struct {
	dm       *storage.DiskManager
	pool     *buffer.Pool
	log      *wal.Log
	mgr      *Manager
	dataPath string
	logPath  string
}

// openEnv opens the files, recovering them first if asked, and puts a pool and
// a manager on top.
func openEnv(tb testing.TB, dataPath, logPath string, frames int, recoverFirst bool, opts ...Option) (*env, wal.Stats) {
	tb.Helper()
	dm, err := storage.OpenDiskManager(dataPath, storage.TruncatePartialPage())
	require.NoError(tb, err)
	l, err := wal.Open(logPath, wal.WithoutSync())
	require.NoError(tb, err)
	var st wal.Stats
	if recoverFirst {
		st, err = wal.Recover(dm, l)
		require.NoError(tb, err)
	}
	pool := buffer.NewPool(dm, frames)
	e := &env{dm: dm, pool: pool, log: l, mgr: NewManager(pool, l, opts...), dataPath: dataPath, logPath: logPath}
	tb.Cleanup(func() { _ = l.Close(); _ = dm.Close() })
	return e, st
}

func newEnv(tb testing.TB, frames int, opts ...Option) *env {
	tb.Helper()
	dir := tb.TempDir()
	e, _ := openEnv(tb, filepath.Join(dir, "data.db"), filepath.Join(dir, "wal.log"), frames, false, opts...)
	return e
}

func copyFile(tb testing.TB, from, to string) {
	tb.Helper()
	b, err := os.ReadFile(from)
	require.NoError(tb, err)
	require.NoError(tb, os.WriteFile(to, b, 0o644))
}

// snapshot copies the two files as they are at this moment, which is what a
// crash would leave behind.
func (e *env) snapshot(tb testing.TB, dir string) (dataPath, logPath string) {
	tb.Helper()
	require.NoError(tb, os.MkdirAll(dir, 0o755))
	dataPath, logPath = filepath.Join(dir, "data.db"), filepath.Join(dir, "wal.log")
	copyFile(tb, e.dataPath, dataPath)
	copyFile(tb, e.logPath, logPath)
	return dataPath, logPath
}

// crash takes a snapshot and recovers it.
func (e *env) crash(tb testing.TB, frames int) (*env, wal.Stats) {
	tb.Helper()
	dataPath, logPath := e.snapshot(tb, tb.TempDir())
	return openEnv(tb, dataPath, logPath, frames, true)
}

func valueAt(tb testing.TB, pool *buffer.Pool, id storage.PageID) string {
	tb.Helper()
	p, err := pool.Fetch(id)
	require.NoError(tb, err)
	b, err := p.Get(0)
	require.NoError(tb, err)
	s := string(b)
	require.NoError(tb, pool.Unpin(id, false))
	return s
}

func setValue(tb testing.TB, pool *buffer.Pool, id storage.PageID, v string) {
	tb.Helper()
	p, err := pool.FetchForUpdate(id)
	require.NoError(tb, err)
	require.NoError(tb, p.Update(0, []byte(v)))
	require.NoError(tb, pool.Unpin(id, true))
}

// committedPage makes a page that holds v, committed and checkpointed: it is
// in the data file and the log is empty.
func committedPage(tb testing.TB, e *env, v string) storage.PageID {
	tb.Helper()
	tx, err := e.mgr.Begin()
	require.NoError(tb, err)
	id, p, err := e.pool.NewPage()
	require.NoError(tb, err)
	_, err = p.Insert([]byte(v))
	require.NoError(tb, err)
	require.NoError(tb, e.pool.Unpin(id, true))
	require.NoError(tb, tx.Commit())
	require.NoError(tb, e.mgr.Checkpoint())
	return id
}

func recordTypes(tb testing.TB, l *wal.Log) []wal.Type {
	tb.Helper()
	var out []wal.Type
	require.NoError(tb, l.Scan(func(_ wal.LSN, r wal.Record) error {
		out = append(out, r.Type)
		return nil
	}))
	return out
}

func TestACommittedTransactionSurvivesACrash(t *testing.T) {
	e := newEnv(t, 8)
	tx, err := e.mgr.Begin()
	require.NoError(t, err)
	id, p, err := e.pool.NewPage()
	require.NoError(t, err)
	_, err = p.Insert([]byte("committed"))
	require.NoError(t, err)
	require.NoError(t, e.pool.Unpin(id, true))
	require.NoError(t, tx.Commit())

	assert.Equal(t, []wal.Type{wal.TypeUndo, wal.TypeRedo, wal.TypeCommit}, recordTypes(t, e.log))
	assert.False(t, e.mgr.Active())

	// the page was never written to the data file: only the log knows the change
	recovered, st := e.crash(t, 8)
	assert.Equal(t, wal.Stats{Committed: 1, Redone: 1}, st)
	assert.Equal(t, "committed", valueAt(t, recovered.pool, id))
}

func TestAnUnfinishedTransactionIsUndoneAfterACrash(t *testing.T) {
	e := newEnv(t, 8)
	id := committedPage(t, e, "original")

	tx, err := e.mgr.Begin()
	require.NoError(t, err)
	setValue(t, e.pool, id, "modified")
	synced := e.log.SyncedLSN()
	require.NoError(t, e.pool.Flush(id)) // the page reaches the data file before the commit
	assert.Greater(t, e.log.SyncedLSN(), synced, "and the log was made safe first")

	recovered, st := e.crash(t, 8)
	assert.Equal(t, wal.Stats{Unfinished: 1, Undone: 1}, st)
	assert.Equal(t, "original", valueAt(t, recovered.pool, id))
	require.NoError(t, tx.Rollback())
}

func TestRollback(t *testing.T) {
	e := newEnv(t, 8)
	id := committedPage(t, e, "original")

	tx, err := e.mgr.Begin()
	require.NoError(t, err)
	setValue(t, e.pool, id, "modified")
	require.NoError(t, e.pool.Flush(id)) // a page of the transaction reached the data file
	require.NoError(t, tx.Rollback())

	assert.Equal(t, "original", valueAt(t, e.pool, id))
	assert.False(t, e.mgr.Active())
	assert.Equal(t, []wal.Type{wal.TypeUndo, wal.TypeRedo, wal.TypeAbort}, recordTypes(t, e.log))

	// a crash right after: the restored page was never written, and the page on disk is the modified one
	recovered, st := e.crash(t, 8)
	assert.Equal(t, wal.Stats{Aborted: 1, Redone: 1}, st)
	assert.Equal(t, "original", valueAt(t, recovered.pool, id))
}

func TestRollbackOfAStatement(t *testing.T) {
	e := newEnv(t, 8)
	p0 := committedPage(t, e, "P0")
	q0 := committedPage(t, e, "Q0")

	tx, err := e.mgr.Begin()
	require.NoError(t, err)
	require.NoError(t, tx.BeginStatement())
	setValue(t, e.pool, p0, "P1")
	require.NoError(t, tx.EndStatement())

	require.NoError(t, tx.BeginStatement())
	setValue(t, e.pool, p0, "P2")
	setValue(t, e.pool, q0, "Q1")
	require.NoError(t, e.pool.FlushAll()) // both reach the data file
	require.NoError(t, tx.RollbackStatement())

	assert.Equal(t, "P1", valueAt(t, e.pool, p0), "back to where the statement began")
	assert.Equal(t, "Q0", valueAt(t, e.pool, q0))
	require.NoError(t, tx.Commit())

	// the page that only the failed statement touched is part of the commit too
	assert.Equal(t, []wal.Type{
		wal.TypeUndo, wal.TypeUndo, wal.TypeUndo, // p0 in the first statement, p0 and q0 in the second
		wal.TypeRedo, wal.TypeRedo, wal.TypeCommit,
	}, recordTypes(t, e.log))

	recovered, st := e.crash(t, 8)
	assert.Equal(t, wal.Stats{Committed: 1, Redone: 2}, st)
	assert.Equal(t, "P1", valueAt(t, recovered.pool, p0))
	assert.Equal(t, "Q0", valueAt(t, recovered.pool, q0), "Q went to disk as Q1, and the commit puts Q0 back")
}

func TestAPageIsSavedOncePerStatement(t *testing.T) {
	e := newEnv(t, 8)
	id := committedPage(t, e, "v0")
	count := func() int {
		n := 0
		for _, ty := range recordTypes(t, e.log) {
			if ty == wal.TypeUndo {
				n++
			}
		}
		return n
	}

	tx, err := e.mgr.Begin()
	require.NoError(t, err)
	require.NoError(t, tx.BeginStatement())
	for i := 1; i <= 5; i++ {
		setValue(t, e.pool, id, "v"+strconv.Itoa(i))
	}
	assert.Equal(t, 1, count(), "five changes in one statement, one saved copy")
	require.NoError(t, tx.EndStatement())

	require.NoError(t, tx.BeginStatement())
	for i := 6; i <= 8; i++ {
		setValue(t, e.pool, id, "v"+strconv.Itoa(i))
	}
	assert.Equal(t, 2, count(), "the next statement saves it again, so that it can be taken back alone")
	require.NoError(t, tx.Rollback())
	assert.Equal(t, "v0", valueAt(t, e.pool, id), "a rollback goes back to the oldest copy")
}

func TestChangesNeedATransaction(t *testing.T) {
	e := newEnv(t, 8)
	id := committedPage(t, e, "x")

	_, err := e.pool.FetchForUpdate(id)
	assert.ErrorIs(t, err, ErrNoTransaction)
	_, _, err = e.pool.NewPage()
	assert.ErrorIs(t, err, ErrNoTransaction)
	_, err = e.pool.Fetch(id) // reading needs none
	require.NoError(t, err)
	require.NoError(t, e.pool.Unpin(id, false))
	for _, fi := range e.pool.Frames() {
		assert.Zero(t, fi.Pins)
	}
}

func TestOneTransactionAtATime(t *testing.T) {
	e := newEnv(t, 8)
	tx, err := e.mgr.Begin()
	require.NoError(t, err)
	assert.True(t, e.mgr.Active())
	_, err = e.mgr.Begin()
	assert.ErrorIs(t, err, ErrActive)
	assert.ErrorIs(t, e.mgr.Checkpoint(), ErrActive)

	require.NoError(t, tx.Commit())
	assert.ErrorIs(t, tx.Commit(), ErrFinished)
	assert.ErrorIs(t, tx.Rollback(), ErrFinished)
	assert.ErrorIs(t, tx.BeginStatement(), ErrFinished)
	assert.ErrorIs(t, tx.EndStatement(), ErrFinished)
	assert.ErrorIs(t, tx.RollbackStatement(), ErrFinished)

	tx2, err := e.mgr.Begin()
	require.NoError(t, err)
	assert.Greater(t, tx2.ID(), tx.ID())
	require.NoError(t, tx2.BeginStatement())
	assert.Error(t, tx2.BeginStatement(), "two statements at once make no sense")
}

func TestNothingChangedMeansNothingLogged(t *testing.T) {
	e := newEnv(t, 8)
	id := committedPage(t, e, "x")

	tx, err := e.mgr.Begin()
	require.NoError(t, err)
	_ = valueAt(t, e.pool, id) // only reading
	require.NoError(t, tx.Commit())
	tx, err = e.mgr.Begin()
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())

	assert.Equal(t, int64(8), e.log.Size(), "the log is only its header")
}

func TestCheckpoint(t *testing.T) {
	e := newEnv(t, 8, WithCheckpointSize(10000))
	id := committedPage(t, e, "v0")

	tx, err := e.mgr.Begin()
	require.NoError(t, err)
	setValue(t, e.pool, id, "v1")
	require.NoError(t, tx.Commit())
	assert.Greater(t, e.log.Size(), int64(8))
	assert.False(t, e.mgr.NeedsCheckpoint(), "two page images are under the limit")
	require.NoError(t, e.mgr.MaybeCheckpoint())
	assert.Greater(t, e.log.Size(), int64(8), "so nothing happened")

	var p storage.Page
	require.NoError(t, e.dm.ReadPage(id, &p))
	b, _ := p.Get(0)
	assert.Equal(t, "v0", string(b), "the data file still has the old page: only the log has the commit")

	tx, err = e.mgr.Begin()
	require.NoError(t, err)
	setValue(t, e.pool, id, "v2")
	require.NoError(t, tx.Commit())
	assert.True(t, e.mgr.NeedsCheckpoint(), "four images are over it")
	require.NoError(t, e.mgr.MaybeCheckpoint())
	assert.Equal(t, int64(8), e.log.Size())
	require.NoError(t, e.dm.ReadPage(id, &p))
	b, _ = p.Get(0)
	assert.Equal(t, "v2", string(b), "the checkpoint wrote the page")

	recovered, st := e.crash(t, 8)
	assert.Equal(t, wal.Stats{}, st, "there is nothing to recover")
	assert.Equal(t, "v2", valueAt(t, recovered.pool, id))
}

func TestPagesStolenBeforeTheCommitAreUndone(t *testing.T) {
	e := newEnv(t, 2) // two frames: a transaction that changes six pages must write some of them out
	var ids []storage.PageID
	for i := 0; i < 6; i++ {
		ids = append(ids, committedPage(t, e, "orig-"+strconv.Itoa(i)))
	}

	tx, err := e.mgr.Begin()
	require.NoError(t, err)
	synced := e.log.SyncedLSN()
	for i, id := range ids {
		setValue(t, e.pool, id, "mod--"+strconv.Itoa(i))
	}
	assert.Greater(t, e.log.SyncedLSN(), synced, "evictions flushed the log first")

	recovered, st := e.crash(t, 2)
	assert.Equal(t, wal.Stats{Unfinished: 1, Undone: 6}, st)
	for i, id := range ids {
		assert.Equal(t, "orig-"+strconv.Itoa(i), valueAt(t, recovered.pool, id))
	}

	require.NoError(t, tx.Commit()) // and the same transaction, committed, keeps all six
	recovered, st = e.crash(t, 2)
	assert.Equal(t, 6, st.Redone)
	for i, id := range ids {
		assert.Equal(t, "mod--"+strconv.Itoa(i), valueAt(t, recovered.pool, id))
	}
}

func TestWhenTheLogFailsTheManagerStops(t *testing.T) {
	e := newEnv(t, 8)
	id := committedPage(t, e, "x")

	tx, err := e.mgr.Begin()
	require.NoError(t, err)
	setValue(t, e.pool, id, "y")
	require.NoError(t, e.log.Close()) // the disk goes away

	assert.Error(t, tx.Commit())
	assert.True(t, e.mgr.Active(), "the transaction is still open after a failed commit")
	assert.Error(t, tx.Rollback(), "and it cannot be rolled back with a log that is gone")
	_, err = e.mgr.Begin()
	assert.ErrorIs(t, err, ErrFailed)
	assert.ErrorIs(t, e.mgr.Checkpoint(), ErrFailed)
}

// ---- a real heap and tree, crashed at every point

type world struct {
	e      *env
	schema *types.Schema
	heap   *table.Heap
	tree   *index.Tree
	first  storage.PageID // where the heap starts
	meta   storage.PageID // where the tree starts
}

// reopen rebuilds what is held in memory about the heap and the tree. It is
// needed after a rollback and after recovery, because the pages under them
// went back to an earlier state.
func (w *world) reopen(tb testing.TB) {
	tb.Helper()
	var err error
	w.heap, err = table.Open(w.e.pool, w.schema, w.first)
	require.NoError(tb, err)
	w.tree, err = index.Open(w.e.pool, w.meta, index.WithNodeSizes(3, 3))
	require.NoError(tb, err)
}

func row(id int64, v string) []types.Value { return []types.Value{types.NewInt(id), types.NewText(v)} }

func (w *world) insert(tb testing.TB, id int64, v string) {
	tb.Helper()
	rid, err := w.heap.Insert(row(id, v))
	require.NoError(tb, err)
	require.NoError(tb, w.tree.Insert(id, rid))
}

func (w *world) update(tb testing.TB, id int64, v string, finish bool) {
	tb.Helper()
	rid, found, err := w.tree.Search(id)
	require.NoError(tb, err)
	require.True(tb, found)
	moved, err := w.heap.Update(rid, row(id, v))
	require.NoError(tb, err)
	if !finish {
		return // the statement "fails" here, with the tree not yet told that the row may have moved
	}
	if moved != rid {
		require.NoError(tb, w.tree.Delete(id))
		require.NoError(tb, w.tree.Insert(id, moved))
	}
}

func (w *world) remove(tb testing.TB, id int64) {
	tb.Helper()
	rid, found, err := w.tree.Search(id)
	require.NoError(tb, err)
	require.True(tb, found)
	require.NoError(tb, w.heap.Delete(rid))
	require.NoError(tb, w.tree.Delete(id))
}

// contents reads the heap, and checks that the tree agrees with it exactly.
func (w *world) contents(tb testing.TB) map[int64]string {
	tb.Helper()
	got := map[int64]string{}
	rids := map[int64]table.RID{}
	it := w.heap.Scan()
	for it.Next() {
		v := it.Values()
		id := v[0].Int()
		require.NotContains(tb, got, id, "a row appears twice")
		got[id], rids[id] = v[1].Text(), it.RID()
	}
	require.NoError(tb, it.Err())
	n, err := w.tree.Verify()
	require.NoError(tb, err)
	require.Equal(tb, len(got), n, "the tree has as many keys as the heap has rows")
	for id, rid := range rids {
		at, found, err := w.tree.Search(id)
		require.NoError(tb, err)
		require.True(tb, found, "key %d is missing from the tree", id)
		require.Equal(tb, rid, at, "key %d points at the wrong place", id)
	}
	return got
}

func clone(m map[int64]string) map[int64]string {
	out := make(map[int64]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func keys(m map[int64]string) []int64 {
	out := make([]int64, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(a, b int) bool { return out[a] < out[b] })
	return out
}

// statement runs one random statement. It returns false if the statement
// "failed" half way, in which case the caller rolls it back and the model
// stays as it was.
func (w *world) statement(tb testing.TB, rng *rand.Rand, local map[int64]string) bool {
	tb.Helper()
	text := func() string { return strings.Repeat(string(rune('a'+rng.Intn(26))), rng.Intn(300)) }
	ids := keys(local)
	newID := func() int64 {
		for {
			id := int64(rng.Intn(60))
			if _, taken := local[id]; !taken {
				return id
			}
		}
	}

	switch k := rng.Intn(10); {
	case k == 0 || (k < 4 && len(ids) == 0): // an insert that fails after the heap, before the tree
		_, err := w.heap.Insert(row(newID(), text()))
		require.NoError(tb, err)
		return false
	case k < 4 || len(ids) == 0:
		id, v := newID(), text()
		w.insert(tb, id, v)
		local[id] = v
	case k < 7:
		id, v := ids[rng.Intn(len(ids))], text()
		w.update(tb, id, v, true)
		local[id] = v
	case k < 9:
		id := ids[rng.Intn(len(ids))]
		w.remove(tb, id)
		delete(local, id)
	default: // an update that fails before the tree is told
		w.update(tb, ids[rng.Intn(len(ids))], text(), false)
		return false
	}
	return true
}

func TestCrashAtEveryPointOfARealWorkload(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	const frames = 6 // few, so that pages of an open transaction are written out all the time
	e := newEnv(t, frames)
	schema, err := types.NewSchema([]types.Column{{Name: "id", Type: types.Int, NotNull: true}, {Name: "v", Type: types.Text}})
	require.NoError(t, err)

	tx, err := e.mgr.Begin()
	require.NoError(t, err)
	heap, err := table.Create(e.pool, schema)
	require.NoError(t, err)
	tree, err := index.Create(e.pool, index.WithNodeSizes(3, 3))
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	require.NoError(t, e.mgr.Checkpoint())
	w := &world{e: e, schema: schema, heap: heap, tree: tree, first: heap.FirstPage(), meta: tree.MetaPage()}

	// every few records of the log, and at every end of a transaction, the two
	// files are copied, as a crash would leave them
	type snap struct {
		data, log string
		finished  int
	}
	var snaps []snap
	root := t.TempDir()
	finished, appends := 0, 0
	e.log.SetAppendHook(func(r wal.Record, _ wal.LSN) {
		appends++
		end := r.Type == wal.TypeCommit || r.Type == wal.TypeAbort
		if end {
			finished++
		}
		if appends%3 != 0 && !end {
			return
		}
		d, l := e.snapshot(t, filepath.Join(root, strconv.Itoa(len(snaps))))
		snaps = append(snaps, snap{data: d, log: l, finished: finished})
	})

	model := map[int64]string{}
	states := []map[int64]string{clone(model)} // after 0, 1, 2 ... finished transactions
	for round := 0; round < 12; round++ {
		tx, err := e.mgr.Begin()
		require.NoError(t, err)
		local := clone(model)
		for s, n := 0, 2+rng.Intn(4); s < n; s++ {
			require.NoError(t, tx.BeginStatement())
			if w.statement(t, rng, local) {
				require.NoError(t, tx.EndStatement())
			} else {
				require.NoError(t, tx.RollbackStatement())
				w.reopen(t)
			}
		}
		if rng.Intn(10) < 7 {
			require.NoError(t, tx.Commit())
			model = local
		} else {
			require.NoError(t, tx.Rollback())
			w.reopen(t)
		}
		for len(states) <= finished {
			states = append(states, clone(model))
		}
		assert.Equal(t, model, w.contents(t), "the live database after round %d", round)
		if rng.Intn(3) == 0 {
			require.NoError(t, e.mgr.Checkpoint())
		}
	}
	require.Greater(t, len(snaps), 40, "the workload must give many crash points")

	unfinished, extended := 0, 0
	for i, s := range snaps {
		rec, st := openEnv(t, s.data, s.log, frames, true)
		w2 := &world{e: rec, schema: schema, first: w.first, meta: w.meta}
		w2.reopen(t)
		require.Equal(t, states[s.finished], w2.contents(t), "crash point %d, with %d finished transactions", i, s.finished)
		if st.Unfinished > 0 {
			unfinished++
		}
		if st.Undone+st.Redone > 0 && rec.dm.NumPages() > 0 {
			extended++
		}

		if i%7 == 0 { // the recovered database takes new work
			tx, err := rec.mgr.Begin()
			require.NoError(t, err)
			w2.insert(t, 1000, "after the crash")
			require.NoError(t, tx.Commit())
			want := clone(states[s.finished])
			want[1000] = "after the crash"
			require.Equal(t, want, w2.contents(t))
		}
	}
	assert.Greater(t, unfinished, 10, "many crash points must fall in the middle of a transaction")
	assert.Greater(t, extended, 20)
}
