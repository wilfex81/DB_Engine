package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dbengine "github.com/wilfex81/DB_Engine"
)

func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	db, err := dbengine.Open(filepath.Join(t.TempDir(), "w.db"), dbengine.WithoutAutoFlush())
	require.NoError(t, err)
	srv := New(db, true)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		_ = srv.Close()
		_ = db.Close()
	})
	return ts
}

func decode(t *testing.T, res *http.Response) map[string]any {
	t.Helper()
	defer res.Body.Close()
	var out map[string]any
	require.NoError(t, json.NewDecoder(res.Body).Decode(&out))
	return out
}

func post(t *testing.T, ts *httptest.Server, path string, body any) map[string]any {
	t.Helper()
	b, err := json.Marshal(body)
	require.NoError(t, err)
	res, err := http.Post(ts.URL+path, "application/json", bytes.NewReader(b))
	require.NoError(t, err)
	return decode(t, res)
}

func get(t *testing.T, ts *httptest.Server, path string) (int, map[string]any) {
	t.Helper()
	res, err := http.Get(ts.URL + path)
	require.NoError(t, err)
	return res.StatusCode, decode(t, res)
}

func exec(t *testing.T, ts *httptest.Server, sql string) map[string]any {
	return post(t, ts, "/api/exec", map[string]string{"sql": sql})
}

func TestExecReturnsRowsAndColumns(t *testing.T) {
	ts := newTestServer(t)
	out := exec(t, ts, "CREATE TABLE p (id INT PRIMARY KEY, name TEXT, score FLOAT); INSERT INTO p VALUES (1, 'Ann', 2.5), (2, NULL, 3); SELECT id, name, score FROM p ORDER BY id")
	assert.Nil(t, out["error"])
	results := out["results"].([]any)
	require.Len(t, results, 3)
	sel := results[2].(map[string]any)
	assert.Equal(t, "SELECT 2", sel["tag"])
	cols := sel["columns"].([]any)
	assert.Equal(t, map[string]any{"name": "score", "type": "FLOAT"}, cols[2])
	rows := sel["rows"].([]any)
	assert.Equal(t, []any{float64(1), "Ann", 2.5}, rows[0])
	assert.Equal(t, []any{float64(2), nil, float64(3)}, rows[1])
}

func TestExecErrorsCarryAPosition(t *testing.T) {
	ts := newTestServer(t)
	out := exec(t, ts, "SELECT 1;\nSELECT nope")
	errObj := out["error"].(map[string]any)
	assert.Contains(t, errObj["message"], "nope")
	assert.Equal(t, float64(2), errObj["line"])
	assert.Equal(t, float64(8), errObj["col"])
	assert.Len(t, out["results"].([]any), 1, "the statement before the error still gave its result")
}

func TestTransactionStaysOpenBetweenRequests(t *testing.T) {
	ts := newTestServer(t)
	exec(t, ts, "CREATE TABLE q (id INT PRIMARY KEY)")
	assert.Equal(t, true, exec(t, ts, "BEGIN")["inTx"])
	exec(t, ts, "INSERT INTO q VALUES (1), (2)")

	// the inspector must work while the transaction holds the database
	status, st := get(t, ts, "/api/storage")
	assert.Equal(t, 200, status)
	assert.NotEmpty(t, st["pages"])
	status, tree := get(t, ts, "/api/tree?index=q_pkey")
	assert.Equal(t, 200, status)
	assert.Equal(t, float64(2), tree["keys"])
	_, schema := get(t, ts, "/api/schema")
	assert.Equal(t, true, schema["inTx"])

	status, _ = func() (int, map[string]any) {
		res, err := http.Post(ts.URL+"/api/checkpoint", "application/json", bytes.NewReader([]byte("{}")))
		require.NoError(t, err)
		return res.StatusCode, decode(t, res)
	}()
	assert.Equal(t, http.StatusConflict, status, "a checkpoint needs the transaction to end")

	assert.Equal(t, false, exec(t, ts, "ROLLBACK")["inTx"])
	res := exec(t, ts, "SELECT COUNT(*) FROM q")
	assert.Equal(t, []any{float64(0)}, res["results"].([]any)[0].(map[string]any)["rows"].([]any)[0])
}

