package wal

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wilfex81/DB_Engine/internal/storage"
)

func openLog(tb testing.TB, path string, opts ...Option) *Log {
	tb.Helper()
	l, err := Open(path, opts...)
	require.NoError(tb, err)
	return l
}

func scanAll(tb testing.TB, l *Log) ([]Record, []LSN) {
	tb.Helper()
	var recs []Record
	var lsns []LSN
	require.NoError(tb, l.Scan(func(lsn LSN, r Record) error {
		recs = append(recs, r)
		lsns = append(lsns, lsn)
		return nil
	}))
	return recs, lsns
}

// sameRecords compares two lists, treating nil and empty as equal.
func sameRecords(tb testing.TB, want, got []Record, msg string, args ...any) {
	tb.Helper()
	require.Len(tb, got, len(want), msg, args)
	for i := range want {
		require.Equal(tb, want[i], got[i], msg, args)
	}
}

// buildLog writes records to a new log and returns the bytes of the file and
// the end offset of each record.
func buildLog(tb testing.TB, recs []Record) (data []byte, ends []int) {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "build.log")
	l := openLog(tb, path)
	for _, r := range recs {
		lsn, err := l.Append(r)
		require.NoError(tb, err)
		ends = append(ends, int(lsn))
	}
	require.NoError(tb, l.Close())
	data, err := os.ReadFile(path)
	require.NoError(tb, err)
	return data, ends
}

func TestAppendAndScan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.log")
	l := openLog(t, path)
	recs := []Record{
		{Type: TypeUndo, Tx: 1, Page: 4, Image: img(1)},
		{Type: TypeUndo, Tx: 1, Page: 5, Image: img(2)},
		{Type: TypeRedo, Tx: 1, Page: 4, Image: img(3)},
		{Type: TypeRedo, Tx: 1, Page: 5, Image: img(4)},
		{Type: TypeCommit, Tx: 1},
	}
	var lsns []LSN
	for _, r := range recs {
		lsn, err := l.Append(r)
		require.NoError(t, err)
		lsns = append(lsns, lsn)
	}

	assert.Equal(t, LSN(l.Size()), lsns[len(lsns)-1], "the LSN of a record is the end of it")
	assert.Equal(t, LSN(headerSize+recs[0].encodedSize()), lsns[0])
	got, gotLSNs := scanAll(t, l)
	sameRecords(t, recs, got, "scan")
	assert.Equal(t, lsns, gotLSNs)

	require.NoError(t, l.Close())
	st, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, int64(lsns[len(lsns)-1]), st.Size())

	l2 := openLog(t, path) // the records survive a reopen
	defer l2.Close()
	got, gotLSNs = scanAll(t, l2)
	sameRecords(t, recs, got, "after reopen")
	assert.Equal(t, lsns, gotLSNs)
}

func TestFlushTo(t *testing.T) {
	l := openLog(t, filepath.Join(t.TempDir(), "w.log"))
	defer l.Close()
	assert.Equal(t, LSN(headerSize), l.SyncedLSN())

	first, err := l.Append(Record{Type: TypeCommit, Tx: 1})
	require.NoError(t, err)
	assert.Equal(t, LSN(headerSize), l.SyncedLSN(), "appending does not sync")
	require.NoError(t, l.FlushTo(first))
	assert.Equal(t, first, l.SyncedLSN())

	second, err := l.Append(Record{Type: TypeCommit, Tx: 2})
	require.NoError(t, err)
	require.NoError(t, l.FlushTo(first), "an older position is already safe")
	assert.Equal(t, first, l.SyncedLSN())
	require.NoError(t, l.Sync())
	assert.Equal(t, second, l.SyncedLSN())
}

func TestWithoutSyncStillKeepsCount(t *testing.T) {
	l := openLog(t, filepath.Join(t.TempDir(), "w.log"), WithoutSync())
	defer l.Close()
	lsn, err := l.Append(Record{Type: TypeCommit, Tx: 1})
	require.NoError(t, err)
	require.NoError(t, l.Sync())
	assert.Equal(t, lsn, l.SyncedLSN())
}

func TestAppendHook(t *testing.T) {
	l := openLog(t, filepath.Join(t.TempDir(), "w.log"))
	defer l.Close()
	var seen []Type
	var lsns []LSN
	l.SetAppendHook(func(r Record, lsn LSN) {
		seen = append(seen, r.Type)
		lsns = append(lsns, lsn)
	})
	a, _ := l.Append(Record{Type: TypeUndo, Tx: 1, Image: img(1)})
	b, _ := l.Append(Record{Type: TypeCommit, Tx: 1})
	assert.Equal(t, []Type{TypeUndo, TypeCommit}, seen)
	assert.Equal(t, []LSN{a, b}, lsns)
}

func TestAppendRejectsBadRecords(t *testing.T) {
	l := openLog(t, filepath.Join(t.TempDir(), "w.log"))
	defer l.Close()
	for _, r := range []Record{
		{Type: TypeUndo, Tx: 1},
		{Type: TypeRedo, Tx: 1, Image: make([]byte, 100)},
		{Type: TypeCommit, Tx: 1, Image: img(1)},
		{Type: 0},
		{Type: 9},
	} {
		_, err := l.Append(r)
		assert.Error(t, err, "%+v", r.Type)
	}
	assert.Equal(t, int64(headerSize), l.Size(), "nothing was written")
}

