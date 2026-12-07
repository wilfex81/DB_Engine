// Package web serves the browser interface: a query console, a storage
// inspector and a view of the B+ trees. It is a thin JSON layer over the
// public API of package dbengine, and all pages comes from one embedded file.
package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	dbengine "github.com/wilfex81/DB_Engine"
)

//go:embed static
var staticFiles embed.FS

const (
	maxBody = 1 << 20 // the largest request body
	maxRows = 2000    // rows of one result that are sent to the browser
)

// Server answers browser requests. It has one session, so a BEGIN sent from
// the page stays open until COMMIT or ROLLBACK, as in the terminal client.
type Server struct {
	db       *dbengine.DB
	mu       sync.Mutex // the session is for one request at a time
	sess     *dbengine.Session
	loopback bool
}

// New makes a server. With loopbackOnly set, requests that do not name
// localhost in their Host header are refused, which stops a web page on
// another site from reaching the database through the user's browser.
func New(db *dbengine.DB, loopbackOnly bool) *Server {
	return &Server{db: db, sess: db.NewSession(), loopback: loopbackOnly}
}

// Close ends the session. A transaction that is still open is rolled back.
func (s *Server) Close() error {
	s.mu.Lock()
	return s.sess.Close()
}

// Handler returns the routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	static, err := fs.Sub(staticFiles, "static")
	if err != nil {
		panic(err)
	}
	mux.Handle("GET /", http.FileServer(http.FS(static)))
	mux.HandleFunc("GET /api/schema", s.handleSchema)
	mux.HandleFunc("GET /api/storage", s.handleStorage)
	mux.HandleFunc("GET /api/page", s.handlePage)
	mux.HandleFunc("GET /api/tree", s.handleTree)
	mux.HandleFunc("POST /api/exec", s.handleExec)
	mux.HandleFunc("POST /api/explain", s.handleExplain)
	mux.HandleFunc("POST /api/checkpoint", s.handleCheckpoint)
	mux.HandleFunc("POST /api/crash", s.handleCrash)

	mux.HandleFunc("POST /api/import/create", s.handleImportCreate)
	mux.HandleFunc("POST /api/import/rows", s.handleImportRows)
	mux.HandleFunc("POST /api/import/drop", s.handleImportDrop)

	return s.guard(mux)
}

func isLocalHost(hostport string) bool {
	h, _, err := net.SplitHostPort(hostport)
	if err != nil {
		h = hostport
	}
	h = strings.Trim(h, "[]")
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.loopback && !isLocalHost(r.Host) {
			writeErr(w, http.StatusForbidden, errors.New("this server answers only to localhost"))
			return
		}
		if r.Method == http.MethodPost {
			if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				writeErr(w, http.StatusUnsupportedMediaType, errors.New("send application/json"))
				return
			}
			if o := r.Header.Get("Origin"); o != "" && o != "http://"+r.Host && o != "https://"+r.Host {
				writeErr(w, http.StatusForbidden, errors.New("cross site request refused"))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("bad request body: %w", err))
		return false
	}
	return true
}

// ---- JSON shapes

type colJSON struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type resultJSON struct {
	Tag       string    `json:"tag"`
	Columns   []colJSON `json:"columns,omitempty"`
	Rows      [][]any   `json:"rows,omitempty"`
	Truncated bool      `json:"truncated,omitempty"`
}

type errorJSON struct {
	Message string `json:"message"`
	Line    int    `json:"line,omitempty"`
	Col     int    `json:"col,omitempty"`
}

type execResponse struct {
	Results []resultJSON `json:"results"`
	Error   *errorJSON   `json:"error,omitempty"`
	InTx    bool         `json:"inTx"`
	Ms      float64      `json:"ms"`
}

// cell turns a value into something JSON and a browser can carry without
// loss: NULL is null, and numbers that float a cannot hold exactly are text.
func cell(v dbengine.Value) any {
	if v.IsNull() {
		return nil
	}
	switch v.Type() {
	case dbengine.Int:
		n := v.Int()
		if n > 1<<53 || n < -(1<<53) {
			return strconv.FormatInt(n, 10)
		}
		return n
	case dbengine.Float:
		f := v.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return strconv.FormatFloat(f, 'g', -1, 64)
		}
		return f
	case dbengine.Bool:
		return v.Bool()
	case dbengine.Text:
		return v.Text()
	}
	return v.String()
}

