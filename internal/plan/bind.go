package plan

import (
	"fmt"

	"github.com/HemangDulange/latchdb/internal/catalog"
	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/sql"
)

// Binder resolves the names and types of one statement.
type Binder struct {
	cat    *catalog.Catalog
	next   ColID
	params []sql.Type  // types known so far, Unknown if not
	vals   []sql.Datum // nil if the statement is only described
	// Lookup is called for each table before its definition is used. It lets the
	// session lock the table.
	Lookup func(name sql.Name) (*catalog.Table, error)
	depth  int
}

// NewBinder returns a binder. Params are types given by the client; values may
// be nil if the statement will not be run.
func NewBinder(cat *catalog.Catalog, params []sql.Type, values []sql.Datum) *Binder {
	b := &Binder{cat: cat, next: 1, params: append([]sql.Type(nil), params...), vals: values}
	b.Lookup = func(n sql.Name) (*catalog.Table, error) {
		if t := cat.Tables[n.Text]; t != nil {
			return t, nil
		}
		return nil, NoTable(n)
	}
	return b
}

// NoTable is the error for a table that does not exist.
func NoTable(n sql.Name) error {
	return pgerr.At(n.Pos(), pgerr.UndefinedTable, "relation %q does not exist", n.Text)
}

func (b *Binder) newID() ColID {
	b.next++
	return b.next - 1
}

// scopeCol is a column that can be named.
type scopeCol struct {
	table, name string
	id          ColID
	t           sql.Type
	hidden      bool // not part of *
	merged      bool // the right-hand column of a USING join, reachable only with its table
}

// scope is the set of names visible in a query. Names that are not found are
// looked up in the enclosing query.
type scope struct {
	parent *scope
	cols   []scopeCol
	outer  map[ColID]Col // columns taken from enclosing queries
	aggs   *[]*Agg       // where to collect aggregates; nil where they are not allowed
	inAgg  bool
	clause string // for error messages about aggregates
}

func (s *scope) find(table, name string) (*scopeCol, bool) {
	var found *scopeCol
	for i := range s.cols {
		c := &s.cols[i]
		if c.name != name || table != "" && c.table != table || table == "" && c.merged {
			continue
		}
		if found != nil {
			return nil, true
		}
		found = c
	}
	return found, false
}

func (s *scope) hasTable(table string) bool {
	for _, c := range s.cols {
		if c.table == table {
			return true
		}
	}
	return s.parent != nil && s.parent.hasTable(table)
}

func (s *scope) resolve(r *sql.ColumnRef) (Expr, error) {
	full := r.Column
	if r.Table != "" {
		full = r.Table + "." + r.Column
	}
	for at := s; at != nil; at = at.parent {
		c, ambiguous := at.find(r.Table, r.Column)
		if ambiguous {
			return nil, pgerr.At(r.Pos(), pgerr.AmbiguousColumn, "column reference %q is ambiguous", r.Column)
		}
		if c == nil {
			continue
		}
		name := c.name
		if c.table != "" {
			name = c.table + "." + c.name
		}
		col := Col{c.id, c.t, name, r.Pos()}
		for in := s; in != at; in = in.parent {
			in.outer[c.id] = col
		}
		return &col, nil
	}
	if r.Table != "" && !s.hasTable(r.Table) {
		return nil, pgerr.At(r.Pos(), pgerr.UndefinedTable, "missing FROM-clause entry for table %q", r.Table)
	}
	if r.Table != "" {
		return nil, pgerr.At(r.Pos(), pgerr.UndefinedColumn, "column %s does not exist", full)
	}
	return nil, pgerr.At(r.Pos(), pgerr.UndefinedColumn, "column %q does not exist", full)
}

// coerce gives an expression of unknown type the type t.
func (b *Binder) coerce(e Expr, t sql.Type, pos int) (Expr, error) {
	if p, ok := e.(*param); ok {
		if b.params[p.n-1] == sql.Unknown {
			b.params[p.n-1] = t
		}
		return b.cast(b.paramConst(p.n), t, pos)
	}
	if c, ok := e.(*Const); ok && c.T == sql.Unknown {
		if c.V.IsNull() {
			return &Const{sql.Null, t}, nil
		}
		v, err := sql.ParseText(c.V.Str(), t)
		if err != nil {
			pe := pgerr.From(err)
			pe.Position = pos
			return nil, pe
		}
		return &Const{v, t}, nil
	}
	return b.cast(e, t, pos)
}

func (b *Binder) cast(e Expr, t sql.Type, pos int) (Expr, error) {
	from := e.Type()
	if from == t {
		return e, nil
	}
	if !sql.CanCast(from, t) {
		return nil, pgerr.At(pos, "42846", "cannot cast type %v to %v", from, t)
	}
	return fold(&Cast{e, t}), nil
}

// param is a parameter whose type is not known yet.
type param struct{ n, pos int }

func (*param) Type() sql.Type { return sql.Unknown }

// paramConst returns the value of a parameter, or a NULL of its type if the
// statement is only described.
func (b *Binder) paramConst(n int) Expr {
	t := b.params[n-1]
	if n <= len(b.vals) {
		return &Const{b.vals[n-1], t}
	}
	return &Const{sql.Null, t}
}

