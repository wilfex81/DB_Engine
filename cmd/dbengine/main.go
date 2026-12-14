// Command dbengine is an interactive SQL shell, a web interface and a
// PostgreSQL protocol server for a dbengine database file.
//
//	dbengine my.db                          an interactive session in the terminal
//	dbengine -c "SELECT 1" my.db            run one script and exit
//	dbengine -f setup.sql my.db             run the SQL in a file and exit
//	dbengine -http 127.0.0.1:8080 my.db     serve the web interface
//	dbengine -serve 127.0.0.1:5432 my.db    serve the PostgreSQL protocol
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	dbengine "github.com/wilfex81/DB_Engine"
	"github.com/wilfex81/DB_Engine/internal/pgwire"
	"github.com/wilfex81/DB_Engine/internal/shell"
	"github.com/wilfex81/DB_Engine/internal/web"
)

func main() { os.Exit(run()) }

func run() int {
	fs := flag.NewFlagSet("dbengine", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	cmd := fs.String("c", "", "run this SQL and exit")
	file := fs.String("f", "", "run the SQL in this file and exit")
	httpAddr := fs.String("http", "", "serve the web interface on this address, such as 127.0.0.1:8080")
	serveAddr := fs.String("serve", "", "serve the PostgreSQL protocol on this address, such as 127.0.0.1:5432")
	user := fs.String("user", "dbengine", "the user name for the PostgreSQL protocol")
	pwEnv := fs.String("password-env", "DBENGINE_PASSWORD", "the environment variable that holds the password for the PostgreSQL protocol")
	idleTx := fs.Duration("idle-tx", 5*time.Minute, "roll back a transaction that is idle this long on the PostgreSQL protocol (0 never)")
	pool := fs.Int("pool", 0, "pages kept in memory (default 1024, at least 8)")
	noFlush := fs.Bool("no-autoflush", false, "do not sync the log at every commit: faster, but a crash can lose the last commits")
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

	if *httpAddr != "" || *serveAddr != "" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		errc := make(chan error, 2)
		servers := 0
		if *httpAddr != "" {
			servers++
			go func() { errc <- web.Serve(ctx, db, *httpAddr, os.Stderr) }()
		}
		if *serveAddr != "" {
			servers++
			cfg := pgwire.Config{Addr: *serveAddr, User: *user, Password: os.Getenv(*pwEnv), IdleTx: *idleTx, Log: os.Stderr}
			go func() { errc <- pgwire.Serve(ctx, db, cfg) }()
		}
		code := 0
		for i := 0; i < servers; i++ {
			if err := <-errc; err != nil {
				fmt.Fprintln(os.Stderr, "dbengine:", err)
				code = 1
				stop() // one server failing stops the other
			}
		}
		if err := db.Close(); err != nil {
			fmt.Fprintln(os.Stderr, "dbengine: closing:", err)
			code = 1
		}
		return code
	}

	sess := db.NewSession()
	sh := shell.New(sess, os.Stdout, os.Stderr)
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
			fmt.Println("dbengine shell. Type .help for help. End statements with ;")
		}
		sh.Run(os.Stdin, interactive)
	}

	if sess.InTransaction() {
		fmt.Fprintln(os.Stderr, "dbengine: a transaction was still open and has been rolled back")
	}
	if err := sess.Close(); err != nil {
		fmt.Fprintln(os.Stderr, "dbengine: closing the session:", err)
		code = 1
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