func TestReset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.log")
	l := openLog(t, path)
	defer l.Close()
	_, err := l.Append(Record{Type: TypeUndo, Tx: 1, Image: img(1)})
	require.NoError(t, err)
	require.NoError(t, l.Reset())

	got, _ := scanAll(t, l)
	assert.Empty(t, got)
	assert.Equal(t, int64(headerSize), l.Size())
	st, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, int64(headerSize), st.Size())

	_, err = l.Append(Record{Type: TypeCommit, Tx: 2})
	require.NoError(t, err)
	got, _ = scanAll(t, l)
	sameRecords(t, []Record{{Type: TypeCommit, Tx: 2}}, got, "after reset")
}

func TestClosedLog(t *testing.T) {
	l := openLog(t, filepath.Join(t.TempDir(), "w.log"))
	require.NoError(t, l.Close())
	_, err := l.Append(Record{Type: TypeCommit, Tx: 1})
	assert.ErrorIs(t, err, ErrClosed)
	assert.ErrorIs(t, l.Sync(), ErrClosed)
	assert.ErrorIs(t, l.FlushTo(100), ErrClosed)
	assert.ErrorIs(t, l.Scan(func(LSN, Record) error { return nil }), ErrClosed)
	assert.ErrorIs(t, l.Reset(), ErrClosed)
	assert.ErrorIs(t, l.Close(), ErrClosed)
}

func TestOpenChecksTheHeader(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, b, 0o644))
		return p
	}

	_, err := Open(write("foreign", []byte("this is some other file entirely")))
	assert.ErrorIs(t, err, ErrCorrupt)
	_, err = Open(write("short-foreign", []byte("XY")))
	assert.ErrorIs(t, err, ErrCorrupt, "a short file that is not the start of a header is not ours")

	l, err := Open(write("short-ours", []byte("PGW"))) // cut off while the header was written
	require.NoError(t, err)
	assert.Equal(t, int64(headerSize), l.Size())
	require.NoError(t, l.Close())

	newer := append([]byte("PGWL"), 9, 0, 0, 0)
	_, err = Open(write("newer", newer))
	assert.ErrorIs(t, err, ErrCorrupt)
	assert.ErrorContains(t, err, "version 9")

	st, err := os.Stat(filepath.Join(dir, "foreign"))
	require.NoError(t, err)
	assert.Equal(t, int64(len("this is some other file entirely")), st.Size(), "a file that is not a log is left alone")
}

// A crash can cut the log anywhere. Whatever the cut, the log must open, hold
// the records that are whole, drop the rest from the file, and take new records.
func TestEveryCutOfTheLogIsHandled(t *testing.T) {
	recs := []Record{
		{Type: TypeUndo, Tx: 1, Page: 3, Image: img(1)},
		{Type: TypeRedo, Tx: 1, Page: 3, Image: img(2)},
		{Type: TypeCommit, Tx: 1},
	}
	data, ends := buildLog(t, recs)

	cuts := map[int]bool{len(data): true}
	starts := append([]int{headerSize}, ends[:len(ends)-1]...)
	for i := range recs {
		for d := 0; d <= 30; d++ {
			cuts[starts[i]+d] = true
			cuts[ends[i]-d] = true
		}
	}
	for off := 0; off <= headerSize+1; off++ {
		cuts[off] = true
	}
	for off := 0; off < len(data); off += 251 {
		cuts[off] = true
	}

	dir := t.TempDir()
	p := filepath.Join(dir, "cut.log")
	extra := Record{Type: TypeAbort, Tx: 9}
	for cut := range cuts {
		if cut < 0 || cut > len(data) {
			continue
		}
		require.NoError(t, os.WriteFile(p, data[:cut], 0o644))
		l, err := Open(p)
		require.NoError(t, err, "cut at %d", cut)

		whole := 0
		for whole < len(ends) && ends[whole] <= cut {
			whole++
		}
		wantSize := headerSize
		if whole > 0 {
			wantSize = ends[whole-1]
		}
		got, _ := scanAll(t, l)
		sameRecords(t, recs[:whole], got, "cut at %d", cut)
		require.Equal(t, int64(wantSize), l.Size(), "cut at %d", cut)
		st, err := os.Stat(p)
		require.NoError(t, err)
		require.Equal(t, int64(wantSize), st.Size(), "the torn record must be removed from the file (cut at %d)", cut)

		_, err = l.Append(extra)
		require.NoError(t, err)
		got, _ = scanAll(t, l)
		sameRecords(t, append(append([]Record(nil), recs[:whole]...), extra), got, "after an append (cut at %d)", cut)
		require.NoError(t, l.Close())
	}
}

