package table

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wilfex81/DB_Engine/internal/buffer/buffertest"
)

// Whatever the heap does to a page, the log must have been told first, with
// the page as it was. This runs inserts that make new pages, updates that
// grow rows and move them, and deletes, and compares the data file before and
// after.
func TestEveryChangedHeapPageIsAnnouncedFirst(t *testing.T) {
	e := newEnv(t, 16)
	name := strings.Repeat("x", 60)
	var rids []RID
	for i := int64(0); i < 200; i++ {
		rids = append(rids, mustInsert(t, e.h, row(i, name)))
	}
	require.NoError(t, e.pool.FlushAll())
	before := buffertest.DiskPages(t, e.path)

	rec := &buffertest.Recorder{}
	e.pool.SetWAL(rec)

	for i := int64(200); i < 300; i++ { // more rows: new pages
		rids = append(rids, mustInsert(t, e.h, row(i, name)))
	}
	for i := 0; i < 300; i += 3 { // bigger rows: the full pages make some of them move
		moved, err := e.h.Update(rids[i], row(int64(i), strings.Repeat("y", 400)))
		require.NoError(t, err)
		rids[i] = moved
	}
	for i := 1; i < 300; i += 7 {
		require.NoError(t, e.h.Delete(rids[i]))
	}
	require.NoError(t, e.pool.FlushAll())
	after := buffertest.DiskPages(t, e.path)

	changed := rec.CheckChangedPages(t, before, after)
	assert.Greater(t, changed, 10, "the test must really change many pages")
	assert.Greater(t, len(after), len(before), "including new ones")

	calls := rec.TotalCalls()
	scanAll(t, e.h)
	_, err := e.h.Get(rids[0])
	require.NoError(t, err)
	assert.Equal(t, calls, rec.TotalCalls(), "reading announces nothing")
}
