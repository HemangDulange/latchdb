package sql

import (
	"strconv"
	"strings"

	"github.com/HemangDulange/latchdb/internal/pgerr"
)

// maxDepth limits nesting, so that hostile input cannot overflow the stack.
const maxDepth = 500

// reserved words cannot be used as a column or table name without quotes.
var reserved = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`all and as asc between by case cast check constraint create cross default
		delete desc distinct else end except exists false for foreign from full group having in inner insert
		intersect into is join left like ilike limit natural not null offset on or order outer primary references
		returning right select set table then to true union unique update using values when where with`) {
		reserved[w] = true
	}
}

type parser struct {
	lex   lexer
	tok   token
	prev  token
	depth int
}

// parseError unwinds the parser to Parse.
type parseError struct{ err error }

// Parse reads a string of statements separated by semicolons.
func Parse(src string) (stmts []Statement, err error) {
	p := &parser{lex: lexer{src: src}}
	defer func() {
		if r := recover(); r != nil {
			pe, ok := r.(parseError)
			if !ok {
				panic(r)
			}
			stmts, err = nil, pe.err
		}
	}()
	p.advance()
	for {
		for p.op(";") {
		}
		if p.tok.kind == tokEOF {
			return stmts, nil
		}
		stmts = append(stmts, p.statement())
		if p.tok.kind != tokEOF {
			p.expectOp(";")
		}
	}
}

// ParseExpr reads a single expression, such as a stored column default.
func ParseExpr(src string) (x Expr, err error) {
	p := &parser{lex: lexer{src: src}}
	defer func() {
		if r := recover(); r != nil {
			pe, ok := r.(parseError)
			if !ok {
				panic(r)
			}
			x, err = nil, pe.err
		}
	}()
	p.advance()
	x = p.expr()
	if p.tok.kind != tokEOF {
		p.unexpected()
	}
	return x, nil
}

func (p *parser) fail(err error) { panic(parseError{err}) }

func (p *parser) advance() {
	p.prev = p.tok
	t, err := p.lex.next()
	if err != nil {
		p.fail(err)
	}
	p.tok = t
}

// peek returns the token after the current one.
func (p *parser) peek() token {
	save := p.lex
	t, err := p.lex.next()
	p.lex = save
	if err != nil {
		return token{}
	}
	return t
}

func (p *parser) unexpected() {
	if p.tok.kind == tokEOF {
		p.fail(pgerr.At(p.tok.pos, pgerr.SyntaxError, "syntax error at end of input"))
	}
	p.fail(pgerr.At(p.tok.pos, pgerr.SyntaxError, "syntax error at or near %q", p.lex.src[p.tok.pos-1:p.tok.end-1]))
}

func (p *parser) unsupported(what string) {
	p.fail(pgerr.At(p.tok.pos, pgerr.FeatureNotSupported, "%s is not supported", what))
}

func (p *parser) enter() {
	if p.depth++; p.depth > maxDepth {
		p.fail(pgerr.At(p.tok.pos, pgerr.StatementTooComplex, "statement is nested too deeply"))
	}
}

func (p *parser) leave() { p.depth-- }

func (p *parser) isKw(w string) bool { return p.tok.kind == tokIdent && p.tok.text == w }
func (p *parser) isOp(s string) bool { return p.tok.kind == tokOp && p.tok.text == s }

// kw consumes a sequence of keywords if the first one is there; the others must
// then follow.
func (p *parser) kw(words ...string) bool {
	if !p.isKw(words[0]) {
		return false
	}
	p.advance()
	for _, w := range words[1:] {
		p.expectKw(w)
	}
	return true
}

func (p *parser) op(s string) bool {
	if !p.isOp(s) {
		return false
	}
	p.advance()
	return true
}

func (p *parser) expectKw(w string) {
	if !p.kw(w) {
		p.unexpected()
	}
}

func (p *parser) expectOp(s string) {
	if !p.op(s) {
		p.unexpected()
	}
}

func (p *parser) isName() bool {
	return p.tok.kind == tokQuoted || p.tok.kind == tokIdent && !reserved[p.tok.text]
}

