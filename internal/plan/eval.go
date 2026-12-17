package plan

import (
	"fmt"
	"math"
	"math/bits"
	"strings"
	"unicode/utf8"

	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/sql"
)

// Row is a tuple of values.
type Row = []sql.Datum

// Env is the state of one execution of a statement.
type Env struct {
	// Outer holds the current values of columns that come from outside of a
	// plan: from an enclosing query, or from the other side of a nested loop.
	Outer []sql.Datum
	// Subquery evaluates a subquery. It is provided by the executor.
	Subquery func(env *Env, s *Subquery, x sql.Datum) (sql.Datum, error)
	// Now is the start of the transaction in microseconds.
	Now int64
}

// Eval computes an expression for a row.
type Eval func(env *Env, row Row) (sql.Datum, error)

// Layout says where a row has each column.
type Layout map[ColID]int

// LayoutOf returns the layout of rows with the given columns.
func LayoutOf(cols []ColID) Layout {
	l := make(Layout, len(cols))
	for i, c := range cols {
		l[c] = i
	}
	return l
}

func constEval(d sql.Datum) Eval { return func(*Env, Row) (sql.Datum, error) { return d, nil } }

var (
	dTrue  = sql.NewBool(true)
	dFalse = sql.NewBool(false)
)

func errRange(t sql.Type) error {
	if t == sql.Int4 {
		return pgerr.New(pgerr.NumericOutOfRange, "integer out of range")
	}
	if t == sql.Int8 {
		return pgerr.New(pgerr.NumericOutOfRange, "bigint out of range")
	}
	return pgerr.New(pgerr.NumericOutOfRange, "value out of range: overflow")
}