// A flipped bit anywhere in a record must end the log at the record before it.
func TestEveryDamagedBitIsDetected(t *testing.T) {
	recs := []Record{
		{Type: TypeCommit, Tx: 1},
		{Type: TypeUndo, Tx: 2, Page: 1, Image: img(7)},
		{Type: TypeCommit, Tx: 2},
	}
	data, ends := buildLog(t, recs)
	p := filepath.Join(t.TempDir(), "flip.log")

	check := func(off, bit int) {
		damaged := append([]byte(nil), data...)
		damaged[off] ^= 1 << bit
		require.NoError(t, os.WriteFile(p, damaged, 0o644))
		l, err := Open(p)
		require.NoError(t, err, "bit %d of byte %d", bit, off)
		defer l.Close()

		hit := 0 // the record that contains the byte
		for off >= ends[hit] {
			hit++
		}
		got, _ := scanAll(t, l)
		sameRecords(t, recs[:hit], got, "bit %d of byte %d", bit, off)
	}
	for off := headerSize; off < ends[0]; off++ { // the whole of the first record
		for bit := 0; bit < 8; bit++ {
			check(off, bit)
		}
	}
	for off := ends[0]; off < ends[0]+21; off++ { // the frame and the fixed part of the second
		for bit := 0; bit < 8; bit++ {
			check(off, bit)
		}
	}
	for off := ends[0]; off < ends[1]; off += 331 { // and a sample of its image
		check(off, 3)
	}
	check(ends[1]-1, 7)
	for off := ends[1]; off < ends[2]; off++ { // the whole of the last record
		for bit := 0; bit < 8; bit++ {
			check(off, bit)
		}
	}
}

func TestDamagedHeaderIsRefused(t *testing.T) {
	data, _ := buildLog(t, []Record{{Type: TypeCommit, Tx: 1}})
	p := filepath.Join(t.TempDir(), "hdr.log")
	for off := 0; off < headerSize; off++ {
		for bit := 0; bit < 8; bit++ {
			damaged := append([]byte(nil), data...)
			damaged[off] ^= 1 << bit
			require.NoError(t, os.WriteFile(p, damaged, 0o644))
			_, err := Open(p)
			require.ErrorIs(t, err, ErrCorrupt, "bit %d of byte %d", bit, off)
		}
	}
}

// run with -race
func TestConcurrentAppend(t *testing.T) {
	l := openLog(t, filepath.Join(t.TempDir(), "w.log"), WithoutSync())
	defer l.Close()

	const workers, each = 8, 100
	var mu sync.Mutex
	returned := map[LSN]uint64{}
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(w)))
			for i := 0; i < each; i++ {
				tx := uint64(w*1000 + i)
				r := Record{Type: TypeCommit, Tx: tx}
				if rng.Intn(10) == 0 {
					r = Record{Type: TypeUndo, Tx: tx, Page: storage.PageID(i), Image: img(byte(w))}
				}
				lsn, err := l.Append(r)
				if !assert.NoError(t, err) {
					return
				}
				mu.Lock()
				returned[lsn] = tx
				mu.Unlock()
			}
		}(w)
	}
	wg.Wait()

	recs, lsns := scanAll(t, l)
	require.Len(t, recs, workers*each)
	for i, lsn := range lsns {
		if i > 0 {
			require.Greater(t, lsn, lsns[i-1])
		}
		require.Equal(t, returned[lsn], recs[i].Tx, "the record that Append gave this LSN to")
	}
}

// The properties: scanning never panics, the records that it finds encode back
// to exactly the bytes they came from, and the valid part scans to the same
// thing again. Run it for real with:
//
//	go test -fuzz=FuzzScan -fuzztime=20s -fuzzminimizetime=0 ./internal/wal/
func FuzzScan(f *testing.F) {
	good := header()
	for _, r := range []Record{
		{Type: TypeUndo, Tx: 1, Page: 2, Image: img(9)}, {Type: TypeRedo, Tx: 1, Page: 2, Image: img(8)}, {Type: TypeCommit, Tx: 1},
	} {
		good = r.appendTo(good)
	}
	f.Add(good[headerSize:])
	f.Add([]byte{})
	f.Add([]byte{0xff, 0xff, 0xff, 0xff})
	f.Add(good[headerSize : len(good)-3])

	f.Fuzz(func(t *testing.T, tail []byte) {
		data := append(header(), tail...)
		entries, end := scanBytes(data)
		require.GreaterOrEqual(t, end, headerSize)
		require.LessOrEqual(t, end, len(data))

		again := make([]byte, 0)
		for _, e := range entries {
			require.NoError(t, e.rec.validate())
			again = e.rec.appendTo(again)
		}
		require.Equal(t, data[headerSize:end], again)

		entries2, end2 := scanBytes(data[:end])
		require.Equal(t, end, end2)
		require.Len(t, entries2, len(entries))
	})
}

func TestFormatOfTheFileHeaderInErrors(t *testing.T) {
	_, err := Open(filepath.Join(t.TempDir(), "x.log"))
	require.NoError(t, err)
	assert.Equal(t, "wal: corrupt log", ErrCorrupt.Error())
	_ = fmt.Sprint()
}
