package pgwire

import (
	"fmt"
	"hash/fnv"
	"regexp"
	"sort"
	"strconv"
	"strings"

	dbengine "github.com/wilfex81/DB_Engine"
	"github.com/wilfex81/DB_Engine/internal/types"
)

// This file answers the queries that psql sends for \dt, \d, \di, \dn, \l and
// \d NAME. The queries use SQL that the engine does not have yet, so they are
// recognized by their shape and answered from the real catalog. Each answer is
// built from what the query asks for: the columns come from its select list, so
// the answers also fit other versions of psql that ask for more or fewer columns.

var catalogRef = regexp.MustCompile(`(?i)\b(?:from|join)\s+(?:pg_catalog|information_schema)\.`)

// isCatalogQuery reports whether a query reads the system catalog.
func isCatalogQuery(q string) bool { return catalogRef.MatchString(q) }

type catResult struct {
	cols []string
	rows [][]*string // a nil cell is NULL
}

func str(v string) *string { return &v }

func yn(b bool) *string {
	if b {
		return str("t")
	}
	return str("f")
}

func (r *catResult) toResult() *dbengine.Result {
	cols := make([]dbengine.Column, len(r.cols))
	for i, n := range r.cols {
		cols[i] = dbengine.Column{Name: n, Type: dbengine.Text}
	}
	rows := make([][]dbengine.Value, len(r.rows))
	for i, row := range r.rows {
		out := make([]dbengine.Value, len(r.cols))
		for j := range out {
			if j < len(row) && row[j] != nil {
				out[j] = types.NewText(*row[j])
			} else {
				out[j] = types.Null(dbengine.Text)
			}
		}
		rows[i] = out
	}
	return &dbengine.Result{Tag: "SELECT " + strconv.Itoa(len(rows)), Columns: cols, Rows: rows, RowsAffected: int64(len(rows))}
}

// ---- reading a query

func isIdentChar(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func isWordAt(s string, i int, w string) bool {
	if i+len(w) > len(s) || !strings.EqualFold(s[i:i+len(w)], w) {
		return false
	}
	if i > 0 && isIdentChar(s[i-1]) {
		return false
	}
	return i+len(w) >= len(s) || !isIdentChar(s[i+len(w)])
}

// selectItems cuts the select list of a query at its commas. Commas inside
// parentheses, strings and quoted names do not count.
func selectItems(q string) []string {
	s := strings.TrimSpace(q)
	if len(s) < 6 || !strings.EqualFold(s[:6], "select") {
		return nil
	}
	var items []string
	depth, start := 0, 6
	for i := 6; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'':
			i++
			for i < len(s) {
				if s[i] == '\'' {
					if i+1 < len(s) && s[i+1] == '\'' {
						i += 2
						continue
					}
					break
				}
				i++
			}
		case c == '"':
			i++
			for i < len(s) && s[i] != '"' {
				i++
			}
		case c == '(':
			depth++
		case c == ')':
			depth--
		case c == ',' && depth == 0:
			items = append(items, strings.TrimSpace(s[start:i]))
			start = i + 1
		case depth == 0 && (c == 'F' || c == 'f') && isWordAt(s, i, "from"):
			return append(items, strings.TrimSpace(s[start:i]))
		}
	}
	return append(items, strings.TrimSpace(s[start:]))
}

var aliasRe = regexp.MustCompile(`(?is)\s+as\s+(?:"([^"]+)"|([A-Za-z_][A-Za-z0-9_]*))\s*$`)

// aliasOf is the name a select item gives its column.
func aliasOf(item string) string {
	if m := aliasRe.FindStringSubmatch(item); m != nil {
		if m[1] != "" {
			return m[1]
		}
		return m[2]
	}
	item = strings.TrimSpace(item)
	if i := strings.LastIndex(item, "."); i >= 0 && i+1 < len(item) {
		item = item[i+1:]
	}
	if item != "" && (item[0] == '_' || item[0] >= 'a' && item[0] <= 'z' || item[0] >= 'A' && item[0] <= 'Z') {
		for k := 1; k < len(item); k++ {
			if !isIdentChar(item[k]) {
				return "?column?"
			}
		}
		return item
	}
	return "?column?"
}

func aliases(items []string) []string {
	if len(items) == 0 {
		return []string{"?column?"}
	}
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = aliasOf(it)
	}
	return out
}

// fit makes a row n cells long: extra cells are cut, missing ones are NULL.
func fit(vals []*string, n int) []*string {
	out := make([]*string, n)
	copy(out, vals)
	return out
}

// ---- the catalog as psql sees it

type catalogEnv struct {
	user, database string
	tables         []dbengine.TableInfo
}

// relOID is a number for a table that stays the same for the same name.
func relOID(name string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(strings.ToLower(name)))
	return 16384 + h.Sum32()%1_000_000
}

func formatType(t dbengine.Type) string {
	switch t {
	case dbengine.Int:
		return "bigint"
	case dbengine.Float:
		return "double precision"
	case dbengine.Bool:
		return "boolean"
	}
	return "text"
}