func toResult(r *dbengine.Result) resultJSON {
	out := resultJSON{Tag: r.Tag}
	if r.Columns == nil {
		return out
	}
	for _, c := range r.Columns {
		out.Columns = append(out.Columns, colJSON{Name: c.Name, Type: c.Type.String()})
	}
	out.Rows = [][]any{}
	for i, row := range r.Rows {
		if i >= maxRows {
			out.Truncated = true
			break
		}
		cells := make([]any, len(row))
		for j, v := range row {
			cells[j] = cell(v)
		}
		out.Rows = append(out.Rows, cells)
	}
	return out
}

func toError(err error) *errorJSON {
	var se *dbengine.SyntaxError
	var be *dbengine.BindError
	var re *dbengine.RuntimeError
	switch {
	case errors.As(err, &se):
		return &errorJSON{Message: se.Msg, Line: se.Pos.Line, Col: se.Pos.Col}
	case errors.As(err, &be):
		return &errorJSON{Message: be.Msg, Line: be.Pos.Line, Col: be.Pos.Col}
	case errors.As(err, &re):
		return &errorJSON{Message: re.Msg, Line: re.Pos.Line, Col: re.Pos.Col}
	}
	return &errorJSON{Message: err.Error()}
}

// ---- handlers

func (s *Server) handleExec(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SQL string `json:"sql"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	start := time.Now()
	results, err := s.sess.ExecScript(req.SQL)
	resp := execResponse{Results: []resultJSON{}, Ms: float64(time.Since(start).Microseconds() / 1000)}
	for _, res := range results {
		resp.Results = append(resp.Results, toResult(res))
	}
	if err != nil {
		resp.Error = toError(err)
	}
	resp.InTx = s.sess.InTransaction()
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleExplain(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SQL string `json:"sql"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	plan, err := s.sess.Explain(req.SQL)
	resp := map[string]any{"plan": plan, "inTx": s.sess.InTransaction()}
	if err != nil {
		resp["error"] = toError(err)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSchema(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tables, err := s.sess.Tables()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	type column struct {
		Name    string `json:"name"`
		Type    string `json:"type"`
		NotNull bool   `json:"notNull"`
	}
	type ix struct {
		Name   string `json:"name"`
		Column string `json:"column"`
	}
	type table struct {
		Name    string   `json:"name"`
		Columns []column `json:"columns"`
		Indexes []ix     `json:"indexes"`
	}
	out := make([]table, 0, len(tables))
	for _, t := range tables {
		jt := table{Name: t.Name, Columns: []column{}, Indexes: []ix{}}
		for _, c := range t.Columns {
			jt.Columns = append(jt.Columns, column{c.Name, c.Type.String(), c.NotNull})
		}
		for _, i := range t.Indexes {
			jt.Indexes = append(jt.Indexes, ix{i.Name, i.Column})
		}
		out = append(out, jt)
	}
	writeJSON(w, http.StatusOK, map[string]any{"tables": out, "inTx": s.sess.InTransaction()})
}

func (s *Server) handleStorage(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	info, err := s.sess.Storage()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handlePage(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseUint(r.URL.Query().Get("id"), 10, 32)
	if err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("id must be a page number"))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.sess.Page(uint32(id))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) handleTree(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := s.sess.Tree(r.URL.Query().Get("index"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (s *Server) handleCheckpoint(w http.ResponseWriter, r *http.Request) {
	var body struct{}
	if !readJSON(w, r, &body) {
		return
	}
	if err := s.db.Checkpoint(); err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// Serve listens on addre until ctx ends, then shuts down and ends the session.
// Messages for the person who started it go to logw.
func Serve(ctx context.Context, db *dbengine.DB, addr string, logw io.Writer) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("web: bad address %q: %w", addr, err)
	}
	ip := net.ParseIP(host)
	loopback := host == "localhost" || (ip != nil && ip.IsLoopback())

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := New(db, loopback)
	httpSrv := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}

	shown := ln.Addr().String()
	fmt.Fprintf(logw, "dbengine web inteface: http://%s\n", shown)
	if !loopback {
		fmt.Fprintln(logw, "warning: this address is not local, and the interface has no login. Anyone who can reach it can read and change the database.")
	}
	fmt.Fprintln(logw, "press Ctrl-C to stop")

	errc := make(chan error, 1)
	go func() { errc <- httpSrv.Serve(ln) }()

	select {
	case err := <-errc:
		_ = srv.Close()
		return err
	case <-ctx.Done():
	}
	shutdonwCTX, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = httpSrv.Shutdown(shutdonwCTX)
	if cerr := srv.Close(); err == nil {
		err = cerr
	}
	return err
}

func (s *Server) handleCrash(w http.ResponseWriter, r *http.Request) {
	var body struct{}
	if !readJSON(w, r, &body) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rep, err := s.sess.CrashPreview()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}