func (p *parser) name() Name {
	if !p.isName() {
		p.unexpected()
	}
	n := Name{At(p.tok.pos), p.tok.text}
	p.advance()
	return n
}

// tableName accepts a schema in front of a table only if it is "public".
func (p *parser) tableName() Name {
	n := p.name()
	if p.op(".") {
		if n.Text != "public" {
			p.fail(pgerr.At(n.Pos(), "3F000", "schema %q does not exist", n.Text))
		}
		n = p.name()
	}
	return n
}

func list[T any](p *parser, item func() T) []T {
	out := []T{item()}
	for p.op(",") {
		out = append(out, item())
	}
	return out
}

func (p *parser) nameList() []Name {
	p.expectOp("(")
	l := list(p, p.name)
	p.expectOp(")")
	return l
}

func (p *parser) statement() Statement {
	p.enter()
	defer p.leave()
	switch {
	case p.isKw("select") || p.isKw("values") || p.isOp("("):
		return p.query()
	case p.kw("insert", "into"):
		return p.insert()
	case p.kw("update"):
		return p.update()
	case p.kw("delete", "from"):
		return p.delete()
	case p.kw("create"):
		return p.create()
	case p.kw("drop"):
		return p.drop()
	case p.kw("begin"):
		if !p.kw("transaction") {
			p.kw("work")
		}
		return &Begin{p.isolation()}
	case p.kw("start", "transaction"):
		return &Begin{p.isolation()}
	case p.kw("commit"), p.kw("end"):
		if !p.kw("transaction") {
			p.kw("work")
		}
		return &Commit{}
	case p.kw("rollback"), p.kw("abort"):
		if !p.kw("transaction") {
			p.kw("work")
		}
		if p.isKw("to") {
			p.unsupported("SAVEPOINT")
		}
		return &Rollback{}
	case p.kw("analyze"), p.kw("analyse"):
		return &Analyze{p.tableNames()}
	case p.kw("vacuum"):
		analyze := p.kw("analyze")
		return &Vacuum{p.tableNames(), analyze}
	case p.kw("checkpoint"):
		return &Checkpoint{}
	case p.kw("explain"):
		return p.explain()
	case p.kw("set"):
		return p.set()
	case p.kw("reset"):
		return &Set{Name: p.name().Text, Default: true}
	case p.kw("deallocate"):
		p.kw("prepare")
		if p.kw("all") {
			return &Deallocate{}
		}
		return &Deallocate{p.name().Text}
	case p.kw("show"):
		if p.kw("transaction", "isolation", "level") {
			return &Show{"transaction_isolation"}
		}
		return &Show{p.settingName()}
	}
	for _, w := range []string{"alter", "with", "savepoint", "release", "copy", "truncate", "grant", "declare", "fetch", "lock", "prepare", "execute", "listen", "notify"} {
		if p.isKw(w) {
			p.unsupported(strings.ToUpper(w))
		}
	}
	p.unexpected()
	return nil
}

func (p *parser) tableNames() []Name {
	if !p.isName() {
		return nil
	}
	return list(p, p.tableName)
}

func (p *parser) isolation() string {
	level := ""
	for {
		switch {
		case p.kw("isolation", "level"):
			switch {
			case p.kw("serializable"):
				level = "serializable"
			case p.kw("repeatable", "read"), p.kw("snapshot"):
				level = "snapshot"
			case p.kw("read"):
				// Both are served by the stricter snapshot isolation.
				if !p.kw("committed") {
					p.expectKw("uncommitted")
				}
				level = "snapshot"
			default:
				p.unexpected()
			}
		case p.kw("read"):
			if !p.kw("write") {
				p.expectKw("only")
			}
		default:
			return level
		}
		p.op(",")
	}
}

func (p *parser) settingName() string {
	n := p.name().Text
	for p.op(".") {
		n += "." + p.name().Text
	}
	return n
}

