package main

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/HemangDulange/latchdb/internal/engine"
	"github.com/HemangDulange/latchdb/internal/plan"
	"github.com/HemangDulange/latchdb/internal/sql"
	"github.com/HemangDulange/latchdb/internal/txn"
	"github.com/HemangDulange/latchdb/internal/vfs"
	"github.com/HemangDulange/latchdb/internal/wal"
)

// A client runs prepared statements on one connection to a database. LatchDB
// and, in the tests of this package, SQLite implement it, so that both do
// exactly the same work. Both run inside of the benchmark's process.
type client interface {
	// exec runs a statement and reads all its rows. It returns their number and
	// the first value of the last one.
	exec(query string, args ...any) (rows int, last string, err error)
	close()
}

// database opens clients.
type database interface {
	connect() (client, error)
	close()
}

// --- the workloads ---

const (
	lookupRows = 200_000
	runTime    = 3 * time.Second
	repeats    = 3 // each number is the median of this many runs
)

// commitRate is the result of committing from several clients at once.
type commitRate struct {
	Clients       int
	CommitsPerSec float64
}

// commits measures how many single-row transactions per second become durable.
func commits(db database, clients int) (commitRate, error) {
	setup, err := db.connect()
	if err != nil {
		return commitRate{}, err
	}
	defer setup.close()
	if _, _, err := setup.exec("DROP TABLE IF EXISTS log"); err != nil {
		return commitRate{}, err
	}
	if _, _, err := setup.exec("CREATE TABLE log (id BIGINT PRIMARY KEY, v TEXT)"); err != nil {
		return commitRate{}, err
	}
	var rates []float64
	next, all := int64(0), 0
	for range repeats {
		var mu sync.Mutex
		var wg sync.WaitGroup
		var failed error
		total := 0
		start := time.Now()
		for w := range clients {
			base := next + int64(w)<<32
			wg.Add(1)
			go func() {
				defer wg.Done()
				c, err := db.connect()
				n := 0
				if err == nil {
					defer c.close()
					for ; time.Since(start) < runTime && err == nil; n++ {
						_, _, err = c.exec("INSERT INTO log VALUES ($1, $2)", base+int64(n), "a short row of text")
					}
				}
				mu.Lock()
				defer mu.Unlock()
				total += n
				if err != nil {
					failed = err
				}
			}()
		}
		wg.Wait()
		if failed != nil {
			return commitRate{}, failed
		}
		rates = append(rates, float64(total)/time.Since(start).Seconds())
		next += 1 << 24
		all += total
	}
	if _, got, err := setup.exec("SELECT count(*) FROM log"); err != nil || got != fmt.Sprint(all) {
		return commitRate{}, fmt.Errorf("the table has %s rows after %d commits: %v", got, all, err)
	}
	return commitRate{clients, medianOf(rates)}, nil
}

// readResult holds the measurements that only read.
type readResult struct {
	LookupsPerSec        float64
	LookupP50, LookupP99 float64 // microseconds
	RangeMs              float64 // sums 20,000 of 200,000 rows by primary key
	ScanMs               float64 // filters all 200,000 rows
	JoinMs               float64 // joins 200,000 rows with 2,000 and groups them
	SortMs               float64 // sorts 200,000 rows by a column without an index
}

// fillReads creates the tables for reads.
func fillReads(c client) error {
	for _, q := range []string{
		"CREATE TABLE item (id BIGINT PRIMARY KEY, grp BIGINT, price DOUBLE PRECISION, name TEXT)",
		"CREATE TABLE grp (id BIGINT PRIMARY KEY, title TEXT)",
		"BEGIN",
	} {
		if _, _, err := c.exec(q); err != nil {
			return err
		}
	}
	for i := range int64(2000) {
		if _, _, err := c.exec("INSERT INTO grp VALUES ($1, $2)", i, fmt.Sprintf("group %d", i%100)); err != nil {
			return err
		}
	}
	for i := range int64(lookupRows) {
		if _, _, err := c.exec("INSERT INTO item VALUES ($1, $2, $3, $4)", i, i*7919%2000, float64(i%1000)/4, fmt.Sprintf("item number %d", i*104729%lookupRows)); err != nil {
			return err
		}
	}
	for _, q := range []string{"COMMIT", "ANALYZE"} {
		if _, _, err := c.exec(q); err != nil {
			return err
		}
	}
	return nil
}

