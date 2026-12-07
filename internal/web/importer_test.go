package web

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImportCreateRowsAndDrop(t *testing.T) {
	ts := newTestServer(t)
	cols := []map[string]any{
		{"name": "id", "type": "INT", "primaryKey": true},
		{"name": "name", "type": "TEXT"},
		{"name": "score", "type": "FLOAT"},
		{"name": "active", "type": "BOOL"},
	}
	plain := []map[string]any{
		{"name": "id", "type": "INT"}, {"name": "name", "type": "TEXT"},
		{"name": "score", "type": "FLOAT"}, {"name": "active", "type": "BOOL"},
	}
	out := post(t, ts, "/api/import/create", map[string]any{"table": "people", "columns": cols})
	require.Equal(t, true, out["ok"], out)

	rows := [][]any{{"1", "O'Brien", "2.5", "true"}, {"2", nil, "3", nil}, {"3", "two\nlines", "-1.25", "FALSE"}}
	out = post(t, ts, "/api/import/rows", map[string]any{"table": "people", "columns": plain, "rows": rows})
	require.Equal(t, true, out["ok"], out)
	assert.Equal(t, float64(3), out["rows"])

	res := exec(t, ts, "SELECT id, name, score, active FROM people ORDER BY id")
	got := res["results"].([]any)[0].(map[string]any)["rows"].([]any)
	assert.Equal(t, []any{float64(1), "O'Brien", 2.5, true}, got[0])
	assert.Equal(t, []any{float64(2), nil, float64(3), nil}, got[1])
	assert.Equal(t, []any{float64(3), "two\nlines", -1.25, false}, got[2])

	out = post(t, ts, "/api/import/drop", map[string]any{"table": "people"})
	assert.Equal(t, true, out["ok"])
	out = exec(t, ts, "SELECT * FROM people")
	assert.NotNil(t, out["error"], "the table is gone")
}

func TestImportReportsTheBadCell(t *testing.T) {
	ts := newTestServer(t)
	cols := []map[string]any{{"name": "id", "type": "INT"}, {"name": "score", "type": "FLOAT"}}
	post(t, ts, "/api/import/create", map[string]any{"table": "t", "columns": cols})

	out := post(t, ts, "/api/import/rows", map[string]any{"table": "t", "columns": cols,
		"rows": [][]any{{"1", "1.5"}, {"2", "abc"}}})
	e := out["error"].(map[string]any)
	assert.Equal(t, float64(2), e["row"])
	assert.Equal(t, "score", e["column"])
	res := exec(t, ts, "SELECT COUNT(*) FROM t")
	assert.Equal(t, []any{float64(0)}, res["results"].([]any)[0].(map[string]any)["rows"].([]any)[0], "a bad batch inserts nothing")
}

func TestImportRefusesBadNamesAndOpenTransactions(t *testing.T) {
	ts := newTestServer(t)
	cols := []map[string]any{{"name": "id", "type": "INT"}}

	out := post(t, ts, "/api/import/create", map[string]any{"table": "bad name; DROP TABLE x", "columns": cols})
	assert.NotNil(t, out["error"])
	out = post(t, ts, "/api/import/create", map[string]any{"table": "t", "columns": []map[string]any{{"name": "a", "type": "INT"}, {"name": "A", "type": "INT"}}})
	assert.NotNil(t, out["error"], "names are case insensitive, so these are the same")

	exec(t, ts, "BEGIN")
	out = post(t, ts, "/api/import/create", map[string]any{"table": "t", "columns": cols})
	assert.Contains(t, out["error"].(map[string]any)["message"], "transaction")
	exec(t, ts, "ROLLBACK")
	out = post(t, ts, "/api/import/create", map[string]any{"table": "t", "columns": cols})
	assert.Equal(t, true, out["ok"])
}

func TestImportRejectsADuplicateKeyInALaterBatch(t *testing.T) {
	ts := newTestServer(t)
	cols := []map[string]any{{"name": "id", "type": "INT", "primaryKey": true}}
	plain := []map[string]any{{"name": "id", "type": "INT"}}
	post(t, ts, "/api/import/create", map[string]any{"table": "k", "columns": cols})
	out := post(t, ts, "/api/import/rows", map[string]any{"table": "k", "columns": plain, "rows": [][]any{{"1"}, {"2"}}})
	require.Equal(t, true, out["ok"])
	out = post(t, ts, "/api/import/rows", map[string]any{"table": "k", "columns": plain, "rows": [][]any{{"3"}, {"2"}}})
	assert.NotNil(t, out["error"])
}
