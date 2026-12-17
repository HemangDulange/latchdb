// Command latchdb is the LatchDB server, shell and toolbox.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/HemangDulange/latchdb/internal/engine"
	"github.com/HemangDulange/latchdb/internal/pgwire"
	"github.com/HemangDulange/latchdb/internal/plan"
	"github.com/HemangDulange/latchdb/internal/txn"
	"github.com/HemangDulange/latchdb/internal/vfs"
	"github.com/HemangDulange/latchdb/internal/wal"
)

const usage = `LatchDB, a SQL database.

Usage:
  latchdb serve     [-data DIR] [-addr 127.0.0.1:5433] [-pool MB] [-work-mem MB]
  latchdb shell     [-data DIR] [-c SQL]
  latchdb check     DIR
  latchdb wal-dump  [-pages] DIR
  latchdb page-dump DIR FILE [PAGE]
  latchdb version

serve      answers PostgreSQL clients, for example: psql -h 127.0.0.1 -p 5433 latchdb
shell      opens a database directly, without a server
check      verifies every page, table and index; it changes nothing
wal-dump   lists the records of the write-ahead log
page-dump  shows the pages of a file such as rel-20

DIR defaults to latchdb-data.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch args := os.Args[2:]; os.Args[1] {
	case "serve":
		err = serve(args)
	case "shell":
		err = shell(args)
	case "check":
		err = check(args)
	case "wal-dump":
		err = walDump(args)
	case "page-dump":
		err = pageDump(args)
	case "version", "-version", "--version":
		fmt.Println("latchdb", plan.Version)
	case "help", "-h", "-help", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "latchdb:", err)
		os.Exit(1)
	}
}

// flags collects the options that serve and shell share.
type flags struct {
	*flag.FlagSet
	data          *string
	pool, workMem *int
}

func newFlags(name string) flags {
	f := flags{FlagSet: flag.NewFlagSet(name, flag.ExitOnError)}
	f.data = f.String("data", "latchdb-data", "database directory, created if it does not exist")
	f.pool = f.Int("pool", 64, "buffer pool size in MB")
	f.workMem = f.Int("work-mem", 4, "memory in MB for each sort, hash join or aggregation")
	return f
}

// open opens a database for this process alone.
func (f flags) open(background bool) (*engine.Engine, *vfs.Disk, error) {
	disk, err := vfs.NewDisk(*f.data)
	if err != nil {
		return nil, nil, err
	}
	if err := disk.Lock(); err != nil {
		return nil, nil, err
	}
	e, rec, err := engine.Open(disk, engine.Options{
		Options: txn.Options{PoolPages: max(64, *f.pool*128), Background: background},
		Plan:    plan.Options{WorkMem: max(1, *f.workMem) << 20},
	})
	if err != nil {
		disk.Unlock()
		return nil, nil, err
	}
	if rec.Records > 0 {
		fmt.Fprintf(os.Stderr, "recovered %d log records in %v\n", rec.Records, rec.Duration.Round(time.Millisecond))
	}
	return e, disk, nil
}

func serve(args []string) error {
	f := newFlags("serve")
	addr := f.String("addr", "127.0.0.1:5433", "address to listen on; only loopback addresses are allowed")
	if err := f.Parse(args); err != nil {
		return err
	}
	e, disk, err := f.open(true)
	if err != nil {
		return err
	}
	defer disk.Unlock()
	srv, err := pgwire.Listen(e, *addr)
	if err != nil {
		_ = e.Close()
		return err
	}
	stop := make(chan struct{})
	maintained := make(chan struct{})
	go func() {
		defer close(maintained)
		e.Maintain(10*time.Second, stop)
	}()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-signals
		fmt.Fprintln(os.Stderr, "shutting down")
		srv.Close()
	}()
	fmt.Printf("LatchDB is ready on %v, data in %s\n", srv.Addr(), *f.data)
	err = srv.Serve()
	srv.Close() // waits for the sessions to end
	close(stop)
	<-maintained
	return errors.Join(err, e.Close())
}

func dirArg(args []string) (*vfs.Disk, error) {
	dir := "latchdb-data"
	if len(args) > 0 {
		dir = args[0]
	}
	if _, err := os.Stat(filepath.Join(dir, wal.ControlName)); err != nil {
		return nil, fmt.Errorf("%s is not a LatchDB database: %w", dir, err)
	}
	return vfs.NewDisk(dir)
}

// check recovers and verifies a database in memory, so the files stay as they
// are.
func check(args []string) error {
	disk, err := dirArg(args)
	if err != nil {
		return err
	}
	if err := disk.Lock(); err != nil {
		return err
	}
	defer disk.Unlock()
	e, rec, err := engine.Open(vfs.NewOverlay(disk), engine.Options{})
	if err != nil {
		return err
	}
	if rec.Records > 0 {
		fmt.Printf("the database was not shut down cleanly; %d log records would be replayed\n", rec.Records)
	}
	r, err := e.Check()
	if err != nil {
		return err
	}
	for _, l := range r.Lines {
		fmt.Println(l)
	}
	for _, p := range r.Problems {
		fmt.Println("PROBLEM:", p)
	}
	if len(r.Problems) > 0 {
		return fmt.Errorf("%d problems found", len(r.Problems))
	}
	fmt.Println("no problems found")
	return nil
}

func walDump(args []string) error {
	f := flag.NewFlagSet("wal-dump", flag.ExitOnError)
	pages := f.Bool("pages", false, "also list the page changes of each record")
	if err := f.Parse(args); err != nil {
		return err
	}
	disk, err := dirArg(f.Args())
	if err != nil {
		return err
	}
	ctl, err := wal.ReadControl(disk)
	if err != nil {
		return err
	}
	opts := wal.Options{SegmentSize: ctl.SegmentSize}
	from, err := wal.FirstRecord(disk, opts)
	if err != nil {
		return err
	}
	fmt.Printf("redo starts at %d\n", ctl.Redo)
	r, err := wal.NewReader(disk, opts, from)
	if err != nil {
		return err
	}
	for r.Next() {
		rec := r.Record()
		line := fmt.Sprintf("%12d  %5d bytes  %-11s", rec.Start, rec.End-rec.Start, rec.Kind)
		switch rec.Kind {
		case wal.KindCommit, wal.KindAbort:
			xid, drops, err := txn.DecodeCommit(rec.Info)
			if err != nil {
				return err
			}
			line += fmt.Sprintf(" transaction %d", xid)
			for _, d := range drops {
				line += fmt.Sprintf(", deletes rel-%d", d)
			}
		case wal.KindPages:
			var ids []string
			for _, c := range rec.Changes {
				ids = append(ids, c.ID.String())
			}
			line += " " + strings.Join(ids, " ")
		}
		fmt.Println(line)
		if *pages {
			for _, c := range rec.Changes {
				what := "changed"
				if c.Full {
					what = "full page"
				}
				fmt.Printf("%16s page %v: %s, %d bytes in %d ranges\n", "", c.ID, what, c.Size(), len(c.Ranges))
			}
		}
	}
	fmt.Printf("the log ends at %d\n", r.Pos())
	return r.Err()
}

func parseFile(s string) (uint64, error) {
	return strconv.ParseUint(strings.TrimPrefix(s, "rel-"), 10, 32)
}
