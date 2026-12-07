package web

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxImportRows = 5000 // rows in one request

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

type importColumn struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	PrimaryKey bool   `json:"primaryKey"`
}

type importError struct {
	Message string `json:"message"`
	Row     int    `json:"row,omitempty"` // 1 based, inside the batch
	Column  string `json:"column,omitempty"`
}

type importResponse struct {
	OK    bool         `json:"ok,omitempty"`
	Rows  int          `json:"rows,omitempty"`
	Error *importError `json:"error,omitempty"`
}

func validType(t string) bool {
	switch t {
	case "INT", "FLOAT", "BOOL", "TEXT":
		return true
	}
	return false
}

// checkColumns validates every name and type before any of them is put into
// SQL text, so that nothing but identifiers and type names reaches the engine.
func checkColumns(table string, cols []importColumn) error {
	if !identRe.MatchString(table) {
		return fmt.Errorf("%q is not a valid table name: use letters, digits and underscores, and do not start with a digit", table)
	}
	if len(cols) == 0 || len(cols) > 200 {
		return errors.New("a table needs between 1 and 200 columns")
	}
	seen := map[string]bool{}
	keys := 0
	for _, c := range cols {
		if !identRe.MatchString(c.Name) {
			return fmt.Errorf("%q is not a valid column name", c.Name)
		}
		low := strings.ToLower(c.Name)
		if seen[low] {
			return fmt.Errorf("the column name %q is used twice", c.Name)
		}
		seen[low] = true
		if !validType(c.Type) {
			return fmt.Errorf("column %q has an unknown type %q", c.Name, c.Type)
		}
		if c.PrimaryKey {
			keys++
			if c.Type != "INT" {
				return fmt.Errorf("only an INT column can be the key, not %q", c.Name)
			}
		}
	}
	if keys > 1 {
		return errors.New("only one column can be the key")
	}
	return nil
}

func short(v string) string {
	if len(v) > 30 {
		return v[:30] + "..."
	}
	return v
}

// literal turns one cell into SQL text of the column's type. Numbers are
// parsed and printed again, and text is quoted, so a cell can never be
// anything but a value.
func literal(typ string, cell *string) (string, error) {
	if cell == nil {
		return "NULL", nil
	}
	v := *cell
	switch typ {
	case "INT":
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return "", fmt.Errorf("%q is not a whole number that fits in 64 bits", short(v))
		}
		return strconv.FormatInt(n, 10), nil
	case "FLOAT":
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return "", fmt.Errorf("%q is not a number", short(v))
		}
		s := strconv.FormatFloat(f, 'f', -1, 64)
		if !strings.Contains(s, ".") {
			s += ".0"
		}
		return s, nil
	case "BOOL":
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true":
			return "TRUE", nil
		case "false":
			return "FALSE", nil
		}
		return "", fmt.Errorf("%q is not true or false", short(v))
	default: // TEXT
		if !utf8.ValidString(v) {
			return "", errors.New("the text is not valid UTF-8")
		}
		if len(v) > 65535 {
			return "", errors.New("the text is longer than 65535 bytes")
		}
		return "'" + strings.ReplaceAll(v, "'", "''") + "'", nil
	}
}

// importExec runs one statement for an import. An open transaction on the
// Query tab would swallow the batches, so it is refused.
func (s *Server) importExec(w http.ResponseWriter, sqlText string, rows int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sess.InTransaction() {
		writeJSON(w, http.StatusOK, importResponse{Error: &importError{
			Message: "A transaction is open on the Query tab. Commit or roll it back before importing."}})
		return
	}
	if _, err := s.sess.Exec(sqlText); err != nil {
		writeJSON(w, http.StatusOK, importResponse{Error: &importError{Message: toError(err).Message}})
		return
	}
	writeJSON(w, http.StatusOK, importResponse{OK: true, Rows: rows})
}

func importFail(w http.ResponseWriter, e importError) {
	writeJSON(w, http.StatusOK, importResponse{Error: &e})
}

func (s *Server) handleImportCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Table   string         `json:"table"`
		Columns []importColumn `json:"columns"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if err := checkColumns(req.Table, req.Columns); err != nil {
		importFail(w, importError{Message: err.Error()})
		return
	}
	var b strings.Builder
	b.WriteString("CREATE TABLE " + req.Table + " (")
	for i, c := range req.Columns {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(c.Name + " " + c.Type)
		if c.PrimaryKey {
			b.WriteString(" PRIMARY KEY")
		}
	}
	b.WriteString(")")
	s.importExec(w, b.String(), 0)
}

func (s *Server) handleImportRows(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Table   string         `json:"table"`
		Columns []importColumn `json:"columns"`
		Rows    [][]*string    `json:"rows"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if err := checkColumns(req.Table, req.Columns); err != nil {
		importFail(w, importError{Message: err.Error()})
		return
	}
	if len(req.Rows) == 0 || len(req.Rows) > maxImportRows {
		importFail(w, importError{Message: fmt.Sprintf("send between 1 and %d rows at a time", maxImportRows)})
		return
	}

	var b strings.Builder
	b.WriteString("INSERT INTO " + req.Table + " VALUES ")
	for i, row := range req.Rows {
		if len(row) != len(req.Columns) {
			importFail(w, importError{Message: fmt.Sprintf("the row has %d values, the table has %d columns", len(row), len(req.Columns)), Row: i + 1})
			return
		}
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString("(")
		for j, cell := range row {
			lit, err := literal(req.Columns[j].Type, cell)
			if err != nil {
				importFail(w, importError{Message: err.Error(), Row: i + 1, Column: req.Columns[j].Name})
				return
			}
			if j > 0 {
				b.WriteString(", ")
			}
			b.WriteString(lit)
		}
		b.WriteString(")")
	}
	s.importExec(w, b.String(), len(req.Rows))
}

func (s *Server) handleImportDrop(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Table string `json:"table"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if !identRe.MatchString(req.Table) {
		importFail(w, importError{Message: "not a valid table name"})
		return
	}
	s.importExec(w, "DROP TABLE "+req.Table, 0)
}
