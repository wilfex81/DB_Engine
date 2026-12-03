package buffer

import (
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wilfex81/DB_Engine/internal/buffer/buffertest"
	"github.com/wilfex81/DB_Engine/internal/storage"
)

func TestFetchForUpdateAnnouncesThePage(t *testing.T) {
	bp, _, _ := newPool(t, 4)
	rec := &buffertest.Recorder{}
	bp.SetWAL(rec)

	id, p, err := bp.NewPage()
	require.NoError(t, err)
	assert.Equal(t, 1, rec.CallsFor(id), "a new page is announced, as the empty page it is")
	first, _ := rec.First(id)
	assert.Equal(t, buffertest.EmptyPage(), first)
	_, err = p.Insert([]byte("hello"))
	require.NoError(t, err)
	require.NoError(t, bp.Unpin(id, true))

	p, err = bp.FetchForUpdate(id)
	require.NoError(t, err)
	assert.Equal(t, 2, rec.CallsFor(id))
	assert.NotEqual(t, buffertest.EmptyPage(), rec.Images[id][1], "the second copy is the page with its tuple")
	assert.Equal(t, rec.Images[id][1], append([]byte(nil), p[:]...), "and it is the page as it was when it was announced")
	require.NoError(t, bp.Unpin(id, false))
}

func TestAPlainFetchAnnouncesNothing(t *testing.T) {
	bp, _, _ := newPool(t, 4)
	id := addPage(t, bp, []byte("x"))
	rec := &buffertest.Recorder{}
	bp.SetWAL(rec)

	_ = read(t, bp, id)
	_, err := bp.Fetch(id)
	require.NoError(t, err)
	require.NoError(t, bp.Unpin(id, false))
	assert.Equal(t, 0, rec.TotalCalls())
}

func TestAPageIsNotWrittenBeforeTheLogIsSafe(t *testing.T) {
	bp, dm, _ := newPool(t, 4)
	id := addPage(t, bp, []byte("old"))
	require.NoError(t, bp.FlushAll())

	rec := &buffertest.Recorder{}
	var onDisk []byte
	rec.OnFlush = func(uint64) {
		var p storage.Page
		require.NoError(t, dm.ReadPage(id, &p))
		b, err := p.Get(0)
		require.NoError(t, err)
		onDisk = append([]byte(nil), b...)
	}
	bp.SetWAL(rec)

	p, err := bp.FetchForUpdate(id)
	require.NoError(t, err)
	require.NoError(t, p.Update(0, []byte("new")))
	require.NoError(t, bp.Unpin(id, true))
	require.NoError(t, bp.Flush(id))

	assert.Equal(t, []uint64{100}, rec.Flushes, "the log was made safe up to the saved copy")
	assert.Equal(t, []byte("old"), onDisk, "and the data file still had the old page at that moment")
	var after storage.Page
	require.NoError(t, dm.ReadPage(id, &after))
	b, err := after.Get(0)
	require.NoError(t, err)
	assert.Equal(t, []byte("new"), b, "and then the page was written")
}

func TestAnEvictedPageWaitsForTheLog(t *testing.T) {
	bp, dm, _ := newPool(t, 1)
	rec := &buffertest.Recorder{}
	bp.SetWAL(rec)

	first, p, err := bp.NewPage()
	require.NoError(t, err)
	_, err = p.Insert([]byte("first"))
	require.NoError(t, err)
	require.NoError(t, bp.Unpin(first, true))
	assert.Empty(t, rec.Flushes)

	rec.OnFlush = func(uint64) {
		var onDisk storage.Page
		require.NoError(t, dm.ReadPage(first, &onDisk))
		assert.Equal(t, 0, onDisk.SlotCount(), "the log is flushed first: the page on disk is still the empty one")
	}
	_, _, err = bp.NewPage() // needs the only frame, so the first page is written out
	require.NoError(t, err)
	assert.Equal(t, []uint64{100}, rec.Flushes)

	var onDisk storage.Page
	require.NoError(t, dm.ReadPage(first, &onDisk))
	assert.Equal(t, 1, onDisk.SlotCount(), "and then it was written")
}

func TestAChangeThatWasNotAnnouncedIsRefused(t *testing.T) {
	bp, _, _ := newPool(t, 4)
	id := addPage(t, bp, []byte("x"))
	bp.SetWAL(&buffertest.Recorder{})

	p, err := bp.Fetch(id) // a plain fetch: the log is not told
	require.NoError(t, err)
	require.NoError(t, p.Update(0, []byte("y")))
	assert.ErrorIs(t, bp.Unpin(id, true), ErrNotLogged)
	assert.Zero(t, resident(bp)[id].Pins, "the pin was still given back")
	assert.True(t, resident(bp)[id].Dirty, "and the change is not hidden")

	p, err = bp.FetchForUpdate(id)
	require.NoError(t, err)
	require.NoError(t, p.Update(0, []byte("z")))
	assert.NoError(t, bp.Unpin(id, true))

	bp.SetWAL(nil) // with no log, nothing is checked
	p, err = bp.Fetch(id)
	require.NoError(t, err)
	require.NoError(t, p.Update(0, []byte("w")))
	assert.NoError(t, bp.Unpin(id, true))
}