func (p *parser) set() Statement {
	session := p.kw("session")
	if !session {
		p.kw("local")
	}
	if p.isKw("characteristics") {
		p.kw("characteristics", "as", "transaction")
		return &SetTransaction{p.isolation(), true}
	}
	if p.kw("transaction") {
		return &SetTransaction{p.isolation(), false}
	}
	s := &Set{}
	if p.isKw("time") && p.peek().text == "zone" {
		p.kw("time", "zone")
		s.Name = "timezone"
	} else {
		s.Name = p.settingName()
		if !p.op("=") {
			p.expectKw("to")
		}
	}
	if p.kw("default") {
		s.Default = true
		return s
	}
	var parts []string
	for {
		neg := ""
		if p.op("-") {
			neg = "-"
		}
		switch p.tok.kind {
		case tokString, tokInt, tokFloat, tokIdent, tokQuoted:
			parts = append(parts, neg+p.tok.text)
			p.advance()
		default:
			p.unexpected()
		}
		if !p.op(",") {
			break
		}
	}
	s.Value = strings.Join(parts, ", ")
	return s
}

func (p *parser) explain() Statement {
	e := &Explain{}
	if p.op("(") {
		for {
			switch {
			case p.kw("analyze"):
				e.Analyze = !p.kw("false")
				p.kw("true")
			case p.kw("format"):
				switch {
				case p.kw("json"):
					e.JSON = true
				case p.kw("text"):
				default:
					p.unexpected()
				}
			case p.kw("costs"), p.kw("timing"), p.kw("buffers"), p.kw("verbose"), p.kw("summary"):
				if !p.kw("true") && !p.kw("false") && !p.kw("on") {
					p.kw("off")
				}
			default:
				p.unexpected()
			}
			if !p.op(",") {
				break
			}
		}
		p.expectOp(")")
	} else {
		e.Analyze = p.kw("analyze")
		p.kw("verbose")
	}
	e.Stmt = p.statement()
	switch e.Stmt.(type) {
	case *Select, *Insert, *Update, *Delete:
		return e
	}
	p.fail(pgerr.New(pgerr.SyntaxError, "only SELECT, INSERT, UPDATE and DELETE can be explained"))
	return nil
}

func (p *parser) ifNotExists() bool { return p.kw("if", "not", "exists") }

func (p *parser) create() Statement {
	unique := p.kw("unique")
	if p.kw("index") {
		c := &CreateIndex{Unique: unique}
		p.kw("concurrently")
		c.IfNotExists = p.ifNotExists()
		if !p.isKw("on") {
			c.Index = p.tableName()
		}
		p.expectKw("on")
		c.Table = p.tableName()
		if p.kw("using") {
			if m := p.name(); m.Text != "btree" {
				p.fail(pgerr.At(m.Pos(), pgerr.UndefinedObject, "access method %q does not exist", m.Text))
			}
		}
		p.expectOp("(")
		c.Columns = list(p, func() IndexColumn {
			ic := IndexColumn{Name: p.name()}
			if !p.kw("asc") {
				ic.Desc = p.kw("desc")
			}
			return ic
		})
		p.expectOp(")")
		if p.isKw("where") {
			p.unsupported("a partial index")
		}
		return c
	}
	if unique || !p.isKw("table") {
		for _, w := range []string{"view", "schema", "sequence", "function", "type", "trigger", "database", "extension", "temp", "temporary"} {
			if p.isKw(w) {
				p.unsupported("CREATE " + strings.ToUpper(w))
			}
		}
		p.unexpected()
	}
	p.advance()
	c := &CreateTable{IfNotExists: p.ifNotExists()}
	c.Table = p.tableName()
	p.expectOp("(")
	if p.op(")") {
		return c
	}
	for {
		constraint := ""
		if p.kw("constraint") {
			constraint = p.name().Text
		}
		switch {
		case p.kw("primary", "key"):
			c.Keys = append(c.Keys, TableKey{constraint, true, p.nameList()})
		case p.kw("unique"):
			c.Keys = append(c.Keys, TableKey{constraint, false, p.nameList()})
		case p.isKw("foreign") || p.isKw("check"):
			p.unsupported(strings.ToUpper(p.tok.text) + " constraint")
		case constraint != "":
			p.unexpected()
		default:
			c.Columns = append(c.Columns, p.columnDef())
		}
		if !p.op(",") {
			break
		}
	}
	p.expectOp(")")
	return c
}

