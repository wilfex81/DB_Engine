// Package wal is the write-ahead log: a file of records that is only ever
// appended to, so that after a crash the database can be put right again.
//
// A record holds a whole 4 KiB page, or marks the end of a transaction. The
// file is a header and then the records one after another. A crash can leave
// the last record half written, and the log then ends at the last record that
// is complete and whose checksum is right.
package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"

	"github.com/wilfex81/DB_Engine/internal/storage"
)

// Type says what a record means.
type Type uint8

const (
	// TypeUndo holds a page as it was before a transaction changed it. It is
	// written the first time a statement touches the page, before the change.
	TypeUndo Type = iota + 1
	// TypeRedo holds a page as it is when its transaction ends.
	TypeRedo
	// TypeCommit and TypeAbort end a transaction. Both mean that the redo
	// records of the transaction are the truth: an abort has put its pages
	// back, and logs their restored content as redo records first.
	TypeCommit
	TypeAbort
)

func (t Type) String() string {
	switch t {
	case TypeUndo:
		return "undo"
	case TypeRedo:
		return "redo"
	case TypeCommit:
		return "commit"
	case TypeAbort:
		return "abort"
	}
	return fmt.Sprintf("type(%d)", uint8(t))
}

// Record is one entry of the log.
type Record struct {
	Type  Type
	Tx    uint64         // the transaction it belongs to
	Page  storage.PageID // for undo and redo: which page
	Image []byte         // for undo and redo: the page, exactly PageSize bytes
}

// On disk a record is
//
//	length u32   the size of the body that follows the checksum
//	crc    u32   CRC32 of the body
//	body         type (1), tx (8), page (4), then the image
//
// with every number little endian.
const (
	frameSize     = 8
	bodyFixedSize = 1 + 8 + 4
	maxBodySize   = bodyFixedSize + storage.PageSize

	// MaxRecordSize is the largest record in a log.
	MaxRecordSize = frameSize + maxBodySize
)

// ErrCorrupt means a file is not a log that this version can read.
var ErrCorrupt = errors.New("wal: corrupt log")

func (r Record) validate() error {
	switch r.Type {
	case TypeUndo, TypeRedo:
		if len(r.Image) != storage.PageSize {
			return fmt.Errorf("wal: a %s record needs an image of %d bytes, not %d", r.Type, storage.PageSize, len(r.Image))
		}
	case TypeCommit, TypeAbort:
		if len(r.Image) != 0 {
			return fmt.Errorf("wal: a %s record has no image", r.Type)
		}
	default:
		return fmt.Errorf("wal: unknown record type %d", uint8(r.Type))
	}
	return nil
}

func (r Record) encodedSize() int { return frameSize + bodyFixedSize + len(r.Image) }

// appendTo adds the encoded record to dst.
func (r Record) appendTo(dst []byte) []byte {
	n := bodyFixedSize + len(r.Image)
	start := len(dst)
	dst = append(dst, make([]byte, frameSize+n)...)
	b := dst[start:]

	body := b[frameSize:]
	body[0] = byte(r.Type)
	binary.LittleEndian.PutUint64(body[1:], r.Tx)
	binary.LittleEndian.PutUint32(body[9:], uint32(r.Page))
	copy(body[bodyFixedSize:], r.Image)

	binary.LittleEndian.PutUint32(b[0:], uint32(n))
	binary.LittleEndian.PutUint32(b[4:], crc32.ChecksumIEEE(body))
	return dst
}

// decode reads one record from the start of b and says how many bytes it
// used. ok is false if b does not start with a whole, valid record: it is cut
// short, its checksum is wrong, or what it says makes no sense. The log
// cannot tell a torn write from damage, and treats both as its end.
func decode(b []byte) (r Record, n int, ok bool) {
	if len(b) < frameSize {
		return Record{}, 0, false
	}
	length := int(binary.LittleEndian.Uint32(b[0:]))
	if length < bodyFixedSize || length > maxBodySize || len(b) < frameSize+length {
		return Record{}, 0, false
	}
	body := b[frameSize : frameSize+length]
	if crc32.ChecksumIEEE(body) != binary.LittleEndian.Uint32(b[4:]) {
		return Record{}, 0, false
	}

	r = Record{
		Type: Type(body[0]),
		Tx:   binary.LittleEndian.Uint64(body[1:]),
		Page: storage.PageID(binary.LittleEndian.Uint32(body[9:])),
	}
	if length > bodyFixedSize {
		r.Image = append([]byte(nil), body[bodyFixedSize:]...) // the record owns its bytes
	}
	if r.validate() != nil {
		return Record{}, 0, false
	}
	return r, frameSize + length, true
}
