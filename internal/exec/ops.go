package exec

import (
	"encoding/binary"
	"math"
	"sort"

	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/plan"
	"github.com/HemangDulange/latchdb/internal/sql"
)

// appendHashKey writes a value so that two values of one kind are equal in SQL
// exactly if the bytes are. Integers can equal floats, so where both kinds meet
// the integers must first go through toFloat.
func appendHashKey(b []byte, d sql.Datum) []byte {
	if d.IsNull() {
		return append(b, 0)
	}
	switch d.Type() {
	case sql.Text, sql.Unknown:
		b = append(b, 1)
		b = binary.AppendUvarint(b, uint64(len(d.Str())))
		return append(b, d.Str()...)
	case sql.Float8:
		return appendHashFloat(b, d.Float())
	}
	return binary.LittleEndian.AppendUint64(append(b, 3), uint64(d.Int()))
}

// toFloat converts an integer, as comparing it with a float does.
func toFloat(d sql.Datum) sql.Datum {
	if d.IsNull() || !d.Type().IsInt() {
		return d
	}
	return sql.NewFloat(float64(d.Int()))
}

func appendHashFloat(b []byte, f float64) []byte {
	if f == 0 {
		f = 0 // the two zeros are equal
	}
	if f != f {
		f = math.NaN()
	}
	return binary.LittleEndian.AppendUint64(append(b, 2), math.Float64bits(f))
}

type filter struct {
	c    *Context
	in   operator
	cond plan.Eval
}

func (f *filter) Open() error { return f.in.Open() }
func (f *filter) Close()      { f.in.Close() }
func (f *filter) Next() (Row, error) {
	for {
		r, err := f.in.Next()
		if r == nil || err != nil {
			return nil, err
		}
		v, err := f.cond(f.c.env, r)
		if err != nil {
			return nil, err
		}
		if v.True() {
			return r, nil
		}
	}
}

type project struct {
	c     *Context
	in    operator
	exprs []plan.Eval
	row   Row
}

func newProject(c *Context, n *plan.Project) operator {
	p := &project{c: c, in: c.build(n.In), row: make(Row, len(n.Exprs))}
	l := layout(n.In)
	for _, e := range n.Exprs {
		p.exprs = append(p.exprs, plan.Compile(e, l))
	}
	return p
}

func (p *project) Open() error { return p.in.Open() }
func (p *project) Close()      { p.in.Close() }
func (p *project) Next() (Row, error) {
	r, err := p.in.Next()
	if r == nil || err != nil {
		return nil, err
	}
	for i, e := range p.exprs {
		if p.row[i], err = e(p.c.env, r); err != nil {
			return nil, err
		}
	}
	return p.row, nil
}

type nestLoop struct {
	c           *Context
	kind        plan.JoinKind
	left, right operator
	cond        plan.Eval // may be nil
	binds       []bind
	row         Row // the left row followed by the right one
	nl, nr      int
	have        bool // there is a current left row
	matched     bool
	opened      bool
}

type bind struct {
	from int
	as   plan.ColID
}

func newNestLoop(c *Context, n *plan.NestLoop) operator {
	j := &nestLoop{c: c, kind: n.Kind, left: c.build(n.Left), right: c.build(n.Right)}
	lc, rc := n.Left.Base().Cols, n.Right.Base().Cols
	j.nl, j.nr = len(lc), len(rc)
	j.row = make(Row, j.nl+j.nr)
	both := plan.LayoutOf(append(append([]plan.ColID(nil), lc...), rc...))
	if n.Cond != nil {
		j.cond = plan.Compile(n.Cond, both)
	}
	for _, b := range n.Bind {
		j.binds = append(j.binds, bind{both[b.From], b.As})
	}
	return j
}

func (j *nestLoop) Open() error {
	j.have = false
	return j.left.Open()
}

func (j *nestLoop) Close() {
	j.left.Close()
	if j.opened {
		j.right.Close()
	}
}

func (j *nestLoop) Next() (Row, error) {
	for {
		if !j.have {
			l, err := j.left.Next()
			if l == nil || err != nil {
				return nil, err
			}
			copy(j.row, l)
			for _, b := range j.binds {
				j.c.env.Outer[b.as] = l[b.from]
			}
			j.opened = true
			if err := j.right.Open(); err != nil {
				return nil, err
			}
			j.have, j.matched = true, false
		}
		r, err := j.right.Next()
		if err != nil {
			return nil, err
		}
		if r == nil {
			j.have = false
			if !j.matched && (j.kind == plan.LeftJoin || j.kind == plan.AntiJoin) {
				clear(j.row[j.nl:])
				return j.output(), nil
			}
			continue
		}
		if err := j.c.poll(); err != nil {
			return nil, err
		}
		copy(j.row[j.nl:], r)
		if j.cond != nil {
			v, err := j.cond(j.c.env, j.row)
			if err != nil {
				return nil, err
			}
			if !v.True() {
				continue
			}
		}
		j.matched = true
		if j.kind == plan.AntiJoin {
			j.have = false
			continue
		}
		if j.kind == plan.SemiJoin {
			j.have = false
		}
		return j.output(), nil
	}
}

