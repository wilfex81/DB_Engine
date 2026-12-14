package query

import (
	"strings"

	"github.com/wilfex81/DB_Engine/internal/sql"
	"github.com/wilfex81/DB_Engine/internal/types"
)

// Env is what the server tells the binder about itself: the values of functions
// such as version() and current_user. Without an Env those functions do not exist.
type Env struct {
	Version  string
	Database string
	User     string
	Schema   string
	PID      int
	Settings map[string]string // lower case names
}

func (b *binder) env() *Env {
	if b.params == nil {
		return nil
	}
	return b.params.Env
}

func textConst(s string) Expr { return &Const{Value: types.NewText(s)} }

// valueFunc handles the names that stand for a value without parentheses,
// such as current_user. A column of that name wins over them.
func (b *binder) valueFunc(name string) (Expr, bool) {
	env := b.env()
	if env == nil {
		return nil, false
	}
	switch strings.ToLower(name) {
	case "current_user", "session_user", "user", "current_role":
		return textConst(env.User), true
	case "current_schema":
		return textConst(env.Schema), true
	case "current_catalog":
		return textConst(env.Database), true
	}
	return nil, false
}

// constText binds argument i of a call and requires a text constant.
func (b *binder) constText(e *sql.FuncCall, i int, sc *scope) (string, error) {
	x, err := b.expr(e.Args[i], sc)
	if err != nil {
		return "", err
	}
	c, ok := x.(*Const)
	if !ok || c.untyped || c.Value.IsNull() || c.Value.Type() != types.Text {
		return "", errorf(e.Args[i].Start(), "argument %d of %s must be a text constant", i+1, strings.ToLower(e.Name))
	}
	return c.Value.Text(), nil
}

// constFunc folds the functions whose value is fixed for the session. The bool
// says that the call was one of them.
func (b *binder) constFunc(e *sql.FuncCall, sc *scope) (Expr, bool, error) {
	env := b.env()
	if env == nil {
		return nil, false, nil
	}
	name := strings.ToLower(e.Name)
	noArgs := func(v Expr) (Expr, bool, error) {
		if e.Star || len(e.Args) != 0 {
			return nil, true, errorf(e.Start(), "function %s takes no arguments", name)
		}
		return v, true, nil
	}

	switch name {
	case "version":
		return noArgs(textConst(env.Version))
	case "current_database":
		return noArgs(textConst(env.Database))
	case "current_schema":
		return noArgs(textConst(env.Schema))
	case "current_user", "session_user":
		return noArgs(textConst(env.User))
	case "pg_backend_pid":
		return noArgs(&Const{Value: types.NewInt(int64(env.PID))})
	case "pg_is_in_recovery":
		return noArgs(&Const{Value: types.NewBool(false)})
	case "current_setting":
		if e.Star || len(e.Args) < 1 || len(e.Args) > 2 {
			return nil, true, errorf(e.Start(), "function current_setting takes one or two arguments")
		}
		key, err := b.constText(e, 0, sc)
		if err != nil {
			return nil, true, err
		}
		if v, ok := env.Settings[strings.ToLower(key)]; ok {
			return textConst(v), true, nil
		}
		if len(e.Args) == 2 { // current_setting(name, missing_ok)
			if x, err := b.expr(e.Args[1], sc); err == nil {
				if c, ok := x.(*Const); ok && !c.untyped && !c.Value.IsNull() && c.Value.Type() == types.Bool && c.Value.Bool() {
					return typedNull(types.Text), true, nil
				}
			}
		}
		return nil, true, errorf(e.Args[0].Start(), "unrecognized configuration parameter %q", key)
	case "set_config":
		if e.Star || len(e.Args) != 3 {
			return nil, true, errorf(e.Start(), "function set_config takes three arguments")
		}
		if _, err := b.constText(e, 0, sc); err != nil {
			return nil, true, err
		}
		val, err := b.constText(e, 1, sc)
		if err != nil {
			return nil, true, err
		}
		return textConst(val), true, nil // accepted and ignored: a client may set what it likes
	}
	return nil, false, nil
}
