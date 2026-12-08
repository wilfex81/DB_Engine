package pgwire

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dbengine "github.com/wilfex81/DB_Engine"
)

// ---- pure functions

func TestScramRFC7677Vector(t *testing.T) {
	salt, err := base64.StdEncoding.DecodeString("W22ZaJ0SNY7soEsUEjb6gQ==")
	require.NoError(t, err)
	s := newScramServer(newCreds("pencil", salt, 4096), "%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0")

	first, err := s.first("n,,n=user,r=rOprNGfwEbeRWgbNEkqO")
	require.NoError(t, err)
	assert.Equal(t, "r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096", first)

	final, err := s.final("c=biws,r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,p=dHzbZapWIk4jUhN+Ute9ytag9zjfMHgsqmmiz7AndVQ=")
	require.NoError(t, err)
	assert.Equal(t, "v=6rriTRBi23WpRR/wtup+mMhUZUn/dB5nLTJRsjl95G4=", final)
}

func TestScramRefusesAWrongProof(t *testing.T) {
	salt, _ := base64.StdEncoding.DecodeString("W22ZaJ0SNY7soEsUEjb6gQ==")
	s := newScramServer(newCreds("wrong password", salt, 4096), "%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0")
	_, err := s.first("n,,n=user,r=rOprNGfwEbeRWgbNEkqO")
	require.NoError(t, err)
	_, err = s.final("c=biws,r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,p=dHzbZapWIk4jUhN+Ute9ytag9zjfMHgsqmmiz7AndVQ=")
	assert.ErrorIs(t, err, errBadPassword)
}

