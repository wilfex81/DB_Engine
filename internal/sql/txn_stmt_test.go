package sql

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseTransactionStatements(t *testing.T) {
	tests := []struct{ src, want string }{
		{"BEGIN", "BEGIN"}, {"begin;", "BEGIN"}, {"Begin Transaction", "BEGIN"}, {"BEGIN WORK;", "BEGIN"},
		{"COMMIT", "COMMIT"}, {"commit work", "COMMIT"},
		{"ROLLBACK", "ROLLBACK"}, {"rollback transaction;", "ROLLBACK"},
	}
	for _, tc := range tests {
		t.Run(tc.src, func(t *testing.T) {
			s, err := ParseStatement(tc.src)
			require.NoError(t, err)
			assert.Equal(t, tc.want, s.String())
		})
	}
}

func TestTransactionStatementsInAScript(t *testing.T) {
	stmts, err := ParseScript("BEGIN;\nINSERT INTO t VALUES (1);\nCOMMIT;\nROLLBACK")
	require.NoError(t, err)
	require.Len(t, stmts, 4)
	assert.IsType(t, &Begin{}, stmts[0])
	assert.IsType(t, &Commit{}, stmts[2])
	assert.IsType(t, &Rollback{}, stmts[3])
	assert.Equal(t, 3, stmts[2].Start().Line)
}

func TestTransactionWordsAreNotReserved(t *testing.T) {
	_, err := ParseStatement("SELECT begin, commit, rollback FROM t")
	require.NoError(t, err)
	_, err = ParseStatement("CREATE TABLE t (begin INT, work TEXT)")
	require.NoError(t, err)
}

func TestTransactionStatementErrors(t *testing.T) {
	for _, src := range []string{"BEGIN x", "BEGIN TRANSACTION WORK", "COMMIT 1", "ROLLBACK ROLLBACK"} {
		_, err := ParseStatement(src)
		assert.ErrorContains(t, err, "after the statement", src)
	}
}
