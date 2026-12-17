package plan

import (
	"fmt"

	"github.com/HemangDulange/latchdb/internal/catalog"
	"github.com/HemangDulange/latchdb/internal/sql"
)

// Query is a SELECT with resolved names and types, before planning.
type Query struct {
	From     Source // nil without FROM
	Where    []Expr // conditions joined by AND
	Grouped  bool   // has GROUP BY, HAVING or aggregates
	Groups   []Item // grouping keys
	Aggs     []*Agg
	Having   []Expr
	Items    []Item // output columns, then hidden ones that only ORDER BY uses
	Visible  int    // number of output columns
	Distinct bool
	Order    []SortKey
	Limit    Expr // nil for none; constant for the duration of the query
	Offset   Expr
}

// Item is a computed column.
type Item struct {
	X    Expr
	ID   ColID
	Name string
}

// SortKey is a column to sort by.
type SortKey struct {
	ID         ColID
	Desc       bool
	NullsFirst bool
	name       string
}

// Agg is an aggregate. Arg is nil for count(*).
type Agg struct {
	Func     string
	Arg      Expr
	Distinct bool
	ID       ColID
	T        sql.Type
}

func (a *Agg) describe(ids bool) string {
	arg := "*"
	if a.Arg != nil {
		if arg = Format(a.Arg); ids {
			arg = exprKey(a.Arg)
		}
	}
	if a.Distinct {
		arg = "DISTINCT " + arg
	}
	return fmt.Sprintf("%s(%s)", a.Func, arg)
}

// Source is something rows come from in FROM.
type Source interface {
	// IDs returns the columns the source provides.
	IDs() []ColID
}

// Rel is a table. Besides the table's columns it provides the address of each
// row as RowID, if that is wanted.
type Rel struct {
	Table *catalog.Table
	Alias string
	Cols  []ColID
	RowID ColID // 0 if not wanted
}

// SubSource is a subquery in FROM.
type SubSource struct {
	Alias string
	Query *Query
}

// Values is a list of rows. All cells in a column have the same type.
type Values struct {
	Rows [][]Expr
	Cols []ColID
}

// Series is generate_series.
type Series struct {
	From, To, Step Expr
	Col            ColID
	T              sql.Type
	Alias          string
}

// JoinSource is a join.
type JoinSource struct {
	Left, Right Source
	Outer       bool   // a left join, as opposed to an inner join
	On          []Expr // conditions joined by AND
}

// IDs implements Source.
func (r *Rel) IDs() []ColID {
	if r.RowID != 0 {
		return append(append([]ColID(nil), r.Cols...), r.RowID)
	}
	return r.Cols
}

// IDs implements Source.
func (s *SubSource) IDs() []ColID { return s.Query.ids() }

// IDs implements Source.
func (v *Values) IDs() []ColID { return v.Cols }

// IDs implements Source.
func (s *Series) IDs() []ColID { return []ColID{s.Col} }

// IDs implements Source.
func (j *JoinSource) IDs() []ColID {
	return append(append([]ColID(nil), j.Left.IDs()...), j.Right.IDs()...)
}

func (q *Query) ids() []ColID {
	out := make([]ColID, q.Visible)
	for i := range out {
		out[i] = q.Items[i].ID
	}
	return out
}

// Column describes an output column of a statement.
type Column struct {
	Name string
	Type sql.Type
}

// Bound is a statement that is ready to be planned.
type Bound struct {
	Query  *Query   // the query, or the rows to insert, update or delete
	Cols   []Column // what the statement returns
	Params []sql.Type
	NumIDs int // ColIDs are below this

	// For INSERT, UPDATE and DELETE.
	Kind  string // "", "insert", "update" or "delete"
	Table *catalog.Table
	// Row computes the new row from the query's output, one expression per table
	// column.
	Row []Expr
	// Old holds the columns of the old row, and RowID its address, in the
	// query's output.
	Old       []ColID
	RowID     ColID
	NewCols   []ColID // columns of the affected row as seen by RETURNING
	Returning []Item
}
