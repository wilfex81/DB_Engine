package pgwire

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	dbengine "github.com/wilfex81/DB_Engine"
	"github.com/wilfex81/DB_Engine/internal/sql"
)

// Config says how to serve.
type Config struct {
	Addr     string        // address to listen on, such as 127.0.0.1:5432
	User     string        // the one user that may log in. Needed when there is a password
	Password string        // empty means no password, which is only allowed on a local address
	IdleTx   time.Duration // a transaction that waits this long for the next message is rolled back. 0 means never
	MaxConns int           // 100 when zero
	Log      io.Writer
}

// Server accepts connections and gives each one a session on the database.
type Server struct {
	db    *dbengine.DB
	cfg   Config
	ln    net.Listener
	creds scramCreds
	sem   chan struct{}

	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Listen binds the address and prepares the server.
func Listen(db *dbengine.DB, cfg Config) (*Server, error) {
	host, _, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("pgwire: bad address %q: %w", cfg.Addr, err)
	}
	if cfg.Password == "" && !isLoopback(host) {
		return nil, errors.New("pgwire: refusing to listen on a non-local address without a password")
	}
	if cfg.Password != "" && cfg.User == "" {
		return nil, errors.New("pgwire: a password needs a user name")
	}
	if cfg.MaxConns <= 0 {
		cfg.MaxConns = 100
	}
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return nil, err
	}
	s := &Server{db: db, cfg: cfg, ln: ln, sem: make(chan struct{}, cfg.MaxConns), conns: map[net.Conn]struct{}{}}
	if cfg.Password != "" {
		salt := make([]byte, 16)
		if _, err := rand.Read(salt); err != nil {
			ln.Close()
			return nil, err
		}
		s.creds = newCreds(cfg.Password, salt, scramIterations)
	}
	return s, nil
}

// Addr is the address the server listens on.
func (s *Server) Addr() string { return s.ln.Addr().String() }

// Serve listens and serves until ctx ends. Then it closes every connection,
// which rolls back their open transactions, and returns.
func Serve(ctx context.Context, db *dbengine.DB, cfg Config) error {
	s, err := Listen(db, cfg)
	if err != nil {
		return err
	}
	return s.Serve(ctx)
}

func (s *Server) logf(format string, args ...any) {
	fmt.Fprintf(s.cfg.Log, format+"\n", args...)
}

func (s *Server) track(nc net.Conn, add bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if add {
		s.conns[nc] = struct{}{}
	} else {
		delete(s.conns, nc)
	}
}

func (s *Server) closeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for nc := range s.conns {
		_ = nc.Close()
	}
}

func (s *Server) Serve(ctx context.Context) error {
	s.logf("dbengine PostgreSQL protocol: %s", s.Addr())
	if s.cfg.Password == "" {
		s.logf("no password is set: any user name is accepted, from this machine only")
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
		case <-done:
		}
		_ = s.ln.Close()
		s.closeAll()
	}()

	var wg sync.WaitGroup
	var serveErr error
	for {
		nc, err := s.ln.Accept()
		if err != nil {
			if ctx.Err() == nil {
				serveErr = err
			}
			break
		}
		select {
		case s.sem <- struct{}{}:
		default:
			c := &conn{s: s, nc: nc, w: bufio.NewWriter(nc)}
			c.fatal("53300", "too many connections")
			_ = nc.Close()
			continue
		}
		s.track(nc, true)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-s.sem }()
			defer s.track(nc, false)
			s.handle(nc)
		}()
	}
	close(done)
	s.closeAll()
	wg.Wait()
	return serveErr
}

type conn struct {
	s    *Server
	nc   net.Conn
	r    *bufio.Reader
	w    *bufio.Writer
	sess *dbengine.Session
	m    msgBuf
	skip bool // after an unsupported message: ignore everything until Sync

	stmts   map[string]*prepared
	portals map[string]*portal
}

func (s *Server) handle(nc net.Conn) {
	defer nc.Close()
	defer func() {
		if r := recover(); r != nil {
			s.logf("connection from %s stopped by a bug: %v", nc.RemoteAddr(), r)
		}
	}()
	c := &conn{s: s, nc: nc, r: bufio.NewReaderSize(nc, 32<<10),
		w:     bufio.NewWriterSize(nc, 32<<10),
		stmts: map[string]*prepared{}, portals: map[string]*portal{}}

	_ = nc.SetDeadline(time.Now().Add(15 * time.Second))
	user, ok := c.startup()
	if !ok {
		return
	}
	if !c.authenticate(user) {
		s.logf("login failed for %q from %s", user, nc.RemoteAddr())
		return
	}
	_ = nc.SetDeadline(time.Time{})

	c.sess = s.db.NewSession()
	defer c.sess.Close() // rolls back a transaction that is still open
	c.greet(user)
	c.loop()
}

