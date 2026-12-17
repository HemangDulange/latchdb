package exec

import (
	"bytes"

	"github.com/HemangDulange/latchdb/internal/catalog"
	"github.com/HemangDulange/latchdb/internal/index"
	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/plan"
	"github.com/HemangDulange/latchdb/internal/sql"
	"github.com/HemangDulange/latchdb/internal/storage"
	"github.com/HemangDulange/latchdb/internal/txn"
)

func ridDatum(r storage.RID) sql.Datum { return sql.NewInt8(int64(r.Page)<<16 | int64(r.Slot)) }

func datumRID(d sql.Datum) storage.RID {
	return storage.RID{Page: storage.PageNo(d.Int() >> 16), Slot: uint16(d.Int())}
}

// tableRow decodes stored rows into the columns a scan is to produce.
type tableRow struct {
	rel   *plan.Rel
	place []int // for each table column its place in row, or -1
	rid   int   // place of the row address, or -1
	row   Row
}

func newTableRow(rel *plan.Rel, cols []plan.ColID) tableRow {
	l := plan.LayoutOf(cols)
	r := tableRow{rel: rel, rid: -1, row: make(Row, len(cols))}
	for _, id := range rel.Cols {
		at, ok := l[id]
		if !ok {
			at = -1
		}
		r.place = append(r.place, at)
	}
	if at, ok := l[rel.RowID]; ok && rel.RowID != 0 {
		r.rid = at
	}
	return r
}

func (r *tableRow) set(b []byte, rid storage.RID) error {
	if r.rid >= 0 {
		r.row[r.rid] = ridDatum(rid)
	}
	return r.rel.Table.DecodeRow(b, r.row, r.place)
}

func compileFilter(e plan.Expr, n plan.Node) plan.Eval {
	if e == nil {
		return nil
	}
	return plan.Compile(e, layout(n))
}

type seqScan struct {
	tableRow
	c    *Context
	cond plan.Eval // may be nil
	s    *txn.TableScan
}

func newSeqScan(c *Context, n *plan.SeqScan) operator {
	return &seqScan{tableRow: newTableRow(n.Rel, n.Cols), c: c, cond: compileFilter(n.Filter, n)}
}

func (s *seqScan) Open() error {
	s.s = s.c.View.Scan(s.rel.Table.Store)
	return nil
}

func (s *seqScan) Next() (Row, error) {
	for s.s.Next() {
		if err := s.c.poll(); err != nil {
			return nil, err
		}
		if err := s.set(s.s.Row(), s.s.RID()); err != nil {
			return nil, err
		}
		if s.cond != nil {
			if v, err := s.cond(s.c.env, s.row); err != nil {
				return nil, err
			} else if !v.True() {
				continue
			}
		}
		return s.row, nil
	}
	return nil, s.s.Err()
}

func (s *seqScan) Close() {}

type indexScan struct {
	tableRow
	c      *Context
	n      *plan.IndexScan
	cond   plan.Eval // may be nil
	eq     []plan.Eval
	lo, hi plan.Eval
	s      *txn.IndexScan
}

func newIndexScan(c *Context, n *plan.IndexScan) operator {
	s := &indexScan{tableRow: newTableRow(n.Rel, n.Cols), c: c, n: n, cond: compileFilter(n.Filter, n)}
	for _, e := range n.Eq {
		s.eq = append(s.eq, plan.Compile(e, nil))
	}
	if n.Lo != nil {
		s.lo = plan.Compile(n.Lo, nil)
	}
	if n.Hi != nil {
		s.hi = plan.Compile(n.Hi, nil)
	}
	return s
}

func (s *indexScan) Open() error {
	r, ok, err := s.keyRange()
	if err != nil {
		return err
	}
	if s.s = nil; ok {
		s.s = s.c.View.IndexScan(s.rel.Table.Store, s.n.Index.Store, r, s.n.Reverse)
	}
	return nil
}