func (p *parser) columnDef() ColumnDef {
	d := ColumnDef{Name: p.name()}
	d.Type = p.typeName()
	for {
		if p.kw("constraint") {
			p.name()
		}
		switch {
		case p.kw("not", "null"):
			d.NotNull = true
		case p.kw("null"):
		case p.kw("primary", "key"):
			d.PrimaryKey, d.NotNull = true, true
		case p.kw("unique"):
			d.Unique = true
		case p.kw("default"):
			from := p.tok.pos
			d.Default = p.exprPrec(precAdd) // a comparison would swallow NOT NULL
			d.DefaultSQL = p.lex.src[from-1 : p.prev.end-1]
		case p.isKw("references") || p.isKw("check"):
			p.unsupported(strings.ToUpper(p.tok.text) + " constraint")
		default:
			return d
		}
	}
}

func (p *parser) typeName() Type {
	if p.tok.kind != tokIdent {
		p.unexpected()
	}
	pos, n := p.tok.pos, p.tok.text
	p.advance()
	switch n {
	case "double":
		p.expectKw("precision")
		n = "double precision"
	case "character":
		if p.kw("varying") {
			n = "character varying"
		}
	case "timestamp":
		p.precision()
		if p.kw("with", "time", "zone") {
			p.fail(pgerr.At(pos, pgerr.FeatureNotSupported, "type timestamp with time zone is not supported"))
		}
		p.kw("without", "time", "zone")
	}
	t, ok := TypeByName(n)
	if !ok {
		p.fail(pgerr.At(pos, pgerr.UndefinedObject, "type %q does not exist", n))
	}
	if t == Text && p.isOp("(") {
		p.unsupported("a length limit for text")
	}
	if p.isOp("[") {
		p.unsupported("an array type")
	}
	return t
}

func (p *parser) precision() {
	if p.op("(") {
		if p.tok.kind != tokInt {
			p.unexpected()
		}
		p.advance()
		p.expectOp(")")
	}
}

func (p *parser) drop() Statement {
	isTable := p.kw("table")
	if !isTable && !p.kw("index") {
		p.unexpected()
	}
	ifExists := p.kw("if", "exists")
	names := list(p, p.tableName)
	if !p.kw("cascade") {
		p.kw("restrict")
	}
	if isTable {
		return &DropTable{names, ifExists}
	}
	return &DropIndex{names, ifExists}
}

func (p *parser) insert() Statement {
	s := &Insert{Table: p.tableName()}
	if p.isOp("(") {
		s.Columns = p.nameList()
	}
	if p.kw("default", "values") {
		s.DefaultValues = true
	} else {
		if !p.isKw("values") && !p.isKw("select") && !p.isOp("(") {
			p.unexpected()
		}
		s.Query = p.query()
	}
	if p.isKw("on") {
		p.unsupported("ON CONFLICT")
	}
	s.Returning = p.returning()
	return s
}

func (p *parser) returning() []SelectItem {
	if !p.kw("returning") {
		return nil
	}
	return list(p, p.selectItem)
}

func (p *parser) dmlAlias() string {
	if p.kw("as") || p.isName() {
		return p.name().Text
	}
	return ""
}

func (p *parser) update() Statement {
	s := &Update{Table: p.tableName()}
	s.Alias = p.dmlAlias()
	p.expectKw("set")
	s.Set = list(p, func() Assignment {
		a := Assignment{Column: p.name()}
		p.expectOp("=")
		if !p.kw("default") {
			a.Value = p.expr()
		}
		return a
	})
	if p.isKw("from") {
		p.unsupported("UPDATE ... FROM")
	}
	if p.kw("where") {
		s.Where = p.expr()
	}
	s.Returning = p.returning()
	return s
}

func (p *parser) delete() Statement {
	s := &Delete{Table: p.tableName()}
	s.Alias = p.dmlAlias()
	if p.isKw("using") {
		p.unsupported("DELETE ... USING")
	}
	if p.kw("where") {
		s.Where = p.expr()
	}
	s.Returning = p.returning()
	return s
}