// settle turns what is still unknown into text, as PostgreSQL does.
func (b *Binder) settle(e Expr, pos int) (Expr, error) {
	if e.Type() == sql.Unknown {
		return b.coerce(e, sql.Text, pos)
	}
	return e, nil
}

// fold computes an expression now if all its inputs are constant. One that
// fails is left alone: it may never be reached.
func fold(e Expr) Expr {
	if f, ok := e.(*Func); ok && f.Def.Volatile {
		return e
	}
	if _, ok := e.(*Subquery); ok {
		return e
	}
	for _, c := range children(e) {
		if _, ok := (*c).(*Const); !ok {
			return e
		}
	}
	v, err := Compile(e, nil)(&Env{}, nil)
	if err != nil {
		return e
	}
	return &Const{v, e.Type()}
}

// unify finds the common type of several expressions, as for CASE or IN.
func (b *Binder) unify(what string, es []Expr, poss []int) (sql.Type, error) {
	t := sql.Unknown
	for i, e := range es {
		et := e.Type()
		switch {
		case et == sql.Unknown || et == t:
		case t == sql.Unknown:
			t = et
		case t.IsNumber() && et.IsNumber():
			t = max(t, et) // the number types are ordered by range
		default:
			return 0, pgerr.At(poss[i], pgerr.DatatypeMismatch, "%s types %v and %v cannot be matched", what, t, et)
		}
	}
	if t == sql.Unknown {
		t = sql.Text
	}
	for i := range es {
		var err error
		if es[i], err = b.coerce(es[i], t, poss[i]); err != nil {
			return 0, err
		}
	}
	return t, nil
}

func (b *Binder) boolean(s *scope, x sql.Expr, what string) (Expr, error) {
	e, err := b.expr(s, x)
	if err != nil {
		return nil, err
	}
	if e.Type() == sql.Unknown {
		return b.coerce(e, sql.Bool, x.Pos())
	}
	if e.Type() != sql.Bool {
		return nil, pgerr.At(x.Pos(), pgerr.DatatypeMismatch, "argument of %s must be type boolean, not type %v", what, e.Type())
	}
	return e, nil
}

func noOperator(pos int, l sql.Type, op string, r sql.Type) error {
	return pgerr.At(pos, pgerr.UndefinedFunction, "operator does not exist: %v %s %v", l, op, r).
		WithHint("No operator matches the given name and argument types. You might need to add explicit type casts.")
}

// comparable makes two expressions comparable with each other.
func (b *Binder) comparable(l, r Expr, lp, rp, pos int, op string) (Expr, Expr, error) {
	lt, rt := l.Type(), r.Type()
	var err error
	switch {
	case lt == sql.Unknown && rt == sql.Unknown:
		if l, err = b.coerce(l, sql.Text, lp); err == nil {
			r, err = b.coerce(r, sql.Text, rp)
		}
	case lt == sql.Unknown:
		l, err = b.coerce(l, rt, lp)
	case rt == sql.Unknown:
		r, err = b.coerce(r, lt, rp)
	case lt != rt && !(lt.IsNumber() && rt.IsNumber()):
		err = noOperator(pos, lt, op, rt)
	}
	return l, r, err
}

func (b *Binder) expr(s *scope, x sql.Expr) (Expr, error) {
	if b.depth++; b.depth > 2000 {
		return nil, pgerr.New(pgerr.StatementTooComplex, "statement is nested too deeply")
	}
	defer func() { b.depth-- }()
	switch x := x.(type) {
	case *sql.Literal:
		return &Const{x.Value, x.Value.Type()}, nil
	case *sql.ColumnRef:
		return s.resolve(x)
	case *sql.ParamRef:
		for len(b.params) < x.N {
			b.params = append(b.params, sql.Unknown)
		}
		if b.vals != nil && x.N > len(b.vals) {
			return nil, pgerr.At(x.Pos(), pgerr.UndefinedParameter, "there is no parameter $%d", x.N)
		}
		if b.params[x.N-1] == sql.Unknown {
			return &param{x.N, x.Pos()}, nil
		}
		return b.paramConst(x.N), nil
	case *sql.Unary:
		return b.unary(s, x)
	case *sql.Binary:
		return b.binary(s, x)
	case *sql.InList:
		return b.inList(s, x)
	case *sql.CaseExpr:
		return b.caseExpr(s, x)
	case *sql.CastExpr:
		e, err := b.expr(s, x.X)
		if err != nil {
			return nil, err
		}
		return b.coerce(e, x.Type, x.X.Pos())
	case *sql.FuncCall:
		return b.call(s, x)
	case *sql.SubqueryExpr:
		return b.subquery(s, x)
	}
	return nil, fmt.Errorf("plan: unexpected expression %T", x)
}

