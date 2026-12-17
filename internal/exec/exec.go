// Package exec runs plans. Each plan node becomes an operator that hands out
// one row at a time.
package exec

import (
	"time"

	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/plan"
	"github.com/HemangDulange/latchdb/internal/sql"
	"github.com/HemangDulange/latchdb/internal/txn"
)

// Row is a tuple of values.
type Row = plan.Row

// operator produces the rows of a plan node. Open starts from the beginning and
// may be called again at any time. A row returned by Next is valid until the
// next call; nil means the end.
type operator interface {
	Open() error
	Next() (Row, error)
	Close()
}

// NodeStats is what EXPLAIN ANALYZE measures for a node.
type NodeStats = plan.Measured

// Context is one execution of a plan.
type Context struct {
	View  txn.View
	Plan  *plan.Plan
	Stats []NodeStats // filled in if not nil, one per node
	Temp  *Temp       // where to put rows that do not fit in memory
	// Canceled, if set, is polled; a true result ends the query.
	Canceled func() bool

	env  *plan.Env
	subs map[plan.Node]*subState
	tick int
}

// Start prepares to run a plan. Now is the start of the transaction in
// microseconds.
func (c *Context) Start(now int64) {
	c.env = &plan.Env{Outer: make([]sql.Datum, c.Plan.Slots), Now: now, Subquery: c.subquery}
	c.subs = map[plan.Node]*subState{}
}

// poll returns an error if the query was canceled.
func (c *Context) poll() error {
	if c.tick++; c.tick&255 == 0 && c.Canceled != nil && c.Canceled() {
		return pgerr.New(pgerr.QueryCanceled, "canceling statement due to user request")
	}
	return nil
}

// build makes the operator for a node.
func (c *Context) build(n plan.Node) operator {
	var op operator
	switch n := n.(type) {
	case *plan.SeqScan:
		op = newSeqScan(c, n)
	case *plan.ValuesScan:
		op = newValues(c, n)
	case *plan.SeriesScan:
		op = newSeries(c, n)
	case *plan.Filter:
		op = &filter{c: c, in: c.build(n.In), cond: plan.Compile(n.Cond, layout(n.In))}
	case *plan.Project:
		op = newProject(c, n)
	case *plan.IndexScan:
		op = newIndexScan(c, n)
	case *plan.HashJoin:
		op = newHashJoin(c, n)
	case *plan.MergeJoin:
		op = newMergeJoin(c, n)
	case *plan.NestLoop:
		op = newNestLoop(c, n)
	case *plan.Sort:
		op = newSort(c, n)
	case *plan.HashAgg:
		op = newHashAgg(c, n)
	case *plan.Limit:
		op = newLimit(c, n)
	case *plan.Materialize:
		op = &materialize{c: c, in: c.build(n.In)}
	}
	if c.Stats != nil {
		op = &measured{op, &c.Stats[n.Base().Num]}
	}
	return op
}

func layout(n plan.Node) plan.Layout { return plan.LayoutOf(n.Base().Cols) }

// note records how an operator did its work.
func (c *Context) note(n plan.Node, s string) {
	if c.Stats != nil {
		c.Stats[n.Base().Num].Note = s
	}
}

// measured counts rows and time of an operator.
type measured struct {
	operator
	st *NodeStats
}

func (m *measured) Open() error {
	start := time.Now()
	err := m.operator.Open()
	m.st.Time += time.Since(start)
	m.st.Loops++
	return err
}

func (m *measured) Next() (Row, error) {
	start := time.Now()
	r, err := m.operator.Next()
	m.st.Time += time.Since(start)
	if r != nil {
		m.st.Rows++
	}
	return r, err
}

// subState is a subquery in one execution.
type subState struct {
	op operator
	// A subquery that uses nothing from outside is run only once.
	done   bool
	value  sql.Datum       // for "scalar" and "exists"
	set    map[string]bool // for "in"
	null   bool            // the set also contains NULL
	float  bool            // compare as floats
	keyBuf []byte
}

func (c *Context) subquery(_ *plan.Env, s *plan.Subquery, x sql.Datum) (sql.Datum, error) {
	st := c.subs[s.Plan]
	if st == nil {
		st = &subState{op: c.build(s.Plan)}
		if s.Kind == "in" {
			st.float = s.X.Type() == sql.Float8 || s.Query.Items[0].X.Type() == sql.Float8
		}
		c.subs[s.Plan] = st
	}
	fixed := len(s.Outer) == 0
	if fixed && !st.done {
		if err := st.run(c, s); err != nil {
			return sql.Null, err
		}
		st.done = true
	}
	if s.Kind != "in" {
		if fixed {
			return st.value, nil
		}
		if err := st.run(c, s); err != nil {
			return sql.Null, err
		}
		return st.value, nil
	}
	if fixed {
		if len(st.set) == 0 && !st.null {
			return sql.NewBool(false), nil
		}
		if x.IsNull() {
			return sql.Null, nil
		}
		if st.float {
			x = toFloat(x)
		}
		st.keyBuf = appendHashKey(st.keyBuf[:0], x)
		if st.set[string(st.keyBuf)] {
			return sql.NewBool(true), nil
		}
		if st.null {
			return sql.Null, nil
		}
		return sql.NewBool(false), nil
	}
	// Correlated IN: compare with one row after the other.
	defer st.op.Close()
	if err := st.op.Open(); err != nil {
		return sql.Null, err
	}
	null := false
	for {
		r, err := st.op.Next()
		if err != nil {
			return sql.Null, err
		}
		if r == nil {
			break
		}
		if r[0].IsNull() || x.IsNull() {
			null = true
		} else if sql.Compare(x, r[0]) == 0 {
			return sql.NewBool(true), nil
		}
	}
	if null {
		return sql.Null, nil
	}
	return sql.NewBool(false), nil
}

// run executes a subquery and keeps its result.
func (st *subState) run(c *Context, s *plan.Subquery) error {
	defer st.op.Close()
	if err := st.op.Open(); err != nil {
		return err
	}
	r, err := st.op.Next()
	if err != nil {
		return err
	}
	switch s.Kind {
	case "exists":
		st.value = sql.NewBool(r != nil)
		return nil
	case "scalar":
		st.value = sql.Null
		if r == nil {
			return nil
		}
		st.value = r[0]
		if r, err = st.op.Next(); r != nil {
			err = pgerr.New(pgerr.CardinalityViolation, "more than one row returned by a subquery used as an expression")
		}
		return err
	}
	st.set = map[string]bool{}
	for ; r != nil && err == nil; r, err = st.op.Next() {
		if r[0].IsNull() {
			st.null = true
			continue
		}
		v := r[0]
		if st.float {
			v = toFloat(v)
		}
		st.keyBuf = appendHashKey(st.keyBuf[:0], v)
		st.set[string(st.keyBuf)] = true
	}
	return err
}

func copyRow(r Row) Row { return append(make(Row, 0, len(r)), r...) }
