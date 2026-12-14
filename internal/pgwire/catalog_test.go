package pgwire

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const psqlDT = `SELECT n.nspname as "Schema",
  c.relname as "Name",
  CASE c.relkind WHEN 'r' THEN 'table' WHEN 'v' THEN 'view' WHEN 'm' THEN 'materialized view' WHEN 'i' THEN 'index' WHEN 'S' THEN 'sequence' WHEN 's' THEN 'special' WHEN 't' THEN 'TOAST table' WHEN 'f' THEN 'foreign table' WHEN 'p' THEN 'partitioned table' WHEN 'I' THEN 'partitioned index' END as "Type",
  pg_catalog.pg_get_userbyid(c.relowner) as "Owner"
FROM pg_catalog.pg_class c
     LEFT JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
     LEFT JOIN pg_catalog.pg_am am ON am.oid = c.relam
WHERE c.relkind IN ('r','p','')
      AND n.nspname <> 'pg_catalog'
      AND n.nspname !~ '^pg_toast'
      AND n.nspname <> 'information_schema'
  AND pg_catalog.pg_table_is_visible(c.oid)
ORDER BY 1,2;`

const psqlDI = `SELECT n.nspname as "Schema",
  c.relname as "Name",
  CASE c.relkind WHEN 'r' THEN 'table' WHEN 'i' THEN 'index' END as "Type",
  pg_catalog.pg_get_userbyid(c.relowner) as "Owner",
 c2.relname as "Table"
FROM pg_catalog.pg_class c
     LEFT JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
     LEFT JOIN pg_catalog.pg_index i ON i.indexrelid = c.oid
     LEFT JOIN pg_catalog.pg_class c2 ON i.indrelid = c2.oid
WHERE c.relkind IN ('i','I','')
      AND n.nspname <> 'pg_catalog'
      AND n.nspname !~ '^pg_toast'
      AND n.nspname <> 'information_schema'
  AND pg_catalog.pg_table_is_visible(c.oid)
ORDER BY 1,2;`

const psqlDN = `SELECT n.nspname AS "Name",
  pg_catalog.pg_get_userbyid(n.nspowner) AS "Owner"
FROM pg_catalog.pg_namespace n
WHERE n.nspname !~ '^pg_' AND n.nspname <> 'information_schema'
ORDER BY 1;`

const psqlL = `SELECT d.datname as "Name",
       pg_catalog.pg_get_userbyid(d.datdba) as "Owner",
       pg_catalog.pg_encoding_to_char(d.encoding) as "Encoding",
       d.datcollate as "Collate",
       d.datctype as "Ctype",
       pg_catalog.array_to_string(d.datacl, E'\n') AS "Access privileges"
FROM pg_catalog.pg_database d
ORDER BY 1;`

func psqlFindRelation(name string) string {
	return `SELECT c.oid,
  n.nspname,
  c.relname
FROM pg_catalog.pg_class c
     LEFT JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE c.relname OPERATOR(pg_catalog.~) '^(` + name + `)$' COLLATE pg_catalog.default
  AND pg_catalog.pg_table_is_visible(c.oid)
ORDER BY 2, 3;`
}

func psqlFlags(oid string) string {
	return `SELECT c.relchecks, c.relkind, c.relhasindex, c.relhasrules, c.relhastriggers, c.relrowsecurity, c.relforcerowsecurity, false AS relhasoids, c.relispartition, '', c.reltablespace, CASE WHEN c.reloftype = 0 THEN '' ELSE c.reloftype::pg_catalog.regtype::pg_catalog.text END, c.relpersistence, c.relreplident, am.amname
FROM pg_catalog.pg_class c
 LEFT JOIN pg_catalog.pg_class tc ON (c.reltoastrelid = tc.oid)
LEFT JOIN pg_catalog.pg_am am ON (c.relam = am.oid)
WHERE c.oid = '` + oid + `';`
}

func psqlAttributes(oid string) string {
	return `SELECT a.attname,
  pg_catalog.format_type(a.atttypid, a.atttypmod),
  (SELECT pg_catalog.pg_get_expr(d.adbin, d.adrelid, true)
   FROM pg_catalog.pg_attrdef d
   WHERE d.adrelid = a.attrelid AND d.adnum = a.attnum AND a.atthasdef),
  a.attnotnull,
  (SELECT c.collname FROM pg_catalog.pg_collation c, pg_catalog.pg_type t
   WHERE c.oid = a.attcollation AND t.oid = a.atttypid AND a.attcollation <> t.typcollation) AS attcollation,
  a.attidentity,
  a.attgenerated
FROM pg_catalog.pg_attribute a
WHERE a.attrelid = '` + oid + `' AND a.attnum > 0 AND NOT a.attisdropped
ORDER BY a.attnum;`
}

