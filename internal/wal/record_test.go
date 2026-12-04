package wal

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wilfex81/DB_Engine/internal/storage"
)

func img(b byte) []byte { return bytes.Repeat([]byte{b}, storage.PageSize) }

// frame wraps a body in a length and a correct checksum.
func frame(body []byte) []byte {
	b := binary.LittleEndian.AppendUint32(nil, uint32(len(body)))
	b = binary.LittleEndian.AppendUint32(b, crc32.ChecksumIEEE(body))
	return append(b, body...)
}

func TestRecordRoundTrip(t *testing.T) {
	tests := []Record{
		{Type: TypeUndo, Tx: 1, Page: 0, Image: img(1)},
		{Type: TypeRedo, Tx: math.MaxUint64, Page: storage.PageID(math.MaxUint32), Image: img(0xFF)},
		{Type: TypeCommit, Tx: 7},
		{Type: TypeAbort, Tx: 8, Page: 5},
	}
	for _, r := range tests {
		t.Run(r.Type.String(), func(t *testing.T) {
			b := r.appendTo(nil)
			assert.Len(t, b, r.encodedSize())
			got, n, ok := decode(b)
			require.True(t, ok)
			assert.Equal(t, len(b), n)
			assert.Equal(t, r, got)
		})
	}
}

func TestDecodeDoesNotShareMemory(t *testing.T) {
	b := Record{Type: TypeUndo, Tx: 1, Image: img(5)}.appendTo(nil)
	got, _, ok := decode(b)
	require.True(t, ok)
	for i := range b {
		b[i] = 0 // the buffer is reused for something else
	}
	assert.Equal(t, img(5), got.Image)
}

// These bytes end up in log files, like every other format here.
func TestEncodedFormatIsStable(t *testing.T) {
	b := Record{Type: TypeCommit, Tx: 0x0102030405060708, Page: 0x0A0B0C0D}.appendTo(nil)
	body := []byte{3, 8, 7, 6, 5, 4, 3, 2, 1, 0x0D, 0x0C, 0x0B, 0x0A}
	want := append([]byte{13, 0, 0, 0}, binary.LittleEndian.AppendUint32(nil, crc32.ChecksumIEEE(body))...)
	assert.Equal(t, append(want, body...), b)

	assert.Equal(t, []byte{'P', 'G', 'W', 'L', 1, 0, 0, 0}, header())
	assert.Equal(t, 8+13+storage.PageSize, MaxRecordSize)
}

func TestDecodeRejectsBadRecords(t *testing.T) {
	good := Record{Type: TypeCommit, Tx: 1}.appendTo(nil)
	flipped := append([]byte(nil), good...)
	flipped[len(flipped)-1] ^= 1

	tooShort := append([]byte(nil), good...)
	binary.LittleEndian.PutUint32(tooShort, 4)
	tooLong := append([]byte(nil), good...)
	binary.LittleEndian.PutUint32(tooLong, math.MaxUint32)

	tests := []struct {
		name string
		b    []byte
	}{
		{"nothing", nil},
		{"less than a frame", good[:5]},
		{"cut in the body", good[:len(good)-1]},
		{"a wrong checksum", flipped},
		{"a length that is too small", tooShort},
		{"a length that is too large", tooLong},
		{"an unknown type", frame([]byte{9, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})},
		{"type zero", frame(make([]byte, 13))},
		{"an undo record with a short image", frame(append([]byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, make([]byte, 10)...))},
		{"a commit record with an image", frame(append([]byte{3, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, 7))},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, ok := decode(tc.b)
			assert.False(t, ok)
		})
	}
	_, _, ok := decode(good)
	assert.True(t, ok)
}

func TestValidate(t *testing.T) {
	assert.NoError(t, Record{Type: TypeUndo, Image: img(1)}.validate())
	assert.NoError(t, Record{Type: TypeCommit}.validate())
	assert.Error(t, Record{Type: TypeRedo}.validate())
	assert.Error(t, Record{Type: TypeAbort, Image: img(1)}.validate())
	assert.Error(t, Record{}.validate())
	assert.Equal(t, "undo", TypeUndo.String())
	assert.Equal(t, "type(9)", Type(9).String())
}
