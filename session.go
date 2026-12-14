package dbengine

import (
	"errors"
	"fmt"
	"os"

	"github.com/wilfex81/DB_Engine/internal/catalog"
	"github.com/wilfex81/DB_Engine/internal/query"
	"github.com/wilfex81/DB_Engine/internal/sql"
	"github.com/wilfex81/DB_Engine/internal/txn"
)

var (
	// ErrNoTransaction: COMMIT or ROLLBACK with no transaction open.
	ErrNoTransaction = errors.New("dbengine: no transaction is open")
	// ErrInTransaction: BEGIN while a transaction is open.
	ErrInTransaction = errors.New("dbengine: a transaction is alredy open")
	// ErrNeedSession: BEGIN,COMMIT, and ROLLBACK were sent to DB.Exec
	ErrNeedSession = errors.New("dbengine: BEGIN, COMMIT and ROLLBACK need a session: use DB.NewSession or DB.ExecScript")
	// ErrTransactionOpen: Close or Checkpoint was called while a session has a transaction open
	ErrTransactionOpen = errors.New("dbengine: a session still has a transaction open")
	// ErrSessionClosed : the session was closed
	ErrSessionClosed = errors.New("dbengine: the session is closed")
)

// Session runs a statement one after another, and lets BEGIN, COMMIT and
// ROLLBACK group them. A session is for one goroutine at a time.
//
// Transactions are serial: BEGIN waits until no other statement is running,
// and from there unitl COMMIT or ROLLBACK the session holds the whole database,
// so every other session and every DB.Exec waits. Outside a transaction each
// statement of a session is a transaction of its own.
//
// A statement that fails inside a transaction is taken back, and only it: the
// transaction stays open. Close rolls back a transaction that is still open.
type Session struct {
	db             *DB
	tx             *txn.Tx // the open transaction, or nill. While it is set, the session holds db.mu
	closed         bool
	user, database string // who the session belongs to, for current_user and current_database()
	pid            int
}

// SetClient says who the session belongs to. It decides what the current_user,
// current_database() and pg_backend_pid() answer.
func (s *Session) SetClient(user, database string, pid int) {
	s.user, s.database, s.pid = user, database, pid
}

func (s *Session) env() *query.Env {
	user, database, pid := s.user, s.database, s.pid
	if user == "" {
		user = "dbengine"
	}
	if database == "" {
		database = "dbengine"
	}
	if pid == 0 {
		pid = os.Getpid()
	}
	return &query.Env{Version: VersionString(), Database: database, User: user, Schema: "public", PID: pid, Settings: ServerSettings}
}

// NewSession makes a session on the database.
func (db *DB) NewSession() *Session { return &Session{db: db} }

// InTransaction reports whether BEGIN has been run and not yet ended.
func (s *Session) InTransaction() bool { return s.tx != nil }

// Exec runs exactly one statement.
func (s *Session) Exec(src string) (*Result, error) {
	st, err := sql.ParseStatement(src)
	if err != nil {
		return nil, err
	}
	return s.run(st, nil)
}

// ExecScript runs statements separated by semicolons. The whole script is
// parsed first. It stops at the first statement that fails and returns the
// results so far, and an error that names the statement. A transaction that
// the script opens stays open, if the script does not end it.
func (s *Session) ExecScript(src string) ([]*Result, error) {
	stmts, err := sql.ParseScript(src)
	if err != nil {
		return nil, err
	}
	return s.runAll(stmts)
}

// Explain is DB.Explain, for a session that may hold a transaction.
func (s *Session) Explain(src string) (string, error) {
	sel, err := parseSelect(src)
	if err != nil {
		return "", err
	}
	if s.tx != nil {
		return s.db.explainLocked(sel)
	}
	s.db.mu.RLock()
	defer s.db.mu.RUnlock()
	return s.db.explainLocked(sel)
}

// Table is DB.Tables, for a session that may hold a transaction.
func (s *Session) Tables() ([]TableInfo, error) {
	if s.tx != nil {
		return s.db.tablesLocked()
	}
	return s.db.Tables()
}