func (p *parser) query() *Select {
	p.enter()
	defer p.leave()
	s := &Select{At: At(p.tok.pos)}
	if p.op("(") { // a query in parentheses, possibly with more clauses behind
		s = p.query()
		p.expectOp(")")
		if !p.isKw("order") && !p.isKw("limit") && !p.isKw("offset") {
			p.noSetOp()
			return s
		}
		if s.OrderBy != nil || s.Limit != nil || s.Offset != nil {
			p.unexpected()
		}
	} else if p.kw("values") {
		s.Values = list(p, func() []Expr {
			p.expectOp("(")
			row := list(p, func() Expr {
				if p.kw("default") {
					return nil
				}
				return p.expr()
			})
			p.expectOp(")")
			return row
		})
	} else {
		p.expectKw("select")
		if p.kw("distinct") {
			if p.isKw("on") {
				p.unsupported("DISTINCT ON")
			}
			s.Distinct = true
		} else {
			p.kw("all")
		}
		if !p.isKw("from") && !p.isOp(")") && p.tok.kind != tokEOF {
			s.Items = list(p, p.selectItem)
		}
		if p.kw("from") {
			s.From = list(p, p.tableRef)
		}
		if p.kw("where") {
			s.Where = p.expr()
		}
		if p.kw("group", "by") {
			s.GroupBy = list(p, p.expr)
		}
		if p.kw("having") {
			s.Having = p.expr()
		}
	}
	p.noSetOp()
	if p.kw("order", "by") {
		s.OrderBy = list(p, func() OrderItem {
			o := OrderItem{X: p.expr()}
			if !p.kw("asc") {
				o.Desc = p.kw("desc")
			}
			o.NullsFirst = o.Desc
			if p.kw("nulls") {
				if o.NullsFirst = p.kw("first"); !o.NullsFirst {
					p.expectKw("last")
				}
			}
			return o
		})
	}
	for range 2 {
		switch {
		case s.Limit == nil && p.kw("limit"):
			if p.kw("all") {
				s.Limit = &Literal{At(p.prev.pos), Null}
			} else {
				s.Limit = p.expr()
			}
		case s.Offset == nil && p.kw("offset"):
			s.Offset = p.expr()
			if !p.kw("rows") {
				p.kw("row")
			}
		}
	}
	if p.isKw("for") {
		p.unsupported("SELECT ... FOR UPDATE")
	}
	return s
}

func (p *parser) noSetOp() {
	if p.isKw("union") || p.isKw("intersect") || p.isKw("except") {
		p.unsupported(strings.ToUpper(p.tok.text))
	}
}

func (p *parser) selectItem() SelectItem {
	it := SelectItem{At: At(p.tok.pos)}
	if p.op("*") {
		it.Star = true
		return it
	}
	if p.isName() && p.peek().text == "." && p.peek().kind == tokOp {
		// Look two tokens ahead for "table.*".
		saveLex, saveTok, savePrev := p.lex, p.tok, p.prev
		n := p.name()
		p.advance()
		if p.op("*") {
			it.Star, it.Table = true, n.Text
			return it
		}
		p.lex, p.tok, p.prev = saveLex, saveTok, savePrev
	}
	it.X = p.expr()
	if p.kw("as") {
		// Any word can follow AS.
		if p.tok.kind != tokIdent && p.tok.kind != tokQuoted {
			p.unexpected()
		}
		it.Alias = p.tok.text
		p.advance()
	} else if p.isName() {
		it.Alias = p.name().Text
	}
	return it
}

func (p *parser) tableRef() TableRef {
	p.enter()
	defer p.leave()
	left := p.tablePrimary()
	for {
		j := &Join{At: At(p.tok.pos), Left: left, Kind: "inner"}
		switch {
		case p.kw("join"), p.kw("inner", "join"):
		case p.kw("cross", "join"):
			j.Kind = "cross"
		case p.isKw("left"):
			p.advance()
			p.kw("outer")
			p.expectKw("join")
			j.Kind = "left"
		case p.isKw("right") || p.isKw("full") || p.isKw("natural"):
			p.unsupported(strings.ToUpper(p.tok.text) + " JOIN")
		default:
			return left
		}
		j.Right = p.tablePrimary()
		if j.Kind != "cross" {
			if p.kw("using") {
				j.Using = p.nameList()
			} else {
				p.expectKw("on")
				j.On = p.expr()
			}
		}
		left = j
	}
}