// ---- writing

func (c *conn) send(m *msgBuf) {
	binary.BigEndian.PutUint32(m.b[1:5], uint32(len(m.b)-1))
	_, _ = c.w.Write(m.b) // a failure sticks in the writer, and flush reports it
}

func (c *conn) flush() error {
	_ = c.nc.SetWriteDeadline(time.Now().Add(30 * time.Second))
	return c.w.Flush()
}

func (c *conn) errorMsg(severity, code, msg string, pos int) {
	var m msgBuf
	m.start('E')
	m.byte('S')
	m.str(severity)
	m.byte('V')
	m.str(severity)
	m.byte('C')
	m.str(code)
	m.byte('M')
	m.str(msg)
	if pos > 0 {
		m.byte('P')
		m.str(strconv.Itoa(pos))
	}
	m.byte(0)
	c.send(&m)
}

func (c *conn) fatal(code, msg string) {
	c.errorMsg("FATAL", code, msg, 0)
	_ = c.flush()
}

func (c *conn) auth(code int32, data string) {
	c.m.start('R')
	c.m.i32(code)
	c.m.raw([]byte(data))
	c.send(&c.m)
}

func (c *conn) ready() {
	status := byte('I')
	if c.sess != nil && c.sess.InTransaction() {
		status = 'T'
	}
	c.m.start('Z')
	c.m.byte(status)
	c.send(&c.m)
}

func (c *conn) complete(tag string) {
	c.m.start('C')
	c.m.str(tag)
	c.send(&c.m)
}

// ---- startup and login

func parseParams(b []byte) map[string]string {
	out := map[string]string{}
	parts := strings.Split(string(b), "\x00")
	for i := 0; i+1 < len(parts); i += 2 {
		if parts[i] == "" {
			break
		}
		out[parts[i]] = parts[i+1]
	}
	return out
}

func (c *conn) startup() (string, bool) {
	for {
		var lenBuf [4]byte
		if _, err := io.ReadFull(c.r, lenBuf[:]); err != nil {
			return "", false
		}
		n := int(binary.BigEndian.Uint32(lenBuf[:]))
		if n < 8 || n > maxStartup {
			c.fatal("08P01", "invalid startup packet length")
			return "", false
		}
		body := make([]byte, n-4)
		if _, err := io.ReadFull(c.r, body); err != nil {
			return "", false
		}
		code := binary.BigEndian.Uint32(body[:4])
		switch code {
		case sslRequest, gssRequest:
			_, _ = c.w.Write([]byte{'N'}) // not supported: the client goes on without it
			if c.flush() != nil {
				return "", false
			}
			continue
		case cancelRequest:
			return "", false // there is nothing to cancel yet
		}

		major, minor := code>>16, code&0xffff
		if major != 3 {
			c.fatal("0A000", fmt.Sprintf("unsupported frontend protocol %d.%d", major, minor))
			return "", false
		}
		params := parseParams(body[4:])
		var unknown []string
		for k := range params {
			if strings.HasPrefix(k, "_pq_.") {
				unknown = append(unknown, k)
			}
		}
		if minor > 0 || len(unknown) > 0 { // we speak 3.0
			c.m.start('v')
			c.m.i32(0)
			c.m.i32(int32(len(unknown)))
			for _, k := range unknown {
				c.m.str(k)
			}
			c.send(&c.m)
		}
		user := params["user"]
		if user == "" {
			c.fatal("28000", "no user name was given in the startup packet")
			return "", false
		}
		return user, true
	}
}

func parseSASLInitial(p []byte) (mech string, data []byte, ok bool) {
	i := strings.IndexByte(string(p), 0)
	if i < 0 || len(p) < i+5 {
		return "", nil, false
	}
	mech = string(p[:i])
	n := int32(binary.BigEndian.Uint32(p[i+1 : i+5]))
	rest := p[i+5:]
	if n < 0 {
		return mech, nil, true
	}
	if int(n) > len(rest) {
		return "", nil, false
	}
	return mech, rest[:n], true
}