func psqlIndexes(oid string) string {
	return `SELECT c2.relname, i.indisprimary, i.indisunique, i.indisclustered, i.indisvalid, pg_catalog.pg_get_indexdef(i.indexrelid, 0, true),
  pg_catalog.pg_get_constraintdef(con.oid, true), contype, condeferrable, condeferred, i.indisreplident, c2.reltablespace
FROM pg_catalog.pg_class c, pg_catalog.pg_class c2, pg_catalog.pg_index i
  LEFT JOIN pg_catalog.pg_constraint con ON (conrelid = i.indrelid AND conindid = i.indexrelid AND contype IN ('p','u','x'))
WHERE c.oid = '` + oid + `' AND c.oid = i.indrelid AND i.indexrelid = c2.oid
ORDER BY i.indisprimary DESC, c2.relname;`
}

const psqlForeignKeys = `SELECT conname, conrelid::pg_catalog.regclass AS ontable,
       pg_catalog.pg_get_constraintdef(oid, true) AS condef
FROM pg_catalog.pg_constraint r
WHERE r.conrelid = '16385' AND r.contype = 'f' AND conparentid = 0
ORDER BY conname;`

func catClient(t *testing.T) *client {
	c := dial(t, startTestServer(t, Config{}))
	c.login("wilfex", "")
	c.query("CREATE TABLE people (id INT PRIMARY KEY, name TEXT NOT NULL, score FLOAT, active BOOL)")
	c.query("CREATE TABLE orders (id INT PRIMARY KEY, person INT)")
	c.query("CREATE UNIQUE INDEX people_name ON people (id)")
	return c
}

func rows(ms []msg) [][]any {
	var out [][]any
	for _, m := range ms {
		if m.typ == 'D' {
			out = append(out, dataRow(m.body))
		}
	}
	return out
}

func TestSelectItemsAndAliases(t *testing.T) {
	items := selectItems(psqlDT)
	require.Len(t, items, 4)
	assert.Equal(t, []string{"Schema", "Name", "Type", "Owner"}, aliases(items))

	items = selectItems(psqlFlags("1"))
	assert.Len(t, items, 15, "commas inside CASE and parentheses do not split")

	items = selectItems(psqlAttributes("1"))
	assert.Len(t, items, 7, "a subselect is one item")
	assert.Equal(t, "attname", aliasOf(items[0]))
	assert.Equal(t, "attcollation", aliasOf(items[4]))

	assert.Equal(t, []string{"?column?"}, aliases(nil))
}

func TestBackslashDT(t *testing.T) {
	c := catClient(t)
	ms := c.query(psqlDT)
	require.Equal(t, "TDDCZ", internaltypes(ms))
	names, _ := rowDesc(ms[0].body)
	assert.Equal(t, []string{"Schema", "Name", "Type", "Owner"}, names)
	assert.Equal(t, [][]any{{"public", "orders", "table", "wilfex"}, {"public", "people", "table", "wilfex"}}, rows(ms))
}

func TestBackslashDIAndPatterns(t *testing.T) {
	c := catClient(t)
	ms := c.query(psqlDI)
	assert.Equal(t, [][]any{
		{"public", "orders_pkey", "index", "wilfex", "orders"},
		{"public", "people_name", "index", "wilfex", "people"},
		{"public", "people_pkey", "index", "wilfex", "people"},
	}, rows(ms))

	// \dt peo*
	q := psqlDT[:len(psqlDT)-len("ORDER BY 1,2;")] + "AND c.relname OPERATOR(pg_catalog.~) '^(peo.*)$' COLLATE pg_catalog.default\nORDER BY 1,2;"
	assert.Equal(t, [][]any{{"public", "people", "table", "wilfex"}}, rows(c.query(q)))
}

func TestBackslashDNAndL(t *testing.T) {
	c := catClient(t)
	assert.Equal(t, [][]any{{"public", "wilfex"}}, rows(c.query(psqlDN)))

	ms := c.query(psqlL)
	names, _ := rowDesc(ms[0].body)
	assert.Equal(t, []string{"Name", "Owner", "Encoding", "Collate", "Ctype", "Access privileges"}, names)
	assert.Equal(t, [][]any{{"dbengine", "wilfex", "UTF8", "C", "C", nil}}, rows(ms), "the database is named as the client asked for it")
}