// Compile prepares an expression for rows with a layout. A column that the rows
// do not have is taken from Env.Outer.
func Compile(e Expr, l Layout) Eval {
	switch e := e.(type) {
	case *Const:
		return constEval(e.V)
	case *Col:
		if i, ok := l[e.ID]; ok {
			return func(_ *Env, row Row) (sql.Datum, error) { return row[i], nil }
		}
		id := e.ID
		return func(env *Env, _ Row) (sql.Datum, error) { return env.Outer[id], nil }
	case *Arith:
		return compileArith(e, Compile(e.L, l), Compile(e.R, l))
	case *Neg:
		x, t := Compile(e.X, l), e.X.Type()
		return func(env *Env, row Row) (sql.Datum, error) {
			v, err := x(env, row)
			if err != nil || v.IsNull() {
				return sql.Null, err
			}
			if t == sql.Float8 {
				return sql.NewFloat(-v.Float()), nil
			}
			if t == sql.Int4 && v.Int() == math.MinInt32 || v.Int() == math.MinInt64 {
				return sql.Null, errRange(t)
			}
			return sql.NewInt(t, -v.Int()), nil
		}
	case *Cmp:
		return compileCmp(e, l)
	case *Distinct:
		x, y := Compile(e.L, l), Compile(e.R, l)
		return func(env *Env, row Row) (sql.Datum, error) {
			a, err := x(env, row)
			if err != nil {
				return sql.Null, err
			}
			b, err := y(env, row)
			return sql.NewBool(sql.CompareNulls(a, b) != 0), err
		}
	case *And:
		x, y := Compile(e.L, l), Compile(e.R, l)
		return func(env *Env, row Row) (sql.Datum, error) {
			a, err := x(env, row)
			if err != nil || !a.IsNull() && !a.Bool() {
				return a, err
			}
			b, err := y(env, row)
			if err != nil || !b.IsNull() && !b.Bool() || !a.IsNull() {
				return b, err
			}
			return sql.Null, nil
		}
	case *Or:
		x, y := Compile(e.L, l), Compile(e.R, l)
		return func(env *Env, row Row) (sql.Datum, error) {
			a, err := x(env, row)
			if err != nil || a.True() {
				return a, err
			}
			b, err := y(env, row)
			if err != nil || b.True() || !a.IsNull() {
				return b, err
			}
			return sql.Null, nil
		}
	case *Not:
		x := Compile(e.X, l)
		return func(env *Env, row Row) (sql.Datum, error) {
			v, err := x(env, row)
			if err != nil || v.IsNull() {
				return v, err
			}
			return sql.NewBool(!v.Bool()), nil
		}
	case *IsNull:
		x := Compile(e.X, l)
		return func(env *Env, row Row) (sql.Datum, error) {
			v, err := x(env, row)
			return sql.NewBool(v.IsNull()), err
		}
	case *IsBool:
		x := Compile(e.X, l)
		return func(env *Env, row Row) (sql.Datum, error) {
			v, err := x(env, row)
			return sql.NewBool(!v.IsNull() && v.Bool() == e.Want), err
		}
	case *Like:
		x, y := Compile(e.X, l), Compile(e.Pattern, l)
		return func(env *Env, row Row) (sql.Datum, error) {
			s, err := x(env, row)
			if err != nil {
				return sql.Null, err
			}
			p, err := y(env, row)
			if err != nil || s.IsNull() || p.IsNull() {
				return sql.Null, err
			}
			a, b := s.Str(), p.Str()
			if e.Fold {
				a, b = strings.ToLower(a), strings.ToLower(b)
			}
			ok, err := like(a, b)
			return sql.NewBool(ok), err
		}
	case *In:
		return compileIn(e, l)
	case *Case:
		type when struct{ cond, result Eval }
		var whens []when
		for _, w := range e.Whens {
			whens = append(whens, when{Compile(w.Cond, l), Compile(w.Result, l)})
		}
		other := constEval(sql.Null)
		if e.Else != nil {
			other = Compile(e.Else, l)
		}
		return func(env *Env, row Row) (sql.Datum, error) {
			for _, w := range whens {
				c, err := w.cond(env, row)
				if err != nil {
					return sql.Null, err
				}
				if c.True() {
					return w.result(env, row)
				}
			}
			return other(env, row)
		}
	case *Cast:
		x, t := Compile(e.X, l), e.T
		return func(env *Env, row Row) (sql.Datum, error) {
			v, err := x(env, row)
			if err != nil {
				return sql.Null, err
			}
			return sql.Cast(v, t)
		}
	case *Func:
		args := make([]Eval, len(e.Args))
		for i, a := range e.Args {
			args[i] = Compile(a, l)
		}
		if e.Def.Lazy != nil {
			return e.Def.Lazy(args)
		}
		return func(env *Env, row Row) (sql.Datum, error) {
			vals := make([]sql.Datum, len(args))
			for i, a := range args {
				v, err := a(env, row)
				if err != nil {
					return sql.Null, err
				}
				if v.IsNull() {
					return sql.Null, nil
				}
				vals[i] = v
			}
			return e.Def.Call(env, vals)
		}
	case *Subquery:
		x := constEval(sql.Null)
		if e.X != nil {
			x = Compile(e.X, l)
		}
		type bind struct {
			id   ColID
			from int
		}
		var binds []bind
		for _, c := range e.Outer {
			if i, ok := l[c.ID]; ok { // others already come from further out
				binds = append(binds, bind{c.ID, i})
			}
		}
		return func(env *Env, row Row) (sql.Datum, error) {
			v, err := x(env, row)
			if err != nil {
				return sql.Null, err
			}
			for _, b := range binds {
				env.Outer[b.id] = row[b.from]
			}
			return env.Subquery(env, e, v)
		}
	}
	panic(fmt.Sprintf("plan: cannot compile %T", e))
}

func compileArith(e *Arith, x, y Eval) Eval {
	t := e.T
	both := func(fn func(a, b sql.Datum) (sql.Datum, error)) Eval {
		return func(env *Env, row Row) (sql.Datum, error) {
			a, err := x(env, row)
			if err != nil {
				return sql.Null, err
			}
			b, err := y(env, row)
			if err != nil || a.IsNull() || b.IsNull() {
				return sql.Null, err
			}
			return fn(a, b)
		}
	}
	if t == sql.Float8 {
		return both(func(a, b sql.Datum) (sql.Datum, error) {
			return floatArith(e.Op, a.Num(), b.Num())
		})
	}
	return both(func(a, b sql.Datum) (sql.Datum, error) { return intArith(e.Op, t, a.Int(), b.Int()) })
}

func floatArith(op byte, a, b float64) (sql.Datum, error) {
	var r float64
	switch op {
	case '+':
		r = a + b
	case '-':
		r = a - b
	case '*':
		r = a * b
		if r == 0 && a != 0 && b != 0 {
			return sql.Null, pgerr.New(pgerr.NumericOutOfRange, "value out of range: underflow")
		}
	case '/':
		if b == 0 {
			return sql.Null, pgerr.New(pgerr.DivisionByZero, "division by zero")
		}
		r = a / b
	}
	if math.IsInf(r, 0) && !math.IsInf(a, 0) && !math.IsInf(b, 0) {
		return sql.Null, errRange(sql.Float8)
	}
	return sql.NewFloat(r), nil
}

