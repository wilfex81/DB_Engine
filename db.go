// Package dbengine is a small SQL database engine in one file plus a log. It
// stores rows in pages, finds them with B+ trees, and speaks a subset of SQL.
//
//	db, err := dbengine.Open("my.db") // also uses my.db.wal
//	if err != nil { ... }
//	defer db.Close()
//
//	db.Exec("CREATE TABLE people (id INT PRIMARY KEY, name TEXT NOT NULL)")
//	db.Exec("INSERT INTO people VALUES (1, 'Ann'), (2, 'Bob')")
//	res, err := db.Exec("SELECT name FROM people WHERE id = 2")
//
// Every statement is atomic and durable when it returns. For several
// statements in one transaction, use a Session.
//
// The engine never prints. A query returns its column names, types and rows,
// so any front end can draw them.
package dbengine

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"

	"github.com/wilfex81/DB_Engine/internal/buffer"
	"github.com/wilfex81/DB_Engine/internal/catalog"
	"github.com/wilfex81/DB_Engine/internal/query"
	"github.com/wilfex81/DB_Engine/internal/sql"
	"github.com/wilfex81/DB_Engine/internal/storage"
	"github.com/wilfex81/DB_Engine/internal/txn"
	"github.com/wilfex81/DB_Engine/internal/types"
	"github.com/wilfex81/DB_Engine/internal/wal"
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
	// ErrFailed: a write to the log or the file failed in a way that cannot be
	// taken back. Close the database and open it again: recovery puts it right.
	ErrFailed = errors.New("dbengine: the database has failed and must be closed and opened again")
	// ErrLocked : another process, or another open handle, using the database
	ErrLocked = errors.New("the database is in use by another process or another open handle")
)

type config struct {
	poolFrames      int
	noSync          bool
	checkpointBytes int64
}

// Option changes how a database is opened.
type Option func(*config)

// WithPoolSize sets how many 4 KiB pages are kept in memory. The default is
// 1024, which is 4 MiB. The least is 8.
func WithPoolSize(frames int) Option { return func(c *config) { c.poolFrames = frames } }

// WithoutAutoFlush stops the log from being synced to disk at every commit.
// Commits are then much faster, and a crash can lose the last few of them. It
// can never damage the database: recovery still brings it to a state that
// holds some prefix of the finished transactions.
func WithoutAutoFlush() Option { return func(c *config) { c.noSync = true } }

// WithCheckpointSize sets how large the log may grow before the dirty pages
// are written to the data file and the log is emptied. The default is 4 MiB.
func WithCheckpointSize(bytes int64) Option { return func(c *config) { c.checkpointBytes = bytes } }

func walPath(path string) string { return path + ".wal" }

// DB is an open database. It is safe for concurrent use: SELECT statements
// run at the same time, and every other statement runs alone. A session that
// has a transaction open holds the whole database until it ends.
type DB struct {
	mu   sync.RWMutex
	path string
	lock *os.File // holds the lock on path + ".lock" while the database is open
	dm   *storage.DiskManager
	log  *wal.Log
	pool *buffer.Pool
	mgr  *txn.Manager
	cat  *catalog.Catalog

	closed  bool
	broken  error // the first failure that left the memory state in doubt
	ckptErr error // a checkpoint that failed after a commit, reported by Close

	openTx    atomic.Int32 // sessions that hold a transaction
	recovered wal.Stats    // what recovery did when the database was opened
}

