package dbengine

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/wilfex81/DB_Engine/internal/query"
	"github.com/wilfex81/DB_Engine/internal/sql"
	"github.com/wilfex81/DB_Engine/internal/storage"
	"github.com/wilfex81/DB_Engine/internal/wal"
)

const maxCrashTx = 100 // transactions listed in a report

// CrashTx is one transaction found in the log.
type CrashTx struct {
	Tx      uint64 `json:"tx"`
	Outcome string `json:"outcome"` // committed, aborted or unfinished
	Pages   int    `json:"pages"`   //distinct pages it logged
}

// CrashTable compares a table now with the same table after recovery.
// A count of -1 means that the table does not exist there.
type CrashTable struct {
	Name      string `json:"name"`
	Live      int64  `json:"live"`
	Recovered int64  `json:"recovered"`
}

// CrashReport is what recovery would do if the process were killed right now.
type CrashReport struct {
	LogRecords        int          `json:"logRecords"`
	LogBytes          int64        `json:"logBytes"`
	Transactions      []CrashTx    `json:"transactions"` // the most recent ones
	TransactionsTotal int          `json:"transactionsTotal"`
	Recovery          RecoveryInfo `json:"recovery"`
	PagesBefore       int          `json:"pagesBefore"` // pages in the file at the crash
	PagesAfter        int          `json:"pagesAfter"`
	PagesChanged      int          `json:"pagesChanged"` // pages whose bytes recovery changed or added
	Tables            []CrashTable `json:"tables"`
	Error             string       `json:"error,omitempty"` // set when recovery of the copy failed
}

func recoveryInfo(st wal.Stats) RecoveryInfo {
	return RecoveryInfo{
		Committed: st.Committed, Aborted: st.Aborted, Unfinished: st.Unfinished,
		Redone: st.Redone, Undone: st.Undone,
	}
}

// CrashPreview copies the data file and the log as they are at this moment,
// which is what a killed process leaves behind, and recovers the copy in a
// temporary folder. The live database is not changed. It stimulates the
// process being killed, not a power cut that loses what the system had not
// yet written out.
func (s *Session) CrashPreview() (*CrashReport, error) {
	var out *CrashReport
	err := s.readLocked(func() (err error) { out, err = s.db.crashLocked(); return })
	return out, err
}

// CrashPreview is the same, for a caller that has no session.
func (db *DB) CrashPreview() (*CrashReport, error) { return db.NewSession().CrashPreview() }

func copyFileBytes(from, to string) error {
	b, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	return os.WriteFile(to, b, 0o644)
}

// countLocked counts the rows of a table. The caller holds the lock.
func (db *DB) countLocked(name string) (int64, error) {
	st, err := sql.ParseStatement("SELECT COUNT(*) FROM " + name)
	if err != nil {
		return 0, err
	}
	bound, err := query.Bind(query.NewCatalog(db.cat), st)
	if err != nil {
		return 0, err
	}
	res, err := query.Exec(db.cat, bound)
	if err != nil {
		return 0, err
	}
	return res.Rows[0][0].Int(), nil
}

func (db *DB) crashLocked() (*CrashReport, error) {
	if err := db.usable(); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "dbengine-crash-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)

	copyPath := filepath.Join(dir, "crash.db")
	if err := copyFileBytes(db.path, copyPath); err != nil {
		return nil, fmt.Errorf("dbengine: copying the data file: %w", err)
	}
	if err := copyFileBytes(walPath(db.path), walPath(copyPath)); err != nil {
		return nil, fmt.Errorf("dbengine: copying the log: %w", err)
	}
	rep := &CrashReport{Transactions: []CrashTx{}, Tables: []CrashTable{}}

	// what the log holds, before recovery empties it
	lg, err := wal.Open(walPath(copyPath), wal.WithoutSync())
	if err != nil {
		return nil, err
	}
	type agg struct {
		pages   map[storage.PageID]bool
		outcome string
	}
	aggs := map[uint64]*agg{}
	var order []uint64
	rep.LogBytes = lg.Size()
	err = lg.Scan(func(_ wal.LSN, r wal.Record) error {
		rep.LogRecords++
		a := aggs[r.Tx]
		if a == nil {
			a = &agg{pages: map[storage.PageID]bool{}, outcome: "unfinished"}
			aggs[r.Tx] = a
			order = append(order, r.Tx)
		}
		switch r.Type {
		case wal.TypeUndo, wal.TypeRedo:
			a.pages[r.Page] = true
		case wal.TypeCommit:
			a.outcome = "committed"
		case wal.TypeAbort:
			a.outcome = "aborted"
		}
		return nil
	})
	_ = lg.Close()
	if err != nil {
		return nil, err
	}
	rep.TransactionsTotal = len(order)
	if len(order) > maxCrashTx {
		order = order[len(order)-maxCrashTx:]
	}
	for _, id := range order {
		rep.Transactions = append(rep.Transactions, CrashTx{Tx: id, Outcome: aggs[id].outcome, Pages: len(aggs[id].pages)})
	}

	// the tables as they are now
	live := map[string]int64{}
	for _, name := range db.cat.Tables() {
		n, err := db.countLocked(name)
		if err != nil {
			n = -1
		}
		live[name] = n
	}

	// recover the copy
	before, err := os.ReadFile(copyPath)
	if err != nil {
		return nil, err
	}
	rec, err := Open(copyPath, WithoutAutoFlush(), WithPoolSize(64))
	if err != nil {
		rep.Error = err.Error()
		return rep, nil
	}
	rep.Recovery = recoveryInfo(rec.recovered)
	recovered := map[string]int64{}
	if tables, err := rec.Tables(); err == nil {
		for _, t := range tables {
			n := int64(-1)
			if res, err := rec.Exec("SELECT COUNT(*) FROM " + t.Name); err == nil {
				n = res.Rows[0][0].Int()
			}
			recovered[t.Name] = n
		}
	}
	if err := rec.Close(); err != nil {
		rep.Error = err.Error()
	}
	after, err := os.ReadFile(copyPath)
	if err != nil {
		return nil, err
	}

	rep.PagesBefore = len(before) / storage.PageSize
	rep.PagesAfter = len(after) / storage.PageSize
	for i := 0; i < rep.PagesAfter; i++ {
		lo, hi := i*storage.PageSize, (i+1)*storage.PageSize
		if i >= rep.PagesBefore || !bytes.Equal(before[lo:hi], after[lo:hi]) {
			rep.PagesChanged++
		}
	}

	names := map[string]bool{}
	for n := range live {
		names[n] = true
	}
	for n := range recovered {
		names[n] = true
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	for _, n := range sorted {
		ct := CrashTable{Name: n, Live: -1, Recovered: -1}
		if v, ok := live[n]; ok {
			ct.Live = v
		}
		if v, ok := recovered[n]; ok {
			ct.Recovered = v
		}
		rep.Tables = append(rep.Tables, ct)
	}
	return rep, nil
}