func (b *Binder) unary(s *scope, x *sql.Unary) (Expr, error) {
	switch x.Op {
	case "not":
		e, err := b.boolean(s, x.X, "NOT")
		if err != nil {
			return nil, err
		}
		return fold(&Not{e}), nil
	case "is true", "is false", "is unknown":
		e, err := b.boolean(s, x.X, "IS "+map[string]string{"is true": "TRUE", "is false": "FALSE", "is unknown": "UNKNOWN"}[x.Op])
		if err != nil {
			return nil, err
		}
		if x.Op == "is unknown" {
			return fold(&IsNull{e}), nil
		}
		return fold(&IsBool{e, x.Op == "is true"}), nil
	}
	e, err := b.expr(s, x.X)
	if err != nil {
		return nil, err
	}
	if x.Op == "is null" {
		if e, err = b.settle(e, x.X.Pos()); err != nil {
			return nil, err
		}
		return fold(&IsNull{e}), nil
	}
	if e.Type() == sql.Unknown {
		if e, err = b.coerce(e, sql.Float8, x.X.Pos()); err != nil {
			return nil, err
		}
	}
	if !e.Type().IsNumber() {
		return nil, pgerr.At(x.Pos(), pgerr.UndefinedFunction, "operator does not exist: %s %v", x.Op, e.Type())
	}
	if x.Op == "+" {
		return e, nil
	}
	return fold(&Neg{e}), nil
}

func (b *Binder) binary(s *scope, x *sql.Binary) (Expr, error) {
	if x.Op == "and" || x.Op == "or" {
		word := map[string]string{"and": "AND", "or": "OR"}[x.Op]
		l, err := b.boolean(s, x.X, word)
		if err != nil {
			return nil, err
		}
		r, err := b.boolean(s, x.Y, word)
		if err != nil {
			return nil, err
		}
		if x.Op == "and" {
			return fold(&And{l, r}), nil
		}
		return fold(&Or{l, r}), nil
	}
	l, err := b.expr(s, x.X)
	if err != nil {
		return nil, err
	}
	r, err := b.expr(s, x.Y)
	if err != nil {
		return nil, err
	}
	lp, rp := x.X.Pos(), x.Y.Pos()
	switch x.Op {
	case "=", "<>", "<", "<=", ">", ">=", "is distinct from":
		l, r, err = b.comparable(l, r, lp, rp, x.Pos(), map[bool]string{true: "=", false: x.Op}[x.Op == "is distinct from"])
		if err != nil {
			return nil, err
		}
		if x.Op == "is distinct from" {
			return fold(&Distinct{l, r}), nil
		}
		return fold(&Cmp{x.Op, l, r}), nil
	case "like", "ilike":
		op := map[string]string{"like": "~~", "ilike": "~~*"}[x.Op]
		for _, e := range []Expr{l, r} {
			if t := e.Type(); t != sql.Unknown && t != sql.Text {
				return nil, noOperator(x.Pos(), l.Type(), op, r.Type())
			}
		}
		if l, err = b.settle(l, lp); err != nil {
			return nil, err
		}
		if r, err = b.settle(r, rp); err != nil {
			return nil, err
		}
		return fold(&Like{l, r, x.Op == "ilike"}), nil
	case "||":
		if l.Type() != sql.Text && r.Type() != sql.Text && l.Type() != sql.Unknown && r.Type() != sql.Unknown {
			return nil, noOperator(x.Pos(), l.Type(), "||", r.Type())
		}
		if l, err = b.coerce(l, sql.Text, lp); err != nil {
			return nil, err
		}
		if r, err = b.coerce(r, sql.Text, rp); err != nil {
			return nil, err
		}
		return fold(&Func{funcs["||"][0], []Expr{l, r}, sql.Text}), nil
	}
	// Arithmetic. An operand of unknown type takes the type of the other one.
	lt, rt := l.Type(), r.Type()
	if lt == sql.Unknown && rt == sql.Unknown {
		return nil, pgerr.At(x.Pos(), "42725", "operator is not unique: unknown %s unknown", x.Op).
			WithHint("Could not choose a best candidate operator. You might need to add explicit type casts.")
	}
	if lt == sql.Unknown {
		if l, err = b.coerce(l, rt, lp); err != nil {
			return nil, err
		}
		lt = rt
	}
	if rt == sql.Unknown {
		if r, err = b.coerce(r, lt, rp); err != nil {
			return nil, err
		}
		rt = lt
	}
	if !lt.IsNumber() || !rt.IsNumber() || x.Op == "%" && (lt == sql.Float8 || rt == sql.Float8) {
		return nil, noOperator(x.Pos(), lt, x.Op, rt)
	}
	return fold(&Arith{x.Op[0], max(lt, rt), l, r}), nil
}

func (b *Binder) inList(s *scope, x *sql.InList) (Expr, error) {
	es, poss := []Expr{nil}, []int{x.X.Pos()}
	e, err := b.expr(s, x.X)
	if err != nil {
		return nil, err
	}
	es[0] = e
	for _, v := range x.List {
		if e, err = b.expr(s, v); err != nil {
			return nil, err
		}
		es, poss = append(es, e), append(poss, v.Pos())
	}
	// Like PostgreSQL, treat the list as comparisons: a type that cannot be
	// compared with X is a missing operator.
	for i, v := range es[1:] {
		lt, rt := es[0].Type(), v.Type()
		if lt != sql.Unknown && rt != sql.Unknown && lt != rt && !(lt.IsNumber() && rt.IsNumber()) {
			return nil, noOperator(poss[i+1], lt, "=", rt)
		}
	}
	if _, err := b.unify("IN", es, poss); err != nil {
		return nil, err
	}
	return fold(&In{es[0], es[1:]}), nil
}

