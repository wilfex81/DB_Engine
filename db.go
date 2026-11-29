// Package dbengine is a small SQL database engine in one file. It stores rows
// in pages, finds them with B+ trees, and speaks a subset of SQL.
//
//	db, err := dbengine.Open("my.db")
//	if err != nil { ... }
//	defer db.Close()
//
//	db.Exec("CREATE TABLE people (id INT PRIMARY KEY, name TEXT NOT NULL)")
//	db.Exec("INSERT INTO people VALUES (1, 'Ann'), (2, 'Bob')")
//	res, err := db.Exec("SELECT name FROM people WHERE id = 2")
//	// res.Columns, res.Rows
//
// The engine never prints. A query returns its column names, types, and rows,
// so any front end (a terminal client, a web page) can draw them.
package dbengine

import (
	"errors"
	"fmt"
	"sync"

	"github.com/wilfex81/DB_Engine/internal/buffer"
	"github.com/wilfex81/DB_Engine/internal/catalog"
	"github.com/wilfex81/DB_Engine/internal/query"
	"github.com/wilfex81/DB_Engine/internal/sql"
	"github.com/wilfex81/DB_Engine/internal/storage"
	"github.com/wilfex81/DB_Engine/internal/types"
)

// What a caller needs to read results and errors, under their public names.
type (
	Result       = query.Result
	Column       = query.Column
	Value        = types.Value
	Type         = types.Type
	SyntaxError  = sql.SyntaxError
	BindError    = query.BindError
	RuntimeError = query.RuntimeError
)

const (
	Int   = types.Int
	Float = types.Float
	Bool  = types.Bool
	Text  = types.Text
)

var (
	// ErrUniqueViolation: a statement would put the same key into a unique index twice.
	ErrUniqueViolation = query.ErrUniqueViolation
	// ErrClosed: the database was closed.
	ErrClosed = errors.New("dbengine: the database is closed")
)

type config struct {
	poolFrames int
	autoFlush  bool
}

// Option changes how a database is opened
type Option func(*config)

// WithPoolSize sets how many 4 KiB pages are kept in memory. The default is
// 1024, which is 4 MiB. The least is 8.
func WithPoolSize(frames int) Option { return func(c *config) { c.poolFrames = frames } }

// WithoutAutoFlush stops Exec from writing to disk after every statetment that
// changes something. The data is much faster when pages are evicted, and at
// Close. A bulk load runs much faster this way, and a crash loses more.
func WithoutAutoFlush() Option { return func(c *config) { c.autoFlush = false } }

// DB is an open database file. It is safe for concurrent use: SELECT
// statements run at the same time, and every other statement runs alone
type DB struct {
	mu     sync.RWMutex
	dm     *storage.DiskManager
	pool   *buffer.Pool
	cat    *catalog.Catalog
	cfg    config
	closed bool
}

// Open opens the databse file, or creates it if it does not exist.
func Open(path string, opts ...Option) (*DB, error) {
	cfg := config{poolFrames: 1024, autoFlush: true}
	for _, o := range opts {
		o(&cfg)
	}
	if cfg.poolFrames < 8 {
		return nil, fmt.Errorf("pagedb: a pool of %d pages is too small, the least is 8", cfg.poolFrames)
	}
	dm, err := storage.OpenDiskManager(path)
	if err != nil {
		return nil, err
	}
	pool := buffer.NewPool(dm, cfg.poolFrames)

	var cat *catalog.Catalog
	if dm.NumPages() == 0 {
		cat, err = catalog.Create(pool)
	} else {
		cat, err = catalog.Open(pool)
	}
	if err != nil {
		_ = dm.Close()
		return nil, err
	}
	db := &DB{dm: dm, pool: pool, cat: cat, cfg: cfg}
	if cfg.autoFlush {
		if err := pool.FlushAll(); err != nil {
			_ = dm.Close()
			return nil, err
		}
	}
	return db, nil
}

