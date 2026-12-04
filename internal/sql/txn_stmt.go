package sql

import "strings"

// Begin, Commit, and Rollback have no parts. BEGIN, COMMIT, and ROLLBACK may be
// followed by the word TRANSACTION or WORK, which is read and not kept, so the
// printed form is the bare word.
type Begin struct{ stmt }
type Commit struct{ stmt }
type Rollback struct{ stmt }

func (*Begin) String() string    { return "BEGIN" }
func (*Commit) String() string   { return "COMMIT" }
func (*Rollback) String() string { return "ROLLBACK" }

// isWord reports whether t is the identifier w, in any letter case. The lenght
// check keeps letters that only fold to ASCII, such as the Kelvin sign, out.
func isWord(t Token, w string) bool {
	return t.Kind == Ident && len(t.Text) == len(w) && strings.EqualFold(t.Text, w)
}

// parseTexnStmt reads BEGIN, COMMIT, or ROLLBACK if the next token is one of
// them. These words are not reserved, so a column may still be called begin.
func (p *parser) parseTxnStmt() (Stmt, bool) {
	t := p.peek()
	var make func(stmt) Stmt
	switch {
	case isWord(t, "BEGIN"):
		make = func(s stmt) Stmt { return &Begin{s} }
	case isWord(t, "COMMIT"):
		make = func(s stmt) Stmt { return &Commit{s} }
	case isWord(t, "ROLLBACK"):
		make = func(s stmt) Stmt { return &Rollback{s} }
	default:
		return nil, false
	}
	p.advance()
	if w := p.peek(); isWord(w, "TRANSACTION") || isWord(w, "WORK") {
		p.advance()
	}
	return make(stmt{t.Pos}), true
}
