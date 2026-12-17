package plan

import (
	"math"
	"strings"
	"unicode/utf8"

	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/sql"
)

// Version is what version() returns and what clients are told.
const Version = "16.0 (LatchDB 1.0)"

// FuncDef is a built-in function. Args are the argument types; Optional says how
// many at the end may be left out. A function with Call returns NULL if any
// argument is NULL. Lazy functions handle NULL themselves and have arguments of
// one common type, which is also the result's if Result is Unknown.
type FuncDef struct {
	Name     string
	Args     []sql.Type
	Optional int
	Result   sql.Type
	Volatile bool // not folded at plan time
	Call     func(env *Env, a []sql.Datum) (sql.Datum, error)
	Lazy     func(args []Eval) Eval
	min, max int // argument count of lazy functions, max 0 for no limit
}

func text1(name string, fn func(string) string) *FuncDef {
	return &FuncDef{Name: name, Args: []sql.Type{sql.Text}, Result: sql.Text,
		Call: func(_ *Env, a []sql.Datum) (sql.Datum, error) { return sql.NewText(fn(a[0].Str())), nil }}
}

func float1(name string, fn func(float64) (float64, error)) *FuncDef {
	return &FuncDef{Name: name, Args: []sql.Type{sql.Float8}, Result: sql.Float8,
		Call: func(_ *Env, a []sql.Datum) (sql.Datum, error) {
			v, err := fn(a[0].Float())
			return sql.NewFloat(v), err
		}}
}

func fixed(name string, t sql.Type, fn func(*Env) sql.Datum) *FuncDef {
	return &FuncDef{Name: name, Result: t, Volatile: true,
		Call: func(env *Env, _ []sql.Datum) (sql.Datum, error) { return fn(env), nil }}
}

func noErr(fn func(float64) float64) func(float64) (float64, error) {
	return func(v float64) (float64, error) { return fn(v), nil }
}

// substring works on characters with a 1-based start that may lie outside the
// string, as in the SQL standard.
func substring(_ *Env, a []sql.Datum) (sql.Datum, error) {
	r := []rune(a[0].Str())
	from := a[1].Int()
	to := int64(len(r)) + 1
	if len(a) == 3 {
		if a[2].Int() < 0 {
			return sql.Null, pgerr.New("22011", "negative substring length not allowed")
		}
		to = min(to, from+a[2].Int())
	}
	from = max(from, 1)
	if from >= to {
		return sql.NewText(""), nil
	}
	return sql.NewText(string(r[from-1 : to-1])), nil
}

// pick returns GREATEST or LEAST, which ignore NULLs.
func pick(sign int) func(args []Eval) Eval {
	return func(args []Eval) Eval {
		return func(env *Env, row Row) (sql.Datum, error) {
			best := sql.Null
			for _, a := range args {
				v, err := a(env, row)
				if err != nil {
					return sql.Null, err
				}
				if !v.IsNull() && (best.IsNull() || sql.Compare(v, best)*sign > 0) {
					best = v
				}
			}
			return best, nil
		}
	}
}

var funcs = map[string][]*FuncDef{}