var (
	relnameRe = regexp.MustCompile(`c\.relname OPERATOR\(pg_catalog\.~\) '((?:[^']|'')*)'`)
	oidRe     = regexp.MustCompile(`c\.oid = '(\d+)'`)
	attrOidRe = regexp.MustCompile(`a\.attrelid = '(\d+)'`)
	kindsRe   = regexp.MustCompile(`relkind IN \(([^)]*)\)`)
	quotedRe  = regexp.MustCompile(`'([A-Za-z]*)'`)
)

func nameFilter(q string) func(string) bool {
	m := relnameRe.FindStringSubmatch(q)
	if m == nil {
		return func(string) bool { return true }
	}
	re, err := regexp.Compile("(?i)" + strings.ReplaceAll(m[1], "''", "'"))
	if err != nil {
		return func(string) bool { return true }
	}
	return re.MatchString
}

func (e catalogEnv) byOID(re *regexp.Regexp, q string) (dbengine.TableInfo, bool) {
	m := re.FindStringSubmatch(q)
	if m == nil {
		return dbengine.TableInfo{}, false
	}
	oid, err := strconv.ParseUint(m[1], 10, 32)
	if err != nil {
		return dbengine.TableInfo{}, false
	}
	for _, t := range e.tables {
		if uint64(relOID(t.Name)) == oid {
			return t, true
		}
	}
	return dbengine.TableInfo{}, false
}

// \d NAME, first query: which relation has this name.
func (e catalogEnv) findRelation(q string, items []string) *catResult {
	keep := nameFilter(q)
	res := &catResult{cols: aliases(items)}
	for _, t := range e.tables {
		if keep(t.Name) {
			res.rows = append(res.rows, fit([]*string{str(strconv.FormatUint(uint64(relOID(t.Name)), 10)), str("public"), str(t.Name)}, len(items)))
		}
	}
	return res
}

// \d NAME, second query: what kind of relation it is.
func (e catalogEnv) relationFlags(q string, items []string) *catResult {
	res := &catResult{cols: aliases(items)}
	if t, ok := e.byOID(oidRe, q); ok {
		vals := []*string{str("0"), str("r"), yn(len(t.Indexes) > 0), yn(false), yn(false), yn(false), yn(false),
			yn(false), yn(false), str(""), str("0"), str(""), str("p"), str("d"), str("heap")}
		res.rows = append(res.rows, fit(vals, len(items)))
	}
	return res
}

// \d NAME, third query: its columns.
func (e catalogEnv) attributes(q string, items []string) *catResult {
	res := &catResult{cols: aliases(items)}
	t, ok := e.byOID(attrOidRe, q)
	if !ok {
		return res
	}
	for _, col := range t.Columns {
		storage := "p"
		if col.Type == dbengine.Text {
			storage = "x"
		}
		vals := []*string{str(col.Name), str(formatType(col.Type)), nil, yn(col.NotNull), nil, str(""), str(""), str(storage), nil, nil}
		res.rows = append(res.rows, fit(vals, len(items)))
	}
	return res
}

// \d NAME, fourth query: its indexes.
func (e catalogEnv) indexes(q string, items []string) *catResult {
	res := &catResult{cols: aliases(items)}
	t, ok := e.byOID(oidRe, q)
	if !ok {
		return res
	}
	ixs := append([]dbengine.IndexInfo(nil), t.Indexes...)
	isPrimary := func(ix dbengine.IndexInfo) bool { return strings.EqualFold(ix.Name, t.Name+"_pkey") }
	sort.Slice(ixs, func(a, b int) bool { // primary key first, then by name
		if isPrimary(ixs[a]) != isPrimary(ixs[b]) {
			return isPrimary(ixs[a])
		}
		return strings.ToLower(ixs[a].Name) < strings.ToLower(ixs[b].Name)
	})
	for _, ix := range ixs {
		primary := isPrimary(ix)
		def := fmt.Sprintf("CREATE UNIQUE INDEX %s ON public.%s USING btree (%s)", ix.Name, t.Name, ix.Column)
		var condef, contype, deferrable, deferred *string
		if primary {
			condef, contype = str(fmt.Sprintf("PRIMARY KEY (%s)", ix.Column)), str("p")
			deferrable, deferred = yn(false), yn(false)
		}
		vals := []*string{str(ix.Name), yn(primary), yn(true), yn(false), yn(true), str(def), condef, contype,
			deferrable, deferred, yn(false), str("0")}
		res.rows = append(res.rows, fit(vals, len(items)))
	}
	return res
}

type rel struct{ name, kind, table string }

func (e catalogEnv) relCell(alias string, r rel) *string {
	switch alias {
	case "Schema":
		return str("public")
	case "Name":
		return str(r.name)
	case "Type":
		return str(r.kind)
	case "Owner":
		return str(e.user)
	case "Persistence":
		return str("permanent")
	case "Access method":
		if r.kind == "index" {
			return str("btree")
		}
		return str("heap")
	case "Size":
		return str("8192 bytes")
	case "Table":
		if r.table != "" {
			return str(r.table)
		}
	}
	return nil
}

