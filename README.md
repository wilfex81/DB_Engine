# dbengine

A small SQL database engine written in Go, in one data file plus a write-ahead log. It stores rows in pages, finds them with B+ trees, runs a subset of SQL, and survives crashes. Standard library only, plus testify for tests.

It is a learning project. It is not meant for production use(you can use it though😎).

## Quick start

```bash
go build -o dbengine ./cmd/dbengine
./dbengine my.db
```

```
dbengine shell. Type .help for help. End statements with ;
dbengine> CREATE TABLE people (id INT PRIMARY KEY, name TEXT NOT NULL, age INT);
CREATE TABLE
dbengine> INSERT INTO people VALUES (1, 'Ann', 30), (2, 'Bob', NULL);
INSERT 2
dbengine> SELECT name, age FROM people ORDER BY age;
 name |  age
------+------
 Ann  |   30
 Bob  | NULL
(2 rows)
dbengine> BEGIN;
BEGIN
dbengine*> DELETE FROM people;
DELETE 2
dbengine*> ROLLBACK;
ROLLBACK
```

Run a script with `dbengine -f setup.sql my.db`, or one statement with `dbengine -c "SELECT 1" my.db`. Dot commands: `.tables`, `.schema`, `.explain SELECT ...`, `.timer on`, `.read FILE`, `.help`, `.quit`.

## Use it as a library

```go
db, err := dbengine.Open("my.db")
if err != nil { log.Fatal(err) }
defer db.Close()

db.Exec("CREATE TABLE people (id INT PRIMARY KEY, name TEXT NOT NULL)")
db.Exec("INSERT INTO people VALUES (1, 'Ann'), (2, 'Bob')")
res, err := db.Exec("SELECT name FROM people WHERE id = 2")
// res.Columns, res.Rows

s := db.NewSession() // for BEGIN ... COMMIT
s.Exec("BEGIN")
s.Exec("UPDATE people SET name = 'Zed' WHERE id = 1")
s.Exec("COMMIT")
s.Close()
```

The engine never prints. A query returns column names, types and values, so any front end can draw them. `db.Explain`, `db.Tables` and the session versions of both expose the plan and the schema.

A database is two files: `my.db` and `my.db.wal`. Opening runs recovery, so a killed process needs no manual repair.

## Web interface

```bash
dbengine -http 127.0.0.1:8080 my.db
```

Open the address in a browser. The Query tab runs SQL and shows plans. The Storage tab draws every page of the file, colored by what it belongs to, with the buffer pool, the log and what recovery did when the database opened. Click a page to see its rows or its tree entries. The Index tree tab draws a B+ tree level by level.

The interface has no login. It binds to localhost by default and refuses requests whose `Host` or `Origin` is not local. In Docker:

```bash
docker run --rm -p 127.0.0.1:8080:8080 --user "$(id -u):$(id -g)" -v "$PWD:/data" dbengine -http 0.0.0.0:8080 /data/my.db
```

## SQL

| Area | Supported |
| --- | --- |
| Types | `INT` (int64), `FLOAT`, `BOOL`, `TEXT` (UTF-8, up to 65535 bytes) |
| DDL | `CREATE TABLE` (with `PRIMARY KEY`, `NOT NULL`), `DROP TABLE`, `CREATE UNIQUE INDEX`, `DROP INDEX` |
| DML | `INSERT` (multi row, all or nothing), `UPDATE`, `DELETE` |
| Queries | `SELECT` with `WHERE`, inner `JOIN ... ON` (up to 16 tables), `GROUP BY`, `COUNT SUM AVG MIN MAX`, `ORDER BY`, `LIMIT` |
| Transactions | `BEGIN`, `COMMIT`, `ROLLBACK` |

Rules that differ from what you might expect:
- Typing is strict. `INT` converts to `FLOAT` and nothing else converts.
- `NULL` follows three valued logic. `WHERE` keeps only `TRUE`.
- Integer overflow and division by zero are errors with a position, not wrapped values.
- Uniqueness is judged on the final state of a statement, so `UPDATE t SET id = id + 1` works.
- `PRIMARY KEY` creates a unique index named `<table>_pkey`.

## How it is built

```
cmd/dbengine          the terminal client
db.go, session.go   the public API: Open, Exec, sessions, transactions
internal/
  types             values, schemas, row encoding
  storage           4 KiB slotted pages, disk manager
  buffer            buffer pool with LRU eviction and the write-ahead rule
  table             heap files and row ids
  index             B+ tree: splits, delete, range scan
  catalog           tables and indexes, stored in a heap at page 0
  sql               lexer and parser
  query             binder, evaluator, planner, operators, DML, joins, aggregates
  wal               log records, log file, recovery
  txn               transaction manager: undo and redo images, checkpoints
  shell             the interactive client
```

A query goes through parser, binder (names and types), planner (index or scan, join algorithm) and a pull based operator tree. `.explain` shows the plan.

### Durability

Every change to a page is logged before the page can reach the data file. The log holds whole page images: an undo image the first time a statement touches a page, and a redo image of every touched page when the transaction ends, followed by a commit or abort record. A commit costs one log sync. On open, recovery redoes finished transactions, undoes the unfinished one, and empties the log. A checkpoint writes the dirty pages and truncates the log when it grows past 4 MiB.

Transactions run one at a time. A session that has a transaction open holds the whole database, so there are no dirty reads.

### How it is tested

- Table driven unit tests for every package, run with the race detector.
- Models: random statements run against plain Go maps, with and without indexes, and compared after every step.
- Differential tests: the same query with and without indexes must give the same rows.
- Fuzzing for the page layout, the row decoder, the lexer, both parsers and the log scanner.
- Crash tests: both files are copied at every few log records of a SQL workload and every copy must recover to exactly the state after the transactions that had finished.

```bash
go test -race ./...
go test -fuzz=FuzzScan -fuzztime=20s -fuzzminimizetime=0 ./internal/wal/
```

## Limits

- Sort, aggregates and joins hold their data in memory.
- No free page list: `DROP` and `DELETE` do not shrink the file.
- No `HAVING`, `DISTINCT`, outer joins, subqueries or functions besides the five aggregates.
- `UPDATE` and `DELETE` work on one table. Only unique indexes exist, on `INT` columns.
- No statistics or cost model: the planner follows fixed rules.
- One process per database. There is no file lock yet.
- A transaction keeps one page image in memory for every page it touches.

## Docker

```bash
docker build -t dbengine .
docker run -it --rm --user "$(id -u):$(id -g)" -v "$PWD:/data" dbengine /data/my.db
```

## Design references

The page, buffer pool and B+ tree layout follow ideas from the course at https://youtu.be/Xv-2FM16kHc and its code at https://github.com/naderelfeel10/DB_ENGINE_youtube_course. All Go code here is original.