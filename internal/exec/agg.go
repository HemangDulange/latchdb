package exec

import (
	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/plan"
	"github.com/HemangDulange/latchdb/internal/sql"
)

// aggState is the running value of one aggregate in one group.
type aggState struct {
	n     int64 // values seen that are not NULL, or rows for count(*)
	i     int64
	f     float64
	big   bool // the integer sum of avg no longer fits, so f is used
	best  sql.Datum
	seen  map[string]bool // for DISTINCT
	bytes int             // memory held by seen
}

func (s *aggState) add(a *plan.Agg, v sql.Datum, key *[]byte) error {
	if a.Arg != nil {
		if v.IsNull() {
			return nil
		}
		if a.Distinct {
			*key = appendHashKey((*key)[:0], v)
			if s.seen[string(*key)] {
				return nil
			}
			if s.seen == nil {
				s.seen = map[string]bool{}
			}
			s.seen[string(*key)] = true
			s.bytes += len(*key) + 48
		}
	}
	s.n++
	switch a.Func {
	case "sum", "avg":
		if v.Type() == sql.Float8 {
			s.f += v.Float()
			return nil
		}
		if !s.big {
			r := s.i + v.Int()
			if (s.i^r)&(v.Int()^r) >= 0 {
				s.i = r
				return nil
			}
			if a.Func == "sum" {
				return pgerr.New(pgerr.NumericOutOfRange, "bigint out of range")
			}
			s.big, s.f = true, float64(s.i)
		}
		s.f += float64(v.Int())
	case "min":
		if s.best.IsNull() || sql.Compare(v, s.best) < 0 {
			s.best = v
		}
	case "max":
		if s.best.IsNull() || sql.Compare(v, s.best) > 0 {
			s.best = v
		}
	}
	return nil
}

func (s *aggState) result(a *plan.Agg) sql.Datum {
	if a.Func == "count" {
		return sql.NewInt8(s.n)
	}
	if s.n == 0 {
		return sql.Null
	}
	switch a.Func {
	case "min", "max":
		return s.best
	case "sum":
		if a.T == sql.Float8 {
			return sql.NewFloat(s.f)
		}
		return sql.NewInt8(s.i)
	}
	if a.Arg.Type() == sql.Float8 || s.big {
		return sql.NewFloat(s.f / float64(s.n))
	}
	return sql.NewFloat(float64(s.i) / float64(s.n))
}

type group struct {
	keys   Row
	states []aggState
}

type hashAgg struct {
	c      *Context
	n      *plan.HashAgg
	in     operator
	keys   []plan.Eval
	args   []plan.Eval // nil for count(*)
	table  map[string]*group
	groups []*group // in order of appearance
	at     int
	row    Row
	buf    []byte
}

func newHashAgg(c *Context, n *plan.HashAgg) operator {
	h := &hashAgg{c: c, n: n, in: c.build(n.In), row: make(Row, len(n.Cols))}
	l := layout(n.In)
	for _, g := range n.Groups {
		h.keys = append(h.keys, plan.Compile(g.X, l))
	}
	for _, a := range n.Aggs {
		var e plan.Eval
		if a.Arg != nil {
			e = plan.Compile(a.Arg, l)
		}
		h.args = append(h.args, e)
	}
	return h
}

func (h *hashAgg) Open() error {
	h.table, h.groups, h.at = map[string]*group{}, nil, 0
	if err := h.in.Open(); err != nil {
		return err
	}
	keys := make(Row, len(h.keys))
	var distinct []byte
	for {
		r, err := h.in.Next()
		if err != nil {
			return err
		}
		if r == nil {
			break
		}
		h.buf = h.buf[:0]
		for i, k := range h.keys {
			if keys[i], err = k(h.c.env, r); err != nil {
				return err
			}
			h.buf = appendHashKey(h.buf, keys[i])
		}
		g := h.table[string(h.buf)]
		if g == nil {
			g = &group{copyRow(keys), make([]aggState, len(h.args))}
			h.table[string(h.buf)] = g
			h.groups = append(h.groups, g)
		}
		for i, e := range h.args {
			v := sql.Null
			if e != nil {
				if v, err = e(h.c.env, r); err != nil {
					return err
				}
			}
			if err := g.states[i].add(h.n.Aggs[i], v, &distinct); err != nil {
				return err
			}
		}
	}
	if len(h.keys) == 0 && len(h.groups) == 0 { // aggregates over no rows still give one
		h.groups = append(h.groups, &group{nil, make([]aggState, len(h.args))})
	}
	return nil
}

func (h *hashAgg) Next() (Row, error) {
	if h.at == len(h.groups) {
		return nil, nil
	}
	g := h.groups[h.at]
	h.at++
	copy(h.row, g.keys)
	for i, a := range h.n.Aggs {
		h.row[len(g.keys)+i] = g.states[i].result(a)
	}
	return h.row, nil
}

func (h *hashAgg) Close() {
	h.table, h.groups = nil, nil
	h.in.Close()
}