func reads(db database) (readResult, error) {
	var out readResult
	c, err := db.connect()
	if err != nil {
		return out, err
	}
	defer c.close()
	if err := fillReads(c); err != nil {
		return out, err
	}
	rng := rand.New(rand.NewPCG(1, 2))
	lookup := func() error {
		id := rng.Int64N(lookupRows)
		n, v, err := c.exec("SELECT name FROM item WHERE id = $1", id)
		if want := fmt.Sprintf("item number %d", id*104729%lookupRows); err == nil && (n != 1 || v != want) {
			err = fmt.Errorf("lookup of %d gave %d rows, %q, want %q", id, n, v, want)
		}
		return err
	}
	for range 20000 { // warm up
		if err := lookup(); err != nil {
			return out, err
		}
	}
	var rates, p50, p99 []float64
	for range repeats {
		var took []time.Duration
		start := time.Now()
		for time.Since(start) < runTime {
			t := time.Now()
			if err := lookup(); err != nil {
				return out, err
			}
			took = append(took, time.Since(t))
		}
		rates = append(rates, float64(len(took))/time.Since(start).Seconds())
		slices.Sort(took)
		p50 = append(p50, float64(took[len(took)/2].Nanoseconds())/1000)
		p99 = append(p99, float64(took[len(took)*99/100].Nanoseconds())/1000)
	}
	out.LookupsPerSec, out.LookupP50, out.LookupP99 = medianOf(rates), medianOf(p50), medianOf(p99)
	for _, q := range []struct {
		to    *float64
		query string
		rows  int
		last  string
	}{
		{&out.RangeMs, "SELECT count(*) FROM item WHERE id >= 100000 AND id < 120000 AND price >= 0", 1, "20000"},
		{&out.ScanMs, "SELECT count(*) FROM item WHERE price = 100", 1, "200"},
		{&out.JoinMs, "SELECT g.title, count(*), sum(i.price) FROM item i JOIN grp g ON g.id = i.grp GROUP BY g.title ORDER BY g.title", 100, "group 99"},
		{&out.SortMs, "SELECT name FROM item ORDER BY name LIMIT 1 OFFSET 199999", 1, "item number 99999"},
	} {
		var took []time.Duration
		for range 7 {
			start := time.Now()
			n, last, err := c.exec(q.query)
			took = append(took, time.Since(start))
			if err != nil || n != q.rows || last != q.last {
				return out, fmt.Errorf("%s: %d rows, last %q: %v", q.query, n, last, err)
			}
		}
		*q.to = median(took)
	}
	return out, nil
}

func medianOf(v []float64) float64 {
	s := slices.Clone(v)
	slices.Sort(s)
	return s[len(s)/2]
}

