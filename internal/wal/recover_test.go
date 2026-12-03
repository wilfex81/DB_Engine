package wal

import (
	"bytes"
	"errors"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wilfex81/DB_Engine/internal/storage"
)

// pageImage is a valid page. Value 0 is an empty page, and any other value is
// a page with one tuple made of that byte, so a page "holds" a small number.
func pageImage(v byte) []byte {
	var p storage.Page
	p.Init()
	if v != 0 {
		if _, err := p.Insert(bytes.Repeat([]byte{v}, 8)); err != nil {
			panic(err)
		}
	}
	return append([]byte(nil), p[:]...)
}

// valueOf reads back what a page holds. The page must be valid.
func valueOf(tb testing.TB, dm *storage.DiskManager, id int) byte {
	tb.Helper()
	var p storage.Page
	require.NoError(tb, dm.ReadPage(storage.PageID(id), &p), "page %d must be a valid page", id)
	if p.SlotCount() == 0 {
		return 0
	}
	b, err := p.Get(0)
	require.NoError(tb, err)
	return b[0]
}

func valuesOf(tb testing.TB, dm *storage.DiskManager) []byte {
	tb.Helper()
	out := make([]byte, dm.NumPages())
	for i := range out {
		out[i] = valueOf(tb, dm, i)
	}
	return out
}

// dataFile makes a data file whose pages hold the given values.
func dataFile(tb testing.TB, values ...byte) *storage.DiskManager {
	tb.Helper()
	var raw []byte
	for _, v := range values {
		raw = append(raw, pageImage(v)...)
	}
	path := filepath.Join(tb.TempDir(), "data.db")
	require.NoError(tb, os.WriteFile(path, raw, 0o644))
	dm, err := storage.OpenDiskManager(path)
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = dm.Close() })
	return dm
}

func logFromBytes(tb testing.TB, data []byte) *Log {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "r.log")
	require.NoError(tb, os.WriteFile(path, data, 0o644))
	l := openLog(tb, path)
	tb.Cleanup(func() { _ = l.Close() })
	return l
}

func logWith(tb testing.TB, recs ...Record) *Log {
	tb.Helper()
	data, _ := buildLog(tb, recs)
	return logFromBytes(tb, data)
}

func undo(tx uint64, page int, v byte) Record {
	return Record{Type: TypeUndo, Tx: tx, Page: storage.PageID(page), Image: pageImage(v)}
}

func redo(tx uint64, page int, v byte) Record {
	return Record{Type: TypeRedo, Tx: tx, Page: storage.PageID(page), Image: pageImage(v)}
}

func commit(tx uint64) Record { return Record{Type: TypeCommit, Tx: tx} }
func abort(tx uint64) Record  { return Record{Type: TypeAbort, Tx: tx} }

func mustRecover(tb testing.TB, dm *storage.DiskManager, l *Log) Stats {
	tb.Helper()
	st, err := Recover(dm, l)
	require.NoError(tb, err)
	return st
}

func TestRecoverOfAnEmptyLog(t *testing.T) {
	dm := dataFile(t, 1, 2)
	st := mustRecover(t, dm, openLog(t, filepath.Join(t.TempDir(), "e.log")))
	assert.Equal(t, Stats{}, st)
	assert.Equal(t, []byte{1, 2}, valuesOf(t, dm))
}

func TestRecoverRedoesACommittedTransaction(t *testing.T) {
	recs := []Record{undo(1, 0, 1), undo(1, 2, 3), redo(1, 0, 10), redo(1, 2, 30), commit(1)}

	// the crash came before any page reached the data file
	dm := dataFile(t, 1, 2, 3)
	l := logWith(t, recs...)
	st := mustRecover(t, dm, l)
	assert.Equal(t, Stats{Committed: 1, Redone: 2}, st)
	assert.Equal(t, []byte{10, 2, 30}, valuesOf(t, dm))
	assert.Equal(t, int64(headerSize), l.Size(), "the log is empty afterwards")

	// the pages had already been written: the same result
	dm = dataFile(t, 10, 2, 30)
	mustRecover(t, dm, logWith(t, recs...))
	assert.Equal(t, []byte{10, 2, 30}, valuesOf(t, dm))

	// one of them, the other not
	dm = dataFile(t, 10, 2, 3)
	mustRecover(t, dm, logWith(t, recs...))
	assert.Equal(t, []byte{10, 2, 30}, valuesOf(t, dm))
}