func (b *Binder) caseExpr(s *scope, x *sql.CaseExpr) (Expr, error) {
	c := &Case{}
	var results []Expr
	var poss []int
	for _, w := range x.Whens {
		var cond Expr
		var err error
		if x.Operand != nil {
			cond, err = b.binary(s, &sql.Binary{At: sql.At(w.Cond.Pos()), Op: "=", X: x.Operand, Y: w.Cond})
		} else {
			cond, err = b.boolean(s, w.Cond, "CASE/WHEN")
		}
		if err != nil {
			return nil, err
		}
		r, err := b.expr(s, w.Result)
		if err != nil {
			return nil, err
		}
		c.Whens = append(c.Whens, CaseWhen{cond, nil})
		results, poss = append(results, r), append(poss, w.Result.Pos())
	}
	if x.Else != nil {
		r, err := b.expr(s, x.Else)
		if err != nil {
			return nil, err
		}
		results, poss = append(results, r), append(poss, x.Else.Pos())
	}
	t, err := b.unify("CASE", results, poss)
	if err != nil {
		return nil, err
	}
	c.T = t
	for i := range c.Whens {
		c.Whens[i].Result = results[i]
	}
	if x.Else != nil {
		c.Else = results[len(results)-1]
	}
	return fold(c), nil
}

func isAggregate(name string) bool {
	switch name {
	case "count", "sum", "avg", "min", "max":
		return true
	}
	return false
}

func (b *Binder) call(s *scope, x *sql.FuncCall) (Expr, error) {
	if isAggregate(x.Name) {
		return b.aggregate(s, x)
	}
	var args []Expr
	var poss []int
	for _, a := range x.Args {
		e, err := b.expr(s, a)
		if err != nil {
			return nil, err
		}
		args, poss = append(args, e), append(poss, a.Pos())
	}
	noFunc := func() error {
		sig := ""
		for i, a := range args {
			if i > 0 {
				sig += ", "
			}
			sig += a.Type().String()
		}
		return pgerr.At(x.Pos(), pgerr.UndefinedFunction, "function %s(%s) does not exist", x.Name, sig).
			WithHint("No function matches the given name and argument types. You might need to add explicit type casts.")
	}
	defs := funcs[x.Name]
	if x.Star || x.Distinct || x.Name == "||" || len(defs) == 0 {
		return nil, noFunc()
	}
	if d := defs[0]; d.Lazy != nil {
		if len(args) < d.min || d.max > 0 && len(args) > d.max {
			return nil, noFunc()
		}
		t, err := b.unify(x.Name, args, poss)
		if err != nil {
			return nil, err
		}
		return fold(&Func{d, args, t}), nil
	}
	// Take the first definition that the arguments fit without loss.
	for _, d := range defs {
		if len(args) > len(d.Args) || len(args) < len(d.Args)-d.Optional {
			continue
		}
		ok := true
		for i, a := range args {
			at := a.Type()
			ok = ok && (at == sql.Unknown || at == d.Args[i] || at.IsNumber() && d.Args[i].IsNumber() && at < d.Args[i])
		}
		if !ok {
			continue
		}
		for i := range args {
			var err error
			if args[i], err = b.coerce(args[i], d.Args[i], poss[i]); err != nil {
				return nil, err
			}
		}
		return fold(&Func{d, args, d.Result}), nil
	}
	return nil, noFunc()
}

func (b *Binder) aggregate(s *scope, x *sql.FuncCall) (Expr, error) {
	if s.inAgg {
		return nil, pgerr.At(x.Pos(), pgerr.GroupingError, "aggregate function calls cannot be nested")
	}
	if s.aggs == nil {
		return nil, pgerr.At(x.Pos(), pgerr.GroupingError, "aggregate functions are not allowed in %s", s.clause)
	}
	a := &Agg{Func: x.Name, Distinct: x.Distinct, ID: b.newID(), T: sql.Int8}
	if x.Star {
		if x.Name != "count" {
			return nil, pgerr.At(x.Pos(), pgerr.UndefinedFunction, "function %s(*) does not exist", x.Name)
		}
	} else {
		if len(x.Args) != 1 {
			return nil, pgerr.At(x.Pos(), pgerr.UndefinedFunction, "function %s with %d arguments does not exist", x.Name, len(x.Args))
		}
		s.inAgg = true
		arg, err := b.expr(s, x.Args[0])
		s.inAgg = false
		if err != nil {
			return nil, err
		}
		if arg, err = b.settle(arg, x.Args[0].Pos()); err != nil {
			return nil, err
		}
		a.Arg = arg
		t := arg.Type()
		switch x.Name {
		case "sum", "avg":
			if !t.IsNumber() {
				return nil, pgerr.At(x.Pos(), pgerr.UndefinedFunction, "function %s(%v) does not exist", x.Name, t)
			}
			a.T = sql.Float8
			if x.Name == "sum" && t.IsInt() {
				a.T = sql.Int8
			}
		case "min", "max":
			if t == sql.Bool {
				return nil, pgerr.At(x.Pos(), pgerr.UndefinedFunction, "function %s(%v) does not exist", x.Name, t)
			}
			a.T = t
			a.Distinct = false // makes no difference
		}
	}
	for _, have := range *s.aggs { // compute the same aggregate only once
		if have.describe(true) == a.describe(true) {
			return &aggRef{have}, nil
		}
	}
	*s.aggs = append(*s.aggs, a)
	return &aggRef{a}, nil
}