// syncLatency measures what one small synced write costs on this disk, the
// limit for durable commits without group commit.
func syncLatency(dir string) (float64, error) {
	f, err := os.Create(filepath.Join(dir, "sync-test"))
	if err != nil {
		return 0, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	var took []time.Duration
	b := make([]byte, 200)
	for i := range 500 {
		if _, err := f.WriteAt(b, int64(i*len(b))); err != nil {
			return 0, err
		}
		start := time.Now()
		if err := f.Sync(); err != nil {
			return 0, err
		}
		took = append(took, time.Since(start))
	}
	return median(took), nil
}

// liteResult is what TestBenchSQLite measures.
type liteResult struct {
	Version string
	Commits []commitRate
	Reads   readResult
}

// --- LatchDB ---

type latch struct {
	e    *engine.Engine
	done func()
}

func openLatch(noGroup bool) (*latch, error) {
	opts := engine.Options{Options: txn.Options{PoolPages: 8192, Background: true}} // 64 MB
	opts.Log.NoGroupCommit = noGroup
	e, _, done, err := openTemp(opts)
	return &latch{e, done}, err
}

func (l *latch) close() { l.done() }
func (l *latch) connect() (client, error) {
	return &latchClient{s: l.e.NewSession(), stmts: map[string]*engine.Prepared{}}, nil
}

type latchClient struct {
	s     *engine.Session
	stmts map[string]*engine.Prepared
}

func (c *latchClient) close() { c.s.Close() }

func (c *latchClient) exec(query string, args ...any) (int, string, error) {
	p := c.stmts[query]
	if p == nil {
		ps, err := engine.Parse(query)
		if err != nil {
			return 0, "", err
		}
		p = ps[0]
		if err := c.s.Describe(p, nil); err != nil {
			return 0, "", c.s.Finish(err)
		}
		c.stmts[query] = p
	}
	vals := make([]sql.Datum, len(args))
	for i, a := range args {
		switch a := a.(type) {
		case int64:
			vals[i] = sql.NewInt8(a)
		case float64:
			vals[i] = sql.NewFloat(a)
		case string:
			vals[i] = sql.NewText(a)
		}
	}
	r, err := c.s.Execute(p, vals)
	if err != nil {
		return 0, "", c.s.Finish(err)
	}
	defer r.Close()
	n, last := 0, ""
	for {
		row, err := r.Next()
		if err != nil {
			return n, "", c.s.Finish(err)
		}
		if row == nil {
			return n, last, c.s.Finish(nil)
		}
		if len(row) > 0 {
			last = row[0].String()
		}
		n++
	}
}

type commitResult struct {
	SyncMs               float64 // one small write and sync
	GroupCommit, Without []commitRate
}

func benchCommits() (any, error) {
	var out commitResult
	var err error
	if out.SyncMs, err = syncLatency(os.TempDir()); err != nil {
		return nil, err
	}
	for _, noGroup := range []bool{false, true} {
		for _, clients := range []int{1, 8, 32} {
			db, err := openLatch(noGroup)
			if err != nil {
				return nil, err
			}
			r, err := commits(db, clients)
			db.close()
			if err != nil {
				return nil, err
			}
			if noGroup {
				out.Without = append(out.Without, r)
			} else {
				out.GroupCommit = append(out.GroupCommit, r)
			}
		}
	}
	return out, nil
}

func benchReads() (any, error) {
	db, err := openLatch(false)
	if err != nil {
		return nil, err
	}
	defer db.close()
	r, err := reads(db)
	return r, err
}

type recoveryResult struct {
	LogMB      float64
	Records    int
	RecoveryMs float64
	Rows       int
}

// benchRecovery measures how long it takes to open a database whose log was
// never followed by a checkpoint.
func benchRecovery() (any, error) {
	var out []recoveryResult
	for _, target := range []int64{10, 50, 100, 200} {
		dir, err := os.MkdirTemp("", "latchdb-bench-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir)
		disk, err := vfs.NewDisk(dir)
		if err != nil {
			return nil, err
		}
		opts := engine.Options{Options: txn.Options{PoolPages: 8192, CheckpointBytes: -1, Log: wal.Options{}}, Plan: plan.Options{}}
		e, _, err := engine.Open(disk, opts)
		if err != nil {
			return nil, err
		}
		s := e.NewSession()
		if _, err := s.Query("CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)"); err != nil {
			return nil, err
		}
		rows := 0
		for e.DB.Log.End()-e.DB.Log.Redo() < uint64(target)<<20 {
			if _, err := s.Query(fmt.Sprintf("INSERT INTO t SELECT g, repeat('x', 100) FROM generate_series(%d, %d) g", rows+1, rows+1000)); err != nil {
				return nil, err
			}
			rows += 1000
		}
		size := e.DB.Log.End() - e.DB.Log.Redo()
		// Leave the database as a killed process would, and open it again.
		e2, rec, err := engine.Open(disk, opts)
		if err != nil {
			return nil, err
		}
		got, err := e2.NewSession().Query("SELECT count(*) FROM t")
		if err != nil || got[0].Rows[0][0].Int() != int64(rows) {
			return nil, fmt.Errorf("recovery found %v rows, want %d: %v", got, rows, err)
		}
		out = append(out, recoveryResult{float64(size) / (1 << 20), rec.Records, ms(rec.Duration), rows})
		if err := e2.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}
