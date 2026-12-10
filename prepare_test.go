package dbengine

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wilfex81/DB_Engine/internal/types"
)

func TestParamCount(t *testing.T) {
	for src, want := range map[string]int{
		"SELECT 1":             0,
		"SELECT $1":            1,
		"SELECT $2, $1":        2,
		"SELECT '$5', 1":       0,
		"SELECT 1 -- $9\n, $3": 3,
		"SELECT $1 + $1":       1,
		"INSERT INTO t VALUES ($1, 'it''s $4', $2)": 2,
	} {
		assert.Equal(t, want, ParamCount(src), src)
	}
}

func TestDescribeInfersParameterTypes(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, name TEXT, score FLOAT, ok BOOL)")
	s := db.NewSession()
	defer s.Close()

	tests := []struct {
		sql    string
		params []Type
		cols   int
	}{
		{"SELECT * FROM t WHERE id = $1", []Type{Int}, 4},
		{"SELECT id FROM t WHERE name = $1 AND score > $2 AND ok = $3", []Type{Text, Float, Bool}, 1},
		{"INSERT INTO t VALUES ($1, $2, $3, $4)", []Type{Int, Text, Float, Bool}, 0},
		{"UPDATE t SET score = $1 WHERE id = $2", []Type{Float, Int}, 0},
		{"DELETE FROM t WHERE id < $1", []Type{Int}, 0},
		{"SELECT id + $1 FROM t", []Type{Int}, 1},
		{"SELECT $1", []Type{Text}, 1},
		{"SELECT id FROM t", nil, 1},
	}
	for _, tc := range tests {
		d, err := s.Describe(tc.sql, nil)
		require.NoError(t, err, tc.sql)
		if tc.params == nil {
			assert.Empty(t, d.Params, tc.sql)
		} else {
			assert.Equal(t, tc.params, d.Params, tc.sql)
		}
		assert.Len(t, d.Columns, tc.cols, tc.sql)
	}

	d, err := s.Describe("SELECT $1", map[int]Type{0: Int})
	require.NoError(t, err)
	assert.Equal(t, []Type{Int}, d.Params, "what the client declared wins")

	_, err = s.Describe("SELECT nope FROM t WHERE id = $1", nil)
	assert.Error(t, err)
	_, err = s.Describe("SELECT * FROM t WHERE id = $1 AND name = $1", nil)
	assert.Error(t, err, "one parameter cannot be INT and TEXT")
}

func TestExecParams(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, name TEXT, score FLOAT)")
	s := db.NewSession()
	defer s.Close()

	res, err := s.ExecParams("INSERT INTO t VALUES ($1, $2, $3)", []Value{iv(1), sv("Ann"), types.NewFloat(2.5)})
	require.NoError(t, err)
	assert.Equal(t, "INSERT 1", res.Tag)
	_, err = s.ExecParams("INSERT INTO t VALUES ($1, $2, $3)", []Value{iv(2), types.Null(Text), types.Null(Float)})
	require.NoError(t, err)

	res, err = s.ExecParams("SELECT name FROM t WHERE id = $1", []Value{iv(1)})
	require.NoError(t, err)
	assert.Equal(t, [][]Value{{sv("Ann")}}, res.Rows)

	plan, err := db.Explain("SELECT name FROM t WHERE id = 1")
	require.NoError(t, err)
	assert.Contains(t, plan, "t_pkey")

	res, err = s.ExecParams("SELECT id FROM t WHERE name = $1", []Value{types.Null(Text)})
	require.NoError(t, err)
	assert.Empty(t, res.Rows, "nothing equals NULL")

	_, err = s.ExecParams("SELECT $2", []Value{iv(1)})
	assert.ErrorContains(t, err, "no parameter $2")
	_, err = s.ExecParams("INSERT INTO t VALUES ($1, $2, $3)", []Value{iv(1), sv("dup"), types.NewFloat(1)})
	assert.ErrorIs(t, err, ErrUniqueViolation)
	_, err = s.ExecParams("SELECT * FROM t WHERE id = $1", []Value{sv("text")})
	assert.Error(t, err, "a TEXT value cannot be compared with an INT column")
	checkAll(t, db)
}

func TestParametersInATransaction(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY)")
	s := db.NewSession()
	defer s.Close()
	mustS(t, s, "BEGIN")
	_, err := s.ExecParams("INSERT INTO t VALUES ($1)", []Value{iv(7)})
	require.NoError(t, err)
	d, err := s.Describe("SELECT id FROM t WHERE id = $1", nil)
	require.NoError(t, err, "describing works while the session holds the database")
	assert.Equal(t, []Type{Int}, d.Params)
	mustS(t, s, "ROLLBACK")
	assert.Equal(t, [][]Value{{iv(0)}}, mustExec(t, db, "SELECT COUNT(*) FROM t").Rows)
}
