package pgwire

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	dbengine "github.com/wilfex81/DB_Engine"
	"github.com/wilfex81/DB_Engine/internal/sql"
	"github.com/wilfex81/DB_Engine/internal/types"
)

const (
	maxPrepared = 1000
	maxPortals  = 1000
)

// prepared is a statement made by Parse.
type prepared struct {
	piece   piece
	empty   bool   // the query held nothing
	show    string // set for SHOW: the name asked for
	nparams int
	oids    []int32               // the type of each parameter as the client sees it
	types   []dbengine.Type       // and as the engine sees it
	desc    *dbengine.Description // set when the engine bound the statement
	catalog bool
}

func (st *prepared) columns() []dbengine.Column {
	if st.show != "" {
		return []dbengine.Column{{Name: st.show, Type: dbengine.Text}}
	}
	if st.desc != nil {
		return st.desc.Columns
	}
	return nil
}

// portal is a prepared statement with its parameters, ready to run.
type portal struct {
	stmt   *prepared
	values []dbengine.Value
	rcodes []int16          // the formats the client asked for in the result
	res    *dbengine.Result // set by the first Execute
	pos    int              // the next row to send, for a portal that was suspended
}

// reader takes apart the body of a message. A body that is too short sets bad.
type reader struct {
	b   []byte
	bad bool
}

func (r *reader) take(n int) []byte {
	if n < 0 || n > len(r.b) {
		r.bad, r.b = true, nil
		return nil
	}
	out := r.b[:n]
	r.b = r.b[n:]
	return out
}

func (r *reader) byte() byte {
	if b := r.take(1); len(b) == 1 {
		return b[0]
	}
	return 0
}

func (r *reader) i16() int {
	if b := r.take(2); len(b) == 2 {
		return int(int16(binary.BigEndian.Uint16(b)))
	}
	return 0
}

func (r *reader) i32() int {
	if b := r.take(4); len(b) == 4 {
		return int(int32(binary.BigEndian.Uint32(b)))
	}
	return 0
}

func (r *reader) cstr() string {
	i := bytes.IndexByte(r.b, 0)
	if i < 0 {
		r.bad, r.b = true, nil
		return ""
	}
	s := string(r.b[:i])
	r.b = r.b[i+1:]
	return s
}

// fail sends an error and makes the connection ignore messages until Sync.
func (c *conn) fail(code, msg string) {
	c.errorMsg("ERROR", code, msg, 0)
	c.skip = true
	_ = c.flush()
}

func (c *conn) failEngine(err error, p piece, positions bool) {
	c.sendEngineError(err, p, positions)
	c.skip = true
	_ = c.flush()
}

// oidType is the engine type for a type number that a client declared. Types
// that the engine does not have, such as dates, arrive as text.
func oidType(oid int32) (dbengine.Type, bool) {
	switch oid {
	case 0, 705: // unspecified, unknown
		return 0, false
	case oidBool:
		return dbengine.Bool, true
	case 20, 21, 23, 26: // int8, int2, int4, oid
		return dbengine.Int, true
	case 700, 701, 1700: // float4, float8, numeric
		return dbengine.Float, true
	}
	return dbengine.Text, true
}

// ---- Parse

func (c *conn) parse(payload []byte) {
	r := reader{b: payload}
	name, query := r.cstr(), r.cstr()
	n := r.i16()
	if r.bad || n < 0 {
		c.fail("08P01", "malformed Parse message")
		return
	}
	declared := make([]int32, n)
	for i := range declared {
		declared[i] = int32(r.i32())
	}
	if r.bad {
		c.fail("08P01", "malformed Parse message")
		return
	}
	if name != "" {
		if _, ok := c.stmts[name]; ok {
			c.fail("42P05", fmt.Sprintf("prepared statement %q already exists", name))
			return
		}
		if len(c.stmts) >= maxPrepared {
			c.fail("53400", "too many prepared statements")
			return
		}
	}

	st := &prepared{}
	pieces := splitStatements(query)
	switch {
	case len(pieces) > 1:
		c.fail("42601", "cannot insert multiple commands into a prepared statement")
		return
	case len(pieces) == 0:
		st.empty = true
		st.nparams = len(declared)
		st.types = make([]dbengine.Type, st.nparams)
		st.oids = declared
	default:
		if !c.analyze(st, pieces[0], declared) {
			return
		}
	}
	c.stmts[name] = st
	c.m.start('1') // ParseComplete
	c.send(&c.m)
}

