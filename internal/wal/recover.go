package wal

import (
	"fmt"

	"github.com/wilfex81/DB_Engine/internal/storage"
)

// Stats says what recovery found and did.
type Stats struct {
	Committed  int // transactions that finished with a commit
	Aborted    int // transactions that finished with an abort
	Unfinished int // transactions that were cut off, and were undone
	Redone     int // page images written for the unfinished transactions
	Undone     int // page images written to undo the unfinished ones
}

// testAfterWrite is for tests. Recover calls it after every page it writes,
// with the number of pages written so far, and stops with errors if it returns one.
// That is how a test makes recovery itself crash.
var testAfterWrite func(writes int) error

// maxExtend is the most pages recovery will add to the end of the data file
// for one page of the log. A page of the log can be beyond the end of the file
// because the file grew, and the growth did not survive the crash. ANything
// much further than that is damaged log.
const maxExtend = 1 << 24

// Recover puts a data file right after a crash, using the log. Afterwards
// every page that the log mentions holds what the finished transactions left
// in it, with the effects of an unfinished transaction taken out. Then the
// data file is synced and the log is reset, so the database can be opened.
//
// It relies on transactions being one at a time: at most one transaction is
// unfinished, and it is the last one. A log that is not like that is refused
// before anything is written.
//
// Running Recover again, after a crash in the middle of it, gives the same
// result, because every step writes a fixed page.
func Recover(dm *storage.DiskManager, l *Log) (Stats, error) {
	var recs []Record
	if err := l.Scan(func(l LSN, r Record) error {
		recs = append(recs, r)
		return nil
	}); err != nil {
		return Stats{}, err
	}
	if len(recs) == 0 {
		return Stats{}, nil
	}

	// What the log says, and whether it says something that makes sense.
	ended := map[uint64]int{} // transaction -> index of its commit or abort record.
	var st Stats
	for i, r := range recs {
		switch r.Type {
		case TypeCommit, TypeAbort:
			ended[r.Tx] = i
			if r.Type == TypeCommit {
				st.Committed++
			} else {
				st.Aborted++
			}
		}
	}
	unfinished := map[uint64]bool{}
	firstUnfinished, lastFinished := -1, -1
	for i, r := range recs {
		end, done := ended[r.Tx]
		switch {
		case done && i > end:
			return Stats{}, fmt.Errorf("%w: transaction %d has a %s record after it ended", ErrCorrupt, r.Tx, r.Type)
		case done:
			lastFinished = i
		default:
			unfinished[r.Tx] = true
			if firstUnfinished < 0 {
				firstUnfinished = i
			}
		}
		if r.Type == TypeUndo || r.Type == TypeRedo {
			var p storage.Page
			copy(p[:], r.Image)
			if err := p.Validate(); err != nil {
				return Stats{}, fmt.Errorf("%w: the %s image of page %d, transaction %d, is not a valid page: %v", ErrCorrupt, r.Type, r.Page, r.Tx, err)
			}
			if int(r.Page)-dm.NumPages() >= maxExtend {
				return Stats{}, fmt.Errorf("%w: page %d is far beyond the end of the data file (%d pages)", ErrCorrupt, r.Page, dm.NumPages())
			}
		}
	}
	if firstUnfinished >= 0 && lastFinished > firstUnfinished {
		return Stats{}, fmt.Errorf("%w: transaction %d was never finished, but transactions after it were", ErrCorrupt, recs[firstUnfinished].Tx)
	}
	st.Unfinished = len(unfinished)

	writes := 0
	put := func(id storage.PageID, image []byte) error {
		for dm.NumPages() <= int(id) { // the fiile did not grow far enough before the crash
			if _, err := dm.AllocatePage(); err != nil {
				return err
			}
		}
		var p storage.Page
		copy(p[:], image)
		if err := dm.WritePage(id, &p); err != nil {
			return err
		}
		writes++
		if testAfterWrite != nil {
			return testAfterWrite(writes)
		}
		return nil
	}

	// Redo : the last image of a page that a finished transaction left in the log is the truth.
	for _, r := range recs {
		if _, done := ended[r.Tx]; r.Type == TypeRedo && done {
			if err := put(r.Page, r.Image); err != nil {
				return Stats{}, fmt.Errorf("wal: recovery: %w", err)
			}
			st.Redone++
		}
	}

	// Undo: put the pages of the unfinished transaction back, newwest change first.
	for i := len(recs) - 1; i >= 0; i-- {
		r := recs[i]
		if _, done := ended[r.Tx]; r.Type == TypeUndo && !done {
			if err := put(r.Page, r.Image); err != nil {
				return Stats{}, fmt.Errorf("wal: recovery: %w", err)
			}
			st.Undone++
		}
	}

	if err := dm.Sync(); err != nil {
		return Stats{}, fmt.Errorf("wal: recover: %w", err)
	}
	if err := l.Reset(); err != nil {
		return Stats{}, err
	}
	return st, nil
}
