package engine

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/testseed"
	"github.com/HemangDulange/latchdb/internal/txn"
	"github.com/HemangDulange/latchdb/internal/vfs"
)

func open(t testing.TB, fsys vfs.FS, opts Options) *Engine {
	t.Helper()
	e, _, err := Open(fsys, opts)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func newSession(t testing.TB) *Session {
	t.Helper()
	e := open(t, vfs.NewSim(1), Options{Options: txn.Options{PoolPages: 256},
		Clock: func() int64 { return 1_700_000_000_000_000 }})
	return e.NewSession()
}

// show writes a result as one line per row with | between values.
func show(ts []Table) string {
	var out []string
	for _, t := range ts {
		for _, r := range t.Rows {
			var cells []string
			for _, d := range r {
				cells = append(cells, d.String())
			}
			out = append(out, strings.Join(cells, "|"))
		}
	}
	return strings.Join(out, "\n")
}

func run(t testing.TB, s *Session, q string) string {
	t.Helper()
	ts, err := s.Query(q)
	if err != nil {
		t.Fatalf("%s\n%v", q, err)
	}
	return show(ts)
}

// TestStatements checks queries whose results are known from PostgreSQL.
func TestStatements(t *testing.T) {
	s := newSession(t)
	run(t, s, `CREATE TABLE emp (id INTEGER PRIMARY KEY, name TEXT NOT NULL, dept TEXT, salary DOUBLE PRECISION, boss INTEGER, ok BOOLEAN DEFAULT true, at TIMESTAMP);
		INSERT INTO emp (id, name, dept, salary, boss) VALUES (1,'Ann','eng',100,NULL),(2,'Bob','eng',80,1),(3,'Cid','ops',70,1),(4,'Dee','ops',NULL,3),(5,'Eve',NULL,50,3);
		CREATE TABLE dept (code TEXT PRIMARY KEY, title TEXT);
		INSERT INTO dept VALUES ('eng','Engineering'),('hr','People'),('ops','Operations')`)
	for _, c := range []struct{ q, want string }{
		{"SELECT 1+2*3, 7/2, -7/2, 7%3, -7%3, 7/2.0, 2-3-4", "7|3|-3|1|-1|3.5|-5"},
		{"SELECT 'a'||1||'b', 1||'x', upper('é'), length('héé'), substr('hello',2,3), substring('hello' from 2 for 2)", "a1b|1x|É|3|ell|el"},
		{"SELECT NULL AND false, NULL AND true, NULL OR true, NULL OR false, NOT NULL::boolean, NULL = NULL, NULL IS NULL", "f|NULL|t|NULL|NULL|NULL|t"},
		{"SELECT 1 IN (1,NULL), 2 IN (1,NULL), 2 NOT IN (1,NULL), 2 NOT IN (1,3), NULL IN (1)", "t|NULL|NULL|t|NULL"},
		{"SELECT NULL IS DISTINCT FROM NULL, 1 IS DISTINCT FROM NULL, 1 IS NOT DISTINCT FROM 1", "f|t|t"},
		{"SELECT 'abc' LIKE 'a%', 'abc' LIKE '_b_', 'ABC' ILIKE 'ab%', 'a%c' LIKE 'a\\%c', 'abc' LIKE 'a\\%c', 'abc' NOT LIKE '%d%'", "t|t|t|t|f|t"},
		{"SELECT 1e15, 100000.0, 0.1+0.2, 1/3.0, 'NaN'::float8, 1e-7", "1e+15|100000|0.30000000000000004|0.3333333333333333|NaN|1e-07"},
		{"SELECT 2.5::int, 3.5::int, -2.5::int, '42'::int + 1, 1::text||'', true::text, 't'::boolean, 5::boolean", "2|4|-2|43|1|true|t|t"},
		{"SELECT timestamp '2024-02-29 12:30', '2024-01-01'::timestamp < '2024-01-02', now()", "2024-02-29 12:30:00|t|2023-11-14 22:13:20"},
		{"SELECT coalesce(NULL, 3), nullif(1,1), greatest(1,NULL,5), least(2.5,1), abs(-4), round(2.4), sqrt(16)", "3|NULL|5|1|4|2|4"},
		{"SELECT CASE 3 WHEN 1 THEN 'a' WHEN 3 THEN 'c' END, CASE WHEN false THEN 1 END, CASE WHEN 1=1 THEN 1 ELSE 1/0 END", "c|NULL|1"},
		{"SELECT count(*), count(salary), sum(salary), avg(salary), min(name), max(id) FROM emp", "5|4|300|75|Ann|5"},
		{"SELECT count(*), sum(id), min(id) FROM emp WHERE id > 100", "0|NULL|NULL"},
		{"SELECT dept, count(*), sum(salary) FROM emp GROUP BY dept ORDER BY dept", "eng|2|180\nops|2|70\nNULL|1|50"},
		{"SELECT dept, count(*) FROM emp GROUP BY dept ORDER BY dept DESC", "NULL|1\nops|2\neng|2"},
		{"SELECT dept, count(*) c FROM emp GROUP BY 1 HAVING count(*) > 1 ORDER BY c, 1 DESC", "ops|2\neng|2"},
		{"SELECT upper(dept) u, max(salary)-min(salary) FROM emp WHERE dept IS NOT NULL GROUP BY upper(dept) ORDER BY u", "ENG|20\nOPS|0"},
		{"SELECT count(DISTINCT dept), count(DISTINCT boss) FROM emp", "2|2"},
		{"SELECT e.name, d.title FROM emp e JOIN dept d ON e.dept = d.code ORDER BY e.id", "Ann|Engineering\nBob|Engineering\nCid|Operations\nDee|Operations"},
		{"SELECT d.code, e.name FROM dept d LEFT JOIN emp e ON e.dept = d.code AND e.id > 1 ORDER BY 1, 2", "eng|Bob\nhr|NULL\nops|Cid\nops|Dee"},
		{"SELECT a.name, b.name FROM emp a, emp b WHERE a.boss = b.id ORDER BY a.id", "Bob|Ann\nCid|Ann\nDee|Cid\nEve|Cid"},
		{"SELECT count(*) FROM emp CROSS JOIN dept", "15"},
		{"SELECT name FROM emp e WHERE salary > (SELECT avg(salary) FROM emp) ORDER BY 1", "Ann\nBob"},
		{"SELECT name FROM emp e WHERE EXISTS (SELECT 1 FROM emp s WHERE s.boss = e.id) ORDER BY 1", "Ann\nCid"},
		{"SELECT name, (SELECT count(*) FROM emp s WHERE s.boss = e.id) n FROM emp e ORDER BY n DESC, name LIMIT 3", "Ann|2\nCid|2\nBob|0"},
		{"SELECT name FROM emp WHERE id IN (SELECT boss FROM emp) ORDER BY 1", "Ann\nCid"},
		{"SELECT name FROM emp WHERE id NOT IN (SELECT boss FROM emp)", ""},
		{"SELECT name FROM emp WHERE id NOT IN (SELECT boss FROM emp WHERE boss IS NOT NULL) ORDER BY 1", "Bob\nDee\nEve"},
		{"SELECT DISTINCT dept FROM emp ORDER BY dept NULLS FIRST", "NULL\neng\nops"},
		{"SELECT name FROM emp ORDER BY salary DESC NULLS LAST, id OFFSET 1 LIMIT 2", "Bob\nCid"},
		{"SELECT name FROM emp ORDER BY length(name), id DESC LIMIT 2", "Eve\nDee"},
		{"SELECT * FROM generate_series(3, 1, -1)", "3\n2\n1"},
		{"SELECT sum(g) FROM generate_series(1, 100) g WHERE g % 2 = 0", "2550"},
		{"SELECT q.d, q.n FROM (SELECT dept, count(*) FROM emp GROUP BY dept) q (d, n) WHERE q.n > 1 ORDER BY 1", "eng|2\nops|2"},
		{"SELECT * FROM (VALUES (1,'x'),(2,NULL)) v (a,b) ORDER BY a DESC", "2|NULL\n1|x"},
		{"SELECT code, title FROM dept JOIN (SELECT 'hr' AS code) x USING (code)", "hr|People"},
		{"SELECT ok, at FROM emp WHERE id = 1", "t|NULL"},
		{"INSERT INTO emp (id, name) SELECT id+10, lower(name) FROM emp WHERE id < 3 RETURNING id, name", "11|ann\n12|bob"},
		{"UPDATE emp SET salary = coalesce(salary,0)+1, name = name||'!' WHERE id > 10 RETURNING *", "11|ann!|NULL|1|NULL|t|NULL\n12|bob!|NULL|1|NULL|t|NULL"},
		{"UPDATE emp SET boss = (SELECT max(id) FROM dept d, emp m WHERE m.dept = d.code AND m.id < emp.id) WHERE id = 5 RETURNING boss", "4"},
		{"DELETE FROM emp WHERE id > 10 RETURNING id", "11\n12"},
		{"SELECT count(*) FROM emp", "5"},
		{"UPDATE emp SET id = id + 100 WHERE id = 5; SELECT max(id) FROM emp", "105"},
		{"SHOW transaction_isolation", "repeatable read"},
		{"SELECT name, kind FROM latch_relations ORDER BY name", "dept|table\ndept_pkey|index\nemp|table\nemp_pkey|index"},
	} {
		if got := run(t, s, c.q); got != c.want {
			t.Errorf("%s\ngot:\n%s\nwant:\n%s", c.q, got, c.want)
		}
	}
}

// TestErrors checks SQLSTATE codes and positions against PostgreSQL's.
func TestErrors(t *testing.T) {
	s := newSession(t)
	run(t, s, `CREATE TABLE t (id INTEGER PRIMARY KEY, a INTEGER NOT NULL, b TEXT UNIQUE); CREATE TABLE u (id INTEGER, z TEXT);
		INSERT INTO t VALUES (1, 1, 'x')`)
	for _, c := range []struct {
		q, code string
		pos     int
	}{
		{"SELECT nope FROM t", pgerr.UndefinedColumn, 8},
		{"SELECT 'é', nope FROM t", pgerr.UndefinedColumn, 13}, // counts characters, not bytes
		{"SELECT * FROM nope", pgerr.UndefinedTable, 15},
		{"SELECT t.x FROM t", pgerr.UndefinedColumn, 8},
		{"SELECT q.x FROM t", pgerr.UndefinedTable, 8},
		{"SELECT id FROM t, u", pgerr.AmbiguousColumn, 8},
		{"SELECT * FROM t, t", pgerr.DuplicateAlias, 18},
		{"SELECT nofunc(1)", pgerr.UndefinedFunction, 8},
		{"SELECT 1 + true", pgerr.UndefinedFunction, 10},
		{"SELECT id = b FROM t", pgerr.UndefinedFunction, 11},
		{"SELECT 1 WHERE 5", pgerr.DatatypeMismatch, 16},
		{"SELECT 'x'::integer", pgerr.InvalidTextRepresentation, 8},
		{"SELECT '99999999999'::integer", pgerr.NumericOutOfRange, 8},
		{"SELECT 1/0", pgerr.DivisionByZero, 0},
		{"SELECT 2147483647 + 1", pgerr.NumericOutOfRange, 0},
		{"SELECT 9223372036854775807 + 1", pgerr.NumericOutOfRange, 0},
		{"SELECT a, count(*) FROM t", pgerr.GroupingError, 8},
		{"SELECT sum(count(*)) FROM t", pgerr.GroupingError, 12},
		{"SELECT 1 FROM t WHERE count(*) > 1", pgerr.GroupingError, 23},
		{"SELECT a FROM t ORDER BY 2", pgerr.InvalidColumnReference, 26},
		{"SELECT DISTINCT a FROM t ORDER BY b", pgerr.InvalidColumnReference, 35},
		{"SELECT (SELECT id FROM t UNION SELECT 1)", pgerr.FeatureNotSupported, 26},
		{"SELECT (SELECT g FROM generate_series(1,2) g)", pgerr.CardinalityViolation, 0},
		{"SELECT (SELECT 1, 2)", pgerr.SyntaxError, 9},
		{"SELECT 1 LIMIT -1", pgerr.InvalidRowCountInLimit, 0},
		{"INSERT INTO t VALUES (1, 2, 'y')", pgerr.UniqueViolation, 0},
		{"INSERT INTO t VALUES (2, 2, 'x')", pgerr.UniqueViolation, 0},
		{"INSERT INTO t VALUES (2, NULL, 'y')", pgerr.NotNullViolation, 0},
		{"INSERT INTO t (id) VALUES (2)", pgerr.NotNullViolation, 0},
		{"INSERT INTO t VALUES (2, true, 'y')", pgerr.DatatypeMismatch, 26},
		{"INSERT INTO t VALUES (1,2,'a',4)", pgerr.SyntaxError, 15},
		{"INSERT INTO t (id, a) VALUES (1)", pgerr.SyntaxError, 20},
		{"INSERT INTO t (id, id) VALUES (1, 2)", pgerr.DuplicateColumn, 20},
		{"UPDATE t SET zz = 1", pgerr.UndefinedColumn, 14},
		{"UPDATE latch_relations SET name = 'x'", "42501", 8},
		{"CREATE TABLE t (a INTEGER)", pgerr.DuplicateTable, 14},
		{"CREATE TABLE v (a INTEGER, a TEXT)", pgerr.DuplicateColumn, 28},
		{"CREATE TABLE v (a INTEGER PRIMARY KEY, b INTEGER PRIMARY KEY)", pgerr.InvalidTableDefinition, 40},
		{"CREATE INDEX ON t (zz)", pgerr.UndefinedColumn, 20},
		{"CREATE TABLE latch_x (a INTEGER)", "42939", 14},
		{"DROP TABLE nope", pgerr.UndefinedTable, 12},
		{"DROP TABLE t_pkey", pgerr.WrongObjectType, 12},
		{"DROP INDEX t_pkey", "2BP01", 12},
		{"SELECT 1 +", pgerr.SyntaxError, 11},
		{"SHOW nothing_like_this", pgerr.UndefinedObject, 0},
	} {
		_, err := s.Query(c.q)
		if err == nil {
			t.Errorf("%s: no error", c.q)
			continue
		}
		if e := pgerr.From(err); e.Code != c.code || e.Position != c.pos {
			t.Errorf("%s\ngot %s at %d: %s\nwant %s at %d", c.q, e.Code, e.Position, e.Message, c.code, c.pos)
		}
	}
	if got := run(t, s, "SELECT * FROM t"); got != "1|1|x" {
		t.Fatalf("failed statements changed the table: %s", got)
	}
}

func wantErr(t *testing.T, s *Session, q, code string) {
	t.Helper()
	if _, err := s.Query(q); pgerr.CodeOf(err) != code {
		t.Fatalf("%s: got %v, want %s", q, err, code)
	}
}

func TestTransactionsAndDDL(t *testing.T) {
	a := newSession(t)
	b := a.e.NewSession()
	run(t, a, "CREATE TABLE t (id INTEGER PRIMARY KEY, v INTEGER)")

	// A failed statement aborts the transaction.
	run(t, a, "BEGIN; INSERT INTO t VALUES (1, 1)")
	wantErr(t, a, "SELECT nope", pgerr.UndefinedColumn)
	if a.Status() != 'E' {
		t.Fatal("the transaction should have failed")
	}
	wantErr(t, a, "SELECT 1", pgerr.InFailedTransaction)
	run(t, a, "COMMIT") // rolls back
	if got := run(t, b, "SELECT count(*) FROM t"); got != "0" {
		t.Fatal(got)
	}

	// Several statements in one string are one transaction.
	wantErr(t, a, "INSERT INTO t VALUES (1, 1); INSERT INTO t VALUES (1, 2)", pgerr.UniqueViolation)
	if got := run(t, b, "SELECT count(*) FROM t"); got != "0" {
		t.Fatal(got)
	}

	// Definitions are transactional too.
	run(t, a, "BEGIN; CREATE TABLE n (x INTEGER); INSERT INTO n VALUES (5); CREATE INDEX n_x ON n (x)")
	wantErr(t, b, "SELECT * FROM n", pgerr.UndefinedTable)
	if got := run(t, a, "SELECT x FROM n WHERE x = 5"); got != "5" {
		t.Fatal(got)
	}
	run(t, a, "ROLLBACK")
	wantErr(t, a, "SELECT * FROM n", pgerr.UndefinedTable)
	run(t, a, "BEGIN; CREATE TABLE n (x INTEGER); INSERT INTO n VALUES (5); COMMIT")
	if got := run(t, b, "SELECT x FROM n"); got != "5" {
		t.Fatal(got)
	}

	// DROP waits for readers, and those who wait for it see the result.
	run(t, b, "BEGIN; SELECT * FROM n")
	dropped := make(chan error)
	go func() {
		_, err := a.Query("DROP TABLE n")
		dropped <- err
	}()
	run(t, b, "SELECT * FROM n; COMMIT")
	if err := <-dropped; err != nil {
		t.Fatal(err)
	}
	wantErr(t, b, "SELECT * FROM n", pgerr.UndefinedTable)

	// Two sessions race to create the same table: one wins.
	for i := range 20 {
		var wg sync.WaitGroup
		errs := make([]error, 4)
		for w := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s := a.e.NewSession()
				defer s.Close()
				_, errs[w] = s.Query(fmt.Sprintf("CREATE TABLE race%d (id INTEGER PRIMARY KEY)", i))
			}()
		}
		wg.Wait()
		won := 0
		for _, err := range errs {
			switch pgerr.CodeOf(err) {
			case "":
				won++
			case pgerr.DuplicateTable:
			default:
				t.Fatal(err)
			}
		}
		if won != 1 {
			t.Fatalf("%d sessions created the table", won)
		}
	}

	// Write skew through SQL.
	for _, level := range []string{"REPEATABLE READ", "SERIALIZABLE"} {
		run(t, a, "DELETE FROM t; INSERT INTO t VALUES (1, 1), (2, 1)")
		run(t, a, "BEGIN ISOLATION LEVEL "+level+"; SELECT sum(v) FROM t")
		run(t, b, "BEGIN ISOLATION LEVEL "+level+"; SELECT sum(v) FROM t")
		run(t, a, "UPDATE t SET v = 0 WHERE id = 1")
		run(t, b, "UPDATE t SET v = 0 WHERE id = 2")
		run(t, a, "COMMIT")
		_, err := b.Query("COMMIT")
		if want := map[string]string{"SERIALIZABLE": pgerr.SerializationFailure}[level]; pgerr.CodeOf(err) != want {
			t.Fatalf("%s: got %v, want %q", level, err, want)
		}
	}
	wantErr(t, a, "BEGIN; SELECT 1; VACUUM", pgerr.ActiveTransaction)
	run(t, a, "ROLLBACK; ")
	run(t, a, "VACUUM ANALYZE")
	run(t, a, "VACUUM t")
}