// Close writes everything to disk and closes the file
func (db *DB) Close() error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.closed {
		return ErrClosed
	}
	db.closed = true
	err := db.pool.FlushAll()
	if cerr := db.dm.Close(); err == nil {
		err = cerr
	}
	return err
}

// Exec runs exactly one SQL statement.
//
// Errors can be a *SyntaxError (the text is not SQL), a *BindError (a name or
// a type is wrong), a *RuntimeError (division by zero, a number that does not
// fit),or ErrUniqueViolation. The first three carry the position in src.
func (db *DB) Exec(src string) (*Result, error) {
	s, err := sql.ParseStatement(src)
	if err != nil {
		return nil, err
	}
	return db.run(s)
}

// ExecScript runs statements separated by semicolons, one after the other. The
// whole script is parsed first, so a syntax error runs nothing. After that it
// stops at the first statement that fails, and returns the result so far and
// an error that means that names the statement.
func (db *DB) ExecScript(src string) ([]*Result, error) {
	stmts, err := sql.ParseScript(src)
	if err != nil {
		return nil, err
	}
	var results []*Result
	for i, s := range stmts {
		res, err := db.run(s)
		if err != nil {
			return results, fmt.Errorf("statement %d: %w", i+1, err)
		}
		results = append(results, res)
	}
	return results, nil
}

// run binds and executes under the right lock.
func (db *DB) run(s sql.Stmt) (*Result, error) {
	_, readOnly := s.(*sql.Select)
	if readOnly {
		db.mu.RLock()
		defer db.mu.RUnlock()
	} else {
		db.mu.Lock()
		defer db.mu.Unlock()
	}
	if db.closed {
		return nil, ErrClosed
	}
	bound, err := query.Bind(query.NewCatalog(db.cat), s)
	if err != nil {
		return nil, err
	}
	res, err := query.Exec(db.cat, bound)

	// A statement that failed half way may still have changed pages, so they
	// are written either way.
	if !readOnly && db.cfg.autoFlush {
		if ferr := db.pool.FlushAll(); ferr != nil && err == nil {
			err = fmt.Errorf("dbengine: the statement ran but could not be written to disk: %w", ferr)
		}
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

// Explain shows how a SELECT would run: which scans, filters and sorts, and
// which index it would use.
func (db *DB) Explain(src string) (string, error) {
	s, err := sql.ParseStatement(src)
	if err != nil {
		return "", err
	}
	if _, ok := s.(*sql.Select); !ok {
		return "", errors.New("dbengine: Explain works on SELECT statements")
	}

	db.mu.RLock()
	defer db.mu.RUnlock()
	if db.closed {
		return "", ErrClosed
	}
	bound, err := query.Bind(query.NewCatalog(db.cat), s)
	if err != nil {
		return "", err
	}
	plan, err := query.PlanSelect(db.cat, bound.(*query.Select))
	if err != nil {
		return "", err
	}
	return query.Explain(plan.Root), nil
}

// TableInfo describes a table, for a front end that lists tables.
type TableInfo struct {
	Name    string
	Columns []ColumnInfo
	Indexes []IndexInfo
}

type ColumnInfo struct {
	Name    string
	Type    Type
	NotNull bool
}

type IndexInfo struct {
	Name   string
	Column string
}

// Table lists every table with its column and indexes, sorted by name.
func (db *DB) Tables() ([]TableInfo, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	if db.closed {
		return nil, ErrClosed
	}
	var out []TableInfo
	for _, name := range db.cat.Tables() {
		t, ok := db.cat.Table(name)
		if !ok {
			continue
		}
		info := TableInfo{Name: t.Name}
		for _, c := range t.Schema.Columns() {
			info.Columns = append(info.Columns, ColumnInfo{Name: c.Name, Type: c.Type, NotNull: c.NotNull})
		}
		for _, ix := range t.Indexes() {
			info.Indexes = append(info.Indexes, IndexInfo{Name: ix.Name, Column: ix.Column})
		}
		out = append(out, info)
	}
	return out, nil
}
