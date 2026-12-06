package dbengine

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCrashPreviewShowsWhatRecoveryDoes(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, v TEXT)")
	mustExec(t, db, "INSERT INTO t VALUES (1, 'a'), (2, 'b')") // committed, and only the log has it

	rep, err := db.CrashPreview()
	require.NoError(t, err)
	assert.Empty(t, rep.Error)
	assert.GreaterOrEqual(t, rep.Recovery.Committed, 2)
	assert.Equal(t, 0, rep.Recovery.Unfinished)
	assert.Greater(t, rep.PagesChanged, 0)
	assert.Greater(t, rep.LogRecords, 0)
	require.Len(t, rep.Tables, 1)
	assert.Equal(t, CrashTable{Name: "t", Live: 2, Recovered: 2}, rep.Tables[0])

	s := db.NewSession()
	defer s.Close()
	mustS(t, s, "BEGIN")
	mustS(t, s, "INSERT INTO t VALUES (3, 'c')")

	rep, err = s.CrashPreview() // works while the session holds the database
	require.NoError(t, err)
	assert.Equal(t, 1, rep.Recovery.Unfinished)
	assert.Greater(t, rep.Recovery.Undone, 0)
	assert.Equal(t, CrashTable{Name: "t", Live: 3, Recovered: 2}, rep.Tables[0], "the open transaction would be lost")
	last := rep.Transactions[len(rep.Transactions)-1]
	assert.Equal(t, "unfinished", last.Outcome)

	mustS(t, s, "ROLLBACK")
	assert.Equal(t, [][]Value{{iv(2)}}, mustExec(t, db, "SELECT COUNT(*) FROM t").Rows, "the preview changed nothing")
	checkAll(t, db)
}

func TestCrashPreviewOfADatabaseThatWasCheckpointed(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY)")
	require.NoError(t, db.Checkpoint())

	rep, err := db.CrashPreview()
	require.NoError(t, err)
	assert.Equal(t, RecoveryInfo{}, rep.Recovery, "file and log agree")
	assert.Equal(t, 0, rep.LogRecords)
	assert.Equal(t, 0, rep.PagesChanged)
}
