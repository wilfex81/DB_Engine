// Package txn makes changes to the database atomic and durable, with the
// write-ahead log of package wal.
//
// One transaction runs at a time. While it runs, the buffer pool tells the
// manager about every page that is about to change, and the manager logs the
// page as it is: the undo image. When the transaction ends it logs the final
// image of every page it touched, the redo images, and then a commit or abort
// record, and flushes the log. After a crash, wal.Recover puts the data file
// right from these records.
package txn

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/wilfex81/DB_Engine/internal/buffer"
	"github.com/wilfex81/DB_Engine/internal/storage"
	"github.com/wilfex81/DB_Engine/internal/wal"
)

var (
	// ErrNoTransaction: a page was about to be changed with no transaction running.
	ErrNoTransaction = errors.New("txn: a page was changed outside a transaction")
	// ErrActive: a transaction is already running. Transactions are one at a time.
	ErrActive = errors.New("txn: a transaction is already running")
	// ErrFinished: the transaction has already been committed or rolled back.
	ErrFinished = errors.New("txn: the transaction has finished")
	// ErrFailed: the log or the pool failed in a way that cannot be taken
	// back. The data file and the log are still consistent for recovery, so
	// the database must be closed and opened again.
	ErrFailed = errors.New("txn: the database has failed and must be reopened")
)

// Manager runs transactions over a buffer pool and a log. It attaches itself
// to the pool as its WAL. Use one Manager per pool, from one goroutine at a
// time: the database layer above holds a lock for that.
type Manager struct {
	pool            *buffer.Pool
	log             *wal.Log
	cur             atomic.Pointer[Tx]
	nextTx          uint64
	checkpointBytes int64

	mu     sync.Mutex
	failed error
}

// Option changes how a manager works.
type Option func(*Manager)

// WithCheckpointSize sets how large the log may grow before MaybeCheckpoint
// writes the dirty pages and empties it. The default is 4 MiB.
func WithCheckpointSize(bytes int64) Option { return func(m *Manager) { m.checkpointBytes = bytes } }

// NewManager attaches a manager to the pool and the log.
func NewManager(pool *buffer.Pool, log *wal.Log, opts ...Option) *Manager {
	m := &Manager{pool: pool, log: log, nextTx: 1, checkpointBytes: 4 << 20}
	for _, o := range opts {
		o(m)
	}
	pool.SetWAL(m)
	return m
}

// Close detaches the manager from the pool. It does not close the log or the pool.
func (m *Manager) Close() { m.pool.SetWAL(nil) }

func (m *Manager) fail(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failed == nil {
		m.failed = err
	}
}

func (m *Manager) failure() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failed != nil {
		return fmt.Errorf("%w: %v", ErrFailed, m.failed)
	}
	return nil
}

// Active reports whether a transaction is running.
func (m *Manager) Active() bool { return m.cur.Load() != nil }

// Begin starts a transaction.
func (m *Manager) Begin() (*Tx, error) {
	if err := m.failure(); err != nil {
		return nil, err
	}
	t := &Tx{m: m, id: m.nextTx, first: map[storage.PageID][]byte{}}
	if !m.cur.CompareAndSwap(nil, t) {
		return nil, ErrActive
	}
	m.nextTx++
	return t, nil
}

// BeforeWrite is called by the pool. It makes the manager a buffer.WAL.
func (m *Manager) BeforeWrite(id storage.PageID, p *storage.Page) (uint64, error) {
	t := m.cur.Load()
	if t == nil {
		return 0, fmt.Errorf("%w: page %d", ErrNoTransaction, id)
	}
	return t.beforeWrite(id, p)
}

// FlushTo is called by the pool before it writes a page.
func (m *Manager) FlushTo(lsn uint64) error { return m.log.FlushTo(wal.LSN(lsn)) }

// Checkpoint writes every dirty page to the data file, syncs it, and empties
// the log, so that recovery after it has nothing to do. No transaction may be
// running. A crash in the middle is harmless: until the log is emptied it
// still describes pages that are already right.
func (m *Manager) Checkpoint() error {
	if err := m.failure(); err != nil {
		return err
	}
	if m.Active() {
		return fmt.Errorf("%w: a checkpoint needs a quiet moment", ErrActive)
	}
	if err := m.pool.FlushAll(); err != nil {
		return fmt.Errorf("txn: checkpoint: %w", err)
	}
	return m.log.Reset()
}

// NeedsCheckpoint reports whether the log has outgrown its limit.
func (m *Manager) NeedsCheckpoint() bool { return m.log.Size() > m.checkpointBytes }

// MaybeCheckpoint runs a checkpoint if the log is too long and no transaction
// is running.
func (m *Manager) MaybeCheckpoint() error {
	if m.Active() || !m.NeedsCheckpoint() {
		return nil
	}
	return m.Checkpoint()
}

