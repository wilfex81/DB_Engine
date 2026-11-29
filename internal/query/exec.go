package query

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/wilfex81/DB_Engine/internal/catalog"
	"github.com/wilfex81/DB_Engine/internal/index"
	"github.com/wilfex81/DB_Engine/internal/types"
)

// Result is what a statement gives back.
type Result struct {
	// Tag says what was done, like "SELECT 3", "INSERT 2", or "CREATE TABLE".
	Tag string
	// Columns and Rows are set for a SELECT. Row is empty, never nil, when
	// nothing matched.
	Columns []Column
	Rows    [][]types.Value
	// RowsAffected is the number of rows that a SELECT returned, or that an
	// INSERT, UPDATE, or DELETE handled.
	RowsAffected int64
}

// PrimaryKeyIndexName is the name of the index that a PRIMARY KEY creates.
func PrimaryKeyIndexName(table string) string { return table + "_pkey " }

// Exec runs one bound statement. It does no locking: the caller must keep
// other statements away while it runs, and must bind the statement under the
// same lock.
func Exec(cat *catalog.Catalog, s Stmt, opts ...PlanOption) (*Result, error) {
	switch s := s.(type) {
	case *Select:
		plan, err := PlanSelect(cat, s, opts...)
		if err != nil {
			return nil, err
		}
		rows, err := plan.Rows()
		if err != nil {
			return nil, err
		}
		if rows == nil {
			rows = [][]types.Value{}
		}
		return &Result{Tag: "SELECT " + strconv.Itoa(len(rows)), Columns: plan.Columns, Rows: rows, RowsAffected: int64(len(rows))}, nil
	case *Insert:
		n, err := ExecInsert(cat, s)
		return counted("INSERT", n, err)
	case *Update:
		n, err := ExecUpdate(cat, s, opts...)
		return counted("UPDATE", n, err)
	case *Delete:
		n, err := ExecDelete(cat, s, opts...)
		return counted("DELETE", n, err)
	case *CreateTable:
		return execCreateTable(cat, s)
	case *DropTable:
		if err := cat.DropTable(s.Name); err != nil {
			return nil, err
		}
		return &Result{Tag: "DROP TABLE"}, nil
	case *CreateIndex:
		return execCreateIndex(cat, s)
	case *DropIndex:
		if err := cat.DropIndex(s.Name); err != nil {
			return nil, err
		}
		return &Result{Tag: "DROP INDEX"}, nil
	}
	return nil, fmt.Errorf("query: cannot return a %T", s)
}

func counted(tag string, n int64, err error) (*Result, error) {
	if err != nil {
		return nil, err
	}
	return &Result{Tag: fmt.Sprintf("%s %d", tag, n), RowsAffected: n}, nil
}

func execCreateTable(cat *catalog.Catalog, s *CreateTable) (*Result, error) {
	if _, err := cat.CreateTable(s.Name, s.Columns); err != nil {
		return nil, err
	}
	if s.PrimaryKey >= 0 {
		col := s.Columns[s.PrimaryKey].Name
		if _, err := cat.CreateIndex(s.Name, PrimaryKeyIndexName(s.Name), col); err != nil {
			_ = cat.DropTable(s.Name) // do not leave a table that lacks its key
			return nil, err
		}
	}
	return &Result{Tag: "CREATE TABLE"}, nil
}

// execCreateIndex makes the index and fills it from the rows that exist. The
// rows are only read, and a reported key undoes the whole thing.
func execCreateIndex(cat *catalog.Catalog, s *CreateIndex) (*Result, error) {
	ix, err := cat.CreateIndex(s.Table, s.Name, s.Column)
	if err != nil {
		return nil, err
	}
	t, ok := cat.Table(s.Table)
	if !ok {
		return nil, fmt.Errorf("query: table %q disappeared", s.Table)
	}

	rows := t.Heap.Scan()
	for rows.Next() {
		v := rows.Values()[ix.ColumnPos]
		if v.IsNull() {
			continue // rows with a NULL key are not in an index
		}
		if err := ix.Tree.Insert(v.Int(), rows.RID()); err != nil {
			_ = cat.DropIndex(s.Name)
			if errors.Is(err, index.ErrDuplicateKey) {
				return nil, fmt.Errorf("%w: cannot create the unique index %q:  the column %q has the value %d more than once",
					ErrUniqueViolation, s.Name, s.Column, v.Int())
			}
			return nil, err
		}
	}
	if err := rows.Err(); err != nil {
		_ = cat.DropIndex(s.Name)
		return nil, err
	}
	return &Result{Tag: "CREATE INDEX"}, nil
}
