package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

// SQLite is an outside package, so it is only used in tests. This one measures
// the same workloads on it and writes bench/results/sqlite.json.

type lite struct {
	db *sql.DB
}

func openLite(dir string) (*lite, error) {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "bench.sqlite")+"?_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=busy_timeout(60000)&_pragma=cache_size(-65536)")
	if err != nil {
		return nil, err
	}
	var mode string
	var sync int
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		return nil, err
	}
	if err := db.QueryRow("PRAGMA synchronous").Scan(&sync); err != nil {
		return nil, err
	}
	if mode != "wal" || sync != 2 {
		return nil, fmt.Errorf("journal mode %s, synchronous %d; want wal and 2", mode, sync)
	}
	return &lite{db}, nil
}

func (l *lite) close() { _ = l.db.Close() }
func (l *lite) connect() (client, error) {
	c, err := l.db.Conn(context.Background())
	return &liteClient{c: c, stmts: map[string]*sql.Stmt{}}, err
}

type liteClient struct {
	c     *sql.Conn
	stmts map[string]*sql.Stmt
}

func (c *liteClient) close() {
	for _, s := range c.stmts {
		_ = s.Close()
	}
	_ = c.c.Close()
}

func (c *liteClient) exec(query string, args ...any) (int, string, error) {
	ctx := context.Background()
	st := c.stmts[query]
	if st == nil {
		var err error
		if st, err = c.c.PrepareContext(ctx, query); err != nil {
			return 0, "", err
		}
		c.stmts[query] = st
	}
	rows, err := st.QueryContext(ctx, args...)
	if err != nil {
		return 0, "", err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return 0, "", err
	}
	vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	n, last := 0, ""
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return n, "", err
		}
		last = fmt.Sprint(vals[0])
		n++
	}
	return n, last, rows.Err()
}

type liteResult struct {
	Version string
	Commits []commitRate
	Reads   readResult
}

// TestBenchSQLite is the reference measurement. It only runs when asked to:
//
//	LATCHDB_BENCH=1 go test ./bench -run BenchSQLite -v
func TestBenchSQLite(t *testing.T) {
	if os.Getenv("LATCHDB_BENCH") == "" {
		t.Skip("set LATCHDB_BENCH=1 to measure")
	}
	var out liteResult
	for _, clients := range []int{1, 8, 32} {
		db, err := openLite(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		r, err := commits(db, clients)
		db.close()
		if err != nil {
			t.Fatal(err)
		}
		out.Commits = append(out.Commits, r)
	}
	db, err := openLite(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.close()
	if err := db.db.QueryRow("SELECT sqlite_version()").Scan(&out.Version); err != nil {
		t.Fatal(err)
	}
	if out.Reads, err = reads(db); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(".."); err != nil {
		t.Fatal(err)
	}
	if err := save("sqlite", out); err != nil {
		t.Fatal(err)
	}
}