func (b *Binder) subquery(s *scope, x *sql.SubqueryExpr) (Expr, error) {
	out := &Subquery{Kind: x.Kind, T: sql.Bool}
	inner := &scope{parent: s, outer: map[ColID]Col{}}
	q, err := b.query(inner, x.Query)
	if err != nil {
		return nil, err
	}
	out.Query = q
	if x.Kind != "exists" && q.Visible != 1 {
		what := "subquery must return only one column"
		if x.Kind == "in" {
			what = "subquery has too many columns"
		}
		return nil, pgerr.At(x.Query.Pos(), pgerr.SyntaxError, "%s", what)
	}
	switch x.Kind {
	case "scalar":
		out.T = q.Items[0].X.Type()
	case "in":
		l, err := b.expr(s, x.X)
		if err != nil {
			return nil, err
		}
		// Only the left side can still be of unknown type.
		r := &Col{ID: q.Items[0].ID, T: q.Items[0].X.Type()}
		if l, _, err = b.comparable(l, r, x.X.Pos(), x.Query.Pos(), x.Pos(), "="); err != nil {
			return nil, err
		}
		out.X = l
	}
	for _, c := range inner.outer {
		out.Outer = append(out.Outer, c)
	}
	return out, nil
}

// --- FROM ---

func (b *Binder) source(parent *scope, t sql.TableRef) (Source, []scopeCol, error) {
	switch t := t.(type) {
	case *sql.TableName:
		tab, err := b.Lookup(t.Name)
		if err != nil {
			return nil, nil, err
		}
		alias := t.Alias
		if alias == "" {
			alias = tab.Name
		}
		r, cols := b.rel(tab, alias)
		return r, cols, nil
	case *sql.Derived:
		// Other FROM items are not visible inside, only enclosing queries are.
		inner := &scope{parent: parent.parent, outer: parent.outer}
		if inner.outer == nil {
			inner.outer = map[ColID]Col{}
		}
		q, err := b.query(inner, t.Query)
		if err != nil {
			return nil, nil, err
		}
		if len(t.Columns) > q.Visible {
			return nil, nil, pgerr.At(t.Pos(), pgerr.InvalidColumnReference, "table %q has %d columns available but %d columns specified", t.Alias, q.Visible, len(t.Columns))
		}
		var cols []scopeCol
		for i, it := range q.Items[:q.Visible] {
			name := it.Name
			if i < len(t.Columns) {
				name = t.Columns[i]
			}
			cols = append(cols, scopeCol{table: t.Alias, name: name, id: it.ID, t: it.X.Type()})
		}
		return &SubSource{t.Alias, q}, cols, nil
	case *sql.FuncTable:
		return b.series(parent, t)
	case *sql.Join:
		return b.join(parent, t)
	}
	return nil, nil, fmt.Errorf("plan: unexpected FROM item %T", t)
}

func (b *Binder) rel(tab *catalog.Table, alias string) (*Rel, []scopeCol) {
	r := &Rel{Table: tab, Alias: alias}
	var cols []scopeCol
	for _, c := range tab.Columns {
		id := b.newID()
		r.Cols = append(r.Cols, id)
		cols = append(cols, scopeCol{table: alias, name: c.Name, id: id, t: c.Type})
	}
	return r, cols
}

func (b *Binder) series(parent *scope, t *sql.FuncTable) (Source, []scopeCol, error) {
	if t.Func.Name != "generate_series" || len(t.Func.Args) < 2 || len(t.Func.Args) > 3 {
		return nil, nil, pgerr.At(t.Pos(), pgerr.UndefinedFunction, "table function %s with %d arguments does not exist", t.Func.Name, len(t.Func.Args))
	}
	s := &scope{parent: parent.parent, outer: parent.outer, clause: "functions in FROM"}
	var args []Expr
	var poss []int
	for _, a := range t.Func.Args {
		e, err := b.expr(s, a)
		if err != nil {
			return nil, nil, err
		}
		args, poss = append(args, e), append(poss, a.Pos())
	}
	typ, err := b.unify("generate_series", args, poss)
	if err != nil {
		return nil, nil, err
	}
	if !typ.IsInt() {
		return nil, nil, pgerr.At(t.Pos(), pgerr.UndefinedFunction, "function generate_series(%v, %v) does not exist", typ, typ)
	}
	out := &Series{From: args[0], To: args[1], Step: &Const{sql.NewInt(typ, 1), typ}, Col: b.newID(), T: typ, Alias: t.Alias}
	if len(args) == 3 {
		out.Step = args[2]
	}
	name := t.Alias
	if len(t.Columns) > 0 {
		name = t.Columns[0]
	}
	return out, []scopeCol{{table: t.Alias, name: name, id: out.Col, t: typ}}, nil
}

