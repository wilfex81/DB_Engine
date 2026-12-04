package shell

import (
	"bytes"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dbengine "github.com/wilfex81/DB_Engine"
	"github.com/wilfex81/DB_Engine/internal/sql"
	"github.com/wilfex81/DB_Engine/internal/types"
)

func newShell(t *testing.T) (*Shell, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	db, err := dbengine.Open(filepath.Join(t.TempDir(), "s.db"), dbengine.WithoutAutoFlush())
	require.NoError(t, err)
	sess := db.NewSession()
	t.Cleanup(func() { _ = sess.Close() })
	var out, errOut bytes.Buffer
	return New(sess, &out, &errOut), &out, &errOut
}

func feed(sh *Shell, input string) { sh.Run(strings.NewReader(input), false) }

const peopleSetup = "CREATE TABLE people (id INT PRIMARY KEY, name TEXT NOT NULL, age INT);\n" +
	"INSERT INTO people VALUES (1, 'Ann', 30), (2, 'Bob', NULL);\n"

func TestRunsStatementsAndDrawsTables(t *testing.T) {
	sh, out, errOut := newShell(t)
	feed(sh, peopleSetup+"SELECT * FROM people;\n")

	want := "CREATE TABLE\n" +
		"INSERT 2\n" +
		" id | name |  age\n" +
		"----+------+------\n" +
		"  1 | Ann  |   30\n" +
		"  2 | Bob  | NULL\n" +
		"(2 rows)\n"
	assert.Equal(t, want, out.String())
	assert.Empty(t, errOut.String())
}

func TestStatementsGoOverSeveralLines(t *testing.T) {
	sh, out, _ := newShell(t)
	feed(sh, "SELECT\n  1 + 2\n  AS three;\n")
	assert.Equal(t, " three\n-------\n     3\n(1 row)\n", out.String())
}

func TestSemicolonInsideAString(t *testing.T) {
	sh, out, _ := newShell(t)
	feed(sh, "SELECT 'a;\nb';\n") // the first line has a semicolon, but it is inside an open string
	assert.Equal(t, " ?column?\n----------\n a;\\nb\n(1 row)\n", out.String())
}

func TestTwoStatementsOnOneLine(t *testing.T) {
	sh, out, _ := newShell(t)
	feed(sh, "SELECT 1; SELECT 2;\n")
	assert.Equal(t, 2, strings.Count(out.String(), "(1 row)"))
}

func TestInputThatEndsWithoutASemicolonStillRuns(t *testing.T) {
	sh, out, _ := newShell(t)
	feed(sh, "SELECT 7")
	assert.Contains(t, out.String(), "7\n(1 row)")
}

func TestBlankLinesAndCommentsBetweenStatements(t *testing.T) {
	sh, out, errOut := newShell(t)
	feed(sh, "\n-- a comment\n\nSELECT 1;\n-- another\n")
	assert.Contains(t, out.String(), "(1 row)")
	assert.Empty(t, errOut.String())
}

func TestEmptyResultStillHasAHeader(t *testing.T) {
	sh, out, _ := newShell(t)
	feed(sh, peopleSetup)
	out.Reset()
	feed(sh, "SELECT id, name FROM people WHERE id = 99;\n")
	assert.Equal(t, " id | name\n----+------\n(0 rows)\n", out.String())
}

func TestErrorsPointAtTheProblem(t *testing.T) {
	t.Run("a name that does not exist", func(t *testing.T) {
		sh, _, errOut := newShell(t)
		feed(sh, peopleSetup)
		errOut.Reset()
		feed(sh, "SELECT nope FROM people;\n")
		assert.Equal(t, "error: column \"nope\" does not exist\n 1 | SELECT nope FROM people;\n   |        ^\n", errOut.String())
	})

	t.Run("on the second line", func(t *testing.T) {
		sh, _, errOut := newShell(t)
		feed(sh, peopleSetup)
		errOut.Reset()
		feed(sh, "SELECT 1,\n  nope\nFROM people;\n")
		assert.Equal(t, "error: column \"nope\" does not exist\n 2 |   nope\n   |   ^\n", errOut.String())
	})

	t.Run("at run time", func(t *testing.T) {
		sh, _, errOut := newShell(t)
		feed(sh, "SELECT 1 / 0;\n")
		want := "error: division by zero\n 1 | SELECT 1 / 0;\n   | " + strings.Repeat(" ", 9) + "^\n"
		assert.Equal(t, want, errOut.String())
	})

	t.Run("a syntax error", func(t *testing.T) {
		sh, _, errOut := newShell(t)
		feed(sh, "SELEC 1;\n")
		assert.Contains(t, errOut.String(), "error: expected a statement")
		assert.Contains(t, errOut.String(), "\n 1 | SELEC 1;\n   | ^\n")
	})

	t.Run("a tab is one column", func(t *testing.T) {
		sh, _, errOut := newShell(t)
		feed(sh, "SELECT\t@;\n")
		assert.Contains(t, errOut.String(), "\n 1 | SELECT @;\n   | "+strings.Repeat(" ", 7)+"^\n")
	})

	t.Run("an error without a position", func(t *testing.T) {
		sh, _, errOut := newShell(t)
		feed(sh, peopleSetup)
		errOut.Reset()
		feed(sh, "INSERT INTO people VALUES (1, 'again', 1);\n")
		assert.True(t, strings.HasPrefix(errOut.String(), "error: statement 1: query: unique index violation"), errOut.String())
	})

	t.Run("the session goes on", func(t *testing.T) {
		sh, out, errOut := newShell(t)
		feed(sh, "SELECT nope;\nSELECT 1;\n")
		assert.NotEmpty(t, errOut.String())
		assert.Contains(t, out.String(), "(1 row)")
	})
}

