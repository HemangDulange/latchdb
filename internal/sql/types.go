// Package sql holds the SQL language itself: types and values, the lexer, the
// syntax tree and the parser.
package sql

import (
	"cmp"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/HemangDulange/latchdb/internal/pgerr"
)

// Type is a SQL type.
type Type uint8

// The types. Unknown is the type of NULL and of string literals and parameters
// whose type is not known yet.
const (
	Unknown Type = iota
	Int4
	Int8
	Float8
	Text
	Bool
	Timestamp
)

func (t Type) String() string {
	switch t {
	case Int4:
		return "integer"
	case Int8:
		return "bigint"
	case Float8:
		return "double precision"
	case Text:
		return "text"
	case Bool:
		return "boolean"
	case Timestamp:
		return "timestamp without time zone"
	}
	return "unknown"
}

// IsInt reports whether t is an integer type.
func (t Type) IsInt() bool { return t == Int4 || t == Int8 }

// IsNumber reports whether t is a number type.
func (t Type) IsNumber() bool { return t.IsInt() || t == Float8 }

// TypeByName finds a type by one of its names, in lower case.
func TypeByName(name string) (Type, bool) {
	switch name {
	case "integer", "int", "int4", "smallint", "int2":
		return Int4, true
	case "bigint", "int8":
		return Int8, true
	case "double precision", "float8", "float", "real", "float4":
		return Float8, true
	case "text", "varchar", "character varying", "char", "character", "string":
		return Text, true
	case "boolean", "bool":
		return Bool, true
	case "timestamp", "timestamp without time zone":
		return Timestamp, true
	}
	return Unknown, false
}

// Datum is a value of any type, or NULL. The zero Datum is NULL.
type Datum struct {
	s  string
	i  int64 // integer, float bits, 0 or 1, or microseconds since 1970
	t  Type
	ok bool
}

// Null is the NULL value.
var Null Datum

// Constructors.
func NewInt4(v int64) Datum      { return Datum{t: Int4, i: v, ok: true} }
func NewInt8(v int64) Datum      { return Datum{t: Int8, i: v, ok: true} }
func NewFloat(v float64) Datum   { return Datum{t: Float8, i: int64(math.Float64bits(v)), ok: true} }
func NewText(v string) Datum     { return Datum{t: Text, s: v, ok: true} }
func NewUnknown(v string) Datum  { return Datum{t: Unknown, s: v, ok: true} }
func NewTime(micros int64) Datum { return Datum{t: Timestamp, i: micros, ok: true} }

// NewInt returns an integer of type t.
func NewInt(t Type, v int64) Datum { return Datum{t: t, i: v, ok: true} }

// NewBool returns a boolean.
func NewBool(v bool) Datum {
	if v {
		return Datum{t: Bool, i: 1, ok: true}
	}
	return Datum{t: Bool, ok: true}
}

// Accessors. They do not check the type.
func (d Datum) IsNull() bool   { return !d.ok }
func (d Datum) Type() Type     { return d.t }
func (d Datum) Int() int64     { return d.i }
func (d Datum) Float() float64 { return math.Float64frombits(uint64(d.i)) }
func (d Datum) Str() string    { return d.s }
func (d Datum) Bool() bool     { return d.i != 0 }

// True reports whether the value is true, as opposed to false or NULL.
func (d Datum) True() bool { return d.ok && d.i != 0 }

// Num returns a number as a float.
func (d Datum) Num() float64 {
	if d.t == Float8 {
		return d.Float()
	}
	return float64(d.i)
}

// Size estimates the memory a value takes.
func (d Datum) Size() int { return 40 + len(d.s) }

// CompareFloats orders floats as PostgreSQL does: NaN is equal to itself and
// greater than everything else.
func CompareFloats(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	case a == b:
		return 0
	case a != a && b != b:
		return 0
	case a != a:
		return 1
	}
	return -1
}

// Compare orders two values that are not NULL and have comparable types.
func Compare(a, b Datum) int {
	switch {
	case a.t == Text || a.t == Unknown:
		return strings.Compare(a.s, b.s)
	case a.t != Float8 && b.t != Float8:
		return cmp.Compare(a.i, b.i)
	case a.t == Float8 && b.t == Float8:
		return CompareFloats(a.Float(), b.Float())
	case a.t == Float8:
		return compareFloatInt(a.Float(), b.i)
	}
	return -compareFloatInt(b.Float(), a.i)
}

// compareFloatInt converts the integer, as PostgreSQL does.
func compareFloatInt(f float64, i int64) int { return CompareFloats(f, float64(i)) }

// CompareNulls orders two values that may be NULL, with NULL last.
func CompareNulls(a, b Datum) int {
	switch {
	case !a.ok && !b.ok:
		return 0
	case !a.ok:
		return 1
	case !b.ok:
		return -1
	}
	return Compare(a, b)
}

