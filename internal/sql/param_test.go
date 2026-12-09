package sql

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseParameters(t *testing.T) {
	s, err := ParseStatement("SELECT a FROM t WHERE b = $1 AND c > $12")
	require.NoError(t, err)
	assert.Contains(t, s.String(), "$1")
	assert.Contains(t, s.String(), "$12")

	again, err := ParseStatement(s.String())
	require.NoError(t, err, "the printed form parses back")
	assert.Equal(t, s.String(), again.String())

	_, err = ParseStatement("INSERT INTO t VALUES ($1, $2, 'a$3')")
	require.NoError(t, err)
}

func TestParameterErrors(t *testing.T) {
	for src, want := range map[string]string{
		"SELECT $":                     "after $",
		"SELECT $x":                    "after $",
		"SELECT $0":                    "not a valid parameter number",
		"SELECT $70000":                "not a valid parameter number",
		"SELECT $99999999999999999999": "not a valid parameter number",
	} {
		_, err := ParseStatement(src)
		assert.ErrorContains(t, err, want, src)
	}
}