func TestSplitStatements(t *testing.T) {
	type want struct {
		sql    string
		offset int
		word   string
	}
	tests := []struct {
		name string
		src  string
		want []want
	}{
		{"two", "SELECT 1; SELECT 2", []want{{"SELECT 1", 0, "SELECT"}, {"SELECT 2", 10, "SELECT"}}},
		{"semicolons in strings and names", `SELECT ';'; SELECT "a;b"`, []want{{"SELECT ';'", 0, "SELECT"}, {`SELECT "a;b"`, 12, "SELECT"}}},
		{"comment first and empty pieces", "-- c\nSELECT 1;;  ;", []want{{"SELECT 1", 5, "SELECT"}}},
		{"nothing", " ; ", nil},
		{"empty", "", nil},
		{"compat words", "set x = 1; Show y", []want{{"set x = 1", 0, "SET"}, {"Show y", 11, "SHOW"}}},
		{"unterminated string", "SELECT 'abc", []want{{"SELECT 'abc", 0, "SELECT"}}},
		{"characters, not bytes", "SELECT 'é'; SELECT 2", []want{{"SELECT 'é'", 0, "SELECT"}, {"SELECT 2", 12, "SELECT"}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got []want
			for _, p := range splitStatements(tc.src) {
				got = append(got, want{p.sql, p.offset, p.word})
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestRuneIndex(t *testing.T) {
	assert.Equal(t, 0, runeIndex("abc", 1, 1))
	assert.Equal(t, 2, runeIndex("abc", 1, 3))
	assert.Equal(t, 4, runeIndex("ab\ncd", 2, 2))
	assert.Equal(t, 2, runeIndex("éé\nx", 1, 4), "past the end of a line stops at its end")
}

func TestPgFloat(t *testing.T) {
	for in, want := range map[float64]string{
		2.5: "2.5", 3: "3", 0.1: "0.1", -0.5: "-0.5", 0: "0",
		123456789012345: "123456789012345", 1e15: "1e+15", 1e-5: "1e-05", 1e-4: "0.0001",
	} {
		assert.Equal(t, want, pgFloat(in), "%v", in)
	}
}

func TestFixTag(t *testing.T) {
	assert.Equal(t, "INSERT 0 5", fixTag("INSERT 5"))
	assert.Equal(t, "INSERT 0 5", fixTag("INSERT 0 5"))
	assert.Equal(t, "UPDATE 2", fixTag("UPDATE 2"))
	assert.Equal(t, "SELECT 3", fixTag("SELECT 3"))
}

func TestListenRefusesAnOpenServerOnARemoteAddress(t *testing.T) {
	db, err := dbengine.Open(filepath.Join(t.TempDir(), "p.db"), dbengine.WithoutAutoFlush())
	require.NoError(t, err)
	defer db.Close()
	_, err = Listen(db, Config{Addr: "0.0.0.0:0"})
	assert.Error(t, err)
	_, err = Listen(db, Config{Addr: "127.0.0.1:0", Password: "x"})
	assert.Error(t, err, "a password needs a user name")
}

// ---- a small client for the tests

type msg struct {
	typ  byte
	body []byte
}

type client struct {
	t  *testing.T
	nc net.Conn
	r  *bufio.Reader
}

func frame(body []byte) []byte {
	out := make([]byte, 4, 4+len(body))
	binary.BigEndian.PutUint32(out, uint32(4+len(body)))
	return append(out, body...)
}

func dial(t *testing.T, addr string) *client {
	t.Helper()
	nc, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = nc.Close() })
	require.NoError(t, nc.SetDeadline(time.Now().Add(20*time.Second)))
	return &client{t: t, nc: nc, r: bufio.NewReader(nc)}
}

func (c *client) raw(b []byte) {
	c.t.Helper()
	_, err := c.nc.Write(b)
	require.NoError(c.t, err)
}

func (c *client) send(typ byte, body []byte) {
	c.t.Helper()
	c.raw(append([]byte{typ}, frame(body)...))
}

func (c *client) recv() msg {
	c.t.Helper()
	typ, body, err := readMessage(c.r)
	require.NoError(c.t, err)
	return msg{typ, body}
}

func (c *client) until(typ byte) []msg {
	c.t.Helper()
	var out []msg
	for {
		m := c.recv()
		out = append(out, m)
		if m.typ == typ {
			return out
		}
	}
}

func (c *client) startup(user string) {
	c.t.Helper()
	body := []byte{0, 3, 0, 0}
	body = append(body, "user\x00"+user+"\x00database\x00pagedb\x00\x00"...)
	c.raw(frame(body))
}

func (c *client) query(sql string) []msg {
	c.t.Helper()
	c.send('Q', append([]byte(sql), 0))
	return c.until('Z')
}

func errFields(body []byte) map[byte]string {
	out := map[byte]string{}
	for i := 0; i < len(body) && body[i] != 0; {
		k := body[i]
		end := i + 1
		for body[end] != 0 {
			end++
		}
		out[k] = string(body[i+1 : end])
		i = end + 1
	}
	return out
}

func rowDesc(body []byte) (names []string, oids []int32) {
	n := int(binary.BigEndian.Uint16(body))
	i := 2
	for k := 0; k < n; k++ {
		end := i
		for body[end] != 0 {
			end++
		}
		names = append(names, string(body[i:end]))
		i = end + 1
		oids = append(oids, int32(binary.BigEndian.Uint32(body[i+6:])))
		i += 18
	}
	return
}

func dataRow(body []byte) []any {
	n := int(binary.BigEndian.Uint16(body))
	i := 2
	out := make([]any, n)
	for k := 0; k < n; k++ {
		l := int32(binary.BigEndian.Uint32(body[i:]))
		i += 4
		if l < 0 {
			continue
		}
		out[k] = string(body[i : i+int(l)])
		i += int(l)
	}
	return out
}

func types(ms []msg) string {
	var b strings.Builder
	for _, m := range ms {
		b.WriteByte(m.typ)
	}
	return b.String()
}

// login goes through the startup and, if the server asks, the SCRAM exchange.
func (c *client) login(user, password string) []msg {
	c.t.Helper()
	c.startup(user)
	m := c.recv()
	require.Equal(c.t, byte('R'), m.typ, "%q", m.body)
	if binary.BigEndian.Uint32(m.body) == 10 {
		c.scram(user, password)
	} else {
		require.Equal(c.t, uint32(0), binary.BigEndian.Uint32(m.body))
	}
	return c.until('Z')
}

// scram is the client side of the exchange, written from RFC 5802 on its own.
func (c *client) scram(user, password string) {
	c.t.Helper()
	cnonce := "clientNonce0123456789"
	bare := "n=" + user + ",r=" + cnonce
	first := "n,," + bare
	init := append([]byte("SCRAM-SHA-256\x00"), 0, 0, 0, 0)
	binary.BigEndian.PutUint32(init[len(init)-4:], uint32(len(first)))
	init = append(init, first...)
	c.send('p', init)

	m := c.recv()
	require.Equal(c.t, byte('R'), m.typ, "%q", m.body)
	require.Equal(c.t, uint32(11), binary.BigEndian.Uint32(m.body))
	serverFirst := string(m.body[4:])
	attrs := map[string]string{}
	for _, a := range strings.Split(serverFirst, ",") {
		attrs[a[:1]] = a[2:]
	}
	salt, err := base64.StdEncoding.DecodeString(attrs["s"])
	require.NoError(c.t, err)
	iter, err := strconv.Atoi(attrs["i"])
	require.NoError(c.t, err)
	require.True(c.t, strings.HasPrefix(attrs["r"], cnonce))

	salted := hi(password, salt, iter)
	clientKey := hmacSHA256(salted, []byte("Client Key"))
	stored := sha256.Sum256(clientKey)
	withoutProof := "c=biws,r=" + attrs["r"]
	authMessage := bare + "," + serverFirst + "," + withoutProof
	sig := hmacSHA256(stored[:], []byte(authMessage))
	proof := make([]byte, len(sig))
	for i := range proof {
		proof[i] = clientKey[i] ^ sig[i]
	}
	c.send('p', []byte(withoutProof+",p="+base64.StdEncoding.EncodeToString(proof)))

	m = c.recv()
	if m.typ == 'E' {
		c.t.Fatalf("login refused: %v", errFields(m.body))
	}
	require.Equal(c.t, uint32(12), binary.BigEndian.Uint32(m.body))
	wantSig := hmacSHA256(hmacSHA256(salted, []byte("Server Key")), []byte(authMessage))
	assert.Equal(c.t, "v="+base64.StdEncoding.EncodeToString(wantSig), string(m.body[4:]), "the server proves that it knows the password too")
	m = c.recv()
	require.Equal(c.t, byte('R'), m.typ)
	require.Equal(c.t, uint32(0), binary.BigEndian.Uint32(m.body))
}

func startTestServer(t *testing.T, cfg Config) string {
	t.Helper()
	db, err := dbengine.Open(filepath.Join(t.TempDir(), "p.db"), dbengine.WithoutAutoFlush())
	require.NoError(t, err)
	cfg.Addr = "127.0.0.1:0"
	s, err := Listen(db, cfg)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
		_ = db.Close()
	})
	return s.Addr()
}

func testPassword(t *testing.T) string {
	t.Helper()
	password := make([]byte, 32)
	_, err := rand.Read(password)
	require.NoError(t, err)
	return hex.EncodeToString(password)
}

// ---- the protocol

func TestTrustLoginSendsTheUsualGreeting(t *testing.T) {
	c := dial(t, startTestServer(t, Config{}))
	greeting := c.login("anyone", "")
	assert.Equal(t, byte('Z'), greeting[len(greeting)-1].typ)
	assert.Equal(t, []byte{'I'}, greeting[len(greeting)-1].body)
	assert.Contains(t, types(greeting), "S")
	assert.Contains(t, types(greeting), "K")
	var have []string
	for _, m := range greeting {
		if m.typ == 'S' {
			have = append(have, cstring(m.body))
		}
	}
	assert.Contains(t, have, "server_version")
	assert.Contains(t, have, "client_encoding")
	assert.Contains(t, have, "standard_conforming_strings")
}

func TestSSLRequestIsDeclinedAndTheClientGoesOn(t *testing.T) {
	c := dial(t, startTestServer(t, Config{}))
	req := make([]byte, 8)
	binary.BigEndian.PutUint32(req, 8)
	binary.BigEndian.PutUint32(req[4:], sslRequest)
	c.raw(req)
	one := make([]byte, 1)
	_, err := c.r.Read(one)
	require.NoError(t, err)
	assert.Equal(t, byte('N'), one[0])
	greeting := c.login("u", "")
	assert.Equal(t, byte('Z'), greeting[len(greeting)-1].typ)
}

func TestNewerProtocolMinorIsNegotiatedDown(t *testing.T) {
	c := dial(t, startTestServer(t, Config{}))
	body := []byte{0, 3, 0, 2}
	body = append(body, "user\x00u\x00_pq_.something\x001\x00\x00"...)
	c.raw(frame(body))
	m := c.recv()
	require.Equal(t, byte('v'), m.typ)
	assert.Equal(t, uint32(0), binary.BigEndian.Uint32(m.body))
	assert.Equal(t, uint32(1), binary.BigEndian.Uint32(m.body[4:]))
	assert.Equal(t, "_pq_.something", cstring(m.body[8:]))
}

func TestSimpleQueries(t *testing.T) {
	c := dial(t, startTestServer(t, Config{}))
	c.login("u", "")

	ms := c.query("CREATE TABLE t (id INT PRIMARY KEY, name TEXT, score FLOAT, ok BOOL)")
	assert.Equal(t, "CZ", types(ms))
	assert.Equal(t, "CREATE TABLE", cstring(ms[0].body))

	ms = c.query("INSERT INTO t VALUES (1, 'Ann', 2.5, TRUE), (2, NULL, 3.0, FALSE)")
	assert.Equal(t, "INSERT 0 2", cstring(ms[0].body))

	ms = c.query("SELECT id, name, score, ok FROM t ORDER BY id")
	require.Equal(t, "TDDCZ", types(ms))
	names, oids := rowDesc(ms[0].body)
	assert.Equal(t, []string{"id", "name", "score", "ok"}, names)
	assert.Equal(t, []int32{oidInt8, oidText, oidFloat8, oidBool}, oids)
	assert.Equal(t, []any{"1", "Ann", "2.5", "t"}, dataRow(ms[1].body))
	assert.Equal(t, []any{"2", nil, "3", "f"}, dataRow(ms[2].body))
	assert.Equal(t, "SELECT 2", cstring(ms[3].body))

	ms = c.query("UPDATE t SET name = 'Bob' WHERE id = 2; DELETE FROM t WHERE id = 1")
	assert.Equal(t, "CCZ", types(ms))
	assert.Equal(t, "UPDATE 1", cstring(ms[0].body))
	assert.Equal(t, "DELETE 1", cstring(ms[1].body))

	ms = c.query("   ")
	assert.Equal(t, "IZ", types(ms), "an empty query")
	ms = c.query("-- only a comment")
	assert.Equal(t, "IZ", types(ms))
}

func TestErrorsCarryASQLStateAndAPosition(t *testing.T) {
	c := dial(t, startTestServer(t, Config{}))
	c.login("u", "")
	c.query("CREATE TABLE t (id INT PRIMARY KEY)")

	ms := c.query("SELEC 1")
	require.Equal(t, "EZ", types(ms))
	f := errFields(ms[0].body)
	assert.Equal(t, "42601", f['C'])
	assert.Equal(t, "ERROR", f['S'])
	assert.Equal(t, "1", f['P'])

	ms = c.query("SELECT 1;\nSELECT nope")
	require.Equal(t, "TDCEZ", types(ms), "the first statement ran, the second failed")
	f = errFields(ms[3].body)
	assert.Equal(t, "18", f['P'], "counted in characters from the start of the whole query")

	c.query("INSERT INTO t VALUES (1)")
	ms = c.query("INSERT INTO t VALUES (1)")
	assert.Equal(t, "23505", errFields(ms[0].body)['C'])

	ms = c.query("SELECT 1 / 0")
	assert.Equal(t, "22012", errFields(ms[0].body)['C'])

	ms = c.query("SELECT 1; SELEC 2")
	assert.Equal(t, "EZ", types(ms), "a syntax error anywhere runs nothing")

	ms = c.query("SELECT 1")
	assert.Equal(t, "TDCZ", types(ms), "and the connection is fine afterwards")
}

func TestTransactionStatusInReadyForQuery(t *testing.T) {
	c := dial(t, startTestServer(t, Config{}))
	c.login("u", "")
	c.query("CREATE TABLE t (id INT PRIMARY KEY)")

	status := func(ms []msg) byte { return ms[len(ms)-1].body[0] }
	assert.Equal(t, byte('T'), status(c.query("BEGIN")))
	assert.Equal(t, byte('T'), status(c.query("INSERT INTO t VALUES (1)")))
	assert.Equal(t, byte('I'), status(c.query("ROLLBACK")))
	ms := c.query("SELECT COUNT(*) FROM t")
	assert.Equal(t, []any{"0"}, dataRow(ms[1].body))

	assert.Equal(t, byte('T'), status(c.query("START TRANSACTION ISOLATION LEVEL SERIALIZABLE")))
	assert.Equal(t, byte('I'), status(c.query("END")))
	ms = c.query("COMMIT")
	assert.Equal(t, "25P01", errFields(ms[0].body)['C'])
}

func TestSetShowAndFriendsAreAccepted(t *testing.T) {
	c := dial(t, startTestServer(t, Config{}))
	c.login("u", "")
	for sql, tag := range map[string]string{
		"SET extra_float_digits = 3": "SET", "SET application_name = 'x'": "SET", "RESET ALL": "RESET", "DISCARD ALL": "DISCARD ALL",
	} {
		ms := c.query(sql)
		assert.Equal(t, "CZ", types(ms), sql)
		assert.Equal(t, tag, cstring(ms[0].body), sql)
	}
	ms := c.query("SHOW server_version")
	require.Equal(t, "TDCZ", types(ms))
	assert.Equal(t, []any{"13.0"}, dataRow(ms[1].body))
	ms = c.query("SHOW nonsense")
	assert.Equal(t, "42704", errFields(ms[0].body)['C'])
}

func TestExtendedProtocolIsRefusedButTheConnectionSurvives(t *testing.T) {
	c := dial(t, startTestServer(t, Config{}))
	c.login("u", "")

	c.send('P', []byte("\x00SELECT 1\x00\x00\x00"))
	c.send('B', []byte("\x00\x00\x00\x00\x00\x00\x00\x00\x00"))
	c.send('E', []byte("\x00\x00\x00\x00\x00"))
	c.send('S', nil)
	ms := c.until('Z')
	assert.Equal(t, "EZ", types(ms), "one error, then nothing until Sync")
	assert.Equal(t, "0A000", errFields(ms[0].body)['C'])

	ms = c.query("SELECT 1")
	assert.Equal(t, "TDCZ", types(ms))
}

func TestPasswordLogin(t *testing.T) {
	password := testPassword(t)
	addr := startTestServer(t, Config{User: "wilfex", Password: password})

	c := dial(t, addr)
	greeting := c.login("wilfex", password)
	assert.Equal(t, byte('Z'), greeting[len(greeting)-1].typ)
	assert.Equal(t, "TDCZ", types(c.query("SELECT 1")))
}

func TestWrongPasswordAndWrongUserAreRefused(t *testing.T) {
	password := testPassword(t)
	addr := startTestServer(t, Config{User: "wilfex", Password: password})

	for _, tc := range []struct{ user, password string }{{"wilfex", "wrong"}, {"someone", password}} {
		c := dial(t, addr)
		c.startup(tc.user)
		m := c.recv()
		require.Equal(t, byte('R'), m.typ)
		require.Equal(t, uint32(10), binary.BigEndian.Uint32(m.body))

		// run the exchange by hand, so that a refusal can be read
		cnonce := "clientNonce0123456789"
		bare := "n=" + tc.user + ",r=" + cnonce
		first := "n,," + bare
		init := append([]byte("SCRAM-SHA-256\x00"), 0, 0, 0, 0)
		binary.BigEndian.PutUint32(init[len(init)-4:], uint32(len(first)))
		c.send('p', append(init, first...))
		m = c.recv()
		serverFirst := string(m.body[4:])
		attrs := map[string]string{}
		for _, a := range strings.Split(serverFirst, ",") {
			attrs[a[:1]] = a[2:]
		}
		salt, _ := base64.StdEncoding.DecodeString(attrs["s"])
		iter, _ := strconv.Atoi(attrs["i"])
		salted := hi(tc.password, salt, iter)
		clientKey := hmacSHA256(salted, []byte("Client Key"))
		stored := sha256.Sum256(clientKey)
		withoutProof := "c=biws,r=" + attrs["r"]
		sig := hmacSHA256(stored[:], []byte(bare+","+serverFirst+","+withoutProof))
		proof := make([]byte, len(sig))
		for i := range proof {
			proof[i] = clientKey[i] ^ sig[i]
		}
		c.send('p', []byte(withoutProof+",p="+base64.StdEncoding.EncodeToString(proof)))

		m = c.recv()
		require.Equal(t, byte('E'), m.typ, "%s", tc.user)
		f := errFields(m.body)
		assert.Equal(t, "28P01", f['C'])
		assert.Equal(t, "FATAL", f['S'])
		_, _, err := readMessage(c.r)
		assert.Error(t, err, "the server closes the connection")
	}
}

func TestAnIdleTransactionIsRolledBackAndReleasesTheDatabase(t *testing.T) {
	addr := startTestServer(t, Config{IdleTx: 150 * time.Millisecond})

	a := dial(t, addr)
	a.login("u", "")
	a.query("CREATE TABLE t (id INT PRIMARY KEY)")
	a.query("BEGIN")
	a.query("INSERT INTO t VALUES (1)")

	m := a.recv() // nothing is sent by us, so the server gives up on us
	require.Equal(t, byte('E'), m.typ)
	f := errFields(m.body)
	assert.Equal(t, "25P03", f['C'])
	assert.Equal(t, "FATAL", f['S'])
	_, _, err := readMessage(a.r)
	assert.Error(t, err)

	b := dial(t, addr)
	b.login("u", "")
	ms := b.query("SELECT COUNT(*) FROM t")
	require.Equal(t, "TDCZ", types(ms), "the database is free again")
	assert.Equal(t, []any{"0"}, dataRow(ms[1].body), "and the transaction was rolled back")
}

func TestTwoConnectionsShareTheDatabase(t *testing.T) {
	addr := startTestServer(t, Config{})
	a, b := dial(t, addr), dial(t, addr)
	a.login("u", "")
	b.login("u", "")
	a.query("CREATE TABLE t (id INT PRIMARY KEY)")
	a.query("INSERT INTO t VALUES (1), (2)")
	ms := b.query("SELECT COUNT(*) FROM t")
	assert.Equal(t, []any{"2"}, dataRow(ms[1].body))
}