func TestRecoverUndoesAnUnfinishedTransaction(t *testing.T) {
	dm := dataFile(t, 99, 2, 98) // pages of the transaction were written before the crash
	st := mustRecover(t, dm, logWith(t, undo(1, 0, 1), undo(1, 2, 3)))
	assert.Equal(t, Stats{Unfinished: 1, Undone: 2}, st)
	assert.Equal(t, []byte{1, 2, 3}, valuesOf(t, dm))

	dm = dataFile(t, 1, 2, 3) // nothing had been written
	mustRecover(t, dm, logWith(t, undo(1, 0, 1), undo(1, 2, 3)))
	assert.Equal(t, []byte{1, 2, 3}, valuesOf(t, dm))
}

func TestUndoRunsBackwards(t *testing.T) {
	// the page was touched by two statements: it was 1, then 2, and the data file has 3
	dm := dataFile(t, 3)
	st := mustRecover(t, dm, logWith(t, undo(1, 0, 1), undo(1, 0, 2)))
	assert.Equal(t, 2, st.Undone)
	assert.Equal(t, []byte{1}, valuesOf(t, dm), "the oldest image is written last, and wins")
}

func TestRecoverAnAbortedTransaction(t *testing.T) {
	dm := dataFile(t, 77) // a page of the transaction reached the file, and the abort put it back only in memory
	st := mustRecover(t, dm, logWith(t, undo(1, 0, 5), redo(1, 0, 5), abort(1)))
	assert.Equal(t, Stats{Aborted: 1, Redone: 1}, st)
	assert.Equal(t, []byte{5}, valuesOf(t, dm))
}

func TestRedoComesBeforeUndo(t *testing.T) {
	// transaction 1 committed and left page 0 at 2. Transaction 2 was cut off after
	// changing pages 0 and 1, and its changes had reached the data file.
	dm := dataFile(t, 99, 77)
	st := mustRecover(t, dm, logWith(t,
		undo(1, 0, 1), redo(1, 0, 2), commit(1),
		undo(2, 0, 2), undo(2, 1, 9),
	))
	assert.Equal(t, Stats{Committed: 1, Unfinished: 1, Redone: 1, Undone: 2}, st)
	assert.Equal(t, []byte{2, 9}, valuesOf(t, dm))
}

func TestRecoverExtendsTheDataFile(t *testing.T) {
	t.Run("for a committed page", func(t *testing.T) {
		dm := dataFile(t, 1, 2)
		mustRecover(t, dm, logWith(t, undo(1, 5, 0), redo(1, 5, 7), commit(1)))
		assert.Equal(t, []byte{1, 2, 0, 0, 0, 7}, valuesOf(t, dm), "the pages in between are empty and valid")
	})
	t.Run("for a page of an unfinished transaction", func(t *testing.T) {
		dm := dataFile(t, 1, 2)
		mustRecover(t, dm, logWith(t, undo(1, 4, 0)))
		assert.Equal(t, []byte{1, 2, 0, 0, 0}, valuesOf(t, dm))
	})
}

func TestRecoverRefusesALogThatMakesNoSense(t *testing.T) {
	huge := Record{Type: TypeRedo, Tx: 1, Page: 1 << 30, Image: pageImage(1)}
	tests := []struct {
		name string
		recs []Record
	}{
		{"an unfinished transaction followed by a finished one", []Record{undo(1, 0, 1), undo(2, 0, 1), redo(2, 0, 2), commit(2)}},
		{"a record after the end of its transaction", []Record{undo(1, 0, 1), redo(1, 0, 2), commit(1), undo(1, 0, 2)}},
		{"a redo image that is not a page", []Record{undo(1, 0, 1), {Type: TypeRedo, Tx: 1, Page: 0, Image: make([]byte, storage.PageSize)}, commit(1)}},
		{"an undo image that is not a page", []Record{{Type: TypeUndo, Tx: 1, Page: 0, Image: make([]byte, storage.PageSize)}}},
		{"a page far beyond the file", []Record{huge, commit(1)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dm := dataFile(t, 1, 2)
			l := logWith(t, tc.recs...)
			size := l.Size()
			_, err := Recover(dm, l)
			assert.ErrorIs(t, err, ErrCorrupt)
			assert.Equal(t, []byte{1, 2}, valuesOf(t, dm), "nothing was written")
			assert.Equal(t, size, l.Size(), "and the log was kept")
		})
	}
}

