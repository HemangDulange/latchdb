// Package plan turns parsed statements into executable plans: it resolves names
// and types, and chooses how to run a query.
package plan

import (
	"fmt"
	"strings"

	"github.com/HemangDulange/latchdb/internal/sql"
)

// ColID identifies a column of a query: of a table, or one that is computed.
// Numbers are unique within a statement, subqueries included.
type ColID int

// Expr is an expression with resolved names and types.
type Expr interface{ Type() sql.Type }

type (
	// Const is a constant. T is its type even if the value is NULL.
	Const struct {
		V sql.Datum
		T sql.Type
	}
	// Col is a column.
	Col struct {
		ID   ColID
		T    sql.Type
		Name string
		Pos  int
	}
	// Arith is +, -, *, / or % on two operands of type T.
	Arith struct {
		Op   byte
		T    sql.Type
		L, R Expr
	}
	// Neg is unary minus.
	Neg struct{ X Expr }
	// Cmp is =, <>, <, <=, > or >= on two operands of comparable types.
	Cmp struct {
		Op   string
		L, R Expr
	}
	// Distinct is IS DISTINCT FROM.
	Distinct struct{ L, R Expr }
	// And and Or combine conditions.
	And struct{ L, R Expr }
	Or  struct{ L, R Expr }
	Not struct{ X Expr }
	// IsNull is IS NULL.
	IsNull struct{ X Expr }
	// IsBool is IS TRUE or IS FALSE.
	IsBool struct {
		X    Expr
		Want bool
	}
	// Like is LIKE, or ILIKE with Fold set.
	Like struct {
		X, Pattern Expr
		Fold       bool
	}
	// In is X IN (list).
	In struct {
		X    Expr
		List []Expr
	}
	// Case is CASE with conditions.
	Case struct {
		Whens []CaseWhen
		Else  Expr
		T     sql.Type
	}
	// Cast converts a value.
	Cast struct {
		X Expr
		T sql.Type
	}
	// Func is a call of a built-in function.
	Func struct {
		Def  *FuncDef
		Args []Expr
		T    sql.Type
	}
	// Subquery is a query used as a value. Kind is "in", "exists" or "scalar".
	Subquery struct {
		Kind  string
		X     Expr // for "in"
		Query *Query
		Plan  Node // filled in by the planner
		T     sql.Type
		Outer []Col // columns of enclosing queries that it uses
	}
	// aggRef stands for an aggregate until the query is grouped.
	aggRef struct{ agg *Agg }
)

// CaseWhen is a branch of Case.
type CaseWhen struct{ Cond, Result Expr }

func (e *Const) Type() sql.Type    { return e.T }
func (e *Col) Type() sql.Type      { return e.T }
func (e *Arith) Type() sql.Type    { return e.T }
func (e *Neg) Type() sql.Type      { return e.X.Type() }
func (e *Cmp) Type() sql.Type      { return sql.Bool }
func (e *Distinct) Type() sql.Type { return sql.Bool }
func (e *And) Type() sql.Type      { return sql.Bool }
func (e *Or) Type() sql.Type       { return sql.Bool }
func (e *Not) Type() sql.Type      { return sql.Bool }
func (e *IsNull) Type() sql.Type   { return sql.Bool }
func (e *IsBool) Type() sql.Type   { return sql.Bool }
func (e *Like) Type() sql.Type     { return sql.Bool }
func (e *In) Type() sql.Type       { return sql.Bool }
func (e *Case) Type() sql.Type     { return e.T }
func (e *Cast) Type() sql.Type     { return e.T }
func (e *Func) Type() sql.Type     { return e.T }
func (e *Subquery) Type() sql.Type { return e.T }
func (e *aggRef) Type() sql.Type   { return e.agg.T }

