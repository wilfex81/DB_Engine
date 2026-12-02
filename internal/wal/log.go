package wal

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
)

const (
	fileMagic   = "PGWL"
	fileVersion = 1
	headerSize  = 8
)

// ErrClosed is returned by a log that has been closed.
var ErrClosed = errors.New("wal: the log is closed")

// LSN is a position in the log: the offset just after a record. When
// FlushTo(lsn) has returned, that record and all before it are on stable storage.
type LSN uint64

// Log is an open log file. It is safe for concurrent use.
type Log struct {
	mu       sync.Mutex
	f        *os.File
	size     int64 // the end of the valid records
	synced   int64 // everything up to here has been synced
	nosync   bool
	closed   bool
	onAppend func(Record, LSN)
}

// Option changes how a log behaves.
type Option func(*Log)

// WithoutSync makes Sync a bookeeping step with no fsync. Data written to
// the file survives a crash of the process, but a power failure can lose the
// last records. It is for tests and for bulk loading.
func WithoutSync() Option { return func(l *Log) { l.nosync = true } }

func header() []byte {
	h := make([]byte, headerSize)
	copy(h, fileMagic)
	binary.LittleEndian.AppendUint32(h[4:], fileVersion)
	return h
}

// Open opens the log at path, or creates it. A record that was cut ogg by a
// crash is removed from the end of the file, so that a new records follow the
// last good one.
func Open(path string, opts ...Option) (*Log, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	l := &Log{f: f}
	for _, o := range opts {
		o(l)
	}

	hdr := header()
	switch {
	case len(data) == 0 || (len(data) < headerSize && bytes.HasPrefix(hdr, data)):
		// a new log, or one that was cut off while its header was written
		if err := f.Truncate(0); err != nil {
			f.Close()
			return nil, err
		}
		if _, err := f.WriteAt(hdr, 0); err != nil {
			f.Close()
			return nil, err
		}
		l.size = headerSize
	case len(data) >= headerSize && bytes.HasPrefix(data, []byte(fileMagic)) && !bytes.Equal(data[:headerSize], hdr):
		f.Close()
		return nil, fmt.Errorf("%w: %s has log version %d, and this program reads version %d",
			ErrCorrupt, path, binary.LittleEndian.Uint32(data[4:]), fileVersion)
	case len(data) < headerSize || !bytes.Equal(data[:headerSize], hdr):
		f.Close()
		return nil, fmt.Errorf("%w: %s is not  a dbengine log", ErrCorrupt, path)
	default:
		_, end := scanBytes(data)
		if end < len(data) {
			if err := f.Truncate(int64(end)); err != nil {
				f.Close()
				return nil, err
			}
		}
		l.size = int64(end)
	}
	l.synced = l.size // whatever is in the file now is what survived
	return l, nil
}

// entry is a record and the offset just after it.
type entry struct {
	rec Record
	end int
}

// scanBytes reads the records of a log, whose bytes start with the header. It
// stops at first record that is not whole and valid, and returns where
// the valid part ends.
func scanBytes(data []byte) ([]entry, int) {
	pos := headerSize
	var out []entry
	for pos < len(data) {
		r, n, ok := decode(data[pos:])
		if !ok {
			break
		}
		pos += n
		out = append(out, entry{rec: r, end: pos})
	}
	return out, pos
}

// SetAppendHook makes the log call f after every record that is appended,
// with the log locked. It is for tests and tools that watch the log. The hook
// must not call the log.
func (l *Log) SetAppendHook(f func(Record, LSN)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.onAppend = f
}

// Append adds a record to the end and returns its LSN. The record is in the
// file when Append returns, but not yet safe against a power failure: that
// takes Sync or FlushTo
func (l *Log) Append(r Record) (LSN, error) {
	if err := r.validate(); err != nil {
		return 0, err
	}
	buf := r.appendTo(make([]byte, 0, r.encodedSize()))

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return 0, ErrClosed
	}

	if _, err := l.f.WriteAt(buf, l.size); err != nil {
		_ = l.f.Truncate(l.size) // do not leave half a record
		return 0, fmt.Errorf("wal: append: %w", err)
	}
	l.size += int64(len(buf))
	lsn := LSN(l.size)
	if l.onAppend != nil {
		l.onAppend(r, lsn)
	}
	return lsn, nil
}

func (l *Log) syncLocked() error {
	if l.synced >= l.size {
		return nil
	}
	if !l.nosync {
		if err := l.f.Sync(); err != nil {
			return fmt.Errorf("wal: sync: %w", err)
		}
	}
	l.synced = l.size
	return nil
}

// Sync makes every record appended so far safe against a crash
func (l *Log) Sync() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return ErrClosed
	}
	return l.syncLocked()
}

// FlushTo makes sure the log is a safe up to lsn. A page may be written to the
// data file only after FlushTo of the LSN of its latest record.
func (l *Log) FlushTo(lsn LSN) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return ErrClosed
	}
	if int64(lsn) <= l.synced {
		return nil
	}
	return l.syncLocked()
}

// Size is the length of the log in bytes, and the LSN of its last record.
func (l *Log) Size() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.size
}

// SyncedLSN is the position up to which the log is known to be safe.
func (l *Log) SyncedLSN() LSN {
	l.mu.Lock()
	defer l.mu.Unlock()
	return LSN(l.synced)
}

// Scan calls fn for every record, oldest first, with the LSN of the record.
// It stops at the first error that fn returns. It works on a copy of the log
// as it is when Scan starts, and fn may call the log.
func (l *Log) Scan(fn func(LSN, Record) error) error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return ErrClosed
	}
	data := make([]byte, l.size)
	n, err := l.f.ReadAt(data, 0)
	l.mu.Unlock()
	if n < len(data) {
		return fmt.Errorf("wal: scan: read %d of %d bytes: %v", n, len(data), err)
	}

	entries, _ := scanBytes(data)
	for _, e := range entries {
		if err := fn(LSN(e.end), e.rec); err != nil {
			return err
		}
	}
	return nil
}

// Reset empties the log, keeping its header. It is what a checkpoint does
// once every page is safely in the data file.
func (l *Log) Reset() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return ErrClosed
	}
	if err := l.f.Truncate(headerSize); err != nil {
		return fmt.Errorf("wal: reset: %w", err)
	}
	l.size, l.synced = headerSize, headerSize
	if !l.nosync {
		if err := l.f.Sync(); err != nil {
			return fmt.Errorf("wal: reset: %w", err)
		}
	}
	return nil
}

// Close syncs and closes the file.
func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return ErrClosed
	}
	l.closed = true
	err := l.syncLocked()
	if cerr := l.f.Close(); err == nil {
		err = cerr
	}
	return err
}