// analyze finds out what a statement takes and gives. It reports its own
// errors, and returns false for them.
func (c *conn) analyze(st *prepared, p piece, declared []int32) bool {
	st.piece = p
	hints := map[int]dbengine.Type{}
	for i, oid := range declared {
		if t, ok := oidType(oid); ok {
			hints[i] = t
		}
	}
	n := max(dbengine.ParamCount(p.sql), len(declared))
	if n > dbengine.MaxParams {
		c.fail("54000", "too many parameters")
		return false
	}
	st.nparams = n
	st.types = make([]dbengine.Type, n)
	for i := range st.types {
		st.types[i] = dbengine.Text
	}

	switch {
	case isCatalogQuery(p.sql):
		res, ok := c.catalogQuery(p.sql)
		if !ok {
			c.fail("0A000", catalogUnsupported)
			return false
		}
		st.catalog = true
		st.desc = &dbengine.Description{Columns: res.toResult().Columns}
	case handledHere(p.word):
		if p.word == "SHOW" {
			name := strings.ToLower(strings.TrimSpace(p.sql[len("SHOW"):]))
			if _, ok := settings[name]; !ok {
				c.fail("42704", fmt.Sprintf("unrecognized configuration parameter %q", name))
				return false
			}
			st.show = name
		}
		for i, t := range hints {
			st.types[i] = t
		}
	case n > 0 || p.word == "SELECT":
		d, err := c.sess.Describe(p.sql, hints)
		if err != nil {
			c.failEngine(err, p, true)
			return false
		}
		st.desc = d
		copy(st.types, d.Params)
	default:
		if _, err := sql.ParseStatement(p.sql); err != nil {
			c.failEngine(err, p, true)
			return false
		}
	}

	st.oids = make([]int32, n)
	for i := range st.oids {
		if i < len(declared) && declared[i] != 0 && declared[i] != 705 {
			st.oids[i] = declared[i] // the client keeps the type it asked for
		} else {
			st.oids[i], _ = typeInfo(st.types[i])
		}
	}
	return true
}

// ---- Bind

func decodeParam(t dbengine.Type, format int16, b []byte) (dbengine.Value, error) {
	if format == 0 {
		s := string(b)
		switch t {
		case dbengine.Int:
			n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
			if err != nil {
				return dbengine.Value{}, fmt.Errorf("%q is not a whole number", short(s))
			}
			return types.NewInt(n), nil
		case dbengine.Float:
			f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
				return dbengine.Value{}, fmt.Errorf("%q is not a number", short(s))
			}
			return types.NewFloat(f), nil
		case dbengine.Bool:
			switch strings.ToLower(strings.TrimSpace(s)) {
			case "t", "true", "1", "yes", "y", "on":
				return types.NewBool(true), nil
			case "f", "false", "0", "no", "n", "off":
				return types.NewBool(false), nil
			}
			return dbengine.Value{}, fmt.Errorf("%q is not a boolean", short(s))
		}
		return decodeText(b)
	}

	switch t {
	case dbengine.Int:
		switch len(b) {
		case 2:
			return types.NewInt(int64(int16(binary.BigEndian.Uint16(b)))), nil
		case 4:
			return types.NewInt(int64(int32(binary.BigEndian.Uint32(b)))), nil
		case 8:
			return types.NewInt(int64(binary.BigEndian.Uint64(b))), nil
		}
		return dbengine.Value{}, fmt.Errorf("a binary integer has 2, 4 or 8 bytes, not %d", len(b))
	case dbengine.Float:
		switch len(b) {
		case 4:
			return types.NewFloat(float64(math.Float32frombits(binary.BigEndian.Uint32(b)))), nil
		case 8:
			f := math.Float64frombits(binary.BigEndian.Uint64(b))
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return dbengine.Value{}, fmt.Errorf("NaN and infinity are not supported")
			}
			return types.NewFloat(f), nil
		}
		return dbengine.Value{}, fmt.Errorf("a binary float has 4 or 8 bytes, not %d (binary numeric is not supported: use text)", len(b))
	case dbengine.Bool:
		if len(b) != 1 {
			return dbengine.Value{}, fmt.Errorf("a binary boolean has 1 byte, not %d", len(b))
		}
		return types.NewBool(b[0] != 0), nil
	}
	return decodeText(b)
}

func decodeText(b []byte) (dbengine.Value, error) {
	if !utf8.Valid(b) {
		return dbengine.Value{}, fmt.Errorf("the text is not valid UTF-8")
	}
	if len(b) > 65535 {
		return dbengine.Value{}, fmt.Errorf("the text is longer than 65535 bytes")
	}
	return types.NewText(string(b)), nil
}