// children returns pointers to the direct parts of an expression. The query of
// a subquery is not among them.
func children(e Expr) []*Expr {
	switch e := e.(type) {
	case *Arith:
		return []*Expr{&e.L, &e.R}
	case *Neg:
		return []*Expr{&e.X}
	case *Cmp:
		return []*Expr{&e.L, &e.R}
	case *Distinct:
		return []*Expr{&e.L, &e.R}
	case *And:
		return []*Expr{&e.L, &e.R}
	case *Or:
		return []*Expr{&e.L, &e.R}
	case *Not:
		return []*Expr{&e.X}
	case *IsNull:
		return []*Expr{&e.X}
	case *IsBool:
		return []*Expr{&e.X}
	case *Like:
		return []*Expr{&e.X, &e.Pattern}
	case *In:
		out := []*Expr{&e.X}
		for i := range e.List {
			out = append(out, &e.List[i])
		}
		return out
	case *Case:
		var out []*Expr
		for i := range e.Whens {
			out = append(out, &e.Whens[i].Cond, &e.Whens[i].Result)
		}
		if e.Else != nil {
			out = append(out, &e.Else)
		}
		return out
	case *Cast:
		return []*Expr{&e.X}
	case *Func:
		var out []*Expr
		for i := range e.Args {
			out = append(out, &e.Args[i])
		}
		return out
	case *Subquery:
		if e.X != nil {
			return []*Expr{&e.X}
		}
	}
	return nil
}

// rewrite replaces parts of an expression, from the top down. Where fn returns
// true, its result is final and not looked into. Nodes on the way are copied, so
// the original stays as it is.
func rewrite(e Expr, fn func(Expr) (Expr, bool)) Expr {
	if r, done := fn(e); done {
		return r
	}
	c := shallowCopy(e)
	for _, p := range children(c) {
		*p = rewrite(*p, fn)
	}
	return c
}

func shallowCopy(e Expr) Expr {
	switch e := e.(type) {
	case *Arith:
		c := *e
		return &c
	case *Neg:
		c := *e
		return &c
	case *Cmp:
		c := *e
		return &c
	case *Distinct:
		c := *e
		return &c
	case *And:
		c := *e
		return &c
	case *Or:
		c := *e
		return &c
	case *Not:
		c := *e
		return &c
	case *IsNull:
		c := *e
		return &c
	case *IsBool:
		c := *e
		return &c
	case *Like:
		c := *e
		return &c
	case *In:
		c := *e
		c.List = append([]Expr(nil), e.List...)
		return &c
	case *Case:
		c := *e
		c.Whens = append([]CaseWhen(nil), e.Whens...)
		return &c
	case *Cast:
		c := *e
		return &c
	case *Func:
		c := *e
		c.Args = append([]Expr(nil), e.Args...)
		return &c
	case *Subquery:
		c := *e
		return &c
	}
	return e
}

// walk calls fn for an expression and all its parts.
func walk(e Expr, fn func(Expr)) {
	fn(e)
	for _, p := range children(e) {
		walk(*p, fn)
	}
}

// ColSet is a set of columns.
type ColSet map[ColID]bool

func (s ColSet) add(ids []ColID) {
	for _, id := range ids {
		s[id] = true
	}
}

// columns adds the columns an expression uses, including those a subquery in it
// takes from outside.
func (s ColSet) columns(e Expr) {
	walk(e, func(x Expr) {
		switch x := x.(type) {
		case *Col:
			s[x.ID] = true
		case *Subquery:
			for _, c := range x.Outer {
				s[c.ID] = true
			}
		}
	})
}

func columnsOf(es ...Expr) ColSet {
	s := ColSet{}
	for _, e := range es {
		if e != nil {
			s.columns(e)
		}
	}
	return s
}

func (s ColSet) within(o ColSet) bool {
	for id := range s {
		if !o[id] {
			return false
		}
	}
	return true
}

func hasSubquery(e Expr) bool {
	found := false
	walk(e, func(x Expr) {
		if _, ok := x.(*Subquery); ok {
			found = true
		}
	})
	return found
}

