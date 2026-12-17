package exec

import (
	"fmt"

	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/plan"
	"github.com/HemangDulange/latchdb/internal/sql"
)

// Cursor hands out the result of a statement row by row.
type Cursor struct {
	c        *Context
	op       operator
	opened   bool
	finished bool
	affected int64 // rows changed, or returned by a SELECT
	write    func() (Row, error)
}

// Run starts a statement. Nothing happens before the first call of Next.
func (c *Context) Run() *Cursor {
	cur := &Cursor{c: c, op: c.build(c.Plan.Root)}
	if c.Plan.Kind != "" {
		cur.write = cur.writer()
	}
	return cur
}

// Next returns the next row, or nil at the end. The row is valid until the next
// call. A statement that changes rows without RETURNING does all its work in the
// first call.
func (cur *Cursor) Next() (Row, error) {
	if cur.finished {
		return nil, nil
	}
	r, err := cur.next()
	if r == nil || err != nil {
		cur.finished = true
		cur.op.Close()
	}
	return r, err
}

func (cur *Cursor) next() (Row, error) {
	if !cur.opened {
		cur.opened = true
		if err := cur.op.Open(); err != nil {
			return nil, err
		}
	}
	if cur.write == nil {
		r, err := cur.op.Next()
		if r != nil {
			cur.affected++
		}
		return r, err
	}
	for {
		r, err := cur.write()
		if err != nil || r == nil || len(cur.c.Plan.Returning) > 0 {
			return r, err
		}
	}
}

// Close ends the statement early.
func (cur *Cursor) Close() {
	if !cur.finished {
		cur.finished = true
		cur.op.Close()
	}
}

// Affected returns the number of rows changed or returned so far.
func (cur *Cursor) Affected() int64 { return cur.affected }

// Tag returns the command tag that clients expect.
func (cur *Cursor) Tag() string {
	switch cur.c.Plan.Kind {
	case "insert":
		return fmt.Sprintf("INSERT 0 %d", cur.affected)
	case "update":
		return fmt.Sprintf("UPDATE %d", cur.affected)
	case "delete":
		return fmt.Sprintf("DELETE %d", cur.affected)
	}
	return fmt.Sprintf("SELECT %d", cur.affected)
}

// writer returns a function that changes one row and returns the RETURNING
// list for it, or nil at the end.
func (cur *Cursor) writer() func() (Row, error) {
	c, p := cur.c, cur.c.Plan
	t := p.Table
	in := layout(p.Root)
	var exprs, returning []plan.Eval
	for _, e := range p.Row {
		exprs = append(exprs, plan.Compile(e, in))
	}
	out := plan.LayoutOf(p.NewCols)
	for _, it := range p.Returning {
		returning = append(returning, plan.Compile(it.X, out))
	}
	row := make(Row, len(t.Columns))
	old := make(Row, len(p.Old))
	result := make(Row, len(returning))
	var buf []byte
	change := func(r Row) (bool, error) {
		for i, e := range exprs {
			var err error
			if row[i], err = e(c.env, r); err != nil {
				return false, err
			}
			if p.Kind != "delete" && row[i].IsNull() && t.Columns[i].NotNull {
				return false, pgerr.New(pgerr.NotNullViolation, "null value in column %q of relation %q violates not-null constraint",
					t.Columns[i].Name, t.Name)
			}
		}
		for i, id := range p.Old {
			old[i] = r[in[id]]
		}
		v := c.View
		switch p.Kind {
		case "insert":
			buf = t.EncodeRow(buf[:0], row)
			_, err := v.Insert(t.Store, buf, t.Keys(row))
			return true, describeDuplicate(err, p, row)
		case "update":
			buf = t.EncodeRow(buf[:0], row)
			_, ok, err := v.Update(t.Store, datumRID(r[in[p.RowID]]), t.Keys(old), buf, t.Keys(row))
			return ok, describeDuplicate(err, p, row)
		}
		return v.Delete(t.Store, datumRID(r[in[p.RowID]]), t.Keys(old))
	}
	return func() (Row, error) {
		for {
			r, err := cur.op.Next()
			if r == nil || err != nil {
				return nil, err
			}
			ok, err := change(r)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			cur.affected++
			for i, e := range returning {
				if result[i], err = e(c.env, row); err != nil {
					return nil, err
				}
			}
			return result, nil
		}
	}
}

// describeDuplicate names the key in a uniqueness error.
func describeDuplicate(err error, p *plan.Plan, row Row) error {
	if pgerr.CodeOf(err) != pgerr.UniqueViolation {
		return err
	}
	for _, ix := range p.Table.Indexes {
		if err.Error() == pgerr.New(pgerr.UniqueViolation, "duplicate key value violates unique constraint %q", ix.Name).Error() {
			names, vals := "", ""
			for i, c := range ix.Columns {
				if i > 0 {
					names, vals = names+", ", vals+", "
				}
				names += p.Table.Columns[c.Pos].Name
				vals += row[c.Pos].String()
			}
			return pgerr.From(err).WithDetail("Key (%s)=(%s) already exists.", names, vals)
		}
	}
	return err
}

// EvalConst computes an expression that uses no columns.
func EvalConst(e plan.Expr, now int64) (sql.Datum, error) {
	return plan.Compile(e, nil)(&plan.Env{Now: now}, nil)
}
