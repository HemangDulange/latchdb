package plan

import (
	"github.com/HemangDulange/latchdb/internal/catalog"
	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/sql"
)

// Bind resolves a SELECT, INSERT, UPDATE or DELETE.
func (b *Binder) Bind(st sql.Statement) (*Bound, error) {
	var out *Bound
	var err error
	switch st := st.(type) {
	case *sql.Select:
		out = &Bound{}
		if out.Query, err = b.query(&scope{outer: map[ColID]Col{}}, st); err == nil {
			for _, it := range out.Query.Items[:out.Query.Visible] {
				out.Cols = append(out.Cols, Column{it.Name, it.X.Type()})
			}
		}
	case *sql.Insert:
		out, err = b.insert(st)
	case *sql.Update:
		out, err = b.update(st)
	case *sql.Delete:
		out, err = b.delete(st)
	default:
		return nil, pgerr.New(pgerr.FeatureNotSupported, "%T cannot be planned", st)
	}
	if err != nil {
		return nil, err
	}
	for i, t := range b.params { // never used in a way that shows their type
		if t == sql.Unknown {
			b.params[i] = sql.Text
		}
	}
	out.Params = b.params
	out.NumIDs = int(b.next)
	return out, nil
}

// BindDefault resolves the default expression of a column.
func (b *Binder) BindDefault(x sql.Expr, t sql.Type, column string) (Expr, error) {
	s := &scope{clause: "DEFAULT expressions", outer: map[ColID]Col{}}
	e, err := b.expr(s, x)
	if err != nil {
		if pgerr.CodeOf(err) == pgerr.UndefinedColumn {
			return nil, pgerr.At(x.Pos(), pgerr.FeatureNotSupported, "cannot use column reference in DEFAULT expression")
		}
		return nil, err
	}
	if hasSubquery(e) {
		return nil, pgerr.At(x.Pos(), pgerr.FeatureNotSupported, "cannot use subquery in DEFAULT expression")
	}
	return b.assign(e, t, column, x.Pos())
}

// assign converts a value for storing it in a column. Only conversions between
// numbers happen by themselves, besides those of untyped literals.
func (b *Binder) assign(e Expr, t sql.Type, column string, pos int) (Expr, error) {
	from := e.Type()
	if from != t && from != sql.Unknown && !(from.IsNumber() && t.IsNumber()) && t != sql.Text {
		if column == "" {
			return nil, pgerr.At(pos, pgerr.DatatypeMismatch, "column is of type %v but expression is of type %v", t, from).
				WithHint("You will need to rewrite or cast the expression.")
		}
		return nil, pgerr.At(pos, pgerr.DatatypeMismatch, "column %q is of type %v but expression is of type %v", column, t, from).
			WithHint("You will need to rewrite or cast the expression.")
	}
	return b.coerce(e, t, pos)
}

func (b *Binder) target(n sql.Name) (*catalog.Table, error) {
	t, err := b.Lookup(n)
	if err != nil {
		return nil, err
	}
	if t.System {
		return nil, pgerr.At(n.Pos(), "42501", "permission denied: %q is a system table", t.Name)
	}
	return t, nil
}

func noColumn(n sql.Name, t *catalog.Table) error {
	return pgerr.At(n.Pos(), pgerr.UndefinedColumn, "column %q of relation %q does not exist", n.Text, t.Name)
}