func TestParameters(t *testing.T) {
	s := newSession(t)
	run(t, s, "CREATE TABLE t (id BIGINT, name TEXT, at TIMESTAMP)")
	for _, c := range []struct{ q, types string }{
		{"SELECT * FROM t WHERE id = $1 AND name = $2", "[bigint text]"},
		{"INSERT INTO t VALUES ($1, $2, $3)", "[bigint text timestamp without time zone]"},
		{"SELECT $1 + 1, $2::boolean, $3", "[integer boolean text]"},
		{"UPDATE t SET name = $1 WHERE id IN ($2, $3)", "[text bigint bigint]"},
		{"SELECT 1 LIMIT $1", "[bigint]"},
	} {
		ps, err := Parse(c.q)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Describe(ps[0], nil); err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(ps[0].Params); got != c.types {
			t.Errorf("%s: parameters %s, want %s", c.q, got, c.types)
		}
	}
	_ = s.Finish(nil)
}

// TestDDLCrash crashes while tables are created and dropped. After recovery the
// catalog must be consistent and no file may be left over.
func TestDDLCrash(t *testing.T) {
	seed := testseed.Get(t)
	runs := 600
	if testseed.Race {
		runs = 80
	}
	for i := range runs {
		one := seed + uint64(i)
		rng := testseed.Rand(one)
		sim := vfs.NewSim(one)
		opts := Options{Options: txn.Options{PoolPages: 32, CheckpointBytes: 100000}}
		opts.Log.SegmentSize = 64 << 10
		exists := map[string]int{} // acknowledged tables and their row counts
		sim.CrashAtOp(1 + rng.IntN(400))
		unsure := ""
		e, _, err := Open(sim, opts)
		for err == nil {
			s := e.NewSession()
			name := fmt.Sprintf("t%d", rng.IntN(6))
			n, have := exists[name]
			unsure = name
			switch {
			case !have:
				_, err = s.Query(fmt.Sprintf("BEGIN; CREATE TABLE %s (id INTEGER PRIMARY KEY, v TEXT); INSERT INTO %[1]s SELECT g, 'v' FROM generate_series(1, 20) g; COMMIT", name))
				if err == nil {
					exists[name] = 20
				}
			case rng.IntN(2) == 0:
				_, err = s.Query("DROP TABLE " + name)
				if err == nil {
					delete(exists, name)
				}
			default:
				_, err = s.Query(fmt.Sprintf("INSERT INTO %s VALUES (%d, 'x')", name, n+1))
				if err == nil {
					exists[name]++
				}
			}
		}
		if !errors.Is(err, vfs.ErrCrashed) && !strings.Contains(err.Error(), vfs.ErrCrashed.Error()) {
			t.Fatalf("seed %d: %v", one, err)
		}
		sim.Restart()
		e = open(t, sim, opts)
		s := e.NewSession()
		for name, n := range exists {
			ts, err := s.Query("SELECT count(*) FROM " + name)
			if name == unsure && (err != nil || show(ts) == fmt.Sprint(n+1)) {
				continue
			}
			if err != nil || show(ts) != fmt.Sprint(n) {
				t.Fatalf("seed %d: table %s has %s rows, want %d: %v", one, name, show(ts), n, err)
			}
		}
		cat, err := e.Catalog()
		if err != nil {
			t.Fatal(err)
		}
		files, err := e.DB.Store.Files()
		if err != nil {
			t.Fatal(err)
		}
		if want := len(cat.Tables) + len(cat.Indexes) + 1; len(files) != want {
			t.Fatalf("seed %d: %d files for %d relations", one, len(files), want)
		}
	}
}