func duplicateAlias(cols, more []scopeCol, pos int) error {
	have := map[string]bool{}
	for _, c := range cols {
		have[c.table] = true
	}
	for _, c := range more {
		if have[c.table] {
			return pgerr.At(pos, pgerr.DuplicateAlias, "table name %q specified more than once", c.table)
		}
	}
	return nil
}

func (b *Binder) join(parent *scope, t *sql.Join) (Source, []scopeCol, error) {
	l, lc, err := b.source(parent, t.Left)
	if err != nil {
		return nil, nil, err
	}
	r, rc, err := b.source(parent, t.Right)
	if err != nil {
		return nil, nil, err
	}
	if err := duplicateAlias(lc, rc, t.Right.Pos()); err != nil {
		return nil, nil, err
	}
	j := &JoinSource{Left: l, Right: r, Outer: t.Kind == "left"}
	cols := append(append([]scopeCol(nil), lc...), rc...)
	for _, n := range t.Using {
		find := func(cols []scopeCol, side string) (*scopeCol, error) {
			c, ambiguous := (&scope{cols: cols}).find("", n.Text)
			if ambiguous {
				return nil, pgerr.At(n.Pos(), pgerr.AmbiguousColumn, "common column name %q appears more than once in %s table", n.Text, side)
			}
			if c == nil {
				return nil, pgerr.At(n.Pos(), pgerr.UndefinedColumn, "column %q specified in USING clause does not exist in %s table", n.Text, side)
			}
			return c, nil
		}
		a, err := find(lc, "left")
		if err != nil {
			return nil, nil, err
		}
		c, err := find(rc, "right")
		if err != nil {
			return nil, nil, err
		}
		x, y, err := b.comparable(&Col{a.id, a.t, a.table + "." + a.name, n.Pos()}, &Col{c.id, c.t, c.table + "." + c.name, n.Pos()}, n.Pos(), n.Pos(), n.Pos(), "=")
		if err != nil {
			return nil, nil, err
		}
		j.On = append(j.On, &Cmp{"=", x, y})
		for i := range cols {
			if cols[i].id == c.id {
				cols[i].hidden, cols[i].merged = true, true
			}
		}
	}
	if t.On != nil {
		s := &scope{parent: parent.parent, cols: cols, outer: parent.outer, clause: "JOIN conditions"}
		on, err := b.boolean(s, t.On, "JOIN/ON")
		if err != nil {
			return nil, nil, err
		}
		j.On = append(j.On, conjuncts(on)...)
	}
	return j, cols, nil
}

// --- SELECT ---

// query binds a query. The scope is new, with only its parent set.
func (b *Binder) query(s *scope, q *sql.Select) (*Query, error) {
	if b.depth++; b.depth > 2000 {
		return nil, pgerr.New(pgerr.StatementTooComplex, "statement is nested too deeply")
	}
	defer func() { b.depth-- }()
	out := &Query{Distinct: q.Distinct}
	items := q.Items
	if q.Values != nil {
		vals, cols, err := b.values(s, q, nil)
		if err != nil {
			return nil, err
		}
		out.From, s.cols = vals, cols
		items = []sql.SelectItem{{At: q.At, Star: true}}
	}
	for _, t := range q.From {
		src, cols, err := b.source(s, t)
		if err != nil {
			return nil, err
		}
		if err := duplicateAlias(s.cols, cols, t.Pos()); err != nil {
			return nil, err
		}
		if out.From == nil {
			out.From = src
		} else {
			out.From = &JoinSource{Left: out.From, Right: src}
		}
		s.cols = append(s.cols, cols...)
	}
	if q.Where != nil {
		s.clause = "WHERE"
		e, err := b.boolean(s, q.Where, "WHERE")
		if err != nil {
			return nil, err
		}
		out.Where = conjuncts(e)
	}

	// Output columns and everything else that may contain aggregates.
	var aggs []*Agg
	s.aggs = &aggs
	list, err := b.items(s, items)
	if err != nil {
		return nil, err
	}
	out.Items, out.Visible = list, len(list)

	s.aggs, s.clause = nil, "GROUP BY"
	for _, g := range q.GroupBy {
		e, err := b.groupKey(s, g, out)
		if err != nil {
			return nil, err
		}
		it := Item{X: e, Name: Format(e)}
		if c, ok := e.(*Col); ok {
			it.ID = c.ID
		} else {
			it.ID = b.newID()
		}
		dup := false
		for _, have := range out.Groups {
			dup = dup || exprKey(have.X) == exprKey(e)
		}
		if !dup {
			out.Groups = append(out.Groups, it)
		}
	}
	s.aggs = &aggs
	if q.Having != nil {
		e, err := b.boolean(s, q.Having, "HAVING")
		if err != nil {
			return nil, err
		}
		out.Having = conjuncts(e)
	}
	for _, o := range q.OrderBy {
		if err := b.orderKey(s, o, out); err != nil {
			return nil, err
		}
	}
	s.aggs = nil
	out.Aggs = aggs
	if out.Grouped = len(q.GroupBy) > 0 || q.Having != nil || len(aggs) > 0; out.Grouped {
		if err := out.regroup(s); err != nil {
			return nil, err
		}
	}
	for _, l := range []struct {
		x    sql.Expr
		to   *Expr
		name string
	}{{q.Limit, &out.Limit, "LIMIT"}, {q.Offset, &out.Offset, "OFFSET"}} {
		if l.x == nil {
			continue
		}
		ls := &scope{parent: s.parent, outer: s.outer, clause: l.name}
		e, err := b.expr(ls, l.x)
		if err == nil && !e.Type().IsNumber() && e.Type() != sql.Unknown {
			err = pgerr.At(l.x.Pos(), pgerr.DatatypeMismatch, "argument of %s must be type bigint, not type %v", l.name, e.Type())
		}
		if err == nil {
			e, err = b.coerce(e, sql.Int8, l.x.Pos())
		}
		if err != nil {
			return nil, err
		}
		*l.to = e
	}
	return out, nil
}

