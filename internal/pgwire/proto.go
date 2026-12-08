// Package pgwire lets PostgreSQL clients talk to a dbengine database. It speaks
// version 3 of the frontend and backend protocol: the startup handshake,
// SCRAM-SHA-256 login, and the simple query protocol.
package pgwire

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
)

const (
	sslRequest    = 80877103
	gssRequest    = 80877104
	cancelRequest = 80877102

	maxStartup = 10000    // the largest startup packet
	maxMessage = 16 << 20 // the largest message from a client
)

// The type numbers that clients know by heart.
const (
	oidBool   = 16
	oidInt8   = 20
	oidText   = 25
	oidFloat8 = 701
)

// msgBuf builds one message. start writes the type and a place for the length,
// and send fills the length in.
type msgBuf struct{ b []byte }

func (m *msgBuf) start(typ byte) { m.b = append(m.b[:0], typ, 0, 0, 0, 0) }
func (m *msgBuf) byte(c byte)    { m.b = append(m.b, c) }
func (m *msgBuf) i16(v int)      { m.b = binary.BigEndian.AppendUint16(m.b, uint16(v)) }
func (m *msgBuf) i32(v int32)    { m.b = binary.BigEndian.AppendUint32(m.b, uint32(v)) }
func (m *msgBuf) raw(p []byte)   { m.b = append(m.b, p...) }
func (m *msgBuf) str(s string)   { m.b = append(append(m.b, s...), 0) }

// readMessage reads one message of the running connection: a type byte, a
// length that counts itself, and the body.
func readMessage(r *bufio.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := int(binary.BigEndian.Uint32(hdr[1:]))
	if n < 4 || n-4 > maxMessage {
		return 0, nil, fmt.Errorf("pgwire: bad message length %d", n)
	}
	body := make([]byte, n-4)
	if _, err := io.ReadFull(r, body); err != nil {
		return 0, nil, err
	}
	return hdr[0], body, nil
}

// cstring returns the text up to the first zero byte.
func cstring(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return string(b)
}
