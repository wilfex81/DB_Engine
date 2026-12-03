package index

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wilfex81/DB_Engine/internal/buffer/buffertest"
)

// The same check for the tree: inserts that split nodes at every level, and
// deletes.
func TestEveryChangedTreePageIsAnnouncedFirst(t *testing.T) {
	e := newTreeEnv(t, 16, WithNodeSizes(3, 3))
	for _, k := range shuffled(300) {
		mustInsert(t, e.tr, k)
	}
	require.NoError(t, e.pool.FlushAll())
	before := buffertest.DiskPages(t, e.path)

	rec := &buffertest.Recorder{}
	e.pool.SetWAL(rec)

	for k := int64(300); k < 600; k++ {
		mustInsert(t, e.tr, k)
	}
	for k := int64(0); k < 600; k += 4 {
		require.NoError(t, e.tr.Delete(k))
	}
	require.NoError(t, e.pool.FlushAll())
	after := buffertest.DiskPages(t, e.path)

	changed := rec.CheckChangedPages(t, before, after)
	assert.Greater(t, changed, 20)
	assert.Greater(t, len(after), len(before))

	calls := rec.TotalCalls()
	mustFind(t, e.tr, 5)
	_, err := e.tr.Verify()
	require.NoError(t, err)
	assert.Equal(t, calls, rec.TotalCalls(), "reading announces nothing")
}
