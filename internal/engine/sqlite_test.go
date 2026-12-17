package engine

import (
	"database/sql"
	"fmt"
	"math/rand/v2"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/HemangDulange/latchdb/internal/plan"
	"github.com/HemangDulange/latchdb/internal/testseed"

	_ "modernc.org/sqlite"
)

// The generator below writes queries that mean the same in LatchDB and SQLite.
// docs/SQL.md lists the differences it has to avoid.

type genCol struct {
	name string // qualified
	t    byte   // 'i' integer, 'f' float, 's' text
}

type gen struct {
	rng    *rand.Rand
	tables []genTable
	alias  int
}

type genTable struct {
	name string
	cols []genCol
}

func (g *gen) pick(list ...string) string { return list[g.rng.IntN(len(list))] }

// literal returns a constant of a type. Floats are multiples of 1/4, so sums do
// not depend on the order of addition.
func (g *gen) literal(t byte) string {
	if g.rng.IntN(12) == 0 {
		return map[byte]string{'i': "CAST(NULL AS BIGINT)", 'f': "CAST(NULL AS DOUBLE PRECISION)", 's': "CAST(NULL AS TEXT)"}[t]
	}
	switch t {
	case 'i':
		return strconv.Itoa(g.rng.IntN(16) - 3)
	case 'f':
		return strconv.FormatFloat(float64(g.rng.IntN(48)-8)/4, 'f', 2, 64)
	}
	return "'" + g.pick("", "a", "b", "ab", "abc", "B", "ba", "c%", "x_y", "zz") + "'"
}

// scalar returns an expression of type t over some columns.
func (g *gen) scalar(cols []genCol, t byte, depth int) string {
	var same []genCol
	for _, c := range cols {
		if c.t == t {
			same = append(same, c)
		}
	}
	if depth <= 0 || g.rng.IntN(3) == 0 {
		if len(same) > 0 && g.rng.IntN(5) > 0 {
			return same[g.rng.IntN(len(same))].name
		}
		return g.literal(t)
	}
	sub := func(t byte) string { return g.scalar(cols, t, depth-1) }
	switch g.rng.IntN(5) {
	case 0:
		return fmt.Sprintf("coalesce(%s, %s)", sub(t), sub(t))
	case 1:
		return fmt.Sprintf("CASE WHEN %s THEN %s ELSE %s END", g.cond(cols, depth-1), sub(t), sub(t))
	case 2:
		return fmt.Sprintf("nullif(%s, %s)", sub(t), sub(t))
	}
	switch t {
	case 'i':
		switch g.rng.IntN(5) {
		case 0:
			return fmt.Sprintf("(%s / nullif(%s, 0))", sub('i'), sub('i'))
		case 1:
			return fmt.Sprintf("(%s %% nullif(%s, 0))", sub('i'), sub('i'))
		case 2:
			return fmt.Sprintf("length(%s)", sub('s'))
		case 3:
			return fmt.Sprintf("abs(%s)", sub('i'))
		}
		return fmt.Sprintf("(%s %s %s)", sub('i'), g.pick("+", "-", "*"), sub('i'))
	case 'f':
		return fmt.Sprintf("(%s %s %s)", sub('f'), g.pick("+", "-"), sub(g.pick("i", "f")[0]))
	}
	if g.rng.IntN(3) == 0 {
		return fmt.Sprintf("%s(%s)", g.pick("lower", "upper"), sub('s'))
	}
	return fmt.Sprintf("(%s || %s)", sub('s'), sub('s'))
}

func (g *gen) typ() byte { return "iiifss"[g.rng.IntN(6)] }

// cond returns a condition over some columns.
func (g *gen) cond(cols []genCol, depth int) string {
	if depth > 0 {
		switch g.rng.IntN(8) {
		case 0, 1:
			return fmt.Sprintf("(%s AND %s)", g.cond(cols, depth-1), g.cond(cols, depth-1))
		case 2, 3:
			return fmt.Sprintf("(%s OR %s)", g.cond(cols, depth-1), g.cond(cols, depth-1))
		case 4:
			return fmt.Sprintf("(NOT %s)", g.cond(cols, depth-1))
		}
	}
	t := g.typ()
	x := g.scalar(cols, t, depth-1)
	switch g.rng.IntN(9) {
	case 0:
		return fmt.Sprintf("(%s IS %sNULL)", x, g.pick("", "NOT "))
	case 1:
		return fmt.Sprintf("(%s %sBETWEEN %s AND %s)", x, g.pick("", "NOT "), g.literal(t), g.literal(t))
	case 2:
		return fmt.Sprintf("(%s %sIN (%s, %s, %s))", x, g.pick("", "NOT "), g.literal(t), g.literal(t), g.literal(t))
	case 3:
		return fmt.Sprintf("(%s %sLIKE '%s')", g.scalar(cols, 's', depth-1), g.pick("", "NOT "), g.pick("a%", "%b", "_", "%a%", "a_c", "%"))
	}
	y := g.scalar(cols, t, depth-1)
	if t != 's' && g.rng.IntN(4) == 0 {
		y = g.scalar(cols, "fi"[g.rng.IntN(2)], depth-1)
	}
	return fmt.Sprintf("(%s %s %s)", x, g.pick("=", "=", "<", "<=", ">", ">=", "<>"), y)
}

