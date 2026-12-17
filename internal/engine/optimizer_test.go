package engine

import (
	"fmt"
	"strings"
	"testing"

	"github.com/HemangDulange/latchdb/internal/plan"
	"github.com/HemangDulange/latchdb/internal/testseed"
	"github.com/HemangDulange/latchdb/internal/txn"
	"github.com/HemangDulange/latchdb/internal/vfs"
)

// TestPlanChoice checks that the optimizer makes the obvious choices.
func TestPlanChoice(t *testing.T) {
	s := newSession(t)
	run(t, s, `CREATE TABLE big (id INTEGER PRIMARY KEY, k INTEGER, v TEXT); CREATE INDEX big_k ON big (k, id);
		CREATE TABLE small (id INTEGER PRIMARY KEY, k INTEGER);
		INSERT INTO big SELECT g, g % 1000, 'row ' || g::text FROM generate_series(1, 20000) g;
		INSERT INTO small SELECT g, g FROM generate_series(1, 50) g; ANALYZE`)
	for _, c := range []struct{ q, want, not string }{
		{"SELECT * FROM big WHERE id = 77", "Index Scan using big_pkey", "Seq Scan"},
		{"SELECT * FROM big WHERE k = 5 AND id > 100", "Index Cond: ((k = 5) AND (id > 100))", "Seq Scan"},
		{"SELECT * FROM big WHERE id BETWEEN 10 AND 20", "Index Scan", "Seq Scan"},
		{"SELECT * FROM big WHERE id > 100", "Seq Scan", "Index Scan"},
		{"SELECT * FROM big WHERE v = 'x'", "Seq Scan", "Index Scan"},
		{"SELECT * FROM big ORDER BY id LIMIT 5", "Index Scan using big_pkey", "Sort"},
		{"SELECT * FROM big ORDER BY id DESC LIMIT 5", "Index Scan Backward using big_pkey", "Sort"},
		{"SELECT * FROM big ORDER BY v LIMIT 5", "Sort", "Index Scan"},
		{"SELECT * FROM small JOIN big ON big.id = small.k WHERE small.id < 5", "Index Scan using big_pkey", "Hash"},
		{"SELECT count(*) FROM big a JOIN big b ON a.id = b.id", "Join", "Nested Loop"},
		{"SELECT * FROM small LEFT JOIN big ON big.id = small.k WHERE big.v = 'row 3'", "Nested Loop", "Left"},
		{"SELECT * FROM small WHERE EXISTS (SELECT 1 FROM big WHERE big.k = small.k AND big.v = 'x')", "Semi", "SubPlan"},
		{"SELECT * FROM small WHERE NOT EXISTS (SELECT 1 FROM big WHERE big.id = small.k)", "Anti", "SubPlan"},
	} {
		got := strings.ReplaceAll(run(t, s, "EXPLAIN "+c.q), "big.", "")
		if !strings.Contains(got, c.want) || strings.Contains(got, c.not) {
			t.Errorf("%s: want %q and not %q in\n%s", c.q, c.want, c.not, got)
		}
	}
	got := run(t, s, "EXPLAIN ANALYZE SELECT k, count(*) FROM big GROUP BY k ORDER BY k")
	for _, want := range []string{"actual time=", "rows=1000 loops=1", "rows=20000 loops=1", "Sort Method: in memory", "Execution Time"} {
		if !strings.Contains(got, want) {
			t.Errorf("EXPLAIN ANALYZE lacks %q:\n%s", want, got)
		}
	}
}

// TestManyTables joins more tables than dynamic programming handles, so the
// greedy search is used.
func TestManyTables(t *testing.T) {
	s := newSession(t)
	from, sum := "t0", "t0.id"
	for i := range 13 {
		run(t, s, fmt.Sprintf("CREATE TABLE t%d (id INTEGER PRIMARY KEY, next INTEGER); INSERT INTO t%[1]d SELECT g, (g + %[1]d) %% 10 + 1 FROM generate_series(1, 10) g", i))
		if i > 0 {
			from += fmt.Sprintf(" JOIN t%d ON t%[1]d.id = t%d.next", i, i-1)
			sum += fmt.Sprintf(" + t%d.id * %d", i, i)
		}
	}
	q := fmt.Sprintf("SELECT t0.id, %s FROM %s ORDER BY 1", sum, from)
	s.e.SetPlanOptions(plan.Options{})
	want := run(t, s, q)
	if n := strings.Count(want, "\n") + 1; n != 10 {
		t.Fatalf("%d rows, want 10", n)
	}
	rng := testseed.Rand(testseed.Get(t))
	for range 20 {
		s.e.SetPlanOptions(plan.Options{Random: rng})
		if got := run(t, s, q); got != want {
			t.Fatalf("got\n%s\nwant\n%s", got, want)
		}
	}
}

