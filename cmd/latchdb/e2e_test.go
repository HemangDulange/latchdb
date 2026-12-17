package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/HemangDulange/latchdb/internal/testseed"
)

// binary is the program under test, built once.
var binary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "latchdb-e2e-")
	if err != nil {
		panic(err)
	}
	binary = filepath.Join(dir, "latchdb")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		fmt.Printf("%s", out)
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

type server struct {
	cmd  *exec.Cmd
	addr string
}

func start(t testing.TB, dir string, args ...string) *server {
	t.Helper()
	cmd := exec.Command(binary, append([]string{"serve", "-data", dir, "-addr", "127.0.0.1:0", "-pool", "8"}, args...)...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	cmd.Stderr = &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		_ = cmd.Wait()
		t.Fatalf("the server did not start: %v\n%s", err, log.String())
	}
	addr, _, _ := strings.Cut(strings.TrimPrefix(line, "LatchDB is ready on "), ",")
	return &server{cmd, addr}
}

// kill ends the process as kill -9 does.
func (s *server) kill() {
	_ = s.cmd.Process.Kill()
	_ = s.cmd.Wait()
}

// stop asks the server to shut down and waits for it.
func (s *server) stop(t testing.TB) {
	t.Helper()
	if runtime.GOOS == "windows" { // there is no polite signal for another process
		s.kill()
		return
	}
	_ = s.cmd.Process.Signal(os.Interrupt)
	if err := s.cmd.Wait(); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

func (s *server) url() string {
	return "postgres://latchdb@" + s.addr + "/latchdb?sslmode=disable"
}

func connect(t testing.TB, s *server) *pgx.Conn {
	t.Helper()
	c, err := pgx.Connect(context.Background(), s.url())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

func code(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return fmt.Sprint(err)
}

func TestPgx(t *testing.T) {
	s := start(t, t.TempDir())
	defer s.stop(t)
	ctx := context.Background()
	c := connect(t, s)
	exec := func(q string, args ...any) pgconn.CommandTag {
		t.Helper()
		tag, err := c.Exec(ctx, q, args...)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return tag
	}
	exec("CREATE TABLE p (id INTEGER PRIMARY KEY, big BIGINT, f DOUBLE PRECISION, s TEXT, b BOOLEAN, at TIMESTAMP)")
	when := time.Date(2024, 2, 29, 12, 30, 1, 234567000, time.UTC)
	for i := range 10 {
		if tag := exec("INSERT INTO p VALUES ($1, $2, $3, $4, $5, $6)", i, int64(i)<<40, float64(i)/4, fmt.Sprintf("näme %d", i), i%2 == 0, when); tag.RowsAffected() != 1 {
			t.Fatal(tag)
		}
	}
	exec("INSERT INTO p (id) VALUES ($1)", 10)
	var id int
	var big *int64
	var f *float64
	var str *string
	var b *bool
	var at *time.Time
	if err := c.QueryRow(ctx, "SELECT * FROM p WHERE id = $1", 7).Scan(&id, &big, &f, &str, &b, &at); err != nil {
		t.Fatal(err)
	}
	if id != 7 || *big != 7<<40 || *f != 1.75 || *str != "näme 7" || *b || !at.Equal(when) {
		t.Fatal(id, *big, *f, *str, *b, *at)
	}
	if err := c.QueryRow(ctx, "SELECT * FROM p WHERE id = 10").Scan(&id, &big, &f, &str, &b, &at); err != nil || big != nil || f != nil || str != nil || b != nil || at != nil {
		t.Fatalf("NULLs did not arrive as such: %v", err)
	}
	// The simple protocol uses text for everything.
	if err := c.QueryRow(ctx, "SELECT big, f, at FROM p WHERE id = $1", pgx.QueryExecModeSimpleProtocol, 7).Scan(&big, &f, &at); err != nil || *big != 7<<40 || !at.Equal(when) {
		t.Fatal(err)
	}

	// A named statement, used many times.
	if _, err := c.Prepare(ctx, "get", "SELECT s FROM p WHERE id > $1 AND id < $2 ORDER BY id"); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		rows, err := c.Query(ctx, "get", i, i+3)
		if err != nil {
			t.Fatal(err)
		}
		got, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(got) != 2 || got[0] != fmt.Sprintf("näme %d", i+1) {
			t.Fatal(got, err)
		}
	}

	// Errors have codes and positions, and leave the connection usable.
	_, err := c.Exec(ctx, "SELECT * FROM nope")
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || pe.Code != "42P01" || pe.Position != 15 {
		t.Fatalf("%+v", err)
	}
	if _, err = c.Exec(ctx, "INSERT INTO p (id) VALUES ($1)", 3); code(err) != "23505" {
		t.Fatal(err)
	}
	if !errors.As(err, &pe) || pe.Detail != "Key (id)=(3) already exists." {
		t.Fatalf("%+v", pe)
	}
	if _, err = c.Exec(ctx, "SELECT 1 / $1::integer", 0); code(err) != "22012" {
		t.Fatal(err)
	}

	// Transactions.
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "DELETE FROM p"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := c.QueryRow(ctx, "SELECT count(*) FROM p").Scan(&n); err != nil || n != 11 {
		t.Fatal(n, err)
	}
	tx, _ = c.Begin(ctx)
	if _, err := tx.Exec(ctx, "SELECT nope"); code(err) != "42703" {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "SELECT 1"); code(err) != "25P02" {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); !errors.Is(err, pgx.ErrTxCommitRollback) {
		t.Fatalf("committing a failed transaction: %v", err)
	}

	// Write skew between two connections.
	d := connect(t, s)
	opts := pgx.TxOptions{IsoLevel: pgx.Serializable}
	t1, _ := c.BeginTx(ctx, opts)
	t2, _ := d.BeginTx(ctx, opts)
	for i, tx := range []pgx.Tx{t1, t2} {
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM p WHERE b").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, "UPDATE p SET b = false WHERE id = $1", i*2); err != nil {
			t.Fatal(err)
		}
	}
	if err := t1.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := t2.Commit(ctx); code(err) != "40001" {
		t.Fatalf("write skew was not prevented: %v", err)
	}

	// A batch, which sends many messages before it reads any answer.
	batch := &pgx.Batch{}
	for i := range 100 {
		batch.Queue("INSERT INTO p (id, big) VALUES ($1, $2)", 1000+i, i)
	}
	batch.Queue("SELECT sum(big) FROM p WHERE id >= 1000").QueryRow(func(r pgx.Row) error { return r.Scan(&n) })
	if err := c.SendBatch(ctx, batch).Close(); err != nil || n != 4950 {
		t.Fatal(n, err)
	}

	// Canceling: a slow query, and one that waits for a lock.
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	slow := connect(t, s)
	began := time.Now()
	if _, err := slow.Exec(short, "SELECT count(*) FROM generate_series(1, 100000) a, generate_series(1, 100000) b"); err == nil || time.Since(began) > 5*time.Second {
		t.Fatalf("the query was not canceled: %v after %v", err, time.Since(began))
	}
	hold, _ := c.Begin(ctx)
	if _, err := hold.Exec(ctx, "UPDATE p SET big = 0 WHERE id = 5"); err != nil {
		t.Fatal(err)
	}
	waiter := connect(t, s)
	done := make(chan error)
	go func() {
		_, err := waiter.Exec(ctx, "UPDATE p SET big = 1 WHERE id = 5")
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	if err := waiter.PgConn().CancelRequest(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; code(err) != "57014" {
		t.Fatalf("waiting for a row was not canceled: %v", err)
	}
	_ = hold.Rollback(ctx)
}

// TestPortalLimits reads a result in pieces through the low-level protocol.
func TestPortalLimits(t *testing.T) {
	s := start(t, t.TempDir())
	defer s.stop(t)
	nc, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	msg := func(t byte, parts ...string) []byte {
		body := strings.Join(parts, "")
		n := len(body) + 4
		out := []byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}
		if t != 0 {
			out = append([]byte{t}, out...)
		}
		return append(out, body...)
	}
	r := bufio.NewReader(nc)
	read := func() string { // the types of all messages up to ReadyForQuery
		var types []byte
		for {
			var head [5]byte
			if _, err := io.ReadFull(r, head[:]); err != nil {
				t.Fatal(err)
			}
			n := int(head[1])<<24 | int(head[2])<<16 | int(head[3])<<8 | int(head[4])
			if _, err := io.CopyN(io.Discard, r, int64(n-4)); err != nil {
				t.Fatal(err)
			}
			types = append(types, head[0])
			if head[0] == 'Z' {
				return string(types)
			}
		}
	}
	send := func(ms ...[]byte) {
		for _, m := range ms {
			if _, err := nc.Write(m); err != nil {
				t.Fatal(err)
			}
		}
	}
	send(msg(0, "\x00\x03\x00\x00", "user\x00x\x00\x00"))
	read()
	parse := msg('P', "\x00SELECT * FROM generate_series(1, 5)\x00\x00\x00")
	bind := msg('B', "\x00\x00\x00\x00\x00\x00\x00\x00")
	three := msg('E', "\x00\x00\x00\x00\x03")
	send(parse, bind, three, three, three, msg('S'))
	if got := read(); got != "12DDDsDDCCZ" {
		t.Fatalf("messages %s", got)
	}
	// After an error everything up to Sync is ignored.
	send(msg('P', "\x00SELECT nope\x00\x00\x00"), bind, three, msg('S'), parse, bind, three, msg('S'))
	if a, b := read(), read(); a != "EZ" || b != "12DDDsZ" {
		t.Fatalf("messages %s and %s", a, b)
	}
	send(msg('Q', "\x00"), msg('Q', "SELECT 1; SELECT 2\x00"))
	if a, b := read(), read(); a != "IZ" || b != "TDCTDCZ" {
		t.Fatalf("messages %s and %s", a, b)
	}
	// Nonsense must end the connection, not the server.
	send(msg('B', "\x00"))
	if _, err := io.ReadAll(r); err != nil {
		t.Fatal(err)
	}
	var one int
	if err := connect(t, s).QueryRow(context.Background(), "SELECT 1").Scan(&one); err != nil {
		t.Fatal(err)
	}
}

func need(t *testing.T, name string, args ...string) {
	t.Helper()
	if err := exec.Command(name, args...).Run(); err != nil {
		if os.Getenv("LATCHDB_REQUIRE_CLIENTS") != "" {
			t.Fatalf("%s is required but not usable: %v", name, err)
		}
		t.Skipf("%s is not installed", name)
	}
}

func TestPsql(t *testing.T) {
	need(t, "psql", "--version")
	s := start(t, t.TempDir())
	defer s.stop(t)
	host, port, _ := net.SplitHostPort(s.addr)
	cmd := exec.Command("psql", "-X", "-h", host, "-p", port, "-U", "latchdb", "latchdb")
	cmd.Stdin = strings.NewReader(`\set VERBOSITY verbose
CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT);
INSERT INTO t VALUES (1, 'one'), (2, NULL);
SELECT * FROM t ORDER BY id;
SELECT nme FROM t;
BEGIN;
INSERT INTO t VALUES (3, 'three');
INSERT INTO t VALUES (3, 'again');
SELECT 1;
ROLLBACK;
SELECT count(*) FROM t;
PREPARE x AS SELECT 1;
SELECT name FROM t WHERE id = $1 \bind 1 \g
EXPLAIN SELECT * FROM t WHERE id = 1;
`)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{
		"CREATE TABLE\nINSERT 0 2\n",
		" id | name \n----+------\n  1 | one\n  2 | \n(2 rows)\n",
		"ERROR:  42703: column \"nme\" does not exist\nLINE 1: SELECT nme FROM t;\n               ^\n",
		"ERROR:  23505: duplicate key value violates unique constraint \"t_pkey\"\nDETAIL:  Key (id)=(3) already exists.\n",
		"ERROR:  25P02: current transaction is aborted",
		"ROLLBACK\n count \n-------\n     2\n",
		"ERROR:  0A000: PREPARE is not supported",
		" name \n------\n one\n(1 row)\n",
		"Seq Scan on t",
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("psql output lacks %q:\n%s", want, out)
		}
	}
}

