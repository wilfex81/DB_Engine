package query

import (
	"github.com/wilfex81/DB_Engine/internal/sql"
	"github.com/wilfex81/DB_Engine/internal/types"
)

const MaxParams = 65535

// Params are the parameters of one prepared statement while it is bound.
//
// To describe a statement, the types of the parameters start out unknown, or
// are set from what the client declared. The binder fills in the rest from the
// way each parameter is used. To run a statement, every parameter has a type
// and Values holds its value, and the binder puts the value in place of the
// parameter, as a constant.
type Params struct {
	types  []types.Type
	known  []bool
	Values []types.Value // set to run the statement, nil to describe it
	Env    *Env          // what the server says about itself, for version() and the like
}

func NewParams(n int) *Params {
	return &Params{types: make([]types.Type, n), known: make([]bool, n)}
}

func (p *Params) Len() int { return len(p.types) }

// SetType declares the type of parameter i, counted from 0.
func (p *Params) SetType(i int, t types.Type) {
	if i >= 0 && i < len(p.types) {
		p.types[i], p.known[i] = t, true
	}
}

// Types is the type of every parameter. One that nothing gave a type is TEXT.
func (p *Params) Types() []types.Type {
	out := make([]types.Type, len(p.types))
	for i := range out {
		if p.known[i] {
			out[i] = p.types[i]
		} else {
			out[i] = types.Text
		}
	}
	return out
}

// paramRef ties an untyped constant to the parameter it stands for.
type paramRef struct {
	p *Params
	i int
}

func (r *paramRef) set(t types.Type) {
	if !r.p.known[r.i] {
		r.p.types[r.i], r.p.known[r.i] = t, true
	}
}

// adopt gives an untyped constant its type. If it stands for a parameter, that
// is also the type the parameter must have.
func adopt(e Expr, t types.Type) Expr {
	if c, ok := e.(*Const); ok && c.param != nil {
		c.param.set(t)
	}
	return typedNull(t)
}

func (b *binder) param(e *sql.Param) (Expr, error) {
	p := b.params
	if p == nil || e.Index < 1 || e.Index > p.Len() {
		return nil, errorf(e.Start(), "there is no parameter $%d", e.Index)
	}
	i := e.Index - 1
	switch {
	case !p.known[i]:
		return &Const{untyped: true, param: &paramRef{p, i}}, nil
	case p.Values != nil:
		return &Const{Value: p.Values[i]}, nil
	}
	return &Const{Value: types.Null(p.types[i])}, nil
}