func short(s string) string {
	if len(s) > 30 {
		return s[:30] + "..."
	}
	return s
}

func (c *conn) bind(payload []byte) {
	r := reader{b: payload}
	portalName, stmtName := r.cstr(), r.cstr()
	nf := r.i16()
	if r.bad || nf < 0 {
		c.fail("08P01", "malformed Bind message")
		return
	}
	fcodes := make([]int16, nf)
	for i := range fcodes {
		fcodes[i] = int16(r.i16())
	}
	np := r.i16()
	if r.bad || np < 0 {
		c.fail("08P01", "malformed Bind message")
		return
	}
	raw := make([][]byte, np)
	isNull := make([]bool, np)
	for i := 0; i < np; i++ {
		l := r.i32()
		if l < 0 {
			isNull[i] = true
			continue
		}
		raw[i] = r.take(l)
	}
	nr := r.i16()
	if r.bad || nr < 0 {
		c.fail("08P01", "malformed Bind message")
		return
	}
	rcodes := make([]int16, nr)
	for i := range rcodes {
		rcodes[i] = int16(r.i16())
	}
	if r.bad {
		c.fail("08P01", "malformed Bind message")
		return
	}

	st, ok := c.stmts[stmtName]
	if !ok {
		c.fail("26000", fmt.Sprintf("prepared statement %q does not exist", stmtName))
		return
	}
	if np != st.nparams {
		c.fail("08P01", fmt.Sprintf("bind message supplies %d parameters, but prepared statement %q requires %d", np, stmtName, st.nparams))
		return
	}
	if portalName != "" {
		if _, exists := c.portals[portalName]; exists {
			c.fail("42P03", fmt.Sprintf("portal %q already exists", portalName))
			return
		}
		if len(c.portals) >= maxPortals {
			c.fail("53400", "too many portals")
			return
		}
	}
	if len(fcodes) > 1 && len(fcodes) != np {
		c.fail("08P01", fmt.Sprintf("got %d parameter format codes for %d parameters", len(fcodes), np))
		return
	}
	for _, f := range append(append([]int16(nil), fcodes...), rcodes...) {
		if f != 0 && f != 1 {
			c.fail("08P01", fmt.Sprintf("unknown format code %d", f))
			return
		}
	}
	if len(rcodes) > 1 && len(rcodes) != len(st.columns()) {
		c.fail("08P01", fmt.Sprintf("got %d result format codes for %d columns", len(rcodes), len(st.columns())))
		return
	}

	values := make([]dbengine.Value, np)
	for i := range values {
		format := int16(0)
		switch len(fcodes) {
		case 0:
		case 1:
			format = fcodes[0]
		default:
			format = fcodes[i]
		}
		if isNull[i] {
			values[i] = types.Null(st.types[i])
			continue
		}
		v, err := decodeParam(st.types[i], format, raw[i])
		if err != nil {
			c.fail("22P02", fmt.Sprintf("invalid value for parameter $%d: %v", i+1, err))
			return
		}
		values[i] = v
	}

	c.portals[portalName] = &portal{stmt: st, values: values, rcodes: rcodes}
	c.m.start('2') // BindComplete
	c.send(&c.m)
}

// ---- Describe

// formats is the format of each of n result columns, from the codes that Bind
// carried: none means text, one means all, otherwise one for each.
func formats(rcodes []int16, n int) []int16 {
	out := make([]int16, n)
	switch len(rcodes) {
	case 0:
	case 1:
		for i := range out {
			out[i] = rcodes[0]
		}
	default:
		copy(out, rcodes)
	}
	return out
}

func (c *conn) rowsOrNoData(st *prepared, rcodes []int16) {
	cols := st.columns()
	if cols == nil {
		c.m.start('n') // NoData
		c.send(&c.m)
		return
	}
	names := make([]string, len(cols))
	oids := make([]int32, len(cols))
	sizes := make([]int16, len(cols))
	for i, col := range cols {
		names[i] = col.Name
		oids[i], sizes[i] = typeInfo(col.Type)
	}
	c.rowDescription(names, oids, sizes, formats(rcodes, len(cols)))
}