func TestLongLinesAreCutAroundTheColumn(t *testing.T) {
	src := strings.Repeat("a", 500)
	text := formatError(src, &sql.SyntaxError{Pos: sql.Pos{Line: 1, Col: 300}, Msg: "x"})
	lines := strings.Split(text, "\n")
	require.Len(t, lines, 3)
	assert.Less(t, len(lines[1]), 130)
	assert.Equal(t, 5+43, strings.Index(lines[2], "^"), "3 dots, then 40 characters before the column")
}

func TestDotCommands(t *testing.T) {
	sh, out, errOut := newShell(t)
	feed(sh, peopleSetup)
	out.Reset()

	feed(sh, ".tables\n")
	assert.Equal(t, "people\n", out.String())

	out.Reset()
	feed(sh, ".schema people\n")
	assert.Equal(t, "CREATE TABLE people (\n  id INT NOT NULL,\n  name TEXT NOT NULL,\n  age INT\n);\n"+
		"CREATE UNIQUE INDEX people_pkey ON people (id);\n", out.String())

	out.Reset()
	feed(sh, ".schema\n")
	assert.Contains(t, out.String(), "CREATE TABLE people")

	out.Reset()
	feed(sh, ".explain SELECT * FROM people WHERE id = 1\n")
	assert.Equal(t, "Project id, name, age\n  IndexScan people using people_pkey (id = 1)\n", out.String())

	out.Reset()
	feed(sh, ".help\n")
	assert.Contains(t, out.String(), ".tables")

	feed(sh, ".schema nosuch\n.foo\n.timer maybe\n.explain\n.read\n")
	assert.Contains(t, errOut.String(), "error: no such table: nosuch\n")
	assert.Contains(t, errOut.String(), "error: unknown command .foo; try .help\n")
	assert.Contains(t, errOut.String(), "usage: .timer on|off")
	assert.Contains(t, errOut.String(), "usage: .explain")
	assert.Contains(t, errOut.String(), "usage: .read")
}

func TestExplainShowsAnErrorWithACaret(t *testing.T) {
	sh, _, errOut := newShell(t)
	feed(sh, ".explain SELECT nope\n")
	assert.Equal(t, "error: column \"nope\" does not exist (the query has no FROM clause)\n 1 | SELECT nope\n   |        ^\n", errOut.String())
}

func TestNoTablesYet(t *testing.T) {
	sh, out, _ := newShell(t)
	feed(sh, ".tables\n")
	assert.Equal(t, "(no tables)\n", out.String())
}

func TestQuitStopsReading(t *testing.T) {
	sh, out, _ := newShell(t)
	feed(sh, ".quit\nSELECT 1;\n")
	assert.Empty(t, out.String())
}

func TestReadCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "script.sql")
	require.NoError(t, os.WriteFile(path, []byte(peopleSetup+"SELECT COUNT_NOT_A_THING FROM people;\n"), 0o644))

	sh, out, errOut := newShell(t)
	feed(sh, ".read "+path+"\n")
	assert.Contains(t, out.String(), "CREATE TABLE")
	assert.Contains(t, out.String(), "INSERT 2")
	assert.Contains(t, errOut.String(), `column "COUNT_NOT_A_THING" does not exist`)
	assert.Contains(t, errOut.String(), "\n 3 | SELECT COUNT_NOT_A_THING FROM people;", "a position in the file")

	feed(sh, ".read /no/such/file.sql\n")
	assert.Contains(t, errOut.String(), "no such file")
}

func TestTimer(t *testing.T) {
	sh, out, _ := newShell(t)
	feed(sh, ".timer on\nSELECT 1;\n")
	assert.Contains(t, out.String(), "Time: ")
	out.Reset()
	feed(sh, ".timer off\nSELECT 1;\n")
	assert.NotContains(t, out.String(), "Time: ")
}