// regroup replaces aggregates and grouping keys in everything that is computed
// after grouping by the columns that hold them. Other columns are errors.
func (q *Query) regroup(s *scope) error {
	keys := map[string]*Item{}
	for i := range q.Groups {
		keys[exprKey(q.Groups[i].X)] = &q.Groups[i]
	}
	own := map[ColID]bool{}
	for _, c := range s.cols {
		own[c.id] = true
	}
	var bad error
	fix := func(e Expr) Expr {
		return rewrite(e, func(e Expr) (Expr, bool) {
			if a, ok := e.(*aggRef); ok {
				return &Col{ID: a.agg.ID, T: a.agg.T, Name: a.agg.describe(false)}, true
			}
			if _, ok := e.(*Const); ok {
				return e, true
			}
			if g := keys[exprKey(e)]; g != nil {
				return &Col{ID: g.ID, T: g.X.Type(), Name: g.Name}, true
			}
			ungrouped := func(c *Col) {
				if own[c.ID] && bad == nil {
					bad = pgerr.At(c.Pos, pgerr.GroupingError, "column %q must appear in the GROUP BY clause or be used in an aggregate function", c.Name)
				}
			}
			switch x := e.(type) {
			case *Col:
				ungrouped(x)
				return e, true
			case *Subquery:
				for _, c := range x.Outer {
					if g := keys[fmt.Sprintf("#%d", c.ID)]; g == nil {
						ungrouped(&c)
					}
				}
			}
			return e, false
		})
	}
	for i := range q.Items {
		q.Items[i].X = fix(q.Items[i].X)
	}
	for i := range q.Having {
		q.Having[i] = fix(q.Having[i])
	}
	return bad
}

func itemName(it sql.SelectItem) string {
	if it.Alias != "" {
		return it.Alias
	}
	switch x := it.X.(type) {
	case *sql.ColumnRef:
		return x.Column
	case *sql.FuncCall:
		return x.Name
	case *sql.CastExpr:
		if n := itemName(sql.SelectItem{X: x.X}); n != "?column?" {
			return n
		}
		return map[sql.Type]string{sql.Int4: "int4", sql.Int8: "int8", sql.Float8: "float8", sql.Text: "text",
			sql.Bool: "bool", sql.Timestamp: "timestamp"}[x.Type]
	case *sql.CaseExpr:
		return "case"
	case *sql.SubqueryExpr:
		if x.Kind == "exists" {
			return "exists"
		}
		if x.Kind == "scalar" && len(x.Query.Items) == 1 {
			return itemName(x.Query.Items[0])
		}
	}
	return "?column?"
}

// items binds a select list, expanding stars.
func (b *Binder) items(s *scope, list []sql.SelectItem) ([]Item, error) {
	var out []Item
	for _, it := range list {
		if !it.Star {
			e, err := b.expr(s, it.X)
			if err != nil {
				return nil, err
			}
			if e, err = b.settle(e, it.X.Pos()); err != nil {
				return nil, err
			}
			out = append(out, Item{e, b.newID(), itemName(it)})
			continue
		}
		n := len(out)
		for _, c := range s.cols {
			if it.Table == "" && !c.hidden || it.Table != "" && c.table == it.Table {
				name := c.name
				if c.table != "" {
					name = c.table + "." + c.name
				}
				out = append(out, Item{&Col{c.id, c.t, name, it.Pos()}, b.newID(), c.name})
			}
		}
		if len(out) == n {
			if it.Table != "" {
				return nil, pgerr.At(it.Pos(), pgerr.UndefinedTable, "missing FROM-clause entry for table %q", it.Table)
			}
			if len(s.cols) == 0 {
				return nil, pgerr.At(it.Pos(), pgerr.SyntaxError, "SELECT * with no tables specified is not valid")
			}
		}
	}
	return out, nil
}

// ordinal interprets an integer literal in GROUP BY or ORDER BY as the number of
// an output column.
func ordinal(x sql.Expr, q *Query, clause string) (int, bool, error) {
	l, ok := x.(*sql.Literal)
	if !ok || !l.Value.Type().IsInt() {
		return 0, false, nil
	}
	n := l.Value.Int()
	if n < 1 || n > int64(q.Visible) {
		return 0, false, pgerr.At(x.Pos(), pgerr.InvalidColumnReference, "%s position %d is not in select list", clause, n)
	}
	return int(n) - 1, true, nil
}