func (c *conn) describe(payload []byte) {
	r := reader{b: payload}
	kind, name := r.byte(), r.cstr()
	if r.bad {
		c.fail("08P01", "malformed Describe message")
		return
	}
	switch kind {
	case 'S':
		st, ok := c.stmts[name]
		if !ok {
			c.fail("26000", fmt.Sprintf("prepared statement %q does not exist", name))
			return
		}
		c.m.start('t') // ParameterDescription
		c.m.i16(len(st.oids))
		for _, oid := range st.oids {
			c.m.i32(oid)
		}
		c.send(&c.m)
		c.rowsOrNoData(st, nil)
	case 'P':
		p, ok := c.portals[name]
		if !ok {
			c.fail("34000", fmt.Sprintf("portal %q does not exist", name))
			return
		}
		c.rowsOrNoData(p.stmt, p.rcodes)
	default:
		c.fail("08P01", fmt.Sprintf("unknown Describe target %q", kind))
	}
}

// ---- Execute

func binaryCell(v dbengine.Value) []byte {
	switch v.Type() {
	case dbengine.Int:
		return binary.BigEndian.AppendUint64(nil, uint64(v.Int()))
	case dbengine.Float:
		return binary.BigEndian.AppendUint64(nil, math.Float64bits(v.Float()))
	case dbengine.Bool:
		if v.Bool() {
			return []byte{1}
		}
		return []byte{0}
	}
	return []byte(v.Text())
}

func (c *conn) dataRow(row []dbengine.Value, formats []int16) {
	c.m.start('D')
	c.m.i16(len(row))
	for i, v := range row {
		if v.IsNull() {
			c.m.i32(-1)
			continue
		}
		var b []byte
		if i < len(formats) && formats[i] == 1 {
			b = binaryCell(v)
		} else {
			b = []byte(cellText(v))
		}
		c.m.i32(int32(len(b)))
		c.m.raw(b)
	}
	c.send(&c.m)
}

// runPrepared runs the statement of a portal. It reports its own errors.
func (c *conn) runPrepared(p *portal) (*dbengine.Result, bool) {
	st := p.stmt
	if st.catalog {
		res, ok := c.catalogQuery(st.piece.sql)
		if !ok {
			c.fail("0A000", catalogUnsupported)
			return nil, false
		}
		return res.toResult(), true
	}
	switch st.piece.word {
	case "SET", "RESET", "DEALLOCATE":
		return &dbengine.Result{Tag: st.piece.word}, true
	case "DISCARD":
		return &dbengine.Result{Tag: "DISCARD ALL"}, true
	case "SHOW":
		return &dbengine.Result{Tag: "SHOW", Columns: st.columns(), Rows: [][]dbengine.Value{{types.NewText(settings[st.show])}}}, true
	}

	text, positions := st.piece.sql, true
	switch st.piece.word {
	case "BEGIN", "START":
		text, positions = "BEGIN", false
	case "END":
		text, positions = "COMMIT", false
	case "ABORT":
		text, positions = "ROLLBACK", false
	}
	var res *dbengine.Result
	var err error
	if positions {
		res, err = c.sess.ExecParams(text, p.values)
	} else {
		res, err = c.sess.Exec(text)
	}
	if err != nil {
		c.failEngine(err, st.piece, positions)
		return nil, false
	}
	return res, true
}

func (c *conn) execute(payload []byte) {
	r := reader{b: payload}
	name := r.cstr()
	limit := r.i32()
	if r.bad {
		c.fail("08P01", "malformed Execute message")
		return
	}
	p, ok := c.portals[name]
	if !ok {
		c.fail("34000", fmt.Sprintf("portal %q does not exist", name))
		return
	}
	if p.stmt.empty {
		c.m.start('I')
		c.send(&c.m)
		return
	}
	if p.res == nil {
		res, ok := c.runPrepared(p)
		if !ok {
			return
		}
		p.res, p.pos = res, 0
	}

	res := p.res
	if res.Columns != nil {
		fm := formats(p.rcodes, len(res.Columns))
		for sent := 0; p.pos < len(res.Rows); sent++ {
			if limit > 0 && sent >= limit {
				c.m.start('s') // PortalSuspended: the client may Execute again for more
				c.send(&c.m)
				return
			}
			c.dataRow(res.Rows[p.pos], fm)
			p.pos++
		}
	}
	c.complete(fixTag(res.Tag))
	p.res, p.pos = nil, 0
}

// ---- Close

func (c *conn) closeMsg(payload []byte) {
	r := reader{b: payload}
	kind, name := r.byte(), r.cstr()
	if r.bad {
		c.fail("08P01", "malformed Close message")
		return
	}
	switch kind {
	case 'S':
		delete(c.stmts, name)
	case 'P':
		delete(c.portals, name)
	default:
		c.fail("08P01", fmt.Sprintf("unknown Close target %q", kind))
		return
	}
	c.m.start('3') // CloseComplete
	c.send(&c.m)
}