// Open opens the database file, or creates it if it does not exist. It runs
// recovery from the log first, so a database that was killed is repaired here.
func Open(path string, opts ...Option) (*DB, error) {
	cfg := config{poolFrames: 1024, checkpointBytes: 4 << 20}
	for _, o := range opts {
		o(&cfg)
	}
	if cfg.poolFrames < 8 {
		return nil, fmt.Errorf("dbengine: a pool of %d pages is too small, the least is 8", cfg.poolFrames)
	}

	lock, err := lockFile(path + ".lock")
	if err != nil {
		return nil, fmt.Errorf("dbengine: cannot open %s: %w", path, err)
	}

	// A partial page at the end of the file can only be an extension that a
	// crash cut short, so it is cut off.
	dm, err := storage.OpenDiskManager(path, storage.TruncatePartialPage())
	if err != nil {
		unlockFile(lock)
		return nil, err
	}
	var logOpts []wal.Option
	if cfg.noSync {
		logOpts = append(logOpts, wal.WithoutSync())
	}
	lg, err := wal.Open(walPath(path), logOpts...)
	if err != nil {
		_ = dm.Close()
		unlockFile(lock)
		return nil, err
	}
	closeFiles := func() { _ = lg.Close(); _ = dm.Close(); unlockFile(lock) }

	stats, err := wal.Recover(dm, lg)
	if err != nil {
		closeFiles()
		return nil, fmt.Errorf("dbengine: recovery failed: %w", err)
	}

	pool := buffer.NewPool(dm, cfg.poolFrames)
	mgr := txn.NewManager(pool, lg, txn.WithCheckpointSize(cfg.checkpointBytes))
	db := &DB{path: path, lock: lock, dm: dm, log: lg, pool: pool, mgr: mgr, recovered: stats}
	if err := db.loadCatalog(); err != nil {
		mgr.Close()
		closeFiles()
		return nil, err
	}
	if err := mgr.Checkpoint(); err != nil {
		mgr.Close()
		closeFiles()
		return nil, err
	}
	return db, nil
}

