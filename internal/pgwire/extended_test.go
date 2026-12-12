package pgwire

import (
	"encoding/binary"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func parseBody(name, query string, oids ...int32) []byte {
	b := []byte(name + "\x00" + query + "\x00")
	b = binary.BigEndian.AppendUint16(b, uint16(len(oids)))
	for _, o := range oids {
		b = binary.BigEndian.AppendUint32(b, uint32(o))
	}
	return b
}

// bindBody builds Bind. A nil parameter is NULL.
func bindBody(portal, stmt string, fcodes []int16, params [][]byte, rcodes []int16) []byte {
	b := []byte(portal + "\x00" + stmt + "\x00")
	b = binary.BigEndian.AppendUint16(b, uint16(len(fcodes)))
	for _, f := range fcodes {
		b = binary.BigEndian.AppendUint16(b, uint16(f))
	}
	b = binary.BigEndian.AppendUint16(b, uint16(len(params)))
	for _, p := range params {
		if p == nil {
			b = binary.BigEndian.AppendUint32(b, 0xFFFFFFFF)
			continue
		}
		b = binary.BigEndian.AppendUint32(b, uint32(len(p)))
		b = append(b, p...)
	}
	b = binary.BigEndian.AppendUint16(b, uint16(len(rcodes)))
	for _, f := range rcodes {
		b = binary.BigEndian.AppendUint16(b, uint16(f))
	}
	return b
}

func describeBody(kind byte, name string) []byte { return append([]byte{kind}, name+"\x00"...) }

func executeBody(portal string, limit int32) []byte {
	return binary.BigEndian.AppendUint32([]byte(portal+"\x00"), uint32(limit))
}

func paramOIDs(body []byte) []int32 {
	n := int(binary.BigEndian.Uint16(body))
	out := make([]int32, n)
	for i := range out {
		out[i] = int32(binary.BigEndian.Uint32(body[2+4*i:]))
	}
	return out
}

// rawRow returns the bytes of each column of a DataRow, nil for NULL.
func rawRow(body []byte) [][]byte {
	n := int(binary.BigEndian.Uint16(body))
	i := 2
	out := make([][]byte, n)
	for k := 0; k < n; k++ {
		l := int32(binary.BigEndian.Uint32(body[i:]))
		i += 4
		if l < 0 {
			continue
		}
		out[k] = body[i : i+int(l)]
		i += int(l)
	}
	return out
}

func i8(n int64) []byte   { return binary.BigEndian.AppendUint64(nil, uint64(n)) }
func f8(f float64) []byte { return binary.BigEndian.AppendUint64(nil, math.Float64bits(f)) }

func extClient(t *testing.T) *client {
	c := dial(t, startTestServer(t, Config{}))
	c.login("u", "")
	c.query("CREATE TABLE t (id INT PRIMARY KEY, name TEXT, score FLOAT, ok BOOL)")
	c.query("INSERT INTO t VALUES (1, 'Ann', 2.5, TRUE), (2, 'Bob', NULL, FALSE), (3, 'Cy', 4, TRUE)")
	return c
}

func (c *client) sync() []msg {
	c.send('S', nil)
	return c.until('Z')
}

func TestExtendedQueryWithTextParameters(t *testing.T) {
	c := extClient(t)
	c.send('P', parseBody("s1", "SELECT id, name FROM t WHERE id >= $1 AND ok = $2 ORDER BY id"))
	c.send('D', describeBody('S', "s1"))
	c.send('B', bindBody("", "s1", nil, [][]byte{[]byte("2"), []byte("true")}, nil))
	c.send('D', describeBody('P', ""))
	c.send('E', executeBody("", 0))
	ms := c.sync()

	require.Equal(t, "1tT2TDCZ", internaltypes(ms))
	assert.Equal(t, []int32{oidInt8, oidBool}, paramOIDs(ms[1].body), "parameter internaltypes are worked out from the statement")
	names, oids := rowDesc(ms[2].body)
	assert.Equal(t, []string{"id", "name"}, names)
	assert.Equal(t, []int32{oidInt8, oidText}, oids)
	assert.Equal(t, []any{"3", "Cy"}, dataRow(ms[5].body))
	assert.Equal(t, "SELECT 1", cstring(ms[6].body))

	// the same statement again with other values
	c.send('B', bindBody("", "s1", nil, [][]byte{[]byte("1"), []byte("false")}, nil))
	c.send('E', executeBody("", 0))
	ms = c.sync()
	assert.Equal(t, "2DCZ", internaltypes(ms))
	assert.Equal(t, []any{"2", "Bob"}, dataRow(ms[1].body))
}

func TestExtendedInsertWithBinaryParametersAndBinaryResults(t *testing.T) {
	c := extClient(t)
	c.send('P', parseBody("", "INSERT INTO t VALUES ($1, $2, $3, $4)"))
	c.send('B', bindBody("", "", []int16{1}, [][]byte{i8(10), []byte("héllo"), f8(1.25), {1}}, nil))
	c.send('E', executeBody("", 0))
	ms := c.sync()
	require.Equal(t, "12CZ", internaltypes(ms))
	assert.Equal(t, "INSERT 0 1", cstring(ms[2].body))

	c.send('P', parseBody("", "SELECT id, name, score, ok FROM t WHERE id = $1"))
	c.send('B', bindBody("", "", []int16{1}, [][]byte{i8(10)}, []int16{1}))
	c.send('D', describeBody('P', ""))
	c.send('E', executeBody("", 0))
	ms = c.sync()
	require.Equal(t, "12TDCZ", internaltypes(ms))
	row := rawRow(ms[3].body)
	assert.Equal(t, i8(10), row[0])
	assert.Equal(t, []byte("héllo"), row[1])
	assert.Equal(t, f8(1.25), row[2])
	assert.Equal(t, []byte{1}, row[3])

	// the binary format shows in the description of the portal
	n := int(binary.BigEndian.Uint16(ms[2].body))
	assert.Equal(t, 4, n)
	assert.Equal(t, byte(1), ms[2].body[len(ms[2].body)-1], "the last column is described as binary")
}

func TestExtendedNullParameter(t *testing.T) {
	c := extClient(t)
	c.send('P', parseBody("", "INSERT INTO t VALUES ($1, $2, $3, $4)"))
	c.send('B', bindBody("", "", nil, [][]byte{[]byte("20"), nil, nil, nil}, nil))
	c.send('E', executeBody("", 0))
	require.Equal(t, "12CZ", internaltypes(c.sync()))

	ms := c.query("SELECT name, score, ok FROM t WHERE id = 20")
	assert.Equal(t, []any{nil, nil, nil}, dataRow(ms[1].body))
}

func TestExtendedPortalIsSuspendedAndResumed(t *testing.T) {
	c := extClient(t)
	c.send('P', parseBody("", "SELECT id FROM t ORDER BY id"))
	c.send('B', bindBody("p", "", nil, nil, nil))
	c.send('E', executeBody("p", 2))
	ms := c.sync()
	assert.Equal(t, "12DDsZ", internaltypes(ms))

	// Sync ended the transaction, so the portal is gone: portals live inside a transaction
	c.send('E', executeBody("p", 2))
	ms = c.sync()
	assert.Equal(t, "EZ", internaltypes(ms))
	assert.Equal(t, "34000", errFields(ms[0].body)['C'])

	c.query("BEGIN")
	c.send('P', parseBody("", "SELECT id FROM t ORDER BY id"))
	c.send('B', bindBody("p", "", nil, nil, nil))
	c.send('E', executeBody("p", 2))
	c.send('E', executeBody("p", 2))
	ms = c.sync()
	assert.Equal(t, "12DDsDCZ", internaltypes(ms), "inside a transaction the portal survives Sync and goes on where it stopped")
	assert.Equal(t, []any{"3"}, dataRow(ms[5].body))
	c.query("ROLLBACK")
}

func TestExtendedErrorsSkipToSync(t *testing.T) {
	c := extClient(t)
	c.send('P', parseBody("", "SELEC 1"))
	c.send('B', bindBody("", "", nil, nil, nil))
	c.send('E', executeBody("", 0))
	ms := c.sync()
	require.Equal(t, "EZ", internaltypes(ms), "one error, then nothing until Sync")
	f := errFields(ms[0].body)
	assert.Equal(t, "42601", f['C'])
	assert.Equal(t, "1", f['P'])

	assert.Equal(t, "TDCZ", internaltypes(c.query("SELECT 1")), "the connection is fine afterwards")
}

func TestExtendedParameterDescription(t *testing.T) {
	c := extClient(t)
	c.send('P', parseBody("a", "SELECT $1"))
	c.send('P', parseBody("b", "SELECT $1", 20))
	c.send('P', parseBody("c", "INSERT INTO t VALUES (99, 'x', 1.5, TRUE)"))
	c.send('D', describeBody('S', "a"))
	c.send('D', describeBody('S', "b"))
	c.send('D', describeBody('S', "c"))
	ms := c.sync()
	require.Equal(t, "111tTtTtnZ", internaltypes(ms))
	assert.Equal(t, []int32{oidText}, paramOIDs(ms[3].body), "nothing says what $1 is, so it is text")
	assert.Equal(t, []int32{20}, paramOIDs(ms[5].body), "what the client declared is kept")
	assert.Equal(t, []int32{}, paramOIDs(ms[7].body))
}

func TestExtendedUnknownNamesAndWrongCounts(t *testing.T) {
	c := extClient(t)
	c.send('B', bindBody("", "nope", nil, nil, nil))
	ms := c.sync()
	assert.Equal(t, "26000", errFields(ms[0].body)['C'])

	c.send('P', parseBody("two", "SELECT id FROM t WHERE id = $1 OR id = $2"))
	c.send('B', bindBody("", "two", nil, [][]byte{[]byte("1")}, nil))
	ms = c.sync()
	assert.Equal(t, "08P01", errFields(ms[1].body)['C'])

	c.send('P', parseBody("two", "SELECT 1"))
	ms = c.sync()
	assert.Equal(t, "42P05", errFields(ms[0].body)['C'], "a named statement cannot be made twice")

	c.send('C', describeBody('S', "two"))
	c.send('P', parseBody("two", "SELECT 2"))
	ms = c.sync()
	assert.Equal(t, "31Z", internaltypes(ms), "after Close the name is free again")

	c.send('B', bindBody("", "two", nil, nil, nil))
	c.send('E', executeBody("", 0))
	c.send('D', describeBody('P', "missing"))
	ms = c.sync()
	assert.Equal(t, "EZ", internaltypes(ms)[len(internaltypes(ms))-2:])
}

func TestExtendedBadParameterValue(t *testing.T) {
	c := extClient(t)
	c.send('P', parseBody("", "SELECT name FROM t WHERE id = $1"))
	c.send('B', bindBody("", "", nil, [][]byte{[]byte("abc")}, nil))
	ms := c.sync()
	assert.Equal(t, "22P02", errFields(ms[1].body)['C'])
}

func TestExtendedTransactionsAndEngineErrors(t *testing.T) {
	c := extClient(t)
	status := func(ms []msg) byte { return ms[len(ms)-1].body[0] }

	c.send('P', parseBody("", "BEGIN"))
	c.send('B', bindBody("", "", nil, nil, nil))
	c.send('E', executeBody("", 0))
	ms := c.sync()
	assert.Equal(t, "BEGIN", cstring(ms[2].body))
	assert.Equal(t, byte('T'), status(ms))

	c.send('P', parseBody("", "INSERT INTO t VALUES ($1, 'x', 1.0, TRUE)"))
	c.send('B', bindBody("", "", nil, [][]byte{[]byte("1")}, nil)) // id 1 exists
	c.send('E', executeBody("", 0))
	ms = c.sync()
	assert.Equal(t, "23505", errFields(ms[2].body)['C'])
	assert.Equal(t, byte('T'), status(ms), "the transaction goes on")

	ms = c.query("ROLLBACK")
	assert.Equal(t, byte('I'), status(ms))
}

func TestExtendedSetShowAndEmptyQueries(t *testing.T) {
	c := extClient(t)
	c.send('P', parseBody("", "SET extra_float_digits = 3"))
	c.send('B', bindBody("", "", nil, nil, nil))
	c.send('E', executeBody("", 0))
	c.send('P', parseBody("", "SHOW server_version"))
	c.send('D', describeBody('S', ""))
	c.send('B', bindBody("", "", nil, nil, nil))
	c.send('E', executeBody("", 0))
	c.send('P', parseBody("", ""))
	c.send('B', bindBody("", "", nil, nil, nil))
	c.send('E', executeBody("", 0))
	ms := c.sync()
	assert.Equal(t, "12C1tT2DC12IZ", internaltypes(ms))
}