func (p *parser) tableAlias() (alias string, cols []string) {
	if p.kw("as") || p.isName() {
		alias = p.name().Text
		if p.isOp("(") {
			for _, n := range p.nameList() {
				cols = append(cols, n.Text)
			}
		}
	}
	return alias, cols
}

func (p *parser) tablePrimary() TableRef {
	at := At(p.tok.pos)
	if p.op("(") {
		if p.isKw("select") || p.isKw("values") || p.isOp("(") && p.startsQuery() {
			d := &Derived{At: at, Query: p.query()}
			p.expectOp(")")
			d.Alias, d.Columns = p.tableAlias()
			if d.Alias == "" {
				p.fail(pgerr.At(int(at), pgerr.SyntaxError, "subquery in FROM must have an alias"))
			}
			return d
		}
		t := p.tableRef()
		p.expectOp(")")
		return t
	}
	if p.isName() && p.peek().text == "(" {
		f := &FuncTable{At: at}
		n := p.name()
		p.advance()
		f.Func = p.call(n)
		f.Alias, f.Columns = p.tableAlias()
		if f.Alias == "" {
			f.Alias = n.Text
		}
		return f
	}
	t := &TableName{Name: p.tableName()}
	var cols []string
	t.Alias, cols = p.tableAlias()
	if cols != nil {
		p.unsupported("a column alias list for a table")
	}
	return t
}

// startsQuery looks past opening parentheses for SELECT or VALUES.
func (p *parser) startsQuery() bool {
	save := p.lex
	defer func() { p.lex = save }()
	for {
		t, err := p.lex.next()
		if err != nil {
			return false
		}
		if t.kind == tokOp && t.text == "(" {
			continue
		}
		return t.kind == tokIdent && (t.text == "select" || t.text == "values")
	}
}

// Operator precedence, from loosest to tightest.
const (
	precOr = iota + 1
	precAnd
	precNot
	precIs
	precCompare
	precLike // LIKE, IN, BETWEEN
	precOther
	precAdd
	precMul
	precUnary
	precCast
)

func (p *parser) expr() Expr { return p.exprPrec(precOr) }

func (p *parser) exprPrec(min int) Expr {
	p.enter()
	defer p.leave()
	x := p.prefix()
	// Chains of operators are parsed in a loop but make a deep tree, so they
	// count towards the limit too.
	chain := 0
	defer func() { p.depth -= chain }()
	for {
		next := p.infix(x, min)
		if next == nil {
			return x
		}
		x = next
		chain++
		p.enter()
	}
}

var binaryOps = map[string]int{
	"=": precCompare, "<>": precCompare, "<": precCompare, "<=": precCompare, ">": precCompare, ">=": precCompare,
	"||": precOther, "+": precAdd, "-": precAdd, "*": precMul, "/": precMul, "%": precMul,
}