// keyRange turns the conditions into a range of index keys. It returns false if
// a value is NULL, because then no row can match.
func (s *indexScan) keyRange() (index.Range, bool, error) {
	ix := s.n.Index
	value := func(e plan.Eval, at int) (sql.Datum, error) {
		v, err := e(s.c.env, nil)
		if err == nil && s.rel.Table.Columns[ix.Columns[at].Pos].Type == sql.Float8 {
			v = toFloat(v)
		}
		return v, err
	}
	var prefix []byte
	for i, e := range s.eq {
		v, err := value(e, i)
		if err != nil || v.IsNull() {
			return index.Range{}, false, err
		}
		prefix = catalog.AppendKey(prefix, v, ix.Columns[i].Desc)
	}
	if s.lo == nil && s.hi == nil {
		if len(s.eq) == 0 {
			return index.Range{}, true, nil
		}
		return index.Range{Lo: prefix, Hi: index.PrefixEnd(prefix)}, true, nil
	}
	at := len(s.eq)
	desc := ix.Columns[at].Desc
	// In a descending index the larger values come first, and so do NULLs.
	first, last, firstExcl, lastExcl := s.lo, s.hi, s.n.LoExcl, s.n.HiExcl
	if desc {
		first, last, firstExcl, lastExcl = last, first, lastExcl, firstExcl
	}
	nulls := index.AppendNull(bytes.Clone(prefix), desc)
	r := index.Range{Lo: prefix, Hi: nulls}
	if desc {
		r = index.Range{Lo: index.PrefixEnd(nulls), Hi: index.PrefixEnd(prefix)}
	}
	if first != nil {
		v, err := value(first, at)
		if err != nil || v.IsNull() {
			return r, false, err
		}
		if r.Lo = catalog.AppendKey(bytes.Clone(prefix), v, desc); firstExcl {
			r.Lo = index.PrefixEnd(r.Lo)
		}
	}
	if last != nil {
		v, err := value(last, at)
		if err != nil || v.IsNull() {
			return r, false, err
		}
		if r.Hi = catalog.AppendKey(bytes.Clone(prefix), v, desc); !lastExcl {
			r.Hi = index.PrefixEnd(r.Hi)
		}
	}
	return r, r.Hi == nil || bytes.Compare(r.Lo, r.Hi) < 0, nil
}

func (s *indexScan) Next() (Row, error) {
	if s.s == nil {
		return nil, nil
	}
	for s.s.Next() {
		if err := s.c.poll(); err != nil {
			return nil, err
		}
		if err := s.set(s.s.Row(), s.s.RID()); err != nil {
			return nil, err
		}
		if s.cond != nil {
			if v, err := s.cond(s.c.env, s.row); err != nil {
				return nil, err
			} else if !v.True() {
				continue
			}
		}
		return s.row, nil
	}
	return nil, s.s.Err()
}

func (s *indexScan) Close() {}

type values struct {
	c    *Context
	rows [][]plan.Eval
	at   int
	row  Row
}

func newValues(c *Context, n *plan.ValuesScan) operator {
	v := &values{c: c, row: make(Row, len(n.Cols))}
	for _, r := range n.Rows {
		var evals []plan.Eval
		for _, e := range r {
			evals = append(evals, plan.Compile(e, nil))
		}
		v.rows = append(v.rows, evals)
	}
	return v
}

func (v *values) Open() error {
	v.at = 0
	return nil
}

func (v *values) Next() (Row, error) {
	if v.at == len(v.rows) {
		return nil, nil
	}
	for i, e := range v.rows[v.at] {
		var err error
		if v.row[i], err = e(v.c.env, nil); err != nil {
			return nil, err
		}
	}
	v.at++
	return v.row, nil
}

func (v *values) Close() {}

type series struct {
	c              *Context
	n              *plan.Series
	from, to, step plan.Eval
	at, end, by    int64
	done           bool
	row            Row
}

func newSeries(c *Context, n *plan.SeriesScan) operator {
	s := n.Series
	return &series{c: c, n: s, from: plan.Compile(s.From, nil), to: plan.Compile(s.To, nil),
		step: plan.Compile(s.Step, nil), row: make(Row, 1)}
}

func (s *series) Open() error {
	s.done = false
	for _, p := range []struct {
		e  plan.Eval
		to *int64
	}{{s.from, &s.at}, {s.to, &s.end}, {s.step, &s.by}} {
		v, err := p.e(s.c.env, nil)
		if err != nil {
			return err
		}
		if v.IsNull() {
			s.done = true
			return nil
		}
		*p.to = v.Int()
	}
	if s.by == 0 {
		return pgerr.New(pgerr.InvalidParameterValue, "step size cannot equal zero")
	}
	return nil
}

func (s *series) Next() (Row, error) {
	if s.done || s.by > 0 && s.at > s.end || s.by < 0 && s.at < s.end {
		return nil, nil
	}
	if err := s.c.poll(); err != nil {
		return nil, err
	}
	s.row[0] = sql.NewInt(s.n.T, s.at)
	next := s.at + s.by
	if s.by > 0 && next < s.at || s.by < 0 && next > s.at {
		s.done = true // the next value does not fit in 64 bits
	}
	s.at = next
	return s.row, nil
}

func (s *series) Close() {}
