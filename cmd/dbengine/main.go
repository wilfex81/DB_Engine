// Command dbengine is an interactive SQL shell for a dbengine database file.
//
//	dbengine my.db                 an interactive session
//	dbengine -c "SELECT 1" my.db   run one script and exit
//	dbengine -f setup.sql my.db    run the SQL in a file and exit
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	dbengine "github.com/wilfex81/DB_Engine"
	"github.com/wilfex81/DB_Engine/internal/shell"
)

func main() { os.Exit(run()) }

func run() int {
	fs := flag.NewFlagSet("dbengine", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	cmd := fs.String("c", "", "run this SQL and exit")
	file := fs.String("f", "", "run the SQL in this file and exit")
	pool := fs.Int("pool", 0, "pages kept in memory (default 1024, at least 8)")
	noFlush := fs.Bool("no-autoflush", false, "write to disk only at the end: faster bulk loads, but a crash loses more")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: dbengine [flags] FILE")
		fs.PrintDefaults()
	}
	if err := fs.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2
	}

	var opts []dbengine.Option
	if *pool != 0 {
		opts = append(opts, dbengine.WithPoolSize(*pool))
	}
	if *noFlush {
		opts = append(opts, dbengine.WithoutAutoFlush())
	}
	db, err := dbengine.Open(fs.Arg(0), opts...)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dbengine:", err)
		return 1
	}

	sh := shell.New(db, os.Stdout, os.Stderr)
	code := 0
	switch {
	case *cmd != "":
		if !sh.RunScript(*cmd) {
			code = 1
		}
	case *file != "":
		data, err := os.ReadFile(*file)
		if err != nil {
			fmt.Fprintln(os.Stderr, "dbengine:", err)
			code = 1
		} else if !sh.RunScript(string(data)) {
			code = 1
		}
	default:
		interactive := isTerminal(os.Stdin)
		if interactive {
			fmt.Println("dbengine shel. Type .help for help. End statements with;")
		}
		sh.Run(os.Stdin, interactive)
	}

	if err := db.Close(); err != nil {
		fmt.Fprintln(os.Stderr, "dbengine: closing:", err)
		code = 1
	}
	return code
}

func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}
