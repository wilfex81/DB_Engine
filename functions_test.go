package dbengine

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServerFunctions(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	s := db.NewSession()
	defer s.Close()
	s.SetClient("wilfex", "mydb", 4242)

	res := mustS(t, s, "SELECT version()")
	assert.Contains(t, res.Rows[0][0].Text(), "PostgreSQL 13.0")

	res = mustS(t, s, "SELECT current_database(), current_schema(), current_user, session_user, pg_backend_pid()")
	assert.Equal(t, []Value{sv("mydb"), sv("public"), sv("wilfex"), sv("wilfex"), iv(4242)}, res.Rows[0])

	res = mustS(t, s, "SELECT pg_catalog.current_setting('server_version'), pg_catalog.version()")
	assert.Equal(t, sv("13.0"), res.Rows[0][0])

	res = mustS(t, s, "SELECT set_config('search_path', 'x', false), current_setting('nope', true)")
	assert.Equal(t, sv("x"), res.Rows[0][0])
	assert.True(t, res.Rows[0][1].IsNull())

	res = mustS(t, s, "SELECT current_user, current_schema()")
	assert.Equal(t, "current_user", res.Columns[0].Name)
	assert.Equal(t, "current_schema", res.Columns[1].Name)

	for sql, want := range map[string]string{
		"SELECT current_setting('nope')": "unrecognized configuration parameter",
		"SELECT version(1)":              "takes no arguments",
		"SELECT current_setting(1)":      "text constant",
		"SELECT set_config('a')":         "three arguments",
	} {
		_, err := s.Exec(sql)
		assert.ErrorContains(t, err, want, sql)
	}

	d, err := s.Describe("SELECT version()", nil)
	require.NoError(t, err)
	require.Len(t, d.Columns, 1)
	assert.Equal(t, Text, d.Columns[0].Type)
}

func TestServerFunctionsInsideBiggerQueries(t *testing.T) {
	db, _ := openTemp(t, WithoutAutoFlush())
	mustExec(t, db, "CREATE TABLE u (id INT PRIMARY KEY, user TEXT)")
	mustExec(t, db, "INSERT INTO u VALUES (1, 'x'), (2, 'y')")

	res := mustExec(t, db, "SELECT user FROM u WHERE id = 1")
	assert.Equal(t, sv("x"), res.Rows[0][0], "a column called user wins over the name")
	res = mustExec(t, db, "SELECT user")
	assert.Equal(t, sv("dbengine"), res.Rows[0][0], "and without a table the name is the user")
	res = mustExec(t, db, "SELECT COUNT(*) FROM u WHERE current_user = 'dbengine'")
	assert.Equal(t, iv(2), res.Rows[0][0])
	res = mustExec(t, db, "SELECT current_database()")
	assert.Equal(t, sv("dbengine"), res.Rows[0][0], "the defaults apply to a plain Exec")
}