// TestLargerThanMemory sorts, joins and groups tables of about 90 MB with a
// buffer pool of 16 MB and 4 MB of working memory.
func TestLargerThanMemory(t *testing.T) {
	const pool = 16 << 20 / 8192
	rows := 400000
	if testseed.Race {
		rows = 60000
	}
	disk, err := vfs.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := open(t, disk, Options{Options: txn.Options{PoolPages: pool}})
	s := e.NewSession()
	run(t, s, fmt.Sprintf(`CREATE TABLE a (id INTEGER, k INTEGER, pad TEXT); CREATE TABLE b (id INTEGER, k INTEGER, pad TEXT);
		INSERT INTO a SELECT g, ((g::bigint * 7919) %% %d)::integer, repeat('a', 100) FROM generate_series(0, %d) g;
		INSERT INTO b SELECT g, ((g::bigint * 104729) %% %[1]d)::integer, repeat('b', 100) FROM generate_series(0, %[2]d) g; ANALYZE`, rows, rows-1))
	var pages int64
	for _, n := range []string{"a", "b"} {
		cat, err := e.Catalog()
		if err != nil {
			t.Fatal(err)
		}
		p, err := cat.Tables[n].Store.Heap.Pages()
		if err != nil {
			t.Fatal(err)
		}
		pages += int64(p)
	}
	if !testseed.Race && pages < 5*pool {
		t.Fatalf("the tables have only %d pages, the pool has %d", pages, pool)
	}
	n := int64(rows)
	total := n * (n - 1) / 2
	// Every k occurs once in each table, so all results can be computed.
	for _, c := range []struct {
		name, q, want, note string
		opts                plan.Options
	}{
		{"sort", "SELECT count(*), sum(k) FROM (SELECT k, pad FROM a ORDER BY k) x", fmt.Sprintf("%d|%d", n, total), "external merge", plan.Options{}},
		{"hash join", "SELECT count(*), sum(a.k), sum(length(b.pad)) FROM a JOIN b ON a.k = b.k", fmt.Sprintf("%d|%d|%d", n, total, 100*n), "on disk", plan.Options{NoMerge: true}},
		{"merge join", "SELECT count(*), sum(a.k), sum(length(b.pad)) FROM a JOIN b ON a.k = b.k", fmt.Sprintf("%d|%d|%d", n, total, 100*n), "external merge", plan.Options{NoHash: true}},
		{"left join", "SELECT count(*), count(b.k) FROM a LEFT JOIN b ON a.k = b.k * 2", fmt.Sprintf("%d|%d", n, (n+1)/2), "on disk", plan.Options{}},
		{"aggregation", "SELECT count(*), sum(c), max(p) FROM (SELECT k, count(*) AS c, max(pad) AS p FROM a GROUP BY k) x", fmt.Sprintf("%d|%d|%s", n, n, strings.Repeat("a", 100)), "on disk", plan.Options{}},
	} {
		e.SetPlanOptions(c.opts)
		// EXPLAIN ANALYZE runs it too and tells how.
		if how := run(t, s, "EXPLAIN ANALYZE "+c.q); !strings.Contains(how, c.note) {
			t.Errorf("%s should have used the disk:\n%s", c.name, how)
		}
		if got := run(t, s, c.q); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
	// The order itself, streamed.
	e.SetPlanOptions(plan.Options{})
	ps, err := Parse("SELECT k, id FROM a ORDER BY k DESC")
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.Execute(ps[0], nil)
	if err != nil {
		t.Fatal(err)
	}
	for want := n - 1; want >= 0; want-- {
		row, err := r.Next()
		if err != nil || row == nil || row[0].Int() != want {
			t.Fatalf("row %v, want k = %d: %v", row, want, err)
		}
	}
	r.Close()
	if err := s.Finish(nil); err != nil {
		t.Fatal(err)
	}
	names, err := disk.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if strings.HasPrefix(name, "tmp-") {
			t.Errorf("temporary file %s was left behind", name)
		}
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
}
