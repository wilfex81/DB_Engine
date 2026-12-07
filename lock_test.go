package dbengine

import (
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestASecondOpenIsRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no file lock on this system")
	}
	path := filepath.Join(t.TempDir(), "l.db")
	db, err := Open(path, WithoutAutoFlush())
	require.NoError(t, err)

	_, err = Open(path)
	assert.ErrorIs(t, err, ErrLocked)

	require.NoError(t, db.Close())
	db2, err := Open(path)
	require.NoError(t, err, "the lock is gone after Close")
	require.NoError(t, db2.Close())
}