func TestPsycopg(t *testing.T) {
	need(t, "python3", "-c", "import psycopg")
	s := start(t, t.TempDir())
	defer s.stop(t)
	script := `
import sys, datetime, psycopg
from psycopg import errors
c = psycopg.connect(sys.argv[1])
cur = c.cursor()
cur.execute("CREATE TABLE t (id BIGINT PRIMARY KEY, f DOUBLE PRECISION, s TEXT, b BOOLEAN, at TIMESTAMP)")
at = datetime.datetime(2024, 2, 29, 1, 2, 3, 456789)
cur.executemany("INSERT INTO t VALUES (%s, %s, %s, %s, %s)", [(i, i / 4, "r\u00f6w %d" % i, i % 2 == 0, at) for i in range(50)])
cur.execute("INSERT INTO t (id) VALUES (%s)", (50,))
c.commit()
assert cur.execute("SELECT * FROM t WHERE id = %s", (3,)).fetchone() == (3, 0.75, "r\u00f6w 3", False, at)
assert cur.execute("SELECT f, s, b, at FROM t WHERE id = 50").fetchone() == (None,) * 4
for binary in (False, True):
    b = c.cursor(binary=binary)
    assert b.execute("SELECT id, f, b, at FROM t WHERE s = %s", ("r\u00f6w 4",)).fetchone() == (4, 1.0, True, at)
for i in range(20):  # becomes a prepared statement on the way
    assert cur.execute("SELECT count(*) FROM t WHERE id < %s", (i,), prepare=i > 3).fetchone() == (i,)
c.commit()
for q, e in [("SELECT * FROM nope", errors.UndefinedTable), ("SELEC", errors.SyntaxError), ("INSERT INTO t (id) VALUES (1)", errors.UniqueViolation), ("SELECT 1/0", errors.DivisionByZero)]:
    try:
        cur.execute(q)
        raise SystemExit("no error for " + q)
    except e:
        c.rollback()
try:
    with c.transaction():
        cur.execute("DELETE FROM t")
        raise ValueError
except ValueError:
    pass
assert cur.execute("SELECT count(*) FROM t").fetchone() == (51,)
c.commit()
d = psycopg.connect(sys.argv[1])
for x in (c, d):
    x.isolation_level = psycopg.IsolationLevel.SERIALIZABLE
    x.execute("SELECT sum(f) FROM t")
c.execute("UPDATE t SET f = 0 WHERE id = 1")
d.execute("UPDATE t SET f = 0 WHERE id = 2")
c.commit()
try:
    d.commit()
    raise SystemExit("write skew")
except errors.SerializationFailure:
    pass
with c.cursor(name=None) as s:
    assert sum(1 for _ in s.stream("SELECT * FROM generate_series(1, 5000)")) == 5000
print("ok")
`
	out, err := exec.Command("python3", "-c", script, s.url()).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("%v\n%s", err, out)
	}
}

