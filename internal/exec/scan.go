package exec

import (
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

type seqScan struct {
	c    *Context
	rel  *plan.Rel
	cond plan.Eval // may be nil
	s    *txn.TableScan
	row  Row
}

func newSeqScan(c *Context, n *plan.SeqScan) operator {
	s := &seqScan{c: c, rel: n.Rel, row: make(Row, len(n.Cols))}
	if n.Filter != nil {
		s.cond = plan.Compile(n.Filter, layout(n))
	}
	return s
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
		if err := s.rel.Table.DecodeRow(s.s.Row(), s.row, nil); err != nil {
			return nil, err
		}
		if s.rel.RowID != 0 {
			s.row[len(s.row)-1] = ridDatum(s.s.RID())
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