func TestPageAndExplainEndpoints(t *testing.T) {
	ts := newTestServer(t)
	exec(t, ts, "CREATE TABLE p (id INT PRIMARY KEY, name TEXT); INSERT INTO p VALUES (1, 'Ann')")

	out := post(t, ts, "/api/explain", map[string]string{"sql": "SELECT * FROM p WHERE id = 1"})
	assert.Contains(t, out["plan"], "IndexScan p using p_pkey")
	out = post(t, ts, "/api/explain", map[string]string{"sql": "SELECT nope FROM p"})
	assert.NotNil(t, out["error"])

	status, page := get(t, ts, "/api/page?id=0")
	assert.Equal(t, 200, status)
	assert.Equal(t, "heap", page["kind"])
	assert.Equal(t, "catalog", page["owner"])
	status, _ = get(t, ts, "/api/page?id=99999")
	assert.Equal(t, 400, status)
	status, _ = get(t, ts, "/api/page?id=x")
	assert.Equal(t, 400, status)
	status, _ = get(t, ts, "/api/tree?index=nope")
	assert.Equal(t, 400, status)
}

func TestTheCheckpointButton(t *testing.T) {
	ts := newTestServer(t)
	exec(t, ts, "CREATE TABLE p (id INT PRIMARY KEY)")
	out := post(t, ts, "/api/checkpoint", map[string]any{})
	assert.Equal(t, true, out["ok"])
	_, st := get(t, ts, "/api/storage")
	assert.Equal(t, float64(8), st["logBytes"], "the log is only its header after a checkpoint")
}

func TestTheGuard(t *testing.T) {
	ts := newTestServer(t)

	req, _ := http.NewRequest("GET", ts.URL+"/api/schema", nil)
	req.Host = "evil.example"
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, res.StatusCode, "another host name is refused")
	res.Body.Close()

	res, err = http.Post(ts.URL+"/api/exec", "text/plain", bytes.NewReader([]byte(`{"sql":"SELECT 1"}`)))
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnsupportedMediaType, res.StatusCode, "a form post cannot reach it")
	res.Body.Close()

	req, _ = http.NewRequest("POST", ts.URL+"/api/exec", bytes.NewReader([]byte(`{"sql":"SELECT 1"}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://evil.example")
	res, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, res.StatusCode, "a page from another site is refused")
	res.Body.Close()
}

func TestTheIndexPageIsServed(t *testing.T) {
	ts := newTestServer(t)
	res, err := http.Get(ts.URL + "/")
	require.NoError(t, err)
	defer res.Body.Close()
	assert.Equal(t, 200, res.StatusCode)
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(res.Body)
	assert.Contains(t, buf.String(), "<title>dbengine</title>")
}

func TestLargeIntegersStayExact(t *testing.T) {
	ts := newTestServer(t)
	out := exec(t, ts, "SELECT 9007199254740993, 5")
	row := out["results"].([]any)[0].(map[string]any)["rows"].([]any)[0].([]any)
	assert.Equal(t, "9007199254740993", row[0], "a browser number would round it")
	assert.Equal(t, float64(5), row[1])
}

func TestCrashEndpoint(t *testing.T) {
	ts := newTestServer(t)
	exec(t, ts, "CREATE TABLE p (id INT PRIMARY KEY); INSERT INTO p VALUES (1), (2)")
	exec(t, ts, "BEGIN")
	exec(t, ts, "INSERT INTO p VALUES (3)")

	out := post(t, ts, "/api/crash", map[string]any{})
	assert.Nil(t, out["error"])
	rec := out["recovery"].(map[string]any)
	assert.Equal(t, float64(1), rec["unfinished"])
	tables := out["tables"].([]any)
	assert.Equal(t, map[string]any{"name": "p", "live": float64(3), "recovered": float64(2)}, tables[0])

	assert.Equal(t, false, exec(t, ts, "ROLLBACK")["inTx"])
}
