package buffer

import (
	"errors"
	"fmt"
	"sync"

	"github.com/wilfex81/DB_Engine/internal/storage"
)

var (
	ErrNoFrames    = errors.New("buffer: every frame is pinned")
	ErrNotResident = errors.New("buffer: page is not in the pool")
	ErrNotPinned   = errors.New("buffer: page is not pinned")
	// ErrNotLogged is returned by Unpin when a page that was changed was never
	// announced to the log: it was fetched with a Fetch, not FetchForUpdate
	ErrNotLogged = errors.New("buffer: a page was changed without being announced to the log")
)

// WAL is what the pool needs from the log and from the transaction code above
// it. Neither method may call the pool
type WAL interface {
	//BeforeWrite is called with a page that is about to be changed, before it
	// it changed. It saves the page as it is, and returns the LSN of the log
	// record that holds the saved copy. It may be called for the same page
	// many times, and it can return the same LSN each time.
	BeforeWrite(id storage.PageID, p *storage.Page) (lsn uint64, err error)
	// FlushTo makes the log safe up to lsn.
	FlushTo(lsn uint64) error
}
type frame struct {
	page  storage.Page
	id    storage.PageID
	used  bool // holds a page
	pins  int
	dirty bool
	lsn   uint64 // the log record that holds the saved copy of this page, or 0
}

// FrameInfo describes one frame, for tests and the inspector.
type FrameInfo struct {
	Frame FrameID
	Used  bool
	Page  storage.PageID // meaningful only when Used
	Pins  int
	Dirty bool
	LSN   uint64 // the page may be writtem once the log is safe up to here
}

// Pool keeps a fixed number of pages in memory over a DiskManager.
// It is safe for concurrent use. The pool protects its frames, not the bytes
// inside a page: two goroutines changing the same page must be ordered by
// the caller.
type Pool struct {
	mu     sync.Mutex
	dm     *storage.DiskManager
	frames []frame
	table  map[storage.PageID]FrameID
	free   []FrameID // frames that hold no page, used as a stack
	repl   Replacer
	wal    WAL
}

// NewPool makes a pool of the given number of frames. The pool does not own
// the disk manager, so the caller closes it, after FlushAll.
func NewPool(dm *storage.DiskManager, frames int) *Pool {
	if dm == nil || frames <= 0 {
		panic(fmt.Sprintf("buffer: bad pool arguments (disk manager nil: %v, frames: %d)", dm == nil, frames))
	}
	p := &Pool{
		dm:     dm,
		frames: make([]frame, frames),
		table:  make(map[storage.PageID]FrameID, frames),
		free:   make([]FrameID, 0, frames),
		repl:   NewLRUReplacer(frames),
	}
	for i := frames - 1; i >= 0; i-- { // so frame 0 is handed out first
		p.free = append(p.free, FrameID(i))
	}
	return p
}

// SetWAL attaches a log, or detaches it with nil. With a log attached, every
// page that is changed must be fetched with FetchForUpdate or come from
// NewPage, and no page is written to the data file before the log is safe up
// to its saved copy.
func (p *Pool) SetWAL(w WAL) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.wal = w
}

// Fetch returns page id, pinned. Every Fetch needs one Unpin. The returned
// pointer is valid until that Unpin, and not after: the frame may then hold
// another page.
func (p *Pool) Fetch(id storage.PageID) (*storage.Page, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if fid, ok := p.table[id]; ok {
		f := &p.frames[fid]
		f.pins++
		p.repl.Pin(fid)
		return &f.page, nil
	}

	fid, err := p.takeFrame()
	if err != nil {
		return nil, err
	}
	f := &p.frames[fid]
	if err := p.dm.ReadPage(id, &f.page); err != nil {
		p.release(fid)
		return nil, err
	}
	p.install(fid, id, 0)
	return &f.page, nil
}

