package exec

import (
	"fmt"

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

// hashAgg groups rows in a hash table. When the table is full, rows of groups
// that are already in it are still added there. Rows of other groups are divided
// by the hash of their key into files, which are handled afterwards, one by one.
type hashAgg struct {
	c        *Context
	n        *plan.HashAgg
	in       operator
	keys     []plan.Eval
	args     []plan.Eval // nil for count(*)
	table    map[string]*group
	groups   []*group // in order of appearance
	at       int
	row      Row
	buf      []byte
	distinct []byte
	todo     []aggPart
	cur      *rowFile
	parts    int
	width    int // columns of the input
}

type aggPart struct {
	f     *rowFile
	depth int
}

func newHashAgg(c *Context, n *plan.HashAgg) operator {
	h := &hashAgg{c: c, n: n, in: c.build(n.In), row: make(Row, len(n.Cols)), width: len(n.In.Base().Cols)}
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
	h.release()
	if err := h.in.Open(); err != nil {
		return err
	}
	if err := h.fill(h.in.Next, 0); err != nil {
		return err
	}
	if len(h.keys) == 0 && len(h.groups) == 0 { // aggregates over no rows still give one
		h.groups = append(h.groups, &group{nil, make([]aggState, len(h.args))})
	}
	return nil
}

// fill groups the rows of one source.
func (h *hashAgg) fill(next func() (Row, error), depth int) error {
	h.table, h.groups, h.at = map[string]*group{}, nil, 0
	mem := 0
	keys := make(Row, len(h.keys))
	var files []*rowFile
	for {
		r, err := next()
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
			if mem > h.c.Plan.WorkMem && depth < maxDepth && len(h.keys) > 0 {
				if files == nil {
					for range partitions {
						f, err := h.c.Temp.create()
						if err != nil {
							return err
						}
						files = append(files, f)
						h.todo = append(h.todo, aggPart{f, depth + 1})
					}
					h.parts += partitions
					h.c.note(h.n, fmt.Sprintf("Partitions: %d on disk", h.parts))
				}
				if err := files[partitionOf(h.buf, depth)].add(r); err != nil {
					return err
				}
				continue
			}
			g = &group{copyRow(keys), make([]aggState, len(h.args))}
			h.table[string(h.buf)] = g
			h.groups = append(h.groups, g)
			mem += rowSize(keys) + 2*len(h.buf) + 120*len(h.args) + 64
		}
		for i, e := range h.args {
			v := sql.Null
			if e != nil {
				if v, err = e(h.c.env, r); err != nil {
					return err
				}
			}
			st := &g.states[i]
			mem -= st.bytes
			if err := st.add(h.n.Aggs[i], v, &h.distinct); err != nil {
				return err
			}
			mem += st.bytes
		}
	}
	if h.parts == 0 {
		h.c.note(h.n, "Memory: "+kb(int64(mem)))
	}
	return nil
}

func (h *hashAgg) Next() (Row, error) {
	for h.at == len(h.groups) {
		h.cur.remove()
		if h.cur = nil; len(h.todo) == 0 {
			return nil, nil
		}
		p := h.todo[len(h.todo)-1]
		h.todo = h.todo[:len(h.todo)-1]
		h.cur = p.f
		r, err := p.f.reader()
		if err != nil {
			return nil, err
		}
		row := make(Row, h.width)
		err = h.fill(func() (Row, error) {
			if ok, err := r.next(row); !ok || err != nil {
				return nil, err
			}
			return row, nil
		}, p.depth)
		if err != nil {
			return nil, err
		}
	}
	g := h.groups[h.at]
	h.at++
	copy(h.row, g.keys)
	for i, a := range h.n.Aggs {
		h.row[len(g.keys)+i] = g.states[i].result(a)
	}
	return h.row, nil
}

func (h *hashAgg) release() {
	h.cur.remove()
	for _, p := range h.todo {
		p.f.remove()
	}
	h.cur, h.todo, h.table, h.groups, h.at, h.parts = nil, nil, nil, nil, 0, 0
}

func (h *hashAgg) Close() {
	h.release()
	h.in.Close()
}