func init() {
	absInt := func(t sql.Type) *FuncDef {
		return &FuncDef{Name: "abs", Args: []sql.Type{t}, Result: t, Call: func(_ *Env, a []sql.Datum) (sql.Datum, error) {
			v := a[0].Int()
			if v >= 0 {
				return a[0], nil
			}
			return intArith('-', t, 0, v)
		}}
	}
	trim := func(name string, left, right bool) *FuncDef {
		return &FuncDef{Name: name, Args: []sql.Type{sql.Text, sql.Text}, Optional: 1, Result: sql.Text,
			Call: func(_ *Env, a []sql.Datum) (sql.Datum, error) {
				s, cut := a[0].Str(), " "
				if len(a) == 2 {
					cut = a[1].Str()
				}
				if left {
					s = strings.TrimLeft(s, cut)
				}
				if right {
					s = strings.TrimRight(s, cut)
				}
				return sql.NewText(s), nil
			}}
	}
	length := func(name string) *FuncDef {
		return &FuncDef{Name: name, Args: []sql.Type{sql.Text}, Result: sql.Int4,
			Call: func(_ *Env, a []sql.Datum) (sql.Datum, error) {
				return sql.NewInt4(int64(utf8.RuneCountInString(a[0].Str()))), nil
			}}
	}
	sub := func(name string) *FuncDef {
		return &FuncDef{Name: name, Args: []sql.Type{sql.Text, sql.Int4, sql.Int4}, Optional: 1, Result: sql.Text, Call: substring}
	}
	side := func(name string) *FuncDef {
		return &FuncDef{Name: name, Args: []sql.Type{sql.Text, sql.Int4}, Result: sql.Text,
			Call: func(_ *Env, a []sql.Datum) (sql.Datum, error) {
				r, n := []rune(a[0].Str()), int(a[1].Int())
				if n < 0 {
					n = max(0, len(r)+n)
				}
				n = min(n, len(r))
				if name == "left" {
					return sql.NewText(string(r[:n])), nil
				}
				return sql.NewText(string(r[len(r)-n:])), nil
			}}
	}
	for _, f := range []*FuncDef{
		text1("lower", strings.ToLower), text1("upper", strings.ToUpper),
		text1("reverse", func(s string) string {
			r := []rune(s)
			for i, j := 0, len(r)-1; i < j; i, j = i+1, j-1 {
				r[i], r[j] = r[j], r[i]
			}
			return string(r)
		}),
		length("length"), length("char_length"), length("character_length"),
		{Name: "octet_length", Args: []sql.Type{sql.Text}, Result: sql.Int4,
			Call: func(_ *Env, a []sql.Datum) (sql.Datum, error) { return sql.NewInt4(int64(len(a[0].Str()))), nil }},
		sub("substring"), sub("substr"), side("left"), side("right"),
		trim("trim", true, true), trim("btrim", true, true), trim("ltrim", true, false), trim("rtrim", false, true),
		{Name: "replace", Args: []sql.Type{sql.Text, sql.Text, sql.Text}, Result: sql.Text,
			Call: func(_ *Env, a []sql.Datum) (sql.Datum, error) {
				if a[1].Str() == "" {
					return a[0], nil
				}
				return sql.NewText(strings.ReplaceAll(a[0].Str(), a[1].Str(), a[2].Str())), nil
			}},
		{Name: "strpos", Args: []sql.Type{sql.Text, sql.Text}, Result: sql.Int4,
			Call: func(_ *Env, a []sql.Datum) (sql.Datum, error) {
				i := strings.Index(a[0].Str(), a[1].Str())
				if i >= 0 {
					i = utf8.RuneCountInString(a[0].Str()[:i])
				}
				return sql.NewInt4(int64(i + 1)), nil
			}},
		{Name: "repeat", Args: []sql.Type{sql.Text, sql.Int4}, Result: sql.Text,
			Call: func(_ *Env, a []sql.Datum) (sql.Datum, error) {
				n := max(0, a[1].Int())
				if n*int64(len(a[0].Str())) > 1<<26 {
					return sql.Null, pgerr.New(pgerr.ProgramLimitExceeded, "requested length too large")
				}
				return sql.NewText(strings.Repeat(a[0].Str(), int(n))), nil
			}},
		absInt(sql.Int4), absInt(sql.Int8), float1("abs", noErr(math.Abs)),
		float1("round", noErr(math.RoundToEven)), float1("floor", noErr(math.Floor)),
		float1("ceil", noErr(math.Ceil)), float1("ceiling", noErr(math.Ceil)),
		float1("exp", noErr(math.Exp)),
		float1("sqrt", func(v float64) (float64, error) {
			if v < 0 {
				return 0, pgerr.New("2201F", "cannot take square root of a negative number")
			}
			return math.Sqrt(v), nil
		}),
		float1("ln", func(v float64) (float64, error) {
			if v <= 0 {
				return 0, pgerr.New("2201E", "cannot take logarithm of a non-positive number")
			}
			return math.Log(v), nil
		}),
		{Name: "power", Args: []sql.Type{sql.Float8, sql.Float8}, Result: sql.Float8,
			Call: func(_ *Env, a []sql.Datum) (sql.Datum, error) {
				return sql.NewFloat(math.Pow(a[0].Float(), a[1].Float())), nil
			}},
		{Name: "coalesce", min: 1, Lazy: func(args []Eval) Eval {
			return func(env *Env, row Row) (sql.Datum, error) {
				for _, a := range args {
					if v, err := a(env, row); err != nil || !v.IsNull() {
						return v, err
					}
				}
				return sql.Null, nil
			}
		}},
		{Name: "nullif", min: 2, max: 2, Lazy: func(args []Eval) Eval {
			return func(env *Env, row Row) (sql.Datum, error) {
				a, err := args[0](env, row)
				if err != nil || a.IsNull() {
					return a, err
				}
				b, err := args[1](env, row)
				if err != nil || b.IsNull() || sql.Compare(a, b) != 0 {
					return a, err
				}
				return sql.Null, nil
			}
		}},
		{Name: "greatest", min: 1, Lazy: pick(1)}, {Name: "least", min: 1, Lazy: pick(-1)},
		{Name: "||", min: 2, max: 2, Result: sql.Text, Lazy: func(args []Eval) Eval {
			return func(env *Env, row Row) (sql.Datum, error) {
				a, err := args[0](env, row)
				if err != nil || a.IsNull() {
					return sql.Null, err
				}
				b, err := args[1](env, row)
				if err != nil || b.IsNull() {
					return sql.Null, err
				}
				return sql.NewText(a.Str() + b.Str()), nil
			}
		}},
		fixed("now", sql.Timestamp, func(env *Env) sql.Datum { return sql.NewTime(env.Now) }),
		fixed("version", sql.Text, func(*Env) sql.Datum { return sql.NewText("PostgreSQL " + Version) }),
		fixed("current_database", sql.Text, func(*Env) sql.Datum { return sql.NewText("latchdb") }),
		fixed("current_catalog", sql.Text, func(*Env) sql.Datum { return sql.NewText("latchdb") }),
		fixed("current_schema", sql.Text, func(*Env) sql.Datum { return sql.NewText("public") }),
		fixed("current_user", sql.Text, func(*Env) sql.Datum { return sql.NewText("latchdb") }),
		fixed("session_user", sql.Text, func(*Env) sql.Datum { return sql.NewText("latchdb") }),
		fixed("user", sql.Text, func(*Env) sql.Datum { return sql.NewText("latchdb") }),
	} {
		funcs[f.Name] = append(funcs[f.Name], f)
	}
}