// defaults returns what each column gets if no value is given.
func (b *Binder) defaults(t *catalog.Table) ([]Expr, error) {
	out := make([]Expr, len(t.Columns))
	for i, c := range t.Columns {
		if c.Default == "" {
			out[i] = &Const{sql.Null, c.Type}
			continue
		}
		x, err := sql.ParseExpr(c.Default)
		if err != nil {
			return nil, err
		}
		if out[i], err = b.BindDefault(x, c.Type, c.Name); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (b *Binder) insert(st *sql.Insert) (*Bound, error) {
	t, err := b.target(st.Table)
	if err != nil {
		return nil, err
	}
	defaults, err := b.defaults(t)
	if err != nil {
		return nil, err
	}
	out := &Bound{Kind: "insert", Table: t, Row: append([]Expr(nil), defaults...)}
	var target []int // table column of each value
	if st.Columns == nil {
		for i := range t.Columns {
			target = append(target, i)
		}
	}
	seen := map[int]bool{}
	for _, n := range st.Columns {
		i := t.Column(n.Text)
		if i < 0 {
			return nil, noColumn(n, t)
		}
		if seen[i] {
			return nil, pgerr.At(n.Pos(), pgerr.DuplicateColumn, "column %q specified more than once", n.Text)
		}
		seen[i] = true
		target = append(target, i)
	}
	s := &scope{outer: map[ColID]Col{}}
	width := 0
	switch {
	case st.DefaultValues:
		out.Query = &Query{}
	case st.Query.Values != nil && st.Query.OrderBy == nil && st.Query.Limit == nil && st.Query.Offset == nil:
		// The target columns give the values their types.
		var want []sql.Type
		var defs []Expr
		for _, i := range target {
			want = append(want, t.Columns[i].Type)
			defs = append(defs, defaults[i])
		}
		v, cols, err := b.values(s, st.Query, defs, want...)
		if err != nil {
			return nil, err
		}
		width = len(cols)
		out.Query = &Query{From: v, Visible: width}
		for i, c := range cols {
			id := b.newID()
			out.Query.Items = append(out.Query.Items, Item{&Col{ID: c.id, T: c.t, Name: c.name}, id, c.name})
			if i < len(target) {
				out.Row[target[i]] = &Col{ID: id, T: c.t, Name: c.name}
			}
		}
	default:
		if out.Query, err = b.query(s, st.Query); err != nil {
			return nil, err
		}
		width = out.Query.Visible
		for i, it := range out.Query.Items[:width] {
			if i >= len(target) {
				break
			}
			c := t.Columns[target[i]]
			pos := st.Query.Pos()
			if i < len(st.Query.Items) && st.Query.Items[i].X != nil {
				pos = st.Query.Items[i].X.Pos()
			}
			e, err := b.assign(&Col{ID: it.ID, T: it.X.Type(), Name: it.Name}, c.Type, c.Name, pos)
			if err != nil {
				return nil, err
			}
			out.Row[target[i]] = e
		}
	}
	if width > len(target) {
		return nil, pgerr.At(st.Query.Pos(), pgerr.SyntaxError, "INSERT has more expressions than target columns")
	}
	if width < len(target) && st.Columns != nil {
		return nil, pgerr.At(st.Columns[width].Pos(), pgerr.SyntaxError, "INSERT has more target columns than expressions")
	}
	return out, b.returning(out, t, t.Name, st.Returning)
}

// returning binds a RETURNING list. It sees the new row, or the old one for
// DELETE.
func (b *Binder) returning(out *Bound, t *catalog.Table, alias string, list []sql.SelectItem) error {
	r, cols := b.rel(t, alias)
	out.NewCols = r.Cols
	s := &scope{cols: cols, outer: map[ColID]Col{}, clause: "RETURNING"}
	items, err := b.items(s, list)
	if err != nil {
		return err
	}
	out.Returning = items
	for _, it := range items {
		if hasSubquery(it.X) {
			return pgerr.New(pgerr.FeatureNotSupported, "subqueries in RETURNING are not supported")
		}
		out.Cols = append(out.Cols, Column{it.Name, it.X.Type()})
	}
	return nil
}

// affected builds the query that finds the rows to change. Its output is the
// whole old row and its address.
func (b *Binder) affected(out *Bound, n sql.Name, alias string, where sql.Expr) (*scope, error) {
	t, err := b.target(n)
	if err != nil {
		return nil, err
	}
	if alias == "" {
		alias = t.Name
	}
	r, cols := b.rel(t, alias)
	r.RowID = b.newID()
	s := &scope{cols: cols, outer: map[ColID]Col{}, clause: "WHERE"}
	out.Table, out.RowID = t, r.RowID
	out.Query = &Query{From: r}
	if where != nil {
		e, err := b.boolean(s, where, "WHERE")
		if err != nil {
			return nil, err
		}
		out.Query.Where = conjuncts(e)
	}
	for _, c := range cols {
		out.Query.Items = append(out.Query.Items, Item{&Col{ID: c.id, T: c.t, Name: c.name}, c.id, c.name})
		out.Old = append(out.Old, c.id)
	}
	out.Query.Items = append(out.Query.Items, Item{&Col{ID: r.RowID, T: sql.Int8, Name: "ctid"}, r.RowID, "ctid"})
	out.Query.Visible = len(out.Query.Items)
	return s, nil
}

func (b *Binder) update(st *sql.Update) (*Bound, error) {
	out := &Bound{Kind: "update"}
	s, err := b.affected(out, st.Table, st.Alias, st.Where)
	if err != nil {
		return nil, err
	}
	t := out.Table
	for i, c := range t.Columns {
		out.Row = append(out.Row, &Col{ID: out.Old[i], T: c.Type, Name: c.Name})
	}
	defaults, err := b.defaults(t)
	if err != nil {
		return nil, err
	}
	s.clause = "UPDATE"
	seen := map[int]bool{}
	for _, a := range st.Set {
		i := t.Column(a.Column.Text)
		if i < 0 {
			return nil, noColumn(a.Column, t)
		}
		if seen[i] {
			return nil, pgerr.At(a.Column.Pos(), pgerr.SyntaxError, "multiple assignments to same column %q", a.Column.Text)
		}
		seen[i] = true
		if a.Value == nil {
			out.Row[i] = defaults[i]
			continue
		}
		e, err := b.expr(s, a.Value)
		if err != nil {
			return nil, err
		}
		if e, err = b.assign(e, t.Columns[i].Type, a.Column.Text, a.Value.Pos()); err != nil {
			return nil, err
		}
		// A subquery is computed by the query, so that it is planned with it.
		if hasSubquery(e) {
			id := b.newID()
			out.Query.Items = append(out.Query.Items, Item{e, id, a.Column.Text})
			out.Query.Visible++
			e = &Col{ID: id, T: t.Columns[i].Type, Name: a.Column.Text}
		}
		out.Row[i] = e
	}
	alias := st.Alias
	if alias == "" {
		alias = t.Name
	}
	return out, b.returning(out, t, alias, st.Returning)
}

func (b *Binder) delete(st *sql.Delete) (*Bound, error) {
	out := &Bound{Kind: "delete"}
	if _, err := b.affected(out, st.Table, st.Alias, st.Where); err != nil {
		return nil, err
	}
	for i, c := range out.Table.Columns {
		out.Row = append(out.Row, &Col{ID: out.Old[i], T: c.Type, Name: c.Name})
	}
	alias := st.Alias
	if alias == "" {
		alias = out.Table.Name
	}
	return out, b.returning(out, out.Table, alias, st.Returning)
}
