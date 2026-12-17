package plan

import (
	"math"

	"github.com/HemangDulange/latchdb/internal/catalog"
	"github.com/HemangDulange/latchdb/internal/sql"
)

// Cost constants. One unit is the cost of reading a page in a sequential scan.
const (
	seqPage    = 1.0
	randomPage = 2.0 // less than a disk would need, because most pages are cached
	perTuple   = 0.01
	perEntry   = 0.005 // an index entry
	perOp      = 0.0025
	perSubplan = 1.0 // running a subquery, if its plan's cost is not known
)

// Guesses for tables without statistics.
const (
	rowsPerPage     = 60
	defaultDistinct = 200
	guessRange      = 1.0 / 3
	guessOther      = 0.25
	guessLike       = 0.1
)

// colInfo is what is known about the values of a column.
type colInfo struct {
	stats *catalog.ColumnStats
	rows  float64 // of the table it comes from
}

// tableSize estimates the rows and pages of a table now. ANALYZE may have run a
// while ago, so its row count is scaled by how the file has grown.
func tableSize(t *catalog.Table) (rows, pages float64) {
	pages = 1
	if n, err := t.Store.Heap.Pages(); err == nil {
		pages = math.Max(1, float64(n)-2)
	}
	if t.Stats == nil || t.Stats.Pages == 0 {
		return pages * rowsPerPage, pages
	}
	old := math.Max(1, t.Stats.Pages-2)
	return math.Max(1, t.Stats.Rows*pages/old), pages
}

// distinct estimates the number of different values of an expression.
func (p *planner) distinct(e Expr) float64 {
	if c, ok := e.(*Col); ok {
		if in, ok := p.info[c.ID]; ok {
			if in.stats != nil && in.stats.Distinct > 0 {
				return in.stats.Distinct
			}
			return math.Max(1, math.Min(defaultDistinct, in.rows))
		}
	}
	if _, ok := e.(*Const); ok {
		return 1
	}
	return defaultDistinct
}

func (p *planner) nullFrac(e Expr) float64 {
	if c, ok := e.(*Col); ok {
		if in := p.info[c.ID]; in.stats != nil {
			return in.stats.NullFrac
		}
	}
	return 0
}

// constOf returns the value of a constant that is not NULL.
func constOf(e Expr) (sql.Datum, bool) {
	c, ok := e.(*Const)
	if !ok || c.V.IsNull() {
		return sql.Null, false
	}
	return c.V, true
}

func clamp(s float64) float64 { return math.Min(1, math.Max(0, s)) }

// selectivity estimates the share of rows for which a condition is true.
func (p *planner) selectivity(e Expr) float64 {
	switch e := e.(type) {
	case *Const:
		if e.V.True() {
			return 1
		}
		return 0
	case *And:
		return p.selectivity(e.L) * p.selectivity(e.R)
	case *Or:
		a, b := p.selectivity(e.L), p.selectivity(e.R)
		return a + b - a*b
	case *Not:
		return clamp(1 - p.selectivity(e.X))
	case *IsNull:
		if _, ok := e.X.(*Col); ok {
			return p.nullFrac(e.X)
		}
		return 0.01
	case *Cmp:
		return p.cmpSelectivity(e)
	case *In:
		s := 0.0
		for _, v := range e.List {
			s += p.cmpSelectivity(&Cmp{"=", e.X, v})
		}
		return clamp(s)
	case *Like:
		return guessLike
	}
	return guessOther
}

func flip(op string) string {
	switch op {
	case "<":
		return ">"
	case "<=":
		return ">="
	case ">":
		return "<"
	case ">=":
		return "<="
	}
	return op
}

func (p *planner) cmpSelectivity(e *Cmp) float64 {
	l, r, op := e.L, e.R, e.Op
	if _, ok := l.(*Col); !ok {
		l, r, op = r, l, flip(op)
	}
	lc, lcol := l.(*Col)
	_, rcol := r.(*Col)
	if c, ok := r.(*Const); ok && c.V.IsNull() {
		return 0
	}
	notNull := (1 - p.nullFrac(l)) * (1 - p.nullFrac(r))
	switch op {
	case "=", "<>":
		s := 0.0
		if v, ok := constOf(r); ok && lcol {
			s = p.equalConst(lc, v)
		} else if lcol || rcol {
			s = notNull / math.Max(p.distinct(l), p.distinct(r))
		} else {
			s = 1.0 / defaultDistinct
		}
		if op == "<>" {
			return clamp(notNull - s)
		}
		return s
	}
	if v, ok := constOf(r); ok && lcol {
		if s, ok := p.below(lc, v); ok {
			eq := p.equalConst(lc, v)
			switch op {
			case "<":
				return clamp(s)
			case "<=":
				return clamp(s + eq)
			case ">":
				return clamp(notNull - s - eq)
			}
			return clamp(notNull - s)
		}
	}
	return notNull * guessRange
}

// equalConst estimates the share of rows where a column has a given value.
func (p *planner) equalConst(c *Col, v sql.Datum) float64 {
	st := p.info[c.ID].stats
	if st == nil || st.Distinct == 0 {
		return 1 / p.distinct(c)
	}
	rest := 1 - st.NullFrac
	for _, m := range st.Common {
		if sql.Compare(m.Value, v) == 0 {
			return m.Frac
		}
		rest -= m.Frac
	}
	if others := st.Distinct - float64(len(st.Common)); others >= 1 {
		return clamp(rest / others)
	}
	return 0.5 / math.Max(1, p.info[c.ID].rows) // not a value that was there at ANALYZE
}

// below estimates the share of rows where a column is less than a value.
func (p *planner) below(c *Col, v sql.Datum) (float64, bool) {
	st := p.info[c.ID].stats
	if st == nil || len(st.Common) == 0 && len(st.Bounds) == 0 {
		return 0, false
	}
	s, rest := 0.0, 1-st.NullFrac
	for _, m := range st.Common {
		rest -= m.Frac
		if sql.Compare(m.Value, v) < 0 {
			s += m.Frac
		}
	}
	rest = math.Max(0, rest)
	b := st.Bounds
	if len(b) < 2 {
		return s + rest/2, true
	}
	lo, hi := 0, len(b) // number of bounds below v
	for lo < hi {
		if mid := (lo + hi) / 2; sql.Compare(b[mid], v) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	switch lo {
	case 0:
		return s, true
	case len(b):
		return s + rest, true
	}
	// Assume that values are spread evenly between two bounds.
	in := 0.5
	if from, to := b[lo-1], b[lo]; from.Type().IsNumber() && v.Type().IsNumber() {
		if d := to.Num() - from.Num(); d > 0 {
			in = clamp((v.Num() - from.Num()) / d)
		}
	}
	return s + rest*(float64(lo-1)+in)/float64(len(b)-1), true
}

// width estimates the size of a row in memory.
func (p *planner) width(cols []ColID) float64 {
	w := 24.0
	for _, c := range cols {
		w += 40
		if st := p.info[c].stats; st != nil {
			w += math.Max(0, st.Width-8)
		}
	}
	return w
}