// FormatFloat writes a float the way PostgreSQL does.
func FormatFloat(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	case f == 0:
		if math.Signbit(f) {
			return "-0"
		}
		return "0"
	}
	e := strconv.FormatFloat(f, 'e', -1, 64)
	exp, _ := strconv.Atoi(e[strings.IndexByte(e, 'e')+1:])
	if exp < -4 || exp >= 15 {
		return e
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

const timeLayout = "2006-01-02 15:04:05"

// FormatTime writes a timestamp.
func FormatTime(micros int64) string {
	t := time.UnixMicro(micros).UTC()
	suffix := ""
	if t.Year() <= 0 {
		t, suffix = t.AddDate(1-2*t.Year(), 0, 0), " BC"
	}
	s := t.Format(timeLayout)
	if us := t.Nanosecond() / 1000; us != 0 {
		s += strings.TrimRight(fmt.Sprintf(".%06d", us), "0")
	}
	return s + suffix
}

// String writes the value as the text protocol does. NULL gives "NULL".
func (d Datum) String() string {
	if !d.ok {
		return "NULL"
	}
	switch d.t {
	case Int4, Int8:
		return strconv.FormatInt(d.i, 10)
	case Float8:
		return FormatFloat(d.Float())
	case Bool:
		if d.i != 0 {
			return "t"
		}
		return "f"
	case Timestamp:
		return FormatTime(d.i)
	}
	return d.s
}

// Literal writes the value as a SQL literal.
func (d Datum) Literal() string {
	if !d.ok {
		return "NULL"
	}
	switch d.t {
	case Int4, Int8:
		return d.String()
	case Float8:
		if f := d.Float(); math.IsNaN(f) || math.IsInf(f, 0) {
			return "'" + d.String() + "'::double precision"
		}
		return d.String()
	case Bool:
		return strconv.FormatBool(d.i != 0)
	case Timestamp:
		return "'" + d.String() + "'::timestamp"
	}
	return "'" + strings.ReplaceAll(d.s, "'", "''") + "'"
}

// ParseText reads a value of type t from its text form.
func ParseText(s string, t Type) (Datum, error) {
	trim := strings.TrimSpace(s)
	bad := func() (Datum, error) {
		return Null, pgerr.New(pgerr.InvalidTextRepresentation, "invalid input syntax for type %v: %q", t, s)
	}
	switch t {
	case Int4, Int8:
		v, err := strconv.ParseInt(trim, 10, 64)
		if err != nil {
			if e, ok := err.(*strconv.NumError); ok && e.Err == strconv.ErrRange {
				return Null, pgerr.New(pgerr.NumericOutOfRange, "value %q is out of range for type %v", s, t)
			}
			return bad()
		}
		if t == Int4 && int64(int32(v)) != v {
			return Null, pgerr.New(pgerr.NumericOutOfRange, "value %q is out of range for type %v", s, t)
		}
		return NewInt(t, v), nil
	case Float8:
		low := strings.ToLower(trim)
		switch low {
		case "nan", "infinity", "+infinity", "-infinity", "inf", "+inf", "-inf":
		default:
			if strings.ContainsAny(low, "xpin_") { // forms that only Go accepts
				return bad()
			}
		}
		v, err := strconv.ParseFloat(trim, 64)
		if err != nil {
			if e, ok := err.(*strconv.NumError); ok && e.Err == strconv.ErrRange {
				return Null, pgerr.New(pgerr.NumericOutOfRange, "%q is out of range for type double precision", s)
			}
			return bad()
		}
		return NewFloat(v), nil
	case Bool:
		low := strings.ToLower(trim)
		if low != "" {
			for _, w := range []string{"true", "yes", "on", "1"} {
				if strings.HasPrefix(w, low) && low != "o" {
					return NewBool(true), nil
				}
			}
			for _, w := range []string{"false", "no", "off", "0"} {
				if strings.HasPrefix(w, low) && low != "o" {
					return NewBool(false), nil
				}
			}
		}
		return bad()
	case Timestamp:
		return parseTime(trim, s)
	case Text:
		return NewText(s), nil
	}
	return NewUnknown(s), nil
}

func parseTime(trim, orig string) (Datum, error) {
	s := strings.Replace(trim, "T", " ", 1)
	s = strings.TrimSuffix(s, "Z")
	for _, l := range []string{"2006-1-2 15:04:05", "2006-1-2 15:04", "2006-1-2"} {
		if t, err := time.Parse(l, s); err == nil {
			return NewTime(t.UnixMicro()), nil
		} else if strings.Contains(err.Error(), "out of range") {
			return Null, pgerr.New(pgerr.DatetimeOverflow, "date/time field value out of range: %q", orig)
		}
	}
	return Null, pgerr.New(pgerr.InvalidDatetimeFormat, "invalid input syntax for type timestamp: %q", orig)
}

// Cast converts a value to type t.
func Cast(d Datum, t Type) (Datum, error) {
	if !d.ok || d.t == t {
		return d, nil
	}
	if d.t == Unknown || d.t == Text {
		return ParseText(d.s, t)
	}
	switch t {
	case Text:
		if d.t == Bool {
			return NewText(strconv.FormatBool(d.i != 0)), nil
		}
		return NewText(d.String()), nil
	case Int4, Int8:
		v := d.i
		if d.t == Float8 {
			f := math.RoundToEven(d.Float())
			if f != f || f < -9223372036854775808 || f >= 9223372036854775808 {
				return Null, pgerr.New(pgerr.NumericOutOfRange, "%v out of range", t)
			}
			v = int64(f)
		}
		if t == Int4 && int64(int32(v)) != v {
			return Null, pgerr.New(pgerr.NumericOutOfRange, "integer out of range")
		}
		return NewInt(t, v), nil
	case Float8:
		if d.t.IsInt() {
			return NewFloat(float64(d.i)), nil
		}
	case Bool:
		if d.t == Int4 {
			return NewBool(d.i != 0), nil
		}
	}
	return Null, pgerr.New(pgerr.DatatypeMismatch, "cannot cast type %v to %v", d.t, t)
}

// CanCast says whether an explicit cast between two types exists.
func CanCast(from, to Type) bool {
	switch {
	case from == to, from == Unknown, from == Text, to == Text:
		return true
	case from.IsNumber() && to.IsNumber():
		return true
	case from == Int4 && to == Bool, from == Bool && to == Int4:
		return true
	}
	return false
}
