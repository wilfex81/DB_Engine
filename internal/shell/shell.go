// Package shell is the interactive part of the command line client: it reads
// SQL and dot commands, runs them on a database, and draws the results. It
// takes plain readers and writers, so it can be tested without a terminal.
package shell

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	dbengine "github.com/wilfex81/DB_Engine"
	"github.com/wilfex81/DB_Engine/internal/sql"
)

const (
	primaryPrompt  = "dbengine> "
	continuePrompt = "     -> "
	txPrompt       = "dbengine*> "
)

const helpText = `.tables               list the tables
.schema [table]       show how tables and indexes were created
.explain SELECT ...   show how a query would run
.timer on|off         show how long statements take
.read FILE            run the SQL in a file
.help                 show this text
.quit                 leave (or press Ctrl-D)
BEGIN, COMMIT and ROLLBACK group statements into one transaction.

End a statement with ; and it can go over several lines.
`

// Shell runs SQL on one database and prints what comes back.
type Shell struct {
	sess  *dbengine.Session
	out   io.Writer // results, prompts, plans
	err   io.Writer // errors
	timer bool
	null  string
	quit  bool
}

// New makes a shell. Results and prompts go to out, errors to errOut.
func New(sess *dbengine.Session, out, errOut io.Writer) *Shell {
	return &Shell{sess: sess, out: out, err: errOut, null: "NULL"}
}

// Run reads lines from in until the end of input or .quit. With interactive
// set, it prints a prompt before every line. An error in a statement is
// printed, and the session goes on.
func (s *Shell) Run(in io.Reader, interactive bool) {
	r := bufio.NewReader(in)
	var buf strings.Builder // a statement that is not finished yet

	for !s.quit {
		if interactive {
			switch {
			case buf.Len() > 0:
				fmt.Fprint(s.out, continuePrompt)
			case s.sess.InTransaction():
				fmt.Fprint(s.out, txPrompt)
			default:
				fmt.Fprint(s.out, primaryPrompt)
			}
		}
		line, err := r.ReadString('\n')

		if line != "" {
			trimmed := strings.TrimSpace(line)
			switch {
			case buf.Len() == 0 && (trimmed == "" || strings.HasPrefix(trimmed, "--")):
				// a blank line or a comment between statements
			case buf.Len() == 0 && strings.HasPrefix(trimmed, "."):
				s.dot(trimmed)
			default:
				buf.WriteString(line)
				// Only a line with a semicolon can finish a statement.
				if strings.Contains(line, ";") && statementEnd(buf.String()) {
					s.RunScript(buf.String())
					buf.Reset()
				}
			}
		}

		if err != nil {
			if buf.Len() > 0 && !s.quit {
				s.RunScript(buf.String()) // input that ends without a semicolon still runs
			}
			if interactive {
				fmt.Fprintln(s.out)
			}
			return
		}
	}
}

// statementEnd reports whether the text ends with a semicolon that is not
// inside a string. An open string means the statement goes on. Any other
// problem counts as the end, so that running it shows the error.
func statementEnd(text string) bool {
	toks, err := sql.Lex(text)
	if err != nil {
		var se *sql.SyntaxError
		if errors.As(err, &se) && strings.Contains(se.Msg, "unterminated string") {
			return false
		}
		return true
	}
	return len(toks) >= 2 && toks[len(toks)-2].Kind == sql.Semicolon
}

// RunScript runs the statements in src, printing every result and any error.
// It reports whether everything worked.
func (s *Shell) RunScript(src string) bool {
	start := time.Now()
	results, err := s.sess.ExecScript(src)
	elapsed := time.Since(start)

	for _, r := range results {
		s.printResult(r)
	}
	ok := err == nil
	if err != nil {
		fmt.Fprintln(s.err, formatError(src, err))
	}
	if s.timer {
		fmt.Fprintf(s.out, "Time: %s\n", formatDuration(elapsed))
	}
	return ok
}

func (s *Shell) printResult(r *dbengine.Result) {
	if r.Columns == nil {
		fmt.Fprintln(s.out, r.Tag)
		return
	}
	fmt.Fprint(s.out, renderTable(r.Columns, r.Rows, s.null))
}

func (s *Shell) fail(format string, args ...any) {
	fmt.Fprintf(s.err, "error: "+format+"\n", args...)
}

func (s *Shell) dot(line string) {
	cmd := strings.Fields(line)[0]
	arg := strings.TrimSpace(strings.TrimPrefix(line, cmd))

	switch cmd {
	case ".quit", ".exit":
		s.quit = true
	case ".help":
		fmt.Fprint(s.out, helpText)
	case ".tables":
		tables, err := s.sess.Tables()
		if err != nil {
			s.fail("%v", err)
			return
		}
		if len(tables) == 0 {
			fmt.Fprintln(s.out, "(no tables)")
		}
		for _, t := range tables {
			fmt.Fprintln(s.out, t.Name)
		}
	case ".schema":
		s.schema(arg)
	case ".explain":
		if arg == "" {
			s.fail("usage: .explain SELECT ...")
			return
		}
		plan, err := s.sess.Explain(arg)
		if err != nil {
			fmt.Fprintln(s.err, formatError(arg, err))
			return
		}
		fmt.Fprintln(s.out, plan)
	case ".timer":
		switch arg {
		case "on":
			s.timer = true
		case "off":
			s.timer = false
		default:
			s.fail("usage: .timer on|off")
		}
	case ".read":
		if arg == "" {
			s.fail("usage: .read FILE")
			return
		}
		data, err := os.ReadFile(arg)
		if err != nil {
			s.fail("%v", err)
			return
		}
		s.RunScript(string(data))
	default:
		s.fail("unknown command %s; try .help", cmd)
	}
}

// schema prints the statements that would build a table and its indexes.
func (s *Shell) schema(name string) {
	tables, err := s.sess.Tables()
	if err != nil {
		s.fail("%v", err)
		return
	}
	found := false
	for _, t := range tables {
		if name != "" && !strings.EqualFold(t.Name, name) {
			continue
		}
		found = true
		fmt.Fprintf(s.out, "CREATE TABLE %s (\n", t.Name)
		for i, c := range t.Columns {
			def := "  " + c.Name + " " + c.Type.String()
			if c.NotNull {
				def += " NOT NULL"
			}
			if i < len(t.Columns)-1 {
				def += ","
			}
			fmt.Fprintln(s.out, def)
		}
		fmt.Fprintln(s.out, ");")
		for _, ix := range t.Indexes {
			fmt.Fprintf(s.out, "CREATE UNIQUE INDEX %s ON %s (%s);\n", ix.Name, t.Name, ix.Column)
		}
	}
	if name != "" && !found {
		s.fail("no such table: %s", name)
	}
}