func TestRecoverUsesOnlyTheValidPartOfTheLog(t *testing.T) {
	data, _ := buildLog(t, []Record{
		undo(1, 0, 1), redo(1, 0, 2), commit(1),
		undo(2, 0, 2), redo(2, 0, 3), commit(2),
	})
	// the data file shows transaction 2's page, but the crash tore its commit record
	dm := dataFile(t, 3)
	st := mustRecover(t, dm, logFromBytes(t, data[:len(data)-3]))
	assert.Equal(t, Stats{Committed: 1, Unfinished: 1, Redone: 1, Undone: 1}, st)
	assert.Equal(t, []byte{2}, valuesOf(t, dm), "a transaction without its commit record did not happen")
}

func TestRecoverTwiceIsHarmless(t *testing.T) {
	dm := dataFile(t, 1)
	l := logWith(t, undo(1, 0, 1), redo(1, 0, 2), commit(1))
	mustRecover(t, dm, l)
	assert.Equal(t, Stats{}, mustRecover(t, dm, l))
	assert.Equal(t, []byte{2}, valuesOf(t, dm))
}

// Recovery is itself stopped at every point. Running it again must give the
// result of one clean run.
func TestCrashDuringRecovery(t *testing.T) {
	setup := func() (*storage.DiskManager, *Log) {
		dm := dataFile(t, 91, 92, 93, 94, 95)
		l := logWith(t,
			undo(1, 0, 1), undo(1, 1, 2), redo(1, 0, 10), redo(1, 1, 20), commit(1),
			undo(2, 0, 10), undo(2, 2, 3), undo(2, 0, 11), undo(2, 4, 5),
		)
		return dm, l
	}

	dm, l := setup()
	want := mustRecover(t, dm, l)
	reference := valuesOf(t, dm)
	assert.Equal(t, []byte{10, 20, 3, 94, 5}, reference)
	total := want.Redone + want.Undone
	require.Equal(t, 6, total)

	t.Cleanup(func() { testAfterWrite = nil })
	for crashAt := 1; crashAt <= total; crashAt++ {
		dm, l := setup()
		testAfterWrite = func(n int) error {
			if n == crashAt {
				return errors.New("the power went out")
			}
			return nil
		}
		_, err := Recover(dm, l)
		require.Error(t, err, "crash after write %d", crashAt)
		testAfterWrite = nil

		mustRecover(t, dm, l)
		require.Equal(t, reference, valuesOf(t, dm), "crash after write %d", crashAt)
	}
}