// TestKillNine kills the real server process again and again while clients
// write, and checks after each restart that every acknowledged commit is there.
func TestKillNine(t *testing.T) {
	seed := testseed.Get(t)
	rng := testseed.Rand(seed)
	kills := 120
	if testseed.Race {
		kills = 15
	}
	const clients = 4
	dir := t.TempDir()
	ctx := context.Background()
	s := start(t, dir)
	c := connect(t, s)
	if _, err := c.Exec(ctx, "CREATE TABLE log (client INTEGER, n INTEGER, pad TEXT, PRIMARY KEY (client, n)); CREATE TABLE last (client INTEGER PRIMARY KEY, n INTEGER); INSERT INTO last SELECT g, 0 FROM generate_series(0, 3) g"); err != nil {
		t.Fatal(err)
	}
	acked := make([]int, clients) // the last number each client got confirmed
	total := 0
	for k := range kills {
		var wg sync.WaitGroup
		for w := range clients {
			r := rand.New(rand.NewPCG(rng.Uint64(), uint64(w)))
			wg.Add(1)
			go func() {
				defer wg.Done()
				c, err := pgx.Connect(ctx, s.url())
				if err != nil {
					return // killed before it was ready
				}
				defer c.Close(ctx)
				for {
					n := acked[w] + 1
					tx, err := c.Begin(ctx)
					if err != nil {
						return
					}
					if _, err = tx.Exec(ctx, "INSERT INTO log VALUES ($1, $2, $3)", w, n, strings.Repeat("x", r.IntN(500))); err == nil {
						_, err = tx.Exec(ctx, "UPDATE last SET n = $1 WHERE client = $2", n, w)
					}
					if err != nil || tx.Commit(ctx) != nil {
						if pe := code(err); pe == "23505" {
							t.Errorf("client %d: %v", w, err)
						}
						return
					}
					acked[w] = n
				}
			}()
		}
		time.Sleep(time.Duration(20+rng.IntN(150)) * time.Millisecond)
		s.kill()
		wg.Wait()
		s = start(t, dir)
		c, err := pgx.Connect(ctx, s.url())
		if err != nil {
			t.Fatal(err)
		}
		for w := range clients {
			var n, rows, top int
			if err := c.QueryRow(ctx, "SELECT n FROM last WHERE client = $1", w).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if err := c.QueryRow(ctx, "SELECT count(*), coalesce(max(n), 0) FROM log WHERE client = $1", w).Scan(&rows, &top); err != nil {
				t.Fatal(err)
			}
			// The commit in flight when the server died may or may not have made it.
			if n < acked[w] || n > acked[w]+1 || rows != n || top != n {
				t.Fatalf("kill %d: client %d had %d commits confirmed, but found counter %d, %d rows up to %d", k, w, acked[w], n, rows, top)
			}
			total += n - acked[w]
			acked[w] = n
		}
		_ = c.Close(ctx)
	}
	s.kill()
	out, err := exec.Command(binary, "check", dir).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "no problems found") {
		t.Fatalf("check: %v\n%s", err, out)
	}
	sum := 0
	for _, n := range acked {
		sum += n
	}
	t.Logf("%d kills, %d transactions confirmed, none lost; %d more had been committed without the client hearing of it", kills, sum-total, total)
}