func (j *nestLoop) output() Row {
	if j.kind == plan.SemiJoin || j.kind == plan.AntiJoin {
		return j.row[:j.nl]
	}
	return j.row
}

// compareBy orders rows by sort keys.
type sortKey struct {
	col        int
	desc       bool
	nullsFirst bool
}

func sortKeys(keys []plan.SortKey, l plan.Layout) []sortKey {
	var out []sortKey
	for _, k := range keys {
		out = append(out, sortKey{l[k.ID], k.Desc, k.NullsFirst})
	}
	return out
}

func compareBy(keys []sortKey, a, b Row) int {
	for _, k := range keys {
		x, y := a[k.col], b[k.col]
		if x.IsNull() || y.IsNull() {
			if x.IsNull() && y.IsNull() {
				continue
			}
			if x.IsNull() == k.nullsFirst {
				return -1
			}
			return 1
		}
		if c := sql.Compare(x, y); c != 0 {
			if k.desc {
				return -c
			}
			return c
		}
	}
	return 0
}

type sorter struct {
	c    *Context
	in   operator
	keys []sortKey
	rows []Row
	at   int
}

func newSort(c *Context, n *plan.Sort) operator {
	return &sorter{c: c, in: c.build(n.In), keys: sortKeys(n.Keys, layout(n.In))}
}

func (s *sorter) Open() error {
	s.rows, s.at = s.rows[:0], 0
	if err := s.in.Open(); err != nil {
		return err
	}
	for {
		r, err := s.in.Next()
		if err != nil {
			return err
		}
		if r == nil {
			break
		}
		s.rows = append(s.rows, copyRow(r))
	}
	sort.SliceStable(s.rows, func(i, j int) bool { return compareBy(s.keys, s.rows[i], s.rows[j]) < 0 })
	return nil
}

func (s *sorter) Next() (Row, error) {
	if s.at == len(s.rows) {
		return nil, nil
	}
	s.at++
	return s.rows[s.at-1], nil
}

func (s *sorter) Close() {
	s.rows = nil
	s.in.Close()
}

type limit struct {
	c             *Context
	in            operator
	count, offset plan.Eval
	left, skip    int64 // left is -1 for no limit
}

func newLimit(c *Context, n *plan.Limit) operator {
	l := &limit{c: c, in: c.build(n.In)}
	if n.Count != nil {
		l.count = plan.Compile(n.Count, nil)
	}
	if n.Offset != nil {
		l.offset = plan.Compile(n.Offset, nil)
	}
	return l
}

func (l *limit) Open() error {
	l.left, l.skip = -1, 0
	if l.count != nil {
		v, err := l.count(l.c.env, nil)
		if err != nil {
			return err
		}
		if !v.IsNull() {
			if l.left = v.Int(); l.left < 0 {
				return pgerr.New(pgerr.InvalidRowCountInLimit, "LIMIT must not be negative")
			}
		}
	}
	if l.offset != nil {
		v, err := l.offset(l.c.env, nil)
		if err != nil {
			return err
		}
		if l.skip = v.Int(); l.skip < 0 {
			return pgerr.New(pgerr.InvalidRowCountInOffset, "OFFSET must not be negative")
		}
	}
	return l.in.Open()
}

func (l *limit) Next() (Row, error) {
	if l.left == 0 {
		return nil, nil
	}
	for {
		r, err := l.in.Next()
		if r == nil || err != nil {
			return nil, err
		}
		if l.skip > 0 {
			l.skip--
			continue
		}
		if l.left > 0 {
			l.left--
		}
		return r, nil
	}
}

func (l *limit) Close() { l.in.Close() }

// materialize keeps the rows of its input. The input must not depend on
// anything that changes between two calls of Open.
type materialize struct {
	c    *Context
	in   operator
	rows []Row
	full bool
	at   int
}

func (m *materialize) Open() error {
	m.at = 0
	if m.full {
		return nil
	}
	m.rows = m.rows[:0]
	return m.in.Open()
}

func (m *materialize) Next() (Row, error) {
	if m.at < len(m.rows) {
		m.at++
		return m.rows[m.at-1], nil
	}
	if m.full {
		return nil, nil
	}
	r, err := m.in.Next()
	if err != nil {
		return nil, err
	}
	if r == nil {
		m.full = true
		return nil, nil
	}
	m.rows = append(m.rows, copyRow(r))
	m.at++
	return m.rows[m.at-1], nil
}

func (m *materialize) Close() { m.in.Close() }