// \dt, \d and \di.
func (e catalogEnv) listRelations(q string, items []string) *catResult {
	kinds := map[string]bool{}
	if m := kindsRe.FindStringSubmatch(q); m != nil {
		for _, k := range quotedRe.FindAllStringSubmatch(m[1], -1) {
			kinds[k[1]] = true
		}
	}
	keep := nameFilter(q)
	var rels []rel
	for _, t := range e.tables {
		if (kinds["r"] || kinds["p"]) && keep(t.Name) {
			rels = append(rels, rel{name: t.Name, kind: "table"})
		}
		if kinds["i"] {
			for _, ix := range t.Indexes {
				if keep(ix.Name) {
					rels = append(rels, rel{name: ix.Name, kind: "index", table: t.Name})
				}
			}
		}
	}
	sort.Slice(rels, func(a, b int) bool { return strings.ToLower(rels[a].name) < strings.ToLower(rels[b].name) })

	cols := aliases(items)
	res := &catResult{cols: cols}
	for _, r := range rels {
		row := make([]*string, len(cols))
		for i, a := range cols {
			row[i] = e.relCell(a, r)
		}
		res.rows = append(res.rows, row)
	}
	return res
}

// \dn.
func (e catalogEnv) listSchemas(items []string) *catResult {
	cols := aliases(items)
	row := make([]*string, len(cols))
	for i, a := range cols {
		switch a {
		case "Name":
			row[i] = str("public")
		case "Owner":
			row[i] = str(e.user)
		}
	}
	return &catResult{cols: cols, rows: [][]*string{row}}
}

// \l.
func (e catalogEnv) listDatabases(items []string) *catResult {
	cols := aliases(items)
	row := make([]*string, len(cols))
	for i, a := range cols {
		switch a {
		case "Name":
			row[i] = str(e.database)
		case "Owner":
			row[i] = str(e.user)
		case "Encoding":
			row[i] = str("UTF8")
		case "Collate", "Ctype":
			row[i] = str("C")
		case "Locale Provider":
			row[i] = str("libc")
		}
	}
	return &catResult{cols: cols, rows: [][]*string{row}}
}

// optionalCatalogs are the catalogs that psql reads for the extras of \d NAME:
// constraints, inheritance, publications and so on. There are none, so the
// answer has no rows, and psql prints nothing for them.
var optionalCatalogs = []string{
	"pg_catalog.pg_constraint", "pg_catalog.pg_inherits", "pg_catalog.pg_publication",
	"pg_catalog.pg_statistic_ext", "pg_catalog.pg_policy", "pg_catalog.pg_trigger",
	"pg_catalog.pg_rewrite", "pg_catalog.pg_partitioned_table", "pg_catalog.pg_foreign_table",
}

// catalogQuery answers a query on the system catalog, or says that it cannot.
func (c *conn) catalogQuery(q string) (*catResult, bool) {
	tables, err := c.sess.Tables()
	if err != nil {
		return nil, false
	}
	sort.Slice(tables, func(a, b int) bool { return strings.ToLower(tables[a].Name) < strings.ToLower(tables[b].Name) })
	e := catalogEnv{user: c.user, database: c.database, tables: tables}

	n := strings.Join(strings.Fields(q), " ")
	ln := strings.ToLower(n)
	items := selectItems(n)

	switch {
	case strings.HasPrefix(ln, "select c.oid, n.nspname, c.relname") &&
		strings.Contains(ln, "c.relname operator(pg_catalog.~)"):
		return e.findRelation(n, items), true
	case strings.HasPrefix(ln, "select c.relchecks, c.relkind, c.relhasindex") && strings.Contains(ln, "where c.oid = '"):
		return e.relationFlags(n, items), true
	case strings.HasPrefix(ln, "select a.attname,") && strings.Contains(ln, "from pg_catalog.pg_attribute a"):
		return e.attributes(n, items), true
	case strings.Contains(ln, "from pg_catalog.pg_class c, pg_catalog.pg_class c2, pg_catalog.pg_index i"):
		return e.indexes(n, items), true
	case strings.Contains(ln, "from pg_catalog.pg_class c") && strings.Contains(ln, "c.relkind in (") &&
		strings.Contains(ln, `as "schema"`):
		return e.listRelations(n, items), true
	case strings.Contains(ln, "from pg_catalog.pg_namespace n") && !strings.Contains(ln, "pg_catalog.pg_class"):
		return e.listSchemas(items), true
	case strings.Contains(ln, "from pg_catalog.pg_database d"):
		return e.listDatabases(items), true
	}
	for _, name := range optionalCatalogs {
		if strings.Contains(ln, name) {
			return &catResult{cols: aliases(items)}, true
		}
	}
	return nil, false
}

const catalogUnsupported = "this query reads the system catalog, which dbengine does not provide yet. " +
	"The psql commands \\dt, \\d, \\d NAME, \\di, \\dn and \\l are supported"

// runCatalog answers a catalog query of the simple protocol.
func (c *conn) runCatalog(p piece) bool {
	res, ok := c.catalogQuery(p.sql)
	if !ok {
		c.errorMsg("ERROR", "0A000", catalogUnsupported, 0)
		return false
	}
	c.sendResult(res.toResult())
	return true
}