func (c *conn) authenticate(user string) bool {
	if c.s.cfg.Password == "" {
		c.auth(0, "")
		return true
	}
	fail := func() bool {
		c.fatal("28P01", fmt.Sprintf("password authentication failed for user %q", user))
		return false
	}

	c.auth(10, "SCRAM-SHA-256\x00\x00")
	if c.flush() != nil {
		return false
	}
	typ, payload, err := readMessage(c.r)
	if err != nil || typ != 'p' {
		return false
	}
	mech, data, ok := parseSASLInitial(payload)
	if !ok || mech != "SCRAM-SHA-256" {
		return fail()
	}
	sc := newScramServer(c.s.creds, randomNonce())
	serverFirst, err := sc.first(string(data))
	if err != nil {
		return fail()
	}
	c.auth(11, serverFirst)
	if c.flush() != nil {
		return false
	}
	typ, payload, err = readMessage(c.r)
	if err != nil || typ != 'p' {
		return false
	}
	serverFinal, err := sc.final(string(payload))
	if err != nil || user != c.s.cfg.User { // the exchange runs fully even for a wrong user name
		return fail()
	}
	c.auth(12, serverFinal)
	c.auth(0, "")
	return true
}

var settings = map[string]string{
	"server_version":              "13.0",
	"server_encoding":             "UTF8",
	"client_encoding":             "UTF8",
	"standard_conforming_strings": "on",
	"datestyle":                   "ISO, MDY",
	"timezone":                    "UTC",
	"integer_datetimes":           "on",
	"intervalstyle":               "postgres",
	"transaction_isolation":       "serializable",
	"search_path":                 "public",
	"max_identifier_length":       "63",
	"is_superuser":                "off",
}

// reported to every client at login, under the names that libpq expects
var reported = []string{"server_version", "server_encoding", "client_encoding", "standard_conforming_strings",
	"DateStyle", "TimeZone", "integer_datetimes", "IntervalStyle", "is_superuser"}

func (c *conn) greet(user string) {
	for _, name := range reported {
		c.m.start('S')
		c.m.str(name)
		if name == "is_superuser" {
			c.m.str("off")
		} else {
			c.m.str(settings[strings.ToLower(name)])
		}
		c.send(&c.m)
	}
	c.m.start('S')
	c.m.str("session_authorization")
	c.m.str(user)
	c.send(&c.m)

	var key [8]byte
	_, _ = rand.Read(key[:])
	c.m.start('K')
	c.m.i32(int32(binary.BigEndian.Uint32(key[:4]) & 0x7fffffff))
	c.m.i32(int32(binary.BigEndian.Uint32(key[4:])))
	c.send(&c.m)
	c.ready()
	_ = c.flush()
}

// ---- the message loop

func (c *conn) loop() {
	for {
		if idle := c.s.cfg.IdleTx; idle > 0 && c.sess.InTransaction() {
			_ = c.nc.SetReadDeadline(time.Now().Add(idle))
		} else {
			_ = c.nc.SetReadDeadline(time.Time{})
		}
		typ, payload, err := readMessage(c.r)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() && c.sess.InTransaction() {
				c.fatal("25P03", "terminating connection due to idle-in-transaction timeout")
			}
			return
		}
		if c.skip && typ != 'S' && typ != 'X' {
			continue
		}
		switch typ {
		case 'Q':
			if !c.query(cstring(payload)) {
				return
			}
		case 'X':
			return
		case 'S':
			c.skip = false
			if !c.sess.InTransaction() {
				clear(c.portals) // portals end with the transaction
			}
			c.ready()
			if c.flush() != nil {
				return
			}
		case 'P':
			c.parse(payload)
		case 'B':
			c.bind(payload)
		case 'D':
			c.describe(payload)
		case 'E':
			c.execute(payload)
		case 'C':
			c.closeMsg(payload)
		case 'H':
			if c.flush() != nil {
				return
			}
		case 'F':
			c.fail("0A000", "the function call protocol is not supported")
		default:
			c.fatal("08P01", fmt.Sprintf("unexpected message type %q", typ))
			return
		}
	}
}

// ---- queries

type piece struct {
	sql    string
	offset int    // where it starts in the query, counted in characters
	word   string // its first word, in capitals
}

func firstWord(s string) string {
	end := 0
	for end < len(s) && (s[end] == '_' || (s[end] >= 'a' && s[end] <= 'z') || (s[end] >= 'A' && s[end] <= 'Z')) {
		end++
	}
	return strings.ToUpper(s[:end])
}