// infix parses an operator behind x that binds at least as tightly as min, or
// returns nil.
func (p *parser) infix(x Expr, min int) Expr {
	at := At(p.tok.pos)
	if p.tok.kind == tokOp {
		op := p.tok.text
		if op == "::" && min <= precCast {
			p.advance()
			return &CastExpr{at, x, p.typeName()}
		}
		prec, ok := binaryOps[op]
		if !ok || prec < min {
			return nil
		}
		p.advance()
		y := p.exprPrec(prec + 1)
		if prec == precCompare && p.tok.kind == tokOp && binaryOps[p.tok.text] == precCompare {
			p.unexpected() // comparisons do not chain
		}
		return &Binary{at, op, x, y}
	}
	if p.tok.kind != tokIdent {
		return nil
	}
	switch p.tok.text {
	case "or":
		if min <= precOr {
			p.advance()
			return &Binary{at, "or", x, p.exprPrec(precAnd)}
		}
	case "and":
		if min <= precAnd {
			p.advance()
			return &Binary{at, "and", x, p.exprPrec(precNot)}
		}
	case "is":
		if min <= precIs {
			p.advance()
			return p.isTest(at, x)
		}
	case "isnull", "notnull":
		if min <= precIs {
			not := p.tok.text == "notnull"
			p.advance()
			return negate(at, &Unary{at, "is null", x}, not)
		}
	case "not", "like", "ilike", "in", "between":
		if min > precLike {
			return nil
		}
		not := p.kw("not")
		switch {
		case p.kw("like"):
			return negate(at, p.like(at, "like", x), not)
		case p.kw("ilike"):
			return negate(at, p.like(at, "ilike", x), not)
		case p.kw("in"):
			return negate(at, p.in(at, x), not)
		case p.kw("between"):
			lo := p.exprPrec(precOther)
			p.expectKw("and")
			hi := p.exprPrec(precOther)
			return negate(at, &Binary{at, "and", &Binary{at, ">=", x, lo}, &Binary{at, "<=", x, hi}}, not)
		}
		p.unexpected()
	}
	return nil
}

func negate(at At, x Expr, not bool) Expr {
	if not {
		return &Unary{at, "not", x}
	}
	return x
}

func (p *parser) like(at At, op string, x Expr) Expr {
	y := p.exprPrec(precOther)
	if p.isKw("escape") {
		p.unsupported("LIKE ... ESCAPE")
	}
	return &Binary{at, op, x, y}
}

func (p *parser) in(at At, x Expr) Expr {
	p.expectOp("(")
	if p.isKw("select") || p.isKw("values") || p.isOp("(") && p.startsQuery() {
		q := p.query()
		p.expectOp(")")
		return &SubqueryExpr{at, "in", x, q}
	}
	l := list(p, p.expr)
	p.expectOp(")")
	return &InList{at, x, l}
}

func (p *parser) isTest(at At, x Expr) Expr {
	not := p.kw("not")
	switch {
	case p.kw("null"):
		return negate(at, &Unary{at, "is null", x}, not)
	case p.kw("unknown"):
		return negate(at, &Unary{at, "is unknown", x}, not)
	case p.kw("true"):
		return negate(at, &Unary{at, "is true", x}, not)
	case p.kw("false"):
		return negate(at, &Unary{at, "is false", x}, not)
	case p.kw("distinct", "from"):
		return negate(at, &Binary{at, "is distinct from", x, p.exprPrec(precCompare)}, not)
	}
	p.unexpected()
	return nil
}