// A model of transactions on a few pages, cut off at a random place in the
// log, with a data file that holds any mixture of old and new pages, some of
// them torn. After recovery every page must hold what the transactions that
// finished left in it.
func TestRecoveryAgainstAModel(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	const pages, inFile = 8, 6 // the last two pages are not in the data file yet
	var unfinishedRuns, abortedRuns, tornPages, extendedRuns, crashedRecoveries int
	t.Cleanup(func() { testAfterWrite = nil })

	for iter := 0; iter < 500; iter++ {
		// the history: each page change gets a value that was never used before
		next := byte(10)
		newValue := func() byte { next++; return next }
		cur := make([]byte, pages)
		for p := 0; p < inFile; p++ {
			cur[p] = byte(1 + p)
		}
		base := append([]byte(nil), cur...)
		states := [][]byte{append([]byte(nil), cur...)} // after 0, 1, 2 ... finished transactions

		type version struct {
			idx, page int
			value     byte
		}
		var versions []version // a page can hold this value once recs[idx] is in the log
		var recs []Record

		nTx := 1 + rng.Intn(5)
		for tx := uint64(1); tx <= uint64(nTx); tx++ {
			start := append([]byte(nil), cur...)
			touched := make([]bool, pages)
			for stmt, n := 0, 1+rng.Intn(2); stmt < n; stmt++ {
				for p := 0; p < pages; p++ {
					if rng.Intn(4) != 0 {
						continue
					}
					recs = append(recs, undo(tx, p, cur[p]))
					cur[p] = newValue()
					versions = append(versions, version{len(recs) - 1, p, cur[p]})
					touched[p] = true
				}
			}
			if tx == uint64(nTx) && rng.Intn(2) == 0 {
				break // the crash comes before this transaction ends
			}
			end := commit
			if rng.Intn(5) == 0 {
				end = abort
				copy(cur, start) // an abort puts the pages back
			}
			for p := 0; p < pages; p++ {
				if touched[p] {
					recs = append(recs, redo(tx, p, cur[p]))
				}
			}
			recs = append(recs, end(tx))
			states = append(states, append([]byte(nil), cur...))
		}

		// the log, cut at a random byte
		data, ends := buildLog(t, recs)
		cut := headerSize + rng.Intn(len(data)-headerSize+1)
		whole := 0
		for whole < len(ends) && ends[whole] <= cut {
			whole++
		}
		finished, aborts := 0, 0
		txs, done := map[uint64]bool{}, map[uint64]bool{}
		for _, r := range recs[:whole] {
			txs[r.Tx] = true
			if r.Type == TypeCommit || r.Type == TypeAbort {
				finished++
				done[r.Tx] = true
				if r.Type == TypeAbort {
					aborts++
				}
			}
		}
		want := states[finished]

		// the data file: for every page, any value it could have had by then, and sometimes a torn one
		candidates := make([][]byte, pages)
		inPrefix := make([]bool, pages)
		for p := range candidates {
			candidates[p] = []byte{base[p]}
		}
		for _, v := range versions {
			if v.idx < whole {
				candidates[v.page] = append(candidates[v.page], v.value)
				inPrefix[v.page] = true
			}
		}
		var raw []byte
		for p := 0; p < inFile; p++ {
			img := pageImage(candidates[p][rng.Intn(len(candidates[p]))])
			if inPrefix[p] && rng.Intn(6) == 0 { // a page that was being written when the power went
				if rng.Intn(2) == 0 {
					rng.Read(img[storage.PageSize/2:])
				} else {
					clear(img[:512])
				}
				tornPages++
			}
			raw = append(raw, img...)
		}
		dataPath := filepath.Join(t.TempDir(), "data.db")
		require.NoError(t, os.WriteFile(dataPath, raw, 0o644))
		dm, err := storage.OpenDiskManager(dataPath)
		require.NoError(t, err)
		l := logFromBytes(t, data[:cut])

		var st Stats
		if iter%5 == 0 { // recovery itself crashes once, and is run again
			n := 1 + rng.Intn(4)
			testAfterWrite = func(w int) error {
				if w == n {
					return errors.New("crash in recovery")
				}
				return nil
			}
			if s, err := Recover(dm, l); err != nil {
				crashedRecoveries++
			} else {
				st = s // it had fewer than n pages to write
			}
			testAfterWrite = nil
		}
		if st == (Stats{}) {
			st = mustRecover(t, dm, l)
		}

		for p := 0; p < pages; p++ {
			if p < dm.NumPages() {
				require.Equal(t, want[p], valueOf(t, dm, p), "iteration %d, page %d", iter, p)
			} else {
				require.Equal(t, byte(0), want[p], "iteration %d: page %d does not exist", iter, p)
			}
		}
		require.Equal(t, int64(headerSize), l.Size(), "iteration %d: the log is reset", iter)
		if dm.NumPages() > inFile {
			extendedRuns++
		}
		if len(txs) > len(done) {
			unfinishedRuns++
		}
		if aborts > 0 {
			abortedRuns++
		}
		if st != (Stats{}) { // the numbers are those of the run that finished the job, if it was not a no-op
			require.Equal(t, finished-aborts, st.Committed, "iteration %d", iter)
			require.Equal(t, aborts, st.Aborted, "iteration %d", iter)
			require.Equal(t, len(txs)-len(done), st.Unfinished, "iteration %d", iter)
		}
		require.NoError(t, dm.Close())
	}

	assert.Greater(t, unfinishedRuns, 100, "the test must cut transactions in the middle")
	assert.Greater(t, abortedRuns, 40)
	assert.Greater(t, tornPages, 100)
	assert.Greater(t, extendedRuns, 50)
	assert.Greater(t, crashedRecoveries, 20)
}