// splitStatements cuts a query at its semicolons. Strings, quoted names and
// comments are skipped, so a semicolon inside them does not count. Pieces that
// hold nothing but comments and white space are dropped.
func splitStatements(q string) []piece {
	rs := []rune(q)
	var out []piece
	start := 0
	cut := func(end int) {
		s := start
		for s < end {
			switch {
			case unicode.IsSpace(rs[s]):
				s++
				continue
			case rs[s] == '-' && s+1 < end && rs[s+1] == '-':
				for s < end && rs[s] != '\n' {
					s++
				}
				continue
			}
			break
		}
		text := strings.TrimRight(string(rs[s:end]), " \t\r\n;")
		if text == "" {
			return
		}
		out = append(out, piece{sql: text, offset: s, word: firstWord(text)})
	}

	i := 0
	for i < len(rs) {
		switch ch := rs[i]; {
		case ch == '\'' || ch == '"':
			i++
			for i < len(rs) {
				if rs[i] == ch {
					if i+1 < len(rs) && rs[i+1] == ch {
						i += 2
						continue
					}
					break
				}
				i++
			}
			i++
		case ch == '-' && i+1 < len(rs) && rs[i+1] == '-':
			for i < len(rs) && rs[i] != '\n' {
				i++
			}
		case ch == ';':
			cut(i + 1)
			start = i + 1
			i++
		default:
			i++
		}
	}
	cut(len(rs))
	return out
}

// runeIndex turns a line and a column (both counted from 1) of a text into a
// position counted in characters from 0.
func runeIndex(text string, line, col int) int {
	l, cl, idx := 1, 1, 0
	for _, r := range text {
		if l == line && cl == col {
			return idx
		}
		if r == '\n' {
			if l == line {
				return idx // the column is past the end of the line: stop at its end
			}
			l++
			cl = 1
		} else {
			cl++
		}
		idx++
	}
	return idx
}

// query runs one simple query message. It returns false when the connection
// is lost.
func (c *conn) query(q string) bool {
	pieces := splitStatements(q)
	if len(pieces) == 0 {
		c.m.start('I') // EmptyQueryResponse
		c.send(&c.m)
		c.ready()
		return c.flush() == nil
	}

	// A syntax error anywhere stops the whole query before anything runs.
	for _, p := range pieces {
		if handledHere(p.word) {
			continue
		}
		if _, err := sql.ParseStatement(p.sql); err != nil {
			c.sendEngineError(err, p, true)
			c.ready()
			return c.flush() == nil
		}
	}
	for _, p := range pieces {
		if !c.runPiece(p) {
			break
		}
	}
	c.ready()
	return c.flush() == nil
}

func handledHere(word string) bool {
	switch word {
	case "SET", "RESET", "SHOW", "DEALLOCATE", "DISCARD", "BEGIN", "START", "END", "ABORT":
		return true
	}
	return false
}

func (c *conn) runPiece(p piece) bool {
	switch p.word {
	case "SET", "RESET", "DEALLOCATE":
		c.complete(p.word)
		return true
	case "DISCARD":
		c.complete("DISCARD ALL")
		return true
	case "SHOW":
		return c.show(p)
	case "BEGIN", "START": // BEGIN ISOLATION LEVEL ... and START TRANSACTION ... are taken as plain BEGIN
		return c.exec(p, "BEGIN", false)
	case "END":
		return c.exec(p, "COMMIT", false)
	case "ABORT":
		return c.exec(p, "ROLLBACK", false)
	}
	return c.exec(p, p.sql, true)
}

func (c *conn) exec(p piece, text string, positions bool) bool {
	res, err := c.sess.Exec(text)
	if err != nil {
		c.sendEngineError(err, p, positions)
		return false
	}
	c.sendResult(res)
	return true
}

func (c *conn) show(p piece) bool {
	name := strings.ToLower(strings.TrimSpace(p.sql[len("SHOW"):]))
	val, ok := settings[name]
	if !ok {
		c.errorMsg("ERROR", "42704", fmt.Sprintf("unrecognized configuration parameter %q", name), 0)
		return false
	}
	c.rowDescription([]string{name}, []int32{oidText}, []int16{-1}, nil)
	c.m.start('D')
	c.m.i16(1)
	c.m.i32(int32(len(val)))
	c.m.raw([]byte(val))
	c.send(&c.m)
	c.complete("SHOW")
	return true
}

func (c *conn) rowDescription(names []string, oids []int32, sizes []int16, formats []int16) {
	c.m.start('T')
	c.m.i16(len(names))
	for i, n := range names {
		c.m.str(n)
		c.m.i32(0) // table
		c.m.i16(0) // column number
		c.m.i32(oids[i])
		c.m.i16(int(sizes[i]))
		c.m.i32(-1) // type modifier
		if i < len(formats) {
			c.m.i16(int(formats[i]))
		} else {
			c.m.i16(0)
		}
	}
	c.send(&c.m)
}