func (p *parser) prefix() Expr {
	at := At(p.tok.pos)
	t := p.tok
	switch t.kind {
	case tokInt:
		p.advance()
		return &Literal{at, intLiteral(t.text)}
	case tokFloat:
		p.advance()
		d, err := ParseText(t.text, Float8)
		if err != nil {
			p.fail(pgerr.At(t.pos, pgerr.NumericOutOfRange, "%q is out of range for type double precision", t.text))
		}
		return &Literal{at, d}
	case tokString:
		p.advance()
		return &Literal{at, NewUnknown(t.text)}
	case tokParam:
		p.advance()
		n, err := strconv.Atoi(t.text)
		if err != nil || n < 1 || n > 65535 {
			p.fail(pgerr.At(t.pos, pgerr.UndefinedParameter, "there is no parameter $%s", t.text))
		}
		return &ParamRef{at, n}
	case tokOp:
		switch t.text {
		case "-", "+":
			p.advance()
			if t.text == "-" && p.tok.kind == tokInt && p.tok.text == "9223372036854775808" {
				p.advance() // the smallest bigint has no positive counterpart
				return &Literal{at, NewInt8(-1 << 63)}
			}
			x := p.exprPrec(precUnary)
			if l, ok := x.(*Literal); ok && t.text == "-" && l.Value.Type().IsInt() && l.Value.Int() != -1<<63 {
				return &Literal{at, intLiteral("-" + l.Value.String())}
			}
			return &Unary{at, t.text, x}
		case "(":
			p.advance()
			if p.isKw("select") || p.isKw("values") || p.isOp("(") && p.startsQuery() {
				q := p.query()
				p.expectOp(")")
				return &SubqueryExpr{at, "scalar", nil, q}
			}
			x := p.expr()
			p.expectOp(")")
			return x
		}
	case tokIdent:
		switch t.text {
		case "null":
			p.advance()
			return &Literal{at, Null}
		case "true", "false":
			p.advance()
			return &Literal{at, NewBool(t.text == "true")}
		case "not":
			p.advance()
			return &Unary{at, "not", p.exprPrec(precNot)}
		case "case":
			p.advance()
			return p.caseExpr(at)
		case "cast":
			p.advance()
			p.expectOp("(")
			x := p.expr()
			p.expectKw("as")
			typ := p.typeName()
			p.expectOp(")")
			return &CastExpr{at, x, typ}
		case "exists":
			p.advance()
			p.expectOp("(")
			q := p.query()
			p.expectOp(")")
			return &SubqueryExpr{at, "exists", nil, q}
		case "left", "right":
			if p.peek().text == "(" {
				p.advance()
				p.advance()
				return p.call(Name{at, t.text})
			}
		case "timestamp":
			if p.peek().kind == tokString { // timestamp '2024-01-01'
				p.advance()
				s := p.tok.text
				p.advance()
				return &CastExpr{at, &Literal{at, NewUnknown(s)}, Timestamp}
			}
		case "current_timestamp", "localtimestamp":
			p.advance()
			return &FuncCall{At: at, Name: "now"}
		case "current_user", "session_user", "user", "current_catalog", "current_schema":
			if p.peek().text != "." {
				p.advance()
				if p.op("(") {
					p.expectOp(")")
				}
				return &FuncCall{At: at, Name: t.text}
			}
		}
	}
	if !p.isName() {
		p.unexpected()
	}
	n := p.name()
	if n.Text == "pg_catalog" && p.op(".") {
		n = p.name()
	}
	if p.op("(") {
		return p.call(n)
	}
	if p.op(".") {
		c := p.name()
		return &ColumnRef{n.At, n.Text, c.Text}
	}
	return &ColumnRef{n.At, "", n.Text}
}

// intLiteral gives a literal the smallest type it fits, like PostgreSQL, except
// that one beyond bigint becomes a double.
func intLiteral(s string) Datum {
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		f, _ := strconv.ParseFloat(s, 64)
		return NewFloat(f)
	}
	if int64(int32(v)) == v {
		return NewInt4(v)
	}
	return NewInt8(v)
}

// call parses arguments; the opening parenthesis has been consumed.
func (p *parser) call(n Name) *FuncCall {
	f := &FuncCall{At: n.At, Name: n.Text}
	if p.op("*") {
		f.Star = true
		p.expectOp(")")
		return f
	}
	if p.op(")") {
		return f
	}
	if p.kw("distinct") {
		f.Distinct = true
	} else {
		p.kw("all")
	}
	f.Args = list(p, p.expr)
	if (n.Text == "substring") && p.kw("from") { // substring(s from a for b)
		f.Args = append(f.Args, p.expr())
		if p.kw("for") {
			f.Args = append(f.Args, p.expr())
		}
	}
	p.expectOp(")")
	if p.isKw("over") && p.peek().text == "(" {
		p.unsupported("a window function")
	}
	if p.isKw("filter") && p.peek().text == "(" {
		p.unsupported("FILTER")
	}
	return f
}

func (p *parser) caseExpr(at At) Expr {
	c := &CaseExpr{At: at}
	if !p.isKw("when") {
		c.Operand = p.expr()
	}
	for p.kw("when") {
		w := When{Cond: p.expr()}
		p.expectKw("then")
		w.Result = p.expr()
		c.Whens = append(c.Whens, w)
	}
	if len(c.Whens) == 0 {
		p.unexpected()
	}
	if p.kw("else") {
		c.Else = p.expr()
	}
	p.expectKw("end")
	return c
}
