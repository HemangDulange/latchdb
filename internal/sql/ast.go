package sql

// Statement is a parsed statement.
type Statement interface{ stmt() }

// Expr is a parsed expression. Pos is its 1-based byte position in the query.
type Expr interface{ Pos() int }

// At is the position of a syntax node.
type At int

// Pos returns the position.
func (a At) Pos() int { return int(a) }

// Name is an identifier with its position.
type Name struct {
	At
	Text string
}

// Expressions.
type (
	// Literal is a constant. String literals have type Unknown.
	Literal struct {
		At
		Value Datum
	}
	// ColumnRef is a column, possibly qualified by a table.
	ColumnRef struct {
		At
		Table, Column string
	}
	// ParamRef is $N.
	ParamRef struct {
		At
		N int
	}
	// Unary is an operator with one operand: "-", "+", "not", "is null", "is
	// true", "is false", "is unknown".
	Unary struct {
		At
		Op string
		X  Expr
	}
	// Binary is an operator with two operands, including "and", "or", "like",
	// "ilike" and "is distinct from".
	Binary struct {
		At
		Op   string
		X, Y Expr
	}
	// InList is X IN (a, b, c).
	InList struct {
		At
		X    Expr
		List []Expr
	}
	// SubqueryExpr is a query used as a value. Kind is "in", "exists" or
	// "scalar".
	SubqueryExpr struct {
		At
		Kind  string
		X     Expr // for "in"
		Query *Select
	}
	// FuncCall is a function or aggregate call.
	FuncCall struct {
		At
		Name     string
		Args     []Expr
		Star     bool // count(*)
		Distinct bool
	}
	// CaseExpr is CASE. Operand is nil in the form with conditions.
	CaseExpr struct {
		At
		Operand Expr
		Whens   []When
		Else    Expr
	}
	// CastExpr is CAST(X AS T) or X::T.
	CastExpr struct {
		At
		X    Expr
		Type Type
	}
)

// When is a branch of CASE.
type When struct{ Cond, Result Expr }

// FROM items.
type (
	// TableRef is something in FROM.
	TableRef interface{ Pos() int }
	// TableName is a table. Alias is empty if there is none.
	TableName struct {
		Name
		Alias string
	}
	// Derived is a subquery in FROM.
	Derived struct {
		At
		Query   *Select
		Alias   string
		Columns []string
	}
	// FuncTable is generate_series in FROM.
	FuncTable struct {
		At
		Func    *FuncCall
		Alias   string
		Columns []string
	}
	// Join combines two FROM items. Kind is "inner", "left" or "cross".
	Join struct {
		At
		Kind        string
		Left, Right TableRef
		On          Expr
		Using       []Name
	}
)

// SelectItem is an output column. A star has X nil and possibly a table.
type SelectItem struct {
	At
	X     Expr
	Alias string
	Star  bool
	Table string
}

// OrderItem is an ORDER BY key.
type OrderItem struct {
	X          Expr
	Desc       bool
	NullsFirst bool
}

// Select is a query.
type Select struct {
	At
	Distinct      bool
	Items         []SelectItem
	From          []TableRef // comma-separated items
	Where         Expr
	GroupBy       []Expr
	Having        Expr
	OrderBy       []OrderItem
	Limit, Offset Expr
	Values        [][]Expr // VALUES lists instead of the rest
}

// ColumnDef is a column of CREATE TABLE.
type ColumnDef struct {
	Name
	Type       Type
	NotNull    bool
	Default    Expr
	DefaultSQL string // the source text of Default
	PrimaryKey bool
	Unique     bool
}

// TableKey is a PRIMARY KEY or UNIQUE constraint of CREATE TABLE.
type TableKey struct {
	Name    string
	Primary bool
	Columns []Name
}

// IndexColumn is a column of CREATE INDEX.
type IndexColumn struct {
	Name
	Desc bool
}

// Assignment is a SET item of UPDATE. A nil Value means DEFAULT.
type Assignment struct {
	Column Name
	Value  Expr
}

// Statements.
type (
	CreateTable struct {
		Table       Name
		IfNotExists bool
		Columns     []ColumnDef
		Keys        []TableKey
	}
	DropTable struct {
		Tables   []Name
		IfExists bool
	}
	CreateIndex struct {
		Index       Name // may be empty
		Table       Name
		IfNotExists bool
		Unique      bool
		Columns     []IndexColumn
	}
	DropIndex struct {
		Indexes  []Name
		IfExists bool
	}
	// Insert adds rows. A nil expression in a VALUES row means DEFAULT.
	Insert struct {
		Table         Name
		Columns       []Name
		Query         *Select // nil for DEFAULT VALUES
		Returning     []SelectItem
		DefaultValues bool
	}
	Update struct {
		Table     Name
		Alias     string
		Set       []Assignment
		Where     Expr
		Returning []SelectItem
	}
	Delete struct {
		Table     Name
		Alias     string
		Where     Expr
		Returning []SelectItem
	}
	// Begin starts a transaction. Isolation is empty, "serializable" or
	// "snapshot".
	Begin    struct{ Isolation string }
	Commit   struct{}
	Rollback struct{}
	// SetTransaction changes the isolation level, of this transaction or of the
	// session's later ones.
	SetTransaction struct {
		Isolation string
		Session   bool
	}
	Analyze struct{ Tables []Name }
	Vacuum  struct {
		Tables  []Name
		Analyze bool
	}
	Checkpoint struct{}
	Explain    struct {
		Analyze bool
		JSON    bool
		Stmt    Statement
	}
	// Set changes a session setting; an empty Value with Default set resets it.
	Set struct {
		Name    string
		Value   string
		Default bool
	}
	Show struct{ Name string }
	// Deallocate forgets a prepared statement, or all if Name is empty.
	Deallocate struct{ Name string }
)

func (*Select) stmt()         {}
func (*CreateTable) stmt()    {}
func (*DropTable) stmt()      {}
func (*CreateIndex) stmt()    {}
func (*DropIndex) stmt()      {}
func (*Insert) stmt()         {}
func (*Update) stmt()         {}
func (*Delete) stmt()         {}
func (*Begin) stmt()          {}
func (*Commit) stmt()         {}
func (*Rollback) stmt()       {}
func (*SetTransaction) stmt() {}
func (*Analyze) stmt()        {}
func (*Vacuum) stmt()         {}
func (*Checkpoint) stmt()     {}
func (*Explain) stmt()        {}
func (*Set) stmt()            {}
func (*Show) stmt()           {}
func (*Deallocate) stmt()     {}