func typeInfo(t dbengine.Type) (int32, int16) {
	switch t {
	case dbengine.Int:
		return oidInt8, 8
	case dbengine.Float:
		return oidFloat8, 8
	case dbengine.Bool:
		return oidBool, 1
	}
	return oidText, -1
}

// pgFloat prints a float the way PostgreSQL does: the shortest text that reads
// back exactly, in exponent form only for very large and very small numbers.
func pgFloat(f float64) string {
	a := math.Abs(f)
	if a != 0 && (a < 1e-4 || a >= 1e15) {
		return strconv.FormatFloat(f, 'g', -1, 64)
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

func cellText(v dbengine.Value) string {
	switch v.Type() {
	case dbengine.Int:
		return strconv.FormatInt(v.Int(), 10)
	case dbengine.Float:
		return pgFloat(v.Float())
	case dbengine.Bool:
		if v.Bool() {
			return "t"
		}
		return "f"
	}
	return v.Text()
}

// fixTag gives INSERT the form that clients expect: INSERT, an object number
// that is always 0, and the row count.
func fixTag(tag string) string {
	if n, ok := strings.CutPrefix(tag, "INSERT "); ok && !strings.Contains(n, " ") {
		return "INSERT 0 " + n
	}
	return tag
}

func (c *conn) sendResult(res *dbengine.Result) {
	if res.Columns != nil {
		names := make([]string, len(res.Columns))
		oids := make([]int32, len(res.Columns))
		sizes := make([]int16, len(res.Columns))
		for i, col := range res.Columns {
			names[i] = col.Name
			oids[i], sizes[i] = typeInfo(col.Type)
		}
		c.rowDescription(names, oids, sizes, nil)
		for _, row := range res.Rows {
			c.dataRow(row, nil)
		}
		for _, row := range res.Rows {
			c.m.start('D')
			c.m.i16(len(row))
			for _, v := range row {
				if v.IsNull() {
					c.m.i32(-1)
					continue
				}
				s := cellText(v)
				c.m.i32(int32(len(s)))
				c.m.raw([]byte(s))
			}
			c.send(&c.m)
		}
	}
	c.complete(fixTag(res.Tag))
}

// ---- errors

func bindCode(msg string) string {
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "already exists"):
		return "42P07"
	case strings.Contains(low, "ambiguous"):
		return "42702"
	case strings.Contains(low, "table") && (strings.Contains(low, "unknown") || strings.Contains(low, "not exist") || strings.Contains(low, "no such")):
		return "42P01"
	case strings.Contains(low, "column") && (strings.Contains(low, "unknown") || strings.Contains(low, "not exist") || strings.Contains(low, "no such")):
		return "42703"
	}
	return "42000"
}

func runtimeCode(msg string) string {
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "division by zero"):
		return "22012"
	case strings.Contains(low, "overflow") || strings.Contains(low, "out of range"):
		return "22003"
	}
	return "22000"
}

// classify finds the SQLSTATE of an error, its text, and where in the
// statement it happened.
func classify(err error) (code, msg string, line, col int) {
	var se *dbengine.SyntaxError
	var be *dbengine.BindError
	var re *dbengine.RuntimeError
	switch {
	case errors.As(err, &se):
		return "42601", se.Msg, se.Pos.Line, se.Pos.Col
	case errors.As(err, &be):
		return bindCode(be.Msg), be.Msg, be.Pos.Line, be.Pos.Col
	case errors.As(err, &re):
		return runtimeCode(re.Msg), re.Msg, re.Pos.Line, re.Pos.Col
	case errors.Is(err, dbengine.ErrUniqueViolation):
		return "23505", err.Error(), 0, 0
	case errors.Is(err, dbengine.ErrNoTransaction):
		return "25P01", err.Error(), 0, 0
	case errors.Is(err, dbengine.ErrInTransaction):
		return "25001", err.Error(), 0, 0
	case errors.Is(err, dbengine.ErrFailed):
		return "58000", err.Error(), 0, 0
	case errors.Is(err, dbengine.ErrClosed):
		return "57P01", err.Error(), 0, 0
	}
	return "XX000", err.Error(), 0, 0
}

func (c *conn) sendEngineError(err error, p piece, positions bool) {
	code, msg, line, col := classify(err)
	pos := 0
	if positions && line > 0 {
		pos = p.offset + runeIndex(p.sql, line, col) + 1
	}
	c.errorMsg("ERROR", code, msg, pos)
}
