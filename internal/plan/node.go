package plan

import (
	"github.com/HemangDulange/latchdb/internal/catalog"
)

// Node is a step of an executable plan. It produces rows with the columns Cols.
type Node interface {
	Base() *Info
	// Inputs returns the plans below this one.
	Inputs() []Node
}

// Info is what all nodes have in common.
type Info struct {
	Cols  []ColID
	Rows  float64   // estimated number of rows
	Start float64   // estimated cost before the first row
	Cost  float64   // estimated cost of producing all rows, inputs included
	Order []SortKey // how the rows are sorted, if at all
	Num   int       // position in the plan, for statistics
}

// Base implements Node.
func (i *Info) Base() *Info { return i }

type leaf struct{}

func (leaf) Inputs() []Node { return nil }

// JoinKind says which rows a join produces.
type JoinKind uint8

// The join kinds. Semi and anti joins produce rows of the left input that have
// a match, or none.
const (
	InnerJoin JoinKind = iota
	LeftJoin
	SemiJoin
	AntiJoin
)

func (k JoinKind) String() string { return [...]string{"", "Left ", "Semi ", "Anti "}[k] }

type (
	// SeqScan reads a whole table.
	SeqScan struct {
		Info
		leaf
		Rel    *Rel
		Filter Expr
	}
	// IndexScan reads part of a table through an index. Eq are the values of the
	// first index columns. Lo and Hi limit the next one; nil is no limit.
	IndexScan struct {
		Info
		leaf
		Rel            *Rel
		Index          *catalog.Index
		Eq             []Expr
		Lo, Hi         Expr
		LoExcl, HiExcl bool
		Reverse        bool
		Filter         Expr // also holds what the limits cannot express
		conds          []Expr
	}
	// ValuesScan produces constant rows.
	ValuesScan struct {
		Info
		leaf
		Rows [][]Expr
	}
	// SeriesScan produces generate_series.
	SeriesScan struct {
		Info
		leaf
		Series *Series
	}
	// Filter keeps the rows for which a condition is true.
	Filter struct {
		Info
		In   Node
		Cond Expr
	}
	// Project computes columns.
	Project struct {
		Info
		In    Node
		Exprs []Expr
	}
	// NestLoop runs the right input again for each row on the left. Bind names
	// columns of the left row that the right input uses.
	NestLoop struct {
		Info
		Kind        JoinKind
		Left, Right Node
		Bind        []Binding
		Cond        Expr
	}
	// HashJoin builds a hash table of the right input.
	HashJoin struct {
		Info
		Kind                JoinKind
		Left, Right         Node
		LeftKeys, RightKeys []Expr
		Cond                Expr // checked in addition to the keys
	}
	// MergeJoin joins two inputs that are sorted by their keys.
	MergeJoin struct {
		Info
		Kind                JoinKind
		Left, Right         Node
		LeftKeys, RightKeys []Expr
		Cond                Expr
	}
	// Sort sorts its input. Limit, if positive, is how many rows are needed.
	Sort struct {
		Info
		In    Node
		Keys  []SortKey
		Limit int64
	}
	// HashAgg groups rows and computes aggregates.
	HashAgg struct {
		Info
		In     Node
		Groups []Item
		Aggs   []*Agg
	}
	// Limit cuts off rows.
	Limit struct {
		Info
		In            Node
		Count, Offset Expr
	}
	// Materialize keeps its input's rows, to repeat them cheaply.
	Materialize struct {
		Info
		In Node
	}
)

func (n *Filter) Inputs() []Node      { return []Node{n.In} }
func (n *Project) Inputs() []Node     { return []Node{n.In} }
func (n *NestLoop) Inputs() []Node    { return []Node{n.Left, n.Right} }
func (n *HashJoin) Inputs() []Node    { return []Node{n.Left, n.Right} }
func (n *MergeJoin) Inputs() []Node   { return []Node{n.Left, n.Right} }
func (n *Sort) Inputs() []Node        { return []Node{n.In} }
func (n *HashAgg) Inputs() []Node     { return []Node{n.In} }
func (n *Limit) Inputs() []Node       { return []Node{n.In} }
func (n *Materialize) Inputs() []Node { return []Node{n.In} }

// Binding passes a column of the left side of a nested loop to the right side,
// where it has a number of its own.
type Binding struct{ From, As ColID }

// Plan is a complete plan of a statement.
type Plan struct {
	*Bound
	Root    Node
	Nodes   int // number of nodes, subqueries included
	Slots   int // column numbers are below this
	WorkMem int
}