// loadCatalog makes the catalog from the pages, in a transaction of its own:
// creating one, or removing the rows that a crash left behind, writes pages.
func (db *DB) loadCatalog() error {
	tx, err := db.mgr.Begin()
	if err != nil {
		return err
	}
	var cat *catalog.Catalog
	if db.dm.NumPages() == 0 {
		cat, err = catalog.Create(db.pool)
	} else {
		cat, err = catalog.Open(db.pool)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	db.cat = cat
	return nil
}

// usable reports why the database cannot run a statement, if it cannot. The
// caller holds the lock.
func (db *DB) usable() error {
	if db.closed {
		return ErrClosed
	}
	if db.broken != nil {
		return fmt.Errorf("%w: %v", ErrFailed, db.broken)
	}
	return nil
}

// afterCommit empties the log when it has grown too long. The commit that
// came before is already safe, so a failing checkpoint is kept for Close.
func (db *DB) afterCommit() {
	if db.broken != nil {
		return
	}
	if err := db.mgr.MaybeCheckpoint(); err != nil && db.ckptErr == nil {
		db.ckptErr = err
	}
}

// Checkpoint writes every changed page to the data file and empties the log.
// It happens by itself when the log is long, and at Close.
func (db *DB) Checkpoint() error {
	if db.openTx.Load() > 0 {
		return ErrTransactionOpen
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.usable(); err != nil {
		return err
	}
	return db.mgr.Checkpoint()
}

// Close writes everything to the data file, empties the log, and closes both.
// It refuses while a session still has a transaction open.
func (db *DB) Close() error {
	if db.openTx.Load() > 0 {
		return ErrTransactionOpen
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.closed {
		return ErrClosed
	}
	db.closed = true

	var errs []error
	if db.broken == nil { // after a failure the log stays as it is, for recovery
		if err := db.mgr.Checkpoint(); err != nil {
			errs = append(errs, err)
		}
	}
	db.mgr.Close()
	errs = append(errs, db.log.Close(), db.dm.Close())
	unlockFile(db.lock)
	if db.ckptErr != nil {
		errs = append(errs, db.ckptErr)
	}
	return errors.Join(errs...)
}

// Exec runs exactly one SQL statement as a transaction of its own.
//
// Errors can be a *SyntaxError (the text is not SQL), a *BindError (a name or
// a type is wrong), a *RuntimeError (division by zero, a number that does not
// fit), or ErrUniqueViolation. The first three carry the position in src.
// BEGIN, COMMIT and ROLLBACK are refused here: they need a Session.
func (db *DB) Exec(src string) (*Result, error) {
	s, err := sql.ParseStatement(src)
	if err != nil {
		return nil, err
	}
	if isTxnControl(s) {
		return nil, ErrNeedSession
	}
	return (&Session{db: db}).run(s, nil)
}

// ExecScript runs statements separated by semicolons, in a session of its
// own, so BEGIN and COMMIT work inside it. The whole script is parsed first,
// so a syntax error runs nothing. After that it stops at the first statement
// that fails, and returns the results so far and an error that names the
// statement. A transaction that is still open at the end is rolled back.
func (db *DB) ExecScript(src string) ([]*Result, error) {
	stmts, err := sql.ParseScript(src)
	if err != nil {
		return nil, err
	}
	s := db.NewSession()
	results, err := s.runAll(stmts)
	if s.InTransaction() {
		cerr := s.Close()
		if err == nil {
			err = errors.New("dbengine: the script ended with a transaction still open, so it was rolled back")
		}
		if cerr != nil {
			err = fmt.Errorf("%w (and the rollback failed: %v)", err, cerr)
		}
	}
	return results, err
}

func isTxnControl(s sql.Stmt) bool {
	switch s.(type) {
	case *sql.Begin, *sql.Commit, *sql.Rollback:
		return true
	}
	return false
}

// runAuto runs one statement outside any session transaction.
func (db *DB) runAuto(st sql.Stmt, params *query.Params) (*Result, error) {
	if _, ok := st.(*sql.Select); ok {
		return db.runSelect(st, params)
	}

	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.usable(); err != nil {
		return nil, err
	}
	bound, err := query.BindParams(query.NewCatalog(db.cat), st, params)
	if err != nil {
		return nil, err
	}

	tx, err := db.mgr.Begin()
	if err != nil {
		return nil, err
	}
	if err = tx.BeginStatement(); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	res, err := query.Exec(db.cat, bound)
	if err == nil {
		if err = tx.Commit(); err != nil {
			err = fmt.Errorf("dbengine: the commit failed: %w", err)
		}
	}
	if err != nil {
		// The statement may have changed pages. Put them all back, and
		// rebuild what the catalog holds in memory from the restored pages.
		if rerr := tx.Rollback(); rerr != nil {
			db.broken = rerr
			return nil, fmt.Errorf("%w (and the rollback failed: %v)", err, rerr)
		}
		if lerr := db.loadCatalog(); lerr != nil {
			db.broken = lerr
			return nil, fmt.Errorf("%w (and the catalog could not be rebuilt: %v)", err, lerr)
		}
		return nil, err
	}
	db.afterCommit()
	return res, nil
}

func (db *DB) runSelect(st sql.Stmt, params *query.Params) (*Result, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	if err := db.usable(); err != nil {
		return nil, err
	}
	bound, err := query.BindParams(query.NewCatalog(db.cat), st, params)
	if err != nil {
		return nil, err
	}
	return query.Exec(db.cat, bound)
}

// Explain shows how a SELECT would run: which scans, joins, filters and
// sorts, and which index it would use.
func (db *DB) Explain(src string) (string, error) {
	sel, err := parseSelect(src)
	if err != nil {
		return "", err
	}
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.explainLocked(sel)
}

func parseSelect(src string) (*sql.Select, error) {
	s, err := sql.ParseStatement(src)
	if err != nil {
		return nil, err
	}
	sel, ok := s.(*sql.Select)
	if !ok {
		return nil, errors.New("dbengine: Explain works on SELECT statements")
	}
	return sel, nil
}

func (db *DB) explainLocked(sel *sql.Select) (string, error) {
	if err := db.usable(); err != nil {
		return "", err
	}
	bound, err := query.Bind(query.NewCatalog(db.cat), sel)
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

// Tables lists every table with its columns and indexes, sorted by name.
func (db *DB) Tables() ([]TableInfo, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.tablesLocked()
}

func (db *DB) tablesLocked() ([]TableInfo, error) {
	if err := db.usable(); err != nil {
		return nil, err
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