// Close ends the session. A transaction that is still open is rolled back.
func (s *Session) Close() error {
	if s.closed {
		return nil
	}
	var err error
	if s.tx != nil {
		_, err = s.rollback()
	}
	s.closed = true
	return err
}

func (s *Session) runAll(stmts []sql.Stmt) ([]*Result, error) {
	var results []*Result
	for i, st := range stmts {
		res, err := s.run(st, nil)
		if err != nil {
			return results, fmt.Errorf("statement %d: %w", i+1, err)
		}
		results = append(results, res)
	}
	return results, nil
}

func (s *Session) run(st sql.Stmt, params *query.Params) (*Result, error) {
	if s.closed {
		return nil, ErrSessionClosed
	}
	switch st.(type) {
	case *sql.Begin:
		return s.begin()
	case *sql.Commit:
		return s.commit()
	case *sql.Rollback:
		return s.rollback()
	}
	if params == nil {
		params = query.NewParams(0)
	}
	params.Env = s.env()
	if s.tx != nil {
		return s.runInTx(st, params)
	}
	return s.db.runAuto(st, params)
}

func (s *Session) begin() (*Result, error) {
	if s.tx != nil {
		return nil, ErrInTransaction
	}
	db := s.db
	db.mu.Lock()
	if err := db.usable(); err != nil {
		db.mu.Unlock()
		return nil, err
	}
	tx, err := db.mgr.Begin()
	if err != nil {
		db.mu.Unlock()
		return nil, err
	}
	s.tx = tx
	db.openTx.Add(1)
	return &Result{Tag: "BEGIN"}, nil
}

// release ends the transaction and gives the database back.
func (s *Session) release() {
	db := s.db
	s.tx = nil
	db.openTx.Add(-1)
	db.afterCommit()
	db.mu.Unlock()
}

func (s *Session) commit() (*Result, error) {
	if s.tx == nil {
		return nil, ErrNoTransaction
	}
	if err := s.tx.Commit(); err != nil {
		// Nothing was promised. The transaction is still open and holds the
		// database, and the caller should roll it back.
		return nil, fmt.Errorf("dbengine: the commit failed, so the transaction is still open and must be rolled back: %w", err)
	}
	s.release()
	return &Result{Tag: "COMMIT"}, nil
}

func (s *Session) rollback() (*Result, error) {
	if s.tx == nil {
		return nil, ErrNoTransaction
	}
	db := s.db
	err := s.tx.Rollback()
	if err != nil {
		db.broken = err
	} else if lerr := db.loadCatalog(); lerr != nil {
		db.broken, err = lerr, lerr
	}
	s.release()
	if err != nil {
		return nil, fmt.Errorf("dbengine: rollback: %w", err)
	}
	return &Result{Tag: "ROLLBACK"}, nil
}

// runInTx runs one statement inside the open transaction. The lock is held.
func (s *Session) runInTx(st sql.Stmt, params *query.Params) (*Result, error) {
	db := s.db
	if err := db.usable(); err != nil {
		return nil, err
	}
	bound, err := query.BindParams(query.NewCatalog(db.cat), st, params)
	if err != nil {
		return nil, err
	}
	if _, ok := bound.(*query.Select); ok {
		return query.Exec(db.cat, bound)
	}

	if err := s.tx.BeginStatement(); err != nil {
		return nil, err
	}
	res, err := query.Exec(db.cat, bound)
	if err != nil {
		if rerr := s.tx.RollbackStatement(); rerr != nil {
			db.broken = rerr
			return nil, fmt.Errorf("%w (and taking the statement back failed: %v)", err, rerr)
		}
		// The pages are back as they were before the statement. What the
		// catalog holds in memory is not, so it is read again.
		cat, lerr := catalog.Open(db.pool)
		if lerr != nil {
			db.broken = lerr
			return nil, fmt.Errorf("%w (and the catalog could not be rebuilt: %v)", err, lerr)
		}
		db.cat = cat
		return nil, err
	}
	if err := s.tx.EndStatement(); err != nil {
		return nil, err
	}
	return res, nil
}