// conjuncts splits a condition at its top-level ANDs.
func conjuncts(e Expr) []Expr {
	if e == nil {
		return nil
	}
	if a, ok := e.(*And); ok {
		return append(conjuncts(a.L), conjuncts(a.R)...)
	}
	return []Expr{e}
}

// conjunction joins conditions with AND. It returns nil for none.
func conjunction(es []Expr) Expr {
	var out Expr
	for _, e := range es {
		if out == nil {
			out = e
		} else {
			out = &And{out, e}
		}
	}
	return out
}

// Format writes an expression for EXPLAIN and for comparing expressions. With
// ids set, columns are written as their numbers, which makes the text unique.
func Format(e Expr) string {
	var b strings.Builder
	format(&b, e, false)
	return b.String()
}

func exprKey(e Expr) string {
	var b strings.Builder
	format(&b, e, true)
	return b.String()
}

func format(b *strings.Builder, e Expr, ids bool) {
	list := func(es []Expr) {
		for i, x := range es {
			if i > 0 {
				b.WriteString(", ")
			}
			format(b, x, ids)
		}
	}
	bin := func(l Expr, op string, r Expr) {
		b.WriteByte('(')
		format(b, l, ids)
		b.WriteString(" " + op + " ")
		format(b, r, ids)
		b.WriteByte(')')
	}
	switch e := e.(type) {
	case *Const:
		b.WriteString(e.V.Literal())
		if ids {
			fmt.Fprintf(b, "::%d", e.T)
		}
	case *Col:
		if ids {
			fmt.Fprintf(b, "#%d", e.ID)
		} else {
			b.WriteString(e.Name)
		}
	case *Arith:
		bin(e.L, string(e.Op), e.R)
	case *Neg:
		b.WriteString("(- ")
		format(b, e.X, ids)
		b.WriteByte(')')
	case *Cmp:
		bin(e.L, e.Op, e.R)
	case *Distinct:
		bin(e.L, "IS DISTINCT FROM", e.R)
	case *And:
		bin(e.L, "AND", e.R)
	case *Or:
		bin(e.L, "OR", e.R)
	case *Not:
		b.WriteString("(NOT ")
		format(b, e.X, ids)
		b.WriteByte(')')
	case *IsNull:
		b.WriteByte('(')
		format(b, e.X, ids)
		b.WriteString(" IS NULL)")
	case *IsBool:
		b.WriteByte('(')
		format(b, e.X, ids)
		fmt.Fprintf(b, " IS %s)", strings.ToUpper(fmt.Sprint(e.Want)))
	case *Like:
		op := "LIKE"
		if e.Fold {
			op = "ILIKE"
		}
		bin(e.X, op, e.Pattern)
	case *In:
		b.WriteByte('(')
		format(b, e.X, ids)
		b.WriteString(" IN (")
		list(e.List)
		b.WriteString("))")
	case *Case:
		b.WriteString("CASE")
		for _, w := range e.Whens {
			b.WriteString(" WHEN ")
			format(b, w.Cond, ids)
			b.WriteString(" THEN ")
			format(b, w.Result, ids)
		}
		if e.Else != nil {
			b.WriteString(" ELSE ")
			format(b, e.Else, ids)
		}
		b.WriteString(" END")
	case *Cast:
		b.WriteByte('(')
		format(b, e.X, ids)
		fmt.Fprintf(b, ")::%v", e.T)
	case *Func:
		b.WriteString(e.Def.Name + "(")
		list(e.Args)
		b.WriteByte(')')
	case *Subquery:
		if e.X != nil {
			format(b, e.X, ids)
			b.WriteString(" IN ")
		}
		if ids {
			fmt.Fprintf(b, "(subquery %p)", e.Query)
		} else {
			b.WriteString(map[string]string{"exists": "EXISTS(", "in": "(", "scalar": "("}[e.Kind] + "subquery)")
		}
	case *aggRef:
		b.WriteString(e.agg.describe(ids))
	}
}