func TestBackslashDWithAName(t *testing.T) {
	c := catClient(t)

	ms := c.query(psqlFindRelation("people"))
	found := rows(ms)
	require.Len(t, found, 1)
	oid := found[0][0].(string)
	_, err := strconv.Atoi(oid)
	require.NoError(t, err)
	assert.Equal(t, "public", found[0][1])
	assert.Equal(t, "people", found[0][2])
	assert.Empty(t, rows(c.query(psqlFindRelation("nothing"))), "psql then says that it found no relation")

	flags := rows(c.query(psqlFlags(oid)))
	require.Len(t, flags, 1)
	assert.Len(t, flags[0], 15)
	assert.Equal(t, "r", flags[0][1])
	assert.Equal(t, "t", flags[0][2], "the table has indexes")

	attrs := rows(c.query(psqlAttributes(oid)))
	assert.Equal(t, [][]any{
		{"id", "bigint", nil, "t", nil, "", ""},
		{"name", "text", nil, "t", nil, "", ""},
		{"score", "double precision", nil, "f", nil, "", ""},
		{"active", "boolean", nil, "f", nil, "", ""},
	}, attrs)

	idx := rows(c.query(psqlIndexes(oid)))
	require.Len(t, idx, 2)
	assert.Equal(t, "people_pkey", idx[0][0], "the primary key comes first")
	assert.Equal(t, "t", idx[0][1])
	assert.Equal(t, "CREATE UNIQUE INDEX people_pkey ON public.people USING btree (id)", idx[0][5])
	assert.Equal(t, "PRIMARY KEY (id)", idx[0][6])
	assert.Equal(t, "p", idx[0][7])
	assert.Equal(t, "people_name", idx[1][0])
	assert.Equal(t, "f", idx[1][1])
	assert.Nil(t, idx[1][6], "an index that is not a constraint has no definition of one")
}

func TestPsqlExtrasAreEmpty(t *testing.T) {
	c := catClient(t)
	ms := c.query(psqlForeignKeys)
	require.Equal(t, "TCZ", internaltypes(ms), "no rows, and the client prints nothing")
	names, _ := rowDesc(ms[0].body)
	assert.Equal(t, []string{"conname", "ontable", "condef"}, names)
}

func TestOtherCatalogQueriesGiveOneClearError(t *testing.T) {
	c := catClient(t)
	for _, q := range []string{
		"SELECT * FROM information_schema.tables",
		"SELECT * FROM pg_catalog.pg_proc",
		"SELECT t.oid FROM pg_catalog.pg_type t WHERE t.typname = 'int4'",
	} {
		ms := c.query(q)
		require.Equal(t, "EZ", internaltypes(ms), q)
		assert.Equal(t, "0A000", errFields(ms[0].body)['C'], q)
		assert.Contains(t, errFields(ms[0].body)['M'], "system catalog")
	}
	assert.Equal(t, "TDCZ", internaltypes(c.query("SELECT 1")), "and the connection goes on")
}

func TestServerFunctionsOverTheWire(t *testing.T) {
	c := catClient(t)
	ms := c.query("SELECT version(), current_database(), current_user, current_schema()")
	require.Equal(t, "TDCZ", internaltypes(ms))
	row := dataRow(ms[1].body)
	assert.Contains(t, row[0], "PostgreSQL 13.0")
	assert.Equal(t, []any{"dbengine", "wilfex", "public"}, row[1:])

	ms = c.query("SHOW server_version")
	assert.Equal(t, []any{"13.0"}, dataRow(ms[1].body))
}

func TestCatalogQueriesInTheExtendedProtocol(t *testing.T) {
	c := catClient(t)
	c.send('P', parseBody("", psqlDT))
	c.send('D', describeBody('S', ""))
	c.send('B', bindBody("", "", nil, nil, nil))
	c.send('E', executeBody("", 0))
	ms := c.sync()
	require.Equal(t, "1tT2DDCZ", internaltypes(ms))
	names, _ := rowDesc(ms[2].body)
	assert.Equal(t, []string{"Schema", "Name", "Type", "Owner"}, names)
	assert.Equal(t, []any{"public", "orders", "table", "wilfex"}, dataRow(ms[4].body))

	c.send('P', parseBody("", "SELECT * FROM information_schema.tables"))
	ms = c.sync()
	assert.Equal(t, "EZ", internaltypes(ms))
}