// columnCond prefers conditions an index could serve.
func (g *gen) simpleCond(cols []genCol) string {
	c := cols[g.rng.IntN(len(cols))]
	return fmt.Sprintf("%s %s %s", c.name, g.pick("=", "=", "<", "<=", ">", ">="), g.literal(c.t))
}

func (g *gen) where(cols []genCol, outer []genCol) string {
	var parts []string
	for range []int{0, 0, 0, 1, 1, 2}[g.rng.IntN(6)] {
		switch g.rng.IntN(5) {
		case 0:
			parts = append(parts, g.subqueryCond(cols, outer))
		case 1, 2:
			parts = append(parts, g.simpleCond(cols))
		default:
			parts = append(parts, g.cond(append(append([]genCol(nil), cols...), outer...), 2))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(parts, " AND ")
}

// subqueryCond returns a condition with IN, EXISTS or a scalar subquery. The
// subquery may use the columns in cols. Outer not nil means that this already
// is inside of a subquery, where nesting stops.
func (g *gen) subqueryCond(cols, outer []genCol) string {
	if outer != nil {
		return g.cond(cols, 1)
	}
	from, inner := g.relation()
	corr := ""
	if g.rng.IntN(2) == 0 {
		a, b := cols[g.rng.IntN(len(cols))], inner[g.rng.IntN(len(inner))]
		if a.t == b.t {
			corr = fmt.Sprintf(" AND %s = %s", b.name, a.name)
		}
	}
	cond := g.cond(inner, 1) + corr
	not := g.pick("", "NOT ")
	switch g.rng.IntN(3) {
	case 0:
		return fmt.Sprintf("%sEXISTS (SELECT 1 FROM %s WHERE %s)", not, from, cond)
	case 1:
		c := inner[g.rng.IntN(len(inner))]
		return fmt.Sprintf("%s %sIN (SELECT %s FROM %s WHERE %s)", g.scalar(cols, c.t, 1), not, c.name, from, cond)
	}
	return fmt.Sprintf("%s %s (SELECT %s FROM %s WHERE %s)", g.scalar(cols, 'i', 1), g.pick("<", ">=", "="),
		g.pick("count(*)", "max("+g.scalar(inner, 'i', 0)+")", "min("+g.scalar(inner, 'i', 1)+")"), from, cond)
}

// relation returns a FROM item and its columns.
func (g *gen) relation() (string, []genCol) {
	g.alias++
	a := fmt.Sprintf("a%d", g.alias)
	t := g.tables[g.rng.IntN(len(g.tables))]
	var cols []genCol
	if g.rng.IntN(8) == 0 { // a subquery
		in, inner := g.relation()
		var items []string
		for i := range 1 + g.rng.IntN(3) {
			typ := g.typ()
			items = append(items, fmt.Sprintf("%s AS c%d", g.scalar(inner, typ, 1), i))
			cols = append(cols, genCol{fmt.Sprintf("%s.c%d", a, i), typ})
		}
		return fmt.Sprintf("(SELECT %s%s FROM %s%s) AS %s", g.pick("", "DISTINCT "), strings.Join(items, ", "), in, g.where(inner, inner), a), cols
	}
	for _, c := range t.cols {
		cols = append(cols, genCol{a + "." + c.name, c.t})
	}
	return t.name + " AS " + a, cols
}

func (g *gen) joinCond(left, right []genCol) string {
	for range 10 {
		l, r := left[g.rng.IntN(len(left))], right[g.rng.IntN(len(right))]
		if l.t == r.t || l.t != 's' && r.t != 's' && g.rng.IntN(4) == 0 {
			c := fmt.Sprintf("%s = %s", l.name, r.name)
			switch g.rng.IntN(9) {
			case 0:
				c = fmt.Sprintf("%s %s %s", l.name, g.pick("<", ">=", "<>"), r.name)
			case 1:
				c += " AND " + g.cond(append(append([]genCol(nil), left...), right...), 1)
			case 2:
				c += " AND " + g.simpleCond(right)
			}
			return c
		}
	}
	return g.cond(append(append([]genCol(nil), left...), right...), 1)
}

// query returns a random SELECT whose rows come in a defined order, or with
// ordered false one whose rows must be compared as a set.
func (g *gen) query() (q string, ordered bool) {
	g.alias = 0
	from, cols := g.relation()
	for range []int{0, 0, 1, 1, 1, 2, 2, 3}[g.rng.IntN(8)] {
		r, rc := g.relation()
		switch g.rng.IntN(5) {
		case 0:
			from += fmt.Sprintf(" LEFT JOIN %s ON %s", r, g.joinCond(cols, rc))
		case 1:
			if len(cols) < 12 {
				from += " CROSS JOIN " + r
				break
			}
			fallthrough
		default:
			from += fmt.Sprintf(" JOIN %s ON %s", r, g.joinCond(cols, rc))
		}
		cols = append(cols, rc...)
	}
	where := g.where(cols, nil)
	var items, group []string
	tail := ""
	if g.rng.IntN(3) == 0 { // grouped
		for range g.rng.IntN(3) {
			e := g.scalar(cols, g.typ(), 1)
			if e[0] != '\'' && !strings.HasPrefix(e, "CAST(NULL") { // a constant could mean a position
				if _, err := strconv.ParseFloat(e, 64); err != nil {
					group = append(group, e)
				}
			}
		}
		items = append(items, group...)
		agg := func() string {
			t := g.typ()
			x := g.scalar(cols, t, 1)
			switch g.rng.IntN(6) {
			case 0:
				return "count(*)"
			case 1:
				return fmt.Sprintf("count(%s%s)", g.pick("", "DISTINCT "), x)
			case 2:
				return fmt.Sprintf("%s(%s)", g.pick("min", "max"), x)
			case 3:
				return fmt.Sprintf("avg(%s)", g.scalar(cols, "if"[g.rng.IntN(2)], 1))
			}
			return fmt.Sprintf("sum(%s%s)", g.pick("", "", "DISTINCT "), g.scalar(cols, "if"[g.rng.IntN(2)], 1))
		}
		for range 1 + g.rng.IntN(3) {
			items = append(items, agg())
		}
		if len(group) > 0 {
			tail = " GROUP BY " + strings.Join(group, ", ")
		}
		if g.rng.IntN(3) == 0 {
			tail += fmt.Sprintf(" HAVING %s %s %d", g.pick("count(*)", "max("+g.scalar(cols, 'i', 0)+")"), g.pick(">", "<", "<>"), g.rng.IntN(8))
		}
	} else {
		for range 1 + g.rng.IntN(4) {
			items = append(items, g.scalar(cols, g.typ(), 2))
		}
		if g.rng.IntN(10) == 0 && where == "" {
			items = append(items, fmt.Sprintf("(SELECT count(*) FROM %s)", g.tables[0].name))
		}
	}
	distinct := ""
	if g.rng.IntN(5) == 0 {
		distinct = "DISTINCT "
	}
	for i := range items {
		items[i] += fmt.Sprintf(" AS o%d", i)
	}
	q = fmt.Sprintf("SELECT %s%s FROM %s%s%s", distinct, strings.Join(items, ", "), from, where, tail)
	if g.rng.IntN(2) == 0 {
		// Sort by every output column, so that equal rows are identical and LIMIT
		// has only one possible result.
		var keys []string
		for _, i := range g.rng.Perm(len(items)) {
			keys = append(keys, fmt.Sprintf("%d %s NULLS %s", i+1, g.pick("ASC", "DESC"), g.pick("FIRST", "LAST")))
		}
		q += " ORDER BY " + strings.Join(keys, ", ")
		if g.rng.IntN(2) == 0 {
			q += fmt.Sprintf(" LIMIT %d", g.rng.IntN(20))
			if g.rng.IntN(2) == 0 {
				q += fmt.Sprintf(" OFFSET %d", g.rng.IntN(6))
			}
		}
		return q, true
	}
	return q, false
}

// setup returns statements that create and fill random tables.
func (g *gen) setup() []string {
	var out []string
	types := map[byte][]string{'i': {"BIGINT"}, 'f': {"DOUBLE PRECISION"}, 's': {"TEXT"}}
	g.tables = nil
	for i := range 3 {
		t := genTable{name: fmt.Sprintf("t%d", i)}
		defs := []string{}
		for j := range 2 + g.rng.IntN(4) {
			c := genCol{fmt.Sprintf("c%d", j), g.typ()}
			if j == 0 {
				c.t = 'i'
			}
			t.cols = append(t.cols, c)
			defs = append(defs, c.name+" "+types[c.t][0])
		}
		out = append(out, fmt.Sprintf("CREATE TABLE %s (%s)", t.name, strings.Join(defs, ", ")))
		for n := range g.rng.IntN(4) {
			var cols []string
			for _, j := range g.rng.Perm(len(t.cols))[:1+g.rng.IntN(min(3, len(t.cols)))] {
				cols = append(cols, t.cols[j].name+g.pick("", "", " DESC"))
			}
			out = append(out, fmt.Sprintf("CREATE INDEX %s_i%d ON %s (%s)", t.name, n, t.name, strings.Join(cols, ", ")))
		}
		var rows []string
		for range []int{0, 6, 10, 15, 20, 20, 25, 25, 30, 30, 35, 40}[g.rng.IntN(12)] {
			var vals []string
			for _, c := range t.cols {
				vals = append(vals, g.literal(c.t))
			}
			rows = append(rows, "("+strings.Join(vals, ", ")+")")
		}
		if len(rows) > 0 {
			out = append(out, fmt.Sprintf("INSERT INTO %s VALUES %s", t.name, strings.Join(rows, ", ")))
		}
		g.tables = append(g.tables, t)
	}
	// Some changes, so that tables contain old row versions.
	for range g.rng.IntN(4) {
		t := g.tables[g.rng.IntN(len(g.tables))]
		c := t.cols[g.rng.IntN(len(t.cols))]
		if g.rng.IntN(3) == 0 {
			out = append(out, fmt.Sprintf("DELETE FROM %s WHERE %s", t.name, g.cond(t.cols, 1)))
		} else {
			out = append(out, fmt.Sprintf("UPDATE %s SET %s = %s WHERE %s", t.name, c.name, g.scalar(t.cols, c.t, 1), g.cond(t.cols, 1)))
		}
	}
	return out
}

// canonical writes a number the same way whichever database it comes from.
func canonical(v any) string {
	switch v := v.(type) {
	case nil:
		return "NULL"
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		if v == 0 {
			v = 0
		}
		return strconv.FormatFloat(v, 'g', 12, 64)
	case []byte:
		return "'" + string(v) + "'"
	}
	return fmt.Sprintf("'%v'", v)
}

func sqliteRows(db *sql.DB, q string) ([]string, error) {
	rows, err := db.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []string
	for rows.Next() {
		vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		var cells []string
		for _, v := range vals {
			cells = append(cells, canonical(v))
		}
		out = append(out, strings.Join(cells, "|"))
	}
	return out, rows.Err()
}

func latchRows(s *Session, q string) ([]string, error) {
	ts, err := s.Query(q)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range ts[0].Rows {
		var cells []string
		for _, d := range r {
			switch {
			case d.IsNull():
				cells = append(cells, "NULL")
			case d.Type().IsInt():
				cells = append(cells, canonical(d.Int()))
			case d.Type().IsNumber():
				cells = append(cells, canonical(d.Float()))
			default:
				cells = append(cells, canonical(d.Str()))
			}
		}
		out = append(out, strings.Join(cells, "|"))
	}
	return out, nil
}

// coverage counts which plan nodes were used, so that the test can tell whether
// the plans it compared were really different.
type coverage struct {
	sync.Mutex
	nodes   map[string]int
	spilled int64
}

func (c *coverage) watch(e *Engine) {
	e.onPlan = func(p *plan.Plan) {
		c.Lock()
		defer c.Unlock()
		for _, line := range p.Explain(nil) {
			line = strings.TrimLeft(line, " ->")
			if i := strings.Index(line, "  (cost="); i > 0 {
				line = line[:i]
				for _, cut := range []string{" on ", " using "} {
					line, _, _ = strings.Cut(line, cut)
				}
				c.nodes[line]++
			}
		}
	}
}

// compareWithSQLite runs queries over one random set of tables. It returns the
// number of queries that gave at least one row.
func compareWithSQLite(t *testing.T, seed uint64, queries int, cov *coverage) (nonEmpty int) {
	t.Helper()
	g := &gen{rng: testseed.Rand(seed)}
	ref, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer ref.Close()
	ref.SetMaxOpenConns(1)
	s := newSession(t)
	if _, err := ref.Exec("PRAGMA case_sensitive_like = ON"); err != nil {
		t.Fatal(err)
	}
	for _, q := range g.setup() {
		if _, err := ref.Exec(q); err != nil {
			t.Fatalf("seed %d: sqlite: %s\n%v", seed, q, err)
		}
		if _, err := s.Query(q); err != nil {
			t.Fatalf("seed %d: %s\n%v", seed, q, err)
		}
	}
	if g.rng.IntN(3) > 0 {
		run(t, s, "ANALYZE")
	}
	cov.watch(s.e)
	// Besides the chosen plan, try one picked at random, one with very little
	// memory, and the query run as written.
	opts := []plan.Options{{}, {Random: g.rng}, {Random: g.rng, WorkMem: 2000}, {Naive: true}}
	defer func() {
		cov.Lock()
		cov.spilled += s.e.temp.Written()
		cov.Unlock()
	}()
	for range queries {
		q, ordered := g.query()
		want, err := sqliteRows(ref, q)
		if err != nil {
			t.Fatalf("seed %d: sqlite: %s\n%v", seed, q, err)
		}
		if !ordered {
			sort.Strings(want)
		}
		if len(want) > 0 {
			nonEmpty++
		}
		for _, o := range opts {
			s.e.SetPlanOptions(o)
			got, err := latchRows(s, q)
			if err != nil {
				t.Fatalf("seed %d, plan options %+v: %s\n%v", seed, o, q, err)
			}
			if !ordered {
				sort.Strings(got)
			}
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Fatalf("seed %d, plan options %+v: %s\nsetup is printed by the same seed\nlatchdb (%d rows):\n%s\nsqlite (%d rows):\n%s\nplan:\n%s", seed, o, q,
					len(got), clip(got), len(want), clip(want), run(t, s, "EXPLAIN "+q))
			}
		}
	}
	return nonEmpty
}

func clip(rows []string) string {
	if len(rows) > 15 {
		rows = append(rows[:15:15], "...")
	}
	return strings.Join(rows, "\n")
}

// TestAgainstSQLite compares the results of random queries over random data.
func TestAgainstSQLite(t *testing.T) {
	seed := testseed.Get(t)
	total := 30000 // each with four different plans
	if testseed.Race {
		total = 1500
	}
	const perDB, parts = 100, 4
	var nonEmpty atomic.Int64
	cov := &coverage{nodes: map[string]int{}}
	t.Run("parts", func(t *testing.T) {
		for p := range parts {
			t.Run(strconv.Itoa(p), func(t *testing.T) {
				t.Parallel()
				for i := p; i < total/perDB; i += parts {
					nonEmpty.Add(int64(compareWithSQLite(t, seed+uint64(i), perDB, cov)))
				}
			})
		}
	})
	if t.Failed() {
		return
	}
	t.Logf("%d queries agree with SQLite, %d of them with a non-empty result", total, nonEmpty.Load())
	t.Logf("plan nodes: %v, %d bytes spilled", cov.nodes, cov.spilled)
	if testseed.Race {
		return // the smaller run is too small for the checks of variety below
	}
	for _, want := range []string{"Seq Scan", "Index Scan", "Index Scan Backward", "Nested Loop", "Nested Loop Left Join", "Nested Loop Semi Join",
		"Nested Loop Anti Join", "Hash Join", "Hash Left Join", "Hash Semi Join", "Hash Anti Join", "Merge Join", "Merge Left Join",
		"Sort", "HashAggregate", "HashAggregate (distinct)", "Aggregate", "Limit", "Materialize"} {
		if cov.nodes[want] < 20 {
			t.Errorf("only %d plans had a %s", cov.nodes[want], want)
		}
	}
	if cov.spilled == 0 {
		t.Error("nothing was ever written to temporary files")
	}
	if nonEmpty.Load() < int64(total)/2 {
		t.Fatal("too many empty results to mean much")
	}
}

// TestSQLiteRegressions replays seeds that once failed.
func TestSQLiteRegressions(t *testing.T) {
	for _, seed := range []uint64{1} {
		testseed.Announce(t, seed)
		compareWithSQLite(t, seed, 100, &coverage{nodes: map[string]int{}})
	}
}
