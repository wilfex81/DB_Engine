package dbengine

import (
	"fmt"

	"github.com/wilfex81/DB_Engine/internal/query"
	"github.com/wilfex81/DB_Engine/internal/sql"
)

// MaxParams is the most parameters one statement may have, the limit of the
// PostgreSQL protocol
const MaxParams = query.MaxParams

// ParamCount is the highest parameter number written in the src as $n. Strings and
// comments are skipped.
func ParamCount(src string) int {
	most := 0
	for i := 0; i < len(src); i++ {
		switch c := src[i]; {
		case c == '\'':
			i++
			for i < len(src) {
				if src[i] == '\'' {
					if i+1 < len(src) && src[i+1] == '\'' {
						i += 2
						continue
					}
					break
				}
				i++
			}
		case c == '-' && i+1 < len(src) && src[i+1] == '-':
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case c == '$':
			j, n := i+1, 0
			for j < len(src) && src[j] >= '0' && src[j] <= '9' {
				if n < 1_000_000 {
					n = n*10 + int(src[j]-'0')
				}
				j++
			}
			if j > i+1 && n > most {
				most = n
			}
			i = j - 1
		}
	}
	return most
}

// Description says what a statement takes and gives.
type Description struct {
	Params  []Type   // the type of each parameter
	Columns []Column // the columns of the result, nil if the statement gives no rows
}

// Describe parses and binds one statement without running it. hints holds the
// types that the client declared for parameters, counted from 0. The others
// are worked out from the way the statement uses them, and a parameter that
// the statement does not constrain is TEXT.
func (s *Session) Describe(src string, hints map[int]Type) (*Description, error) {
	st, err := sql.ParseStatement(src)
	if err != nil {
		return nil, err
	}
	n := ParamCount(src)
	for i := range hints {
		n = max(n, i+1)
	}
	if n > MaxParams {
		return nil, fmt.Errorf("dbengine: a statement may have at most %d parameters", MaxParams)
	}
	p := query.NewParams(n)
	p.Env = s.env()
	for i, t := range hints {
		p.SetType(i, t)
	}

	d := &Description{}
	err = s.readLocked(func() error {
		if err := s.db.usable(); err != nil {
			return err
		}
		if isTxnControl(st) {
			return nil
		}
		bound, err := query.BindParams(query.NewCatalog(s.db.cat), st, p)
		if err != nil {
			return err
		}
		if sel, ok := bound.(*query.Select); ok {
			plan, err := query.PlanSelect(s.db.cat, sel)
			if err != nil {
				return err
			}
			d.Columns = plan.Columns
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	d.Params = p.Types()
	return d, nil
}

// ExecParams runs one statement with values for it parameters. Each value
// carries its type, and a NULL is a NULL of the type it stands for.
func (s *Session) ExecParams(src string, values []Value) (*Result, error) {
	st, err := sql.ParseStatement(src)
	if err != nil {
		return nil, err
	}
	p := query.NewParams(len(values))
	for i, v := range values {
		p.SetType(i, v.Type())
	}
	p.Values = values
	return s.run(st, p)
}
