package sql

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQualifiedFunctionCall(t *testing.T) {
	s, err := ParseStatement("SELECT pg_catalog.version()")
	require.NoError(t, err)
	assert.Contains(t, s.String(), "version()")
	assert.NotContains(t, s.String(), "pg_catalog", "the schema is dropped, so the printed form parses back the same")

	_, err = ParseStatement("SELECT other.version()")
	assert.ErrorContains(t, err, "not supported")

	_, err = ParseStatement("SELECT t.a FROM t")
	require.NoError(t, err, "a column of a table is unaffected")
}