func containsAgg(e Expr) bool {
	found := false
	walk(e, func(x Expr) {
		if _, ok := x.(*aggRef); ok {
			found = true
		}
	})
	return found
}

// groupKey binds a GROUP BY item: an input column if there is one by that name,
// otherwise the number or name of an output column, or any expression.
func (b *Binder) groupKey(s *scope, x sql.Expr, q *Query) (Expr, error) {
	i, ok, err := ordinal(x, q, "GROUP BY")
	if err != nil {
		return nil, err
	}
	if c, isCol := x.(*sql.ColumnRef); isCol && !ok && c.Table == "" {
		if in, ambiguous := s.find("", c.Column); in == nil && !ambiguous {
			for j, it := range q.Items[:q.Visible] {
				if it.Name == c.Column {
					i, ok = j, true
					break
				}
			}
		}
	}
	if ok {
		e := q.Items[i].X
		if containsAgg(e) {
			return nil, pgerr.At(x.Pos(), pgerr.GroupingError, "aggregate functions are not allowed in GROUP BY")
		}
		return e, nil
	}
	e, err := b.expr(s, x)
	if err != nil {
		return nil, err
	}
	return b.settle(e, x.Pos())
}

// orderKey binds an ORDER BY item: the number or name of an output column, or
// any expression over the input, for which a hidden output column is added.
func (b *Binder) orderKey(s *scope, o sql.OrderItem, q *Query) error {
	add := func(it Item) {
		q.Order = append(q.Order, SortKey{it.ID, o.Desc, o.NullsFirst, Format(it.X)})
	}
	i, ok, err := ordinal(o.X, q, "ORDER BY")
	if err != nil {
		return err
	}
	if ok {
		add(q.Items[i])
		return nil
	}
	if c, isCol := o.X.(*sql.ColumnRef); isCol && c.Table == "" {
		var found *Item
		for j := range q.Items[:q.Visible] {
			it := &q.Items[j]
			if it.Name != c.Column {
				continue
			}
			if found != nil && exprKey(found.X) != exprKey(it.X) {
				return pgerr.At(o.X.Pos(), pgerr.AmbiguousColumn, "ORDER BY %q is ambiguous", c.Column)
			}
			if found == nil {
				found = it
			}
		}
		if found != nil {
			add(*found)
			return nil
		}
	}
	e, err := b.expr(s, o.X)
	if err != nil {
		return err
	}
	if e, err = b.settle(e, o.X.Pos()); err != nil {
		return err
	}
	for _, it := range q.Items {
		if exprKey(it.X) == exprKey(e) {
			add(it)
			return nil
		}
	}
	if q.Distinct {
		return pgerr.At(o.X.Pos(), pgerr.InvalidColumnReference, "for SELECT DISTINCT, ORDER BY expressions must appear in select list")
	}
	it := Item{e, b.newID(), "?column?"}
	q.Items = append(q.Items, it)
	add(it)
	return nil
}

// values binds VALUES lists. For INSERT, want holds the types of the target
// columns and defaults what DEFAULT stands for.
func (b *Binder) values(s *scope, q *sql.Select, defaults []Expr, want ...sql.Type) (*Values, []scopeCol, error) {
	width := len(q.Values[0])
	v := &Values{}
	vs := &scope{parent: s.parent, outer: s.outer, clause: "VALUES"}
	for _, row := range q.Values {
		if len(row) != width {
			return nil, nil, pgerr.At(q.Pos(), pgerr.SyntaxError, "VALUES lists must all be the same length")
		}
		var out []Expr
		for i, x := range row {
			if x == nil {
				if i >= len(defaults) {
					return nil, nil, pgerr.At(q.Pos(), pgerr.SyntaxError, "DEFAULT is not allowed in this context")
				}
				out = append(out, defaults[i])
				continue
			}
			e, err := b.expr(vs, x)
			if err != nil {
				return nil, nil, err
			}
			if i < len(want) {
				if e, err = b.assign(e, want[i], "", x.Pos()); err != nil {
					return nil, nil, err
				}
			}
			out = append(out, e)
		}
		v.Rows = append(v.Rows, out)
	}
	var cols []scopeCol
	for i := range width {
		col := make([]Expr, len(v.Rows))
		poss := make([]int, len(v.Rows))
		for r := range v.Rows {
			col[r], poss[r] = v.Rows[r][i], q.Pos()
			if x := q.Values[r][i]; x != nil {
				poss[r] = x.Pos()
			}
		}
		var t sql.Type
		if i < len(want) {
			t = want[i]
		} else {
			var err error
			if t, err = b.unify("VALUES", col, poss); err != nil {
				return nil, nil, err
			}
		}
		for r := range v.Rows {
			v.Rows[r][i] = col[r]
		}
		id := b.newID()
		v.Cols = append(v.Cols, id)
		cols = append(cols, scopeCol{name: fmt.Sprintf("column%d", i+1), id: id, t: t})
	}
	return v, cols, nil
}