func TestWhenTheLogRefusesNothingStaysPinned(t *testing.T) {
	bp, _, _ := newPool(t, 2)
	id := addPage(t, bp, []byte("x"))
	rec := &buffertest.Recorder{FailBefore: errors.New("the log is full")}
	bp.SetWAL(rec)

	_, err := bp.FetchForUpdate(id)
	assert.ErrorContains(t, err, "the log is full")
	assert.Zero(t, resident(bp)[id].Pins)

	_, _, err = bp.NewPage()
	assert.ErrorContains(t, err, "the log is full")
	for _, fi := range bp.Frames() {
		assert.Zero(t, fi.Pins)
	}

	rec.FailBefore = nil // and the pool works again
	_, _, err = bp.NewPage()
	require.NoError(t, err)
}

func TestWhenTheLogCannotBeFlushedThePageStaysInMemory(t *testing.T) {
	bp, dm, _ := newPool(t, 2)
	id := addPage(t, bp, []byte("old"))
	require.NoError(t, bp.FlushAll())
	rec := &buffertest.Recorder{}
	bp.SetWAL(rec)

	p, err := bp.FetchForUpdate(id)
	require.NoError(t, err)
	require.NoError(t, p.Update(0, []byte("new")))
	require.NoError(t, bp.Unpin(id, true))

	rec.FailFlush = errors.New("disk full")
	assert.ErrorContains(t, bp.Flush(id), "disk full")
	var onDisk storage.Page
	require.NoError(t, dm.ReadPage(id, &onDisk))
	b, _ := onDisk.Get(0)
	assert.Equal(t, []byte("old"), b, "the page was not written")
	assert.True(t, resident(bp)[id].Dirty, "and it is still dirty")

	rec.FailFlush = nil
	require.NoError(t, bp.Flush(id))
	require.NoError(t, dm.ReadPage(id, &onDisk))
	b, _ = onDisk.Get(0)
	assert.Equal(t, []byte("new"), b)
}

func TestAFrameRemembersItsLogRecordUntilItIsFlushed(t *testing.T) {
	bp, _, _ := newPool(t, 4)
	id := addPage(t, bp, []byte("x"))
	bp.SetWAL(&buffertest.Recorder{})

	p, err := bp.FetchForUpdate(id)
	require.NoError(t, err)
	require.NoError(t, p.Update(0, []byte("y")))
	assert.Equal(t, uint64(100), resident(bp)[id].LSN)

	require.NoError(t, bp.FlushAll()) // flushed while pinned: its writer is not done, so the LSN stays
	assert.Equal(t, uint64(100), resident(bp)[id].LSN)
	require.NoError(t, bp.Unpin(id, true), "and the change can still be released")
	require.NoError(t, bp.Flush(id))
	assert.Zero(t, resident(bp)[id].LSN, "an unpinned page that was written has nothing to wait for")
}

func TestRestore(t *testing.T) {
	bp, dm, _ := newPool(t, 4)
	id := addPage(t, bp, []byte("old"))
	require.NoError(t, bp.FlushAll())
	rec := &buffertest.Recorder{}
	bp.SetWAL(rec)

	p, err := bp.FetchForUpdate(id)
	require.NoError(t, err)
	require.NoError(t, p.Update(0, []byte("new")))
	require.NoError(t, bp.Unpin(id, true))
	saved, ok := rec.First(id)
	require.True(t, ok)

	calls := rec.TotalCalls()
	require.NoError(t, bp.Restore(id, saved))
	assert.Equal(t, calls, rec.TotalCalls(), "a restore is not announced: the page was saved when it first changed")
	assert.Equal(t, []byte("old"), read(t, bp, id))
	assert.Zero(t, resident(bp)[id].Pins)
	assert.True(t, resident(bp)[id].Dirty)

	require.NoError(t, bp.FlushAll())
	var onDisk storage.Page
	require.NoError(t, dm.ReadPage(id, &onDisk))
	b, _ := onDisk.Get(0)
	assert.Equal(t, []byte("old"), b)

	assert.Error(t, bp.Restore(id, saved[:100]), "an image must be a whole page")
	assert.Zero(t, resident(bp)[id].Pins)
	assert.Error(t, bp.Restore(999, saved), "and the page must exist")
}

// run with -race
func TestConcurrentUpdatesWithALog(t *testing.T) {
	const workers, rounds = 8, 200
	bp, _, _ := newPool(t, workers)
	var ids []storage.PageID
	for i := 0; i < workers; i++ {
		ids = append(ids, addPage(t, bp, enc(0)))
	}
	rec := &buffertest.Recorder{}
	bp.SetWAL(rec)

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id storage.PageID) {
			defer wg.Done()
			for i := 1; i <= rounds; i++ {
				p, err := bp.FetchForUpdate(id)
				if !assert.NoError(t, err) {
					return
				}
				assert.NoError(t, p.Update(0, enc(uint64(i))))
				assert.NoError(t, bp.Unpin(id, true))
			}
		}(ids[w])
	}
	wg.Wait()

	for _, id := range ids {
		assert.Equal(t, rounds, rec.CallsFor(id))
	}
	require.NoError(t, bp.FlushAll())
}
