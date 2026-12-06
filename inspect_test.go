package dbengine

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInspectStorageAndTree(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	mustExec(t, db, "CREATE TABLE p (id INT PRIMARY KEY, name TEXT)")
	var values []string
	for i := 1; i <= 600; i++ {
		values = append(values, fmt.Sprintf("(%d, 'name %d')", i, i))
	}
	mustExec(t, db, "INSERT INTO p VALUES "+strings.Join(values, ", "))

	info, err := db.Storage()
	require.NoError(t, err)
	assert.Equal(t, info.TotalPages, len(info.Pages))
	assert.Greater(t, info.LogBytes, int64(8))
	assert.NotEmpty(t, info.Frames)

	kinds := map[string]int{}
	rows, dirty := 0, 0
	var heapPage, leafPage uint32
	for _, p := range info.Pages {
		assert.Empty(t, p.Error, "page %d", p.ID)
		kinds[p.Kind]++
		if p.Dirty {
			dirty++
		}
		switch {
		case p.Kind == "heap" && p.Owner == "table p":
			rows += p.Entries
			heapPage = p.ID
		case p.Kind == "leaf":
			leafPage = p.ID
		case p.Kind == "heap":
			assert.Equal(t, "catalog", p.Owner)
		}
	}
	assert.Equal(t, 600, rows, "the heap pages of the table hold every row")
	assert.Greater(t, kinds["heap"], 2)
	assert.Equal(t, 1, kinds["meta"])
	assert.GreaterOrEqual(t, kinds["leaf"], 3, "600 keys do not fit in one leaf of 291")
	assert.Equal(t, 1, kinds["internal"])
	assert.Greater(t, dirty, 0, "nothing was checkpointed, so pages are changed")

	tree, err := db.Tree("p_pkey")
	require.NoError(t, err)
	assert.True(t, tree.Valid, tree.Problem)
	assert.Equal(t, 600, tree.Keys)
	assert.Equal(t, 2, tree.Height)
	assert.Equal(t, "p", tree.Table)
	leafKeys := 0
	for _, n := range tree.Nodes {
		if n.Leaf {
			leafKeys += n.Count
		}
	}
	assert.Equal(t, 600, leafKeys)
	assert.Equal(t, 0, tree.Nodes[0].Level)
	assert.False(t, tree.Nodes[0].Leaf)

	_, err = db.Tree("nope")
	assert.Error(t, err)

	heap, err := db.Page(heapPage)
	require.NoError(t, err)
	assert.NotEmpty(t, heap.Slots)
	assert.NotEmpty(t, heap.Slots[0].Preview)
	assert.NotEmpty(t, heap.Head)

	leaf, err := db.Page(leafPage)
	require.NoError(t, err)
	require.NotNil(t, leaf.Node)
	assert.Len(t, leaf.Node.Keys, leaf.Node.Count)
	assert.Len(t, leaf.Node.RIDs, leaf.Node.Count)

	_, err = db.Page(uint32(info.TotalPages))
	assert.Error(t, err)
}

func TestInspectWhileATransactionIsOpen(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	s := db.NewSession()
	defer s.Close()
	mustS(t, s, "CREATE TABLE q (id INT PRIMARY KEY)")
	mustS(t, s, "BEGIN")
	mustS(t, s, "INSERT INTO q VALUES (1), (2), (3)")

	// the session holds the database, and must still be able to look at it
	info, err := s.Storage()
	require.NoError(t, err)
	assert.NotEmpty(t, info.Pages)
	tree, err := s.Tree("q_pkey")
	require.NoError(t, err)
	assert.Equal(t, 3, tree.Keys)
	_, err = s.Page(0)
	require.NoError(t, err)
	mustS(t, s, "ROLLBACK")

	tree, err = db.Tree("q_pkey")
	require.NoError(t, err)
	assert.Equal(t, 0, tree.Keys)
}