func TestPromptsOnATerminal(t *testing.T) {
	sh, out, _ := newShell(t)
	sh.Run(strings.NewReader("SELECT\n1;\n"), true)

	table := " ?column?\n----------\n" + strings.Repeat(" ", 8) + "1\n(1 row)\n"
	assert.Equal(t, "dbengine> "+"     -> "+table+"dbengine> "+"\n", out.String())
}

func TestRunScriptReportsFailure(t *testing.T) {
	sh, _, errOut := newShell(t)
	assert.True(t, sh.RunScript("SELECT 1"))
	assert.False(t, sh.RunScript("SELECT nope"))
	assert.NotEmpty(t, errOut.String())
}

func TestOneVeryLongLine(t *testing.T) {
	sh, out, errOut := newShell(t)
	var values []string
	for i := 1; i <= 5000; i++ {
		values = append(values, "("+strconv.Itoa(i)+")")
	}
	feed(sh, "CREATE TABLE t (id INT PRIMARY KEY);\nINSERT INTO t VALUES "+strings.Join(values, ", ")+";\nSELECT id FROM t WHERE id = 4999;\n")
	assert.Empty(t, errOut.String())
	assert.Contains(t, out.String(), "INSERT 5000")
	assert.Contains(t, out.String(), "4999\n(1 row)")
}

func TestFormatValue(t *testing.T) {
	tests := []struct {
		v    dbengine.Value
		want string
	}{
		{types.NewInt(42), "42"},
		{types.NewInt(-7), "-7"},
		{types.NewFloat(3), "3.0"},
		{types.NewFloat(0.1), "0.1"},
		{types.NewFloat(-2.5), "-2.5"},
		{types.NewFloat(1e21), "1e+21"},
		{types.NewFloat(math.Copysign(0, -1)), "-0.0"},
		{types.NewBool(true), "true"},
		{types.NewBool(false), "false"},
		{types.NewText("plain"), "plain"},
		{types.NewText("a\nb"), `a\nb`},
		{types.NewText("a\tb\rc"), `a\tb\rc`},
		{types.NewText(`back\slash`), `back\\slash`},
		{types.Null(types.Int), "NULL"},
	}
	for _, tc := range tests {
		assert.Equal(t, tc.want, formatValue(tc.v, "NULL"))
	}
	assert.Equal(t, "-", formatValue(types.Null(types.Text), "-"), "the NULL text can be changed")
}

func TestRenderTable(t *testing.T) {
	cols := []dbengine.Column{
		{Name: "i", Type: dbengine.Int}, {Name: "f", Type: dbengine.Float},
		{Name: "b", Type: dbengine.Bool}, {Name: "t", Type: dbengine.Text},
	}
	rows := [][]dbengine.Value{
		{types.NewInt(1), types.NewFloat(3), types.NewBool(true), types.NewText("x")},
		{types.NewInt(-20), types.NewFloat(2.5), types.NewBool(false), types.NewText("Zoë\tq\n")},
		{types.Null(types.Int), types.Null(types.Float), types.Null(types.Bool), types.Null(types.Text)},
	}
	want := "    i |    f | b     | t\n" +
		"------+------+-------+----------\n" +
		"    1 |  3.0 | true  | x\n" +
		"  -20 |  2.5 | false | Zoë\\tq\\n\n" +
		" NULL | NULL | NULL  | NULL\n" +
		"(3 rows)\n"
	assert.Equal(t, want, renderTable(cols, rows, "NULL"))
}

func TestAggregateInTheShell(t *testing.T) {
	sh, out, _ := newShell(t)
	feed(sh, peopleSetup)
	out.Reset()
	feed(sh, "SELECT COUNT(*) FROM people;\n")
	assert.Equal(t, " count\n-------\n     2\n(1 row)\n", out.String())
}

func TestTransactionsInTheShell(t *testing.T) {
	sh, out, errOut := newShell(t)
	feed(sh, peopleSetup)
	out.Reset()
	feed(sh, "BEGIN;\nDELETE FROM people;\nSELECT COUNT(*) FROM people;\nROLLBACK;\nSELECT COUNT(*) FROM people;\n")
	assert.Empty(t, errOut.String())
	want := "BEGIN\nDELETE 2\n count\n-------\n     0\n(1 row)\nROLLBACK\n count\n-------\n     2\n(1 row)\n"
	assert.Equal(t, want, out.String())
}

func TestPromptShowsAnOpenTransaction(t *testing.T) {
	sh, out, _ := newShell(t)
	sh.Run(strings.NewReader("BEGIN;\nROLLBACK;\n"), true)
	assert.Equal(t, "dbengine> BEGIN\ndbengine*> ROLLBACK\ndbengine> \n", out.String())
}