func intArith(op byte, t sql.Type, a, b int64) (sql.Datum, error) {
	var r int64
	ok := true
	switch op {
	case '+':
		r = a + b
		ok = (a^r)&(b^r) >= 0
	case '-':
		r = a - b
		ok = (a^b)&(a^r) >= 0
	case '*':
		hi, lo := bits.Mul64(abs(a), abs(b))
		r = a * b
		ok = hi == 0 && (lo < 1<<63 || lo == 1<<63 && (a < 0) != (b < 0))
	default:
		if b == 0 {
			return sql.Null, pgerr.New(pgerr.DivisionByZero, "division by zero")
		}
		if op == '%' {
			if b == -1 {
				return sql.NewInt(t, 0), nil
			}
			return sql.NewInt(t, a%b), nil
		}
		if b == -1 && a == math.MinInt64 {
			return sql.Null, errRange(t)
		}
		r = a / b
	}
	if !ok || t == sql.Int4 && int64(int32(r)) != r {
		return sql.Null, errRange(t)
	}
	return sql.NewInt(t, r), nil
}

func abs(v int64) uint64 {
	if v < 0 {
		return -uint64(v)
	}
	return uint64(v)
}

// cmpTrue reports whether a comparison result satisfies an operator.
func cmpTrue(op string, c int) bool {
	switch op {
	case "=":
		return c == 0
	case "<>":
		return c != 0
	case "<":
		return c < 0
	case "<=":
		return c <= 0
	case ">":
		return c > 0
	}
	return c >= 0
}

func compileCmp(e *Cmp, l Layout) Eval {
	// want tells for -1, 0 and 1 whether the operator is true.
	want := [3]sql.Datum{}
	for c := -1; c <= 1; c++ {
		want[c+1] = sql.NewBool(cmpTrue(e.Op, c))
	}
	// A column against a constant is by far the most common case.
	if c, ok := e.L.(*Col); ok {
		if k, ok := e.R.(*Const); ok && !k.V.IsNull() {
			if i, ok := l[c.ID]; ok {
				v := k.V
				return func(_ *Env, row Row) (sql.Datum, error) {
					if row[i].IsNull() {
						return sql.Null, nil
					}
					return want[sql.Compare(row[i], v)+1], nil
				}
			}
		}
	}
	x, y := Compile(e.L, l), Compile(e.R, l)
	return func(env *Env, row Row) (sql.Datum, error) {
		a, err := x(env, row)
		if err != nil {
			return sql.Null, err
		}
		b, err := y(env, row)
		if err != nil || a.IsNull() || b.IsNull() {
			return sql.Null, err
		}
		return want[sql.Compare(a, b)+1], nil
	}
}

func compileIn(e *In, l Layout) Eval {
	x := Compile(e.X, l)
	list := make([]Eval, len(e.List))
	for i, v := range e.List {
		list[i] = Compile(v, l)
	}
	return func(env *Env, row Row) (sql.Datum, error) {
		v, err := x(env, row)
		if err != nil || v.IsNull() {
			return sql.Null, err
		}
		null := false
		for _, item := range list {
			w, err := item(env, row)
			if err != nil {
				return sql.Null, err
			}
			if w.IsNull() {
				null = true
			} else if sql.Compare(v, w) == 0 {
				return dTrue, nil
			}
		}
		if null {
			return sql.Null, nil
		}
		return dFalse, nil
	}
}

// like matches a LIKE pattern. It goes back only to the last %, so it takes at
// most len(s)*len(p) steps.
func like(s, p string) (bool, error) {
	starP, starS := -1, 0
	i, j := 0, 0
	for i < len(s) {
		if j < len(p) && p[j] == '%' {
			starP, starS = j, i
			j++
			continue
		}
		if j < len(p) {
			if p[j] == '_' {
				_, n := utf8.DecodeRuneInString(s[i:])
				i += n
				j++
				continue
			}
			k := j
			if p[k] == '\\' {
				if k++; k == len(p) {
					return false, pgerr.New(pgerr.InvalidEscape, "LIKE pattern must not end with escape character")
				}
			}
			if p[k] == s[i] {
				i++
				j = k + 1
				continue
			}
		}
		if starP < 0 {
			return false, nil
		}
		_, n := utf8.DecodeRuneInString(s[starS:])
		starS += n
		i, j = starS, starP+1
	}
	for j < len(p) && p[j] == '%' {
		j++
	}
	return j == len(p), nil
}