// TestTools runs the other commands.
func TestTools(t *testing.T) {
	dir := t.TempDir()
	tool := func(ok bool, args ...string) string {
		t.Helper()
		out, err := exec.Command(binary, args...).CombinedOutput()
		if (err == nil) != ok {
			t.Fatalf("latchdb %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	contains := func(out string, wants ...string) {
		t.Helper()
		for _, w := range wants {
			if !strings.Contains(out, w) {
				t.Errorf("output lacks %q:\n%s", w, out)
			}
		}
	}
	contains(tool(true, "shell", "-data", dir, "-c", "CREATE TABLE t (id INTEGER PRIMARY KEY, s TEXT); INSERT INTO t SELECT g, 'v' FROM generate_series(1, 2000) g; SELECT count(*) FROM t"), "INSERT 0 2000", "2000\n(1 row)")
	contains(tool(false, "shell", "-data", dir, "-c", "SELECT x FROM t"), "ERROR 42703", "       ^")
	contains(tool(true, "check", dir), "table t:", "2000 row versions", "index t_pkey: 2000 entries", "no problems found")
	contains(tool(true, "wal-dump", "-pages", dir), "redo starts at", "checkpoint")
	contains(tool(true, "page-dump", dir, "rel-20"), "rel-20 is table t", "heap-meta", "fsm", "page 2: heap")
	contains(tool(true, "page-dump", dir, "rel-20", "2"), "slot 0: xmin=", "(1, 'v')")
	contains(tool(true, "page-dump", dir, "rel-21", "1"), "level 1")
	contains(tool(false, "serve", "-data", dir, "-addr", "0.0.0.0:0"), "refusing to listen")
	contains(tool(false, "check", t.TempDir()), "not a LatchDB database")

	s := start(t, dir)
	contains(tool(false, "shell", "-data", dir, "-c", "SELECT 1"), "in use by another process")
	s.stop(t)

	// Damage a row page: check must find it.
	path := filepath.Join(dir, "rel-20")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b[3*8192+5000] ^= 1
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	contains(tool(false, "check", dir), "PROBLEM", "checksum")
}
