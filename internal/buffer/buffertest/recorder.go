// Package buffertest has a stand-in for the log, for tests of code that uses
// a buffer pool.
package buffertest

import (
	"bytes"
	"os"
	"sync"
	"testing"

	"github.com/wilfex81/DB_Engine/internal/storage"
)

// Recorder is a buffer.WAL that remembers what it was asked. Its LSNs are 100,
// 200, 300 and so on. Set the exported fields before using it and read them
// after the work is done.
type Recorder struct {
	mu sync.Mutex

	// Images holds, for every page, the pages that BeforeWrite was given,in order.
	Images map[storage.PageID][][]byte
	// Flushes holds the arguments of FlushTo
	Flushes []uint64

	FailBefore error        // BeforeWrite returns this error, if it is set
	FailFlush  error        // FlushTo returns this error, if it is set
	OnFlush    func(uint64) // called by FlushTo, so a test can look at the data file

	next uint64
}

func (r *Recorder) BeforeWrite(id storage.PageID, p *storage.Page) (uint64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.FailBefore != nil {
		return 0, r.FailBefore
	}

	if r.Images == nil {
		r.Images = map[storage.PageID][][]byte{}
	}
	r.Images[id] = append(r.Images[id], append([]byte(nil), p[:]...))
	r.next += 100
	return r.next, nil
}

func (r *Recorder) FlushTo(lsn uint64) error {
	r.mu.Lock()
	if r.FailFlush != nil {
		err := r.FailFlush
		r.mu.Unlock()
		return err
	}
	r.Flushes = append(r.Flushes, lsn)
	hook := r.OnFlush
	r.mu.Unlock()
	if hook != nil {
		hook(lsn)
	}
	return nil
}

// First is the first copy of a page that the log was given.
func (r *Recorder) First(id storage.PageID) ([]byte, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	imgs := r.Images[id]
	if len(imgs) == 0 {
		return nil, false
	}
	return imgs[0], true
}

// CallsFor is how many times a page was announced
func (r *Recorder) CallsFor(id storage.PageID) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.Images[id])
}

// TotalCalls is how many times any page was announced.
func (r *Recorder) TotalCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, imgs := range r.Images {
		n += len(imgs)
	}
	return n
}

// EmptyPage is a page as NewPage makes it.
func EmptyPage() []byte {
	var p storage.Page
	p.Init()
	return append([]byte(nil), p[:]...)
}

// DiskPages reads the data files as a list of pages.
func DiskPages(tb testing.TB, path string) [][]byte {
	tb.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		tb.Fatal(err)
	}
	if len(raw)%storage.PageSize != 0 {
		tb.Fatalf("the data file %d bytes, not a whole number of pages", len(raw))
	}
	var pages [][]byte
	for off := 0; off < len(raw); off += storage.PageSize {
		pages = append(pages, raw[off:off+storage.PageSize])
	}
	return pages
}

// CheckChangedPages fails the test unless every page that differs between
// before and after was announced to the recorder first, and the first copy it
// was given is the page as it was in before( or, for a page that is new, an empty page).
// It returns how many pages changed.
func (r *Recorder) CheckChangedPages(tb testing.TB, before, after [][]byte) int {
	tb.Helper()
	changed := 0
	for i := range after {
		old := EmptyPage()
		if i < len(before) {
			old = before[i]
		}
		if bytes.Equal(after[i], old) {
			continue
		}
		changed++
		first, ok := r.First(storage.PageID(i))
		if !ok {
			tb.Fatalf("page %d changed, but the log was never told", i)
		}
		if !bytes.Equal(first, old) {
			tb.Fatalf("page %d: the copy that the log was given is not the page as it was before the change", i)
		}
	}
	return changed
}