// Tx is one transaction.
type Tx struct {
	m    *Manager
	id   uint64
	done bool

	// first holds, for every page that the transaction announced, the image
	// from before its first change. A rollback puts these back, and the redo
	// images at the end are written for exactly these pages.
	first map[storage.PageID][]byte

	// stmt is the statement in progress, if there is one.
	stmt *frame
}

// frame is what one statement has saved, so that the statement alone can be
// taken back.
type frame struct {
	saved map[storage.PageID]uint64 // page -> LSN of its undo record in this statement
	undo  []undoEntry               // in the order of the first change
}

type undoEntry struct {
	page  storage.PageID
	image []byte
}

// ID is the number of the transaction in the log.
func (t *Tx) ID() uint64 { return t.id }

// BeginStatement starts a statement. A statement is the unit that
// RollbackStatement takes back. A change made with no statement open starts
// one by itself.
func (t *Tx) BeginStatement() error {
	if t.done {
		return ErrFinished
	}
	if t.stmt != nil {
		return errors.New("txn: a statement is already open")
	}
	t.stmt = &frame{saved: map[storage.PageID]uint64{}}
	return nil
}

// EndStatement closes the statement in progress, keeping its changes.
func (t *Tx) EndStatement() error {
	if t.done {
		return ErrFinished
	}
	t.stmt = nil
	return nil
}

// RollbackStatement puts back every page that the statement in progress
// changed, and closes the statement. The transaction goes on. Anything held in
// memory about those pages, such as a cached tail of a table, is stale after
// this, and the caller must rebuild it.
func (t *Tx) RollbackStatement() error {
	if t.done {
		return ErrFinished
	}
	f := t.stmt
	t.stmt = nil
	if f == nil {
		return nil
	}
	for i := len(f.undo) - 1; i >= 0; i-- {
		if err := t.m.pool.Restore(f.undo[i].page, f.undo[i].image); err != nil {
			t.m.fail(err)
			return fmt.Errorf("txn: roll back a statement: %w", err)
		}
	}
	return nil
}

// beforeWrite saves a page the first time a statement is about to change it.
func (t *Tx) beforeWrite(id storage.PageID, p *storage.Page) (uint64, error) {
	if t.done {
		return 0, ErrFinished
	}
	if t.stmt == nil {
		t.stmt = &frame{saved: map[storage.PageID]uint64{}}
	}
	if lsn, ok := t.stmt.saved[id]; ok {
		return lsn, nil
	}
	img := append([]byte(nil), p[:]...)
	lsn, err := t.m.log.Append(wal.Record{Type: wal.TypeUndo, Tx: t.id, Page: id, Image: img})
	if err != nil {
		return 0, err
	}
	t.stmt.saved[id] = uint64(lsn)
	t.stmt.undo = append(t.stmt.undo, undoEntry{page: id, image: img})
	if _, ok := t.first[id]; !ok {
		t.first[id] = img
	}
	return uint64(lsn), nil
}

// Commit makes the changes permanent: when it returns, they survive a crash.
// If it returns an error, the transaction is still open and the caller should
// call Rollback.
func (t *Tx) Commit() error {
	if t.done {
		return ErrFinished
	}
	t.stmt = nil
	return t.finish(wal.TypeCommit)
}

// Rollback takes every change of the transaction back.
func (t *Tx) Rollback() error {
	if t.done {
		return ErrFinished
	}
	for id, img := range t.first {
		if err := t.m.pool.Restore(id, img); err != nil {
			t.m.fail(err)
			return fmt.Errorf("txn: roll back: %w", err)
		}
	}
	t.stmt = nil
	if err := t.finish(wal.TypeAbort); err != nil {
		t.m.fail(err)
		return fmt.Errorf("txn: roll back: %w", err)
	}
	return nil
}

// finish logs the final image of every page of the transaction, then the end
// record, and flushes the log. For an abort the pages have been restored, so
// the images are the restored ones: recovery then also repairs a page of the
// transaction that had been written to the data file.
func (t *Tx) finish(end wal.Type) error {
	ids := make([]storage.PageID, 0, len(t.first))
	for id := range t.first {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(a, b int) bool { return ids[a] < ids[b] })

	if len(ids) > 0 { // a transaction that changed nothing leaves nothing in the log
		for _, id := range ids {
			pg, err := t.m.pool.Fetch(id)
			if err != nil {
				return err
			}
			img := append([]byte(nil), pg[:]...)
			if err := t.m.pool.Unpin(id, false); err != nil {
				return err
			}
			if _, err := t.m.log.Append(wal.Record{Type: wal.TypeRedo, Tx: t.id, Page: id, Image: img}); err != nil {
				return err
			}
		}
		lsn, err := t.m.log.Append(wal.Record{Type: end, Tx: t.id})
		if err != nil {
			return err
		}
		if err := t.m.log.FlushTo(lsn); err != nil {
			return err
		}
	}
	t.done = true
	t.stmt = nil
	t.first = nil
	t.m.cur.Store(nil)
	return nil
}
