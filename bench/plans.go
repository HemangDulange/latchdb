package main

import (
	"fmt"
	"os"
	"time"

	"github.com/HemangDulange/latchdb/internal/engine"
	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/plan"
	"github.com/HemangDulange/latchdb/internal/txn"
	"github.com/HemangDulange/latchdb/internal/vfs"
)

// planTimeout is when a hopeless plan is given up.
const planTimeout = 60 * time.Second

type planResult struct {
	Name, Query   string
	ChosenMs      float64
	WorstMs       float64
	WorstTimedOut bool    // then WorstMs is a lower limit
	Speedup       float64 // WorstMs / ChosenMs
	ChosenPlan    []string
	WorstPlan     []string
}

// openTemp opens a new database in a temporary directory.
func openTemp(opts engine.Options) (e *engine.Engine, dir string, done func(), err error) {
	if dir, err = os.MkdirTemp("", "latchdb-bench-"); err != nil {
		return nil, "", nil, err
	}
	disk, err := vfs.NewDisk(dir)
	if err != nil {
		return nil, "", nil, err
	}
	if e, _, err = engine.Open(disk, opts); err != nil {
		return nil, "", nil, err
	}
	return e, dir, func() { _ = e.Close(); _ = os.RemoveAll(dir) }, nil
}

func lines(t engine.Table) []string {
	var out []string
	for _, r := range t.Rows {
		out = append(out, r[0].String())
	}
	return out
}

// plans compares the plan the optimizer chooses with the most expensive one it
// considered. Both use the same operators, so the difference is the choice.
func plans() (any, error) {
	e, _, done, err := openTemp(engine.Options{Options: txn.Options{PoolPages: 8192}})
	if err != nil {
		return nil, err
	}
	defer done()
	s := e.NewSession()
	if _, err := s.Query(`
		CREATE TABLE customers (id INTEGER PRIMARY KEY, city INTEGER, name TEXT);
		CREATE TABLE orders (id INTEGER PRIMARY KEY, customer INTEGER, day INTEGER);
		CREATE TABLE items (id INTEGER PRIMARY KEY, order_id INTEGER, product INTEGER, price DOUBLE PRECISION);
		CREATE INDEX orders_customer ON orders (customer);
		CREATE INDEX items_order ON items (order_id);
		INSERT INTO customers SELECT g, g % 50, 'customer ' || g::text FROM generate_series(1, 1000) g;
		INSERT INTO orders SELECT g, g * 7 % 1000 + 1, g % 365 FROM generate_series(1, 10000) g;
		INSERT INTO items SELECT g, g * 3 % 10000 + 1, g % 200, g % 97 + 0.5 FROM generate_series(1, 30000) g;
		ANALYZE`); err != nil {
		return nil, err
	}
	var out []planResult
	for _, q := range []struct{ name, sql string }{
		{"point lookup", "SELECT * FROM items WHERE id = 12345"},
		{"orders of one customer", "SELECT count(*), sum(i.price) FROM customers c JOIN orders o ON o.customer = c.id JOIN items i ON i.order_id = o.id WHERE c.id = 42"},
		{"three-way join by city", "SELECT c.city, sum(i.price) FROM customers c JOIN orders o ON o.customer = c.id JOIN items i ON i.order_id = o.id WHERE c.city = 7 GROUP BY c.city"},
		{"full three-way join", "SELECT count(*), sum(i.price) FROM customers c JOIN orders o ON o.customer = c.id JOIN items i ON i.order_id = o.id"},
		{"latest ten", "SELECT id, price FROM items ORDER BY id DESC LIMIT 10"},
	} {
		r := planResult{Name: q.name, Query: q.sql}
		results := map[bool]string{}
		for _, worst := range []bool{false, true} {
			e.SetPlanOptions(plan.Options{Worst: worst})
			ex, err := s.Query("EXPLAIN " + q.sql)
			if err != nil {
				return nil, err
			}
			var took []time.Duration
			runs := 5
			if worst {
				runs = 1
			}
			timedOut := false
			for range runs {
				start := time.Now()
				s.Canceled = func() bool { return time.Since(start) > planTimeout }
				res, err := s.Query(q.sql)
				took = append(took, time.Since(start))
				if pgerr.CodeOf(err) == pgerr.QueryCanceled {
					timedOut = true
					break
				}
				if err != nil {
					return nil, err
				}
				results[worst] = fmt.Sprint(res[0].Rows)
			}
			if worst {
				r.WorstMs, r.WorstTimedOut, r.WorstPlan = median(took), timedOut, lines(ex[0])
			} else {
				r.ChosenMs, r.ChosenPlan = median(took), lines(ex[0])
			}
		}
		if !r.WorstTimedOut && results[false] != results[true] {
			return nil, fmt.Errorf("%s: the two plans give different results: %s and %s", q.name, results[false], results[true])
		}
		r.Speedup = r.WorstMs / max(r.ChosenMs, 0.001)
		out = append(out, r)
	}
	return out, nil
}