// FetchForUpdate is Fetch for a page that is going to be changed. It lets the
// log save the page as it is, before the caller changes it.
func (p *Pool) FetchForUpdate(id storage.PageID) (*storage.Page, error) {
	pg, err := p.Fetch(id)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	w := p.wal
	p.mu.Unlock()
	if w == nil {
		return pg, nil
	}

	lsn, err := w.BeforeWrite(id, pg)
	if err != nil {
		_ = p.Unpin(id, false)
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if f := &p.frames[p.table[id]]; lsn > f.lsn {
		f.lsn = lsn
	}
	return pg, nil
}

// NewPage adds an empty page to the file and returns it pinned. A log sees it
// as the empty page it is, before the caller fills it.
func (p *Pool) NewPage() (storage.PageID, *storage.Page, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	fid, err := p.takeFrame() // first, so a full pool does not grow the file
	if err != nil {
		return 0, nil, err
	}
	id, err := p.dm.AllocatePage()
	if err != nil {
		p.release(fid)
		return 0, nil, err
	}
	f := &p.frames[fid]
	f.page.Init() // the file already holds this same empty page

	var lsn uint64
	if p.wal != nil {
		if lsn, err = p.wal.BeforeWrite(id, &f.page); err != nil {
			p.release(fid) // the page stays in the file, empty and unused
			return 0, nil, err
		}
	}
	p.install(fid, id, lsn)
	return id, &f.page, nil
}

// Unpin gives back one pin. Pass dirty as true if you changed the page. The
// flag only ever turns on here: a later Unpin(false) does not undo it.
//
// With a log attached, a page that is released as changed must have been
// announced to the log, or Unpin returns ErrNotLogged. The pin is given back
// and the page is marked changed all the same: the error is for the caller to
// find the bug, and it does not hide the change.
func (p *Pool) Unpin(id storage.PageID, dirty bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	fid, ok := p.table[id]
	if !ok {
		return fmt.Errorf("%w: %d", ErrNotResident, id)
	}
	f := &p.frames[fid]
	if f.pins == 0 {
		return fmt.Errorf("%w: %d", ErrNotPinned, id)
	}
	unlogged := false
	if dirty {
		f.dirty = true
		unlogged = p.wal != nil && f.lsn == 0
	}
	f.pins--
	if f.pins == 0 {
		p.repl.Unpin(fid)
	}
	if unlogged {
		return fmt.Errorf("%w: page %d", ErrNotLogged, id)
	}
	return nil
}

// Restore puts a page back to an earlier image of it, which is how a
// transaction is rolled back. The log is not told: the page was saved when it
// was first changed, and the image comes from that copy.
func (p *Pool) Restore(id storage.PageID, image []byte) error {
	if len(image) != storage.PageSize {
		return fmt.Errorf("buffer: restoring page %d needs %d bytes, not %d", id, storage.PageSize, len(image))
	}
	pg, err := p.Fetch(id)
	if err != nil {
		return err
	}
	copy(pg[:], image)

	p.mu.Lock()
	defer p.mu.Unlock()
	fid := p.table[id]
	f := &p.frames[fid]
	f.dirty = true
	f.pins--
	if f.pins == 0 {
		p.repl.Unpin(fid)
	}
	return nil
}

// Flush writes page id to the file if it is dirty. It does not sync.
func (p *Pool) Flush(id storage.PageID) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	fid, ok := p.table[id]
	if !ok {
		return fmt.Errorf("%w: %d", ErrNotResident, id)
	}
	return p.flush(fid)
}

// FlushAll writes every dirty page and then syncs the file.
func (p *Pool) FlushAll() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	for i := range p.frames {
		if p.frames[i].used {
			if err := p.flush(FrameID(i)); err != nil {
				return err
			}
		}
	}
	return p.dm.Sync()
}

// NumPages is the number of pages in the file.
func (p *Pool) NumPages() int { return p.dm.NumPages() }

// Frames reports the state of every frame, in frame order.
func (p *Pool) Frames() []FrameInfo {
	p.mu.Lock()
	defer p.mu.Unlock()

	out := make([]FrameInfo, len(p.frames))
	for i := range p.frames {
		f := &p.frames[i]
		out[i] = FrameInfo{Frame: FrameID(i), Used: f.used, Pins: f.pins, Dirty: f.dirty, LSN: f.lsn}
		if f.used {
			out[i].Page = f.id
		}
	}
	return out
}

// takeFrame returns an empty frame: a free one, or else an evicted one. An
// evicted dirty page is written first. All of these must be called with the
// lock held.
func (p *Pool) takeFrame() (FrameID, error) {
	if n := len(p.free); n > 0 {
		fid := p.free[n-1]
		p.free = p.free[:n-1]
		return fid, nil
	}

	fid, ok := p.repl.Victim()
	if !ok {
		return 0, ErrNoFrames
	}
	f := &p.frames[fid]
	if err := p.flush(fid); err != nil {
		p.repl.Unpin(fid) // still evictable, and its page stays in memory
		return 0, fmt.Errorf("buffer: evict page %d: %w", f.id, err)
	}
	delete(p.table, f.id)
	f.used, f.pins, f.dirty, f.lsn = false, 0, false, 0
	return fid, nil
}

// release puts an empty frame back on the free stack.
func (p *Pool) release(fid FrameID) {
	f := &p.frames[fid]
	f.used, f.pins, f.dirty, f.lsn = false, 0, false, 0
	p.free = append(p.free, fid)
}

// install makes a frame hold page id, pinned once. The frame is in neither
// the free stack nor the replacer at this point.
func (p *Pool) install(fid FrameID, id storage.PageID, lsn uint64) {
	f := &p.frames[fid]
	f.id, f.used, f.pins, f.dirty, f.lsn = id, true, 1, false, lsn
	p.table[id] = fid
}

// flush writes a dirty page. This is the one place where pages reach the data
// file, so it is the one place that keeps the write-ahead rule: the log is made
// safe up to the saved copy of the page first.
func (p *Pool) flush(fid FrameID) error {
	f := &p.frames[fid]
	if !f.dirty {
		return nil
	}
	if p.wal != nil && f.lsn != 0 {
		if err := p.wal.FlushTo(f.lsn); err != nil {
			return fmt.Errorf("buffer: flush the log before writing page %d: %w", f.id, err)
		}
	}
	if err := p.dm.WritePage(f.id, &f.page); err != nil {
		return err
	}
	f.dirty = false
	if f.pins == 0 {
		f.lsn = 0 // nothing is waiting anymore. A pinned page keeps it: its writer is not done
	}
	return nil
}
