package plan

import (
	"math"
	"math/rand/v2"
)

// Options influence planning.
type Options struct {
	// WorkMem is how much memory in bytes a sort, hash join or aggregation may
	// use before it writes to disk; 0 means 4 MB.
	WorkMem int
	// Each of these rules out one way to run a query, as far as another one
	// exists.
	NoIndex, NoHash, NoMerge, NoNestLoop bool
	// Naive turns off all optimization: tables are read in full and joined in the
	// written order with nested loops. It serves as a reference in tests.
	Naive bool
	// Worst picks the most expensive plan instead of the cheapest, for comparing
	// the two.
	Worst bool
	// Random, if set, picks any plan, for testing that all give the same result.
	Random *rand.Rand
}

func (o *Options) workMem() int {
	if o.WorkMem == 0 {
		return 4 << 20
	}
	return o.WorkMem
}

// planner plans one statement.
type planner struct {
	opts Options
	next ColID
	num  int
	info map[ColID]colInfo
	used ColSet // columns that occur in any expression
}

// Build makes a plan for a bound statement.
func Build(b *Bound, opts Options) *Plan {
	p := &planner{opts: opts, next: ColID(b.NumIDs), info: map[ColID]colInfo{}, used: ColSet{}}
	p.collect(b.Query)
	root := p.query(b.Query)
	p.number(root)
	return &Plan{Bound: b, Root: root, Nodes: p.num, Slots: int(p.next), WorkMem: opts.workMem()}
}

// collect notes every column that a query uses, and what is known about its
// tables.
func (p *planner) collect(q *Query) {
	expr := func(es ...Expr) {
		for _, e := range es {
			if e == nil {
				continue
			}
			p.used.columns(e)
			walk(e, func(x Expr) {
				if s, ok := x.(*Subquery); ok {
					p.collect(s.Query)
				}
			})
		}
	}
	var source func(Source)
	source = func(s Source) {
		switch s := s.(type) {
		case *Rel:
			rows, _ := tableSize(s.Table)
			for i, id := range s.Cols {
				in := colInfo{rows: rows}
				if s.Table.Stats != nil {
					in.stats = &s.Table.Stats.Columns[i]
				}
				p.info[id] = in
			}
		case *SubSource:
			p.collect(s.Query)
		case *Values:
			for _, r := range s.Rows {
				expr(r...)
			}
		case *Series:
			expr(s.From, s.To, s.Step)
		case *JoinSource:
			expr(s.On...)
			source(s.Left)
			source(s.Right)
		}
	}
	if q.From != nil {
		source(q.From)
	}
	expr(q.Where...)
	expr(q.Having...)
	expr(q.Limit, q.Offset)
	for _, it := range q.Items {
		expr(it.X)
		if c, ok := it.X.(*Col); ok { // passes on what is known about its source
			p.info[it.ID] = p.info[c.ID]
		}
	}
	for _, it := range q.Groups {
		expr(it.X)
	}
	for _, a := range q.Aggs {
		expr(a.Arg)
	}
}

// number gives every node its position, including those of subqueries.
func (p *planner) number(n Node) {
	n.Base().Num = p.num
	p.num++
	for _, in := range n.Inputs() {
		p.number(in)
	}
	for _, s := range Subqueries(n) {
		if s.Plan.Base().Num == 0 {
			p.number(s.Plan)
		}
	}
}

// Exprs returns the expressions a node evaluates.
func Exprs(n Node) []Expr {
	var out []Expr
	add := func(es ...Expr) {
		for _, e := range es {
			if e != nil {
				out = append(out, e)
			}
		}
	}
	switch n := n.(type) {
	case *SeqScan:
		add(n.Filter)
	case *IndexScan:
		add(n.Eq...)
		add(n.Lo, n.Hi, n.Filter)
	case *ValuesScan:
		for _, r := range n.Rows {
			add(r...)
		}
	case *SeriesScan:
		add(n.Series.From, n.Series.To, n.Series.Step)
	case *Filter:
		add(n.Cond)
	case *Project:
		add(n.Exprs...)
	case *NestLoop:
		add(n.Cond)
	case *HashJoin:
		add(n.LeftKeys...)
		add(n.RightKeys...)
		add(n.Cond)
	case *MergeJoin:
		add(n.LeftKeys...)
		add(n.RightKeys...)
		add(n.Cond)
	case *HashAgg:
		for _, g := range n.Groups {
			add(g.X)
		}
		for _, a := range n.Aggs {
			add(a.Arg)
		}
	case *Limit:
		add(n.Count, n.Offset)
	}
	return out
}

// Subqueries returns the subqueries in a node's expressions, each once.
func Subqueries(n Node) []*Subquery {
	var out []*Subquery
	seen := map[Node]bool{}
	for _, e := range Exprs(n) {
		walk(e, func(x Expr) {
			if s, ok := x.(*Subquery); ok && !seen[s.Plan] {
				seen[s.Plan] = true
				out = append(out, s)
			}
		})
	}
	return out
}

// planSubqueries plans every subquery in some expressions. Copies of the
// expressions made later share the plans.
func (p *planner) planSubqueries(es ...Expr) {
	for _, e := range es {
		if e == nil {
			continue
		}
		walk(e, func(x Expr) {
			if s, ok := x.(*Subquery); ok && s.Plan == nil {
				s.Plan = p.query(s.Query)
			}
		})
	}
}

func (p *planner) sourceSubqueries(s Source) {
	switch s := s.(type) {
	case *Values:
		for _, r := range s.Rows {
			p.planSubqueries(r...)
		}
	case *Series:
		p.planSubqueries(s.From, s.To, s.Step)
	case *JoinSource:
		p.planSubqueries(s.On...)
		p.sourceSubqueries(s.Left)
		p.sourceSubqueries(s.Right)
	}
}

func itemIDs(items []Item) []ColID {
	out := make([]ColID, len(items))
	for i, it := range items {
		out[i] = it.ID
	}
	return out
}

// query plans a query, including everything above its joins.
func (p *planner) query(q *Query) Node {
	semi, where := []semiJoin(nil), q.Where
	if !p.opts.Naive {
		semi, where = p.semiJoins(q)
	}
	if q.From != nil {
		p.sourceSubqueries(q.From)
	}
	p.planSubqueries(where...)
	p.planSubqueries(q.Having...)
	p.planSubqueries(q.Limit, q.Offset)
	for _, list := range [][]Item{q.Items, q.Groups} {
		for _, it := range list {
			p.planSubqueries(it.X)
		}
	}
	for _, a := range q.Aggs {
		p.planSubqueries(a.Arg)
	}

	rel := p.input(q, where, semi)
	limit := sortLimit(q)
	var n Node
	sorted := false
	if order, ok := inputOrder(q); ok && !q.Grouped && !q.Distinct && !p.opts.Naive {
		n, sorted = p.sorted(rel, order, limit), true // also right without ORDER BY
	} else {
		n = rel.best()
	}
	if q.Grouped {
		n = p.grouped(n, q)
	}
	in := n.Base()
	proj := &Project{Info: Info{Cols: itemIDs(q.Items), Rows: in.Rows, Start: in.Start, Cost: in.Cost}, In: n}
	for _, it := range q.Items {
		proj.Exprs = append(proj.Exprs, it.X)
	}
	proj.Cost += in.Rows * p.evalCost(proj.Exprs...)
	n = proj
	if q.Distinct {
		agg := &HashAgg{In: n}
		for _, it := range q.Items {
			agg.Groups = append(agg.Groups, Item{&Col{ID: it.ID, T: it.X.Type(), Name: it.Name}, it.ID, it.Name})
		}
		p.sizeAgg(agg)
		n = agg
	}
	if len(q.Order) > 0 && !sorted {
		n = p.sort(n, q.Order, limit)
	}
	if q.Limit != nil || q.Offset != nil {
		i := n.Base()
		l := &Limit{Info: Info{Cols: proj.Cols, Rows: i.Rows, Start: i.Start, Cost: i.Cost}, In: n, Count: q.Limit, Offset: q.Offset}
		if limit > 0 && float64(limit) < i.Rows {
			l.Rows = float64(limit)
			l.Cost = i.Start + (i.Cost-i.Start)*float64(limit)/i.Rows
		}
		n = l
	}
	if q.Visible < len(q.Items) { // drop the columns that only served for sorting
		i := n.Base()
		top := &Project{Info: Info{Cols: q.ids(), Rows: i.Rows, Start: i.Start, Cost: i.Cost}, In: n}
		for _, it := range q.Items[:q.Visible] {
			top.Exprs = append(top.Exprs, &Col{ID: it.ID, T: it.X.Type(), Name: it.Name})
		}
		n = top
	}
	return n
}

// inputOrder expresses ORDER BY in terms of the query's input, which is possible
// if all keys are plain columns.
func inputOrder(q *Query) ([]SortKey, bool) {
	var out []SortKey
	for _, k := range q.Order {
		for _, it := range q.Items {
			if it.ID != k.ID {
				continue
			}
			c, ok := it.X.(*Col)
			if !ok {
				return nil, false
			}
			out = append(out, SortKey{c.ID, k.Desc, k.NullsFirst, c.Name})
		}
	}
	return out, true
}

// grouped adds aggregation and HAVING.
func (p *planner) grouped(n Node, q *Query) Node {
	agg := &HashAgg{In: n, Groups: q.Groups, Aggs: q.Aggs}
	p.sizeAgg(agg)
	if c := conjunction(q.Having); c != nil {
		i := agg.Info
		f := &Filter{Info: Info{Cols: i.Cols, Rows: i.Rows * p.selectivity(c), Start: i.Start, Cost: i.Cost + i.Rows*p.evalCost(c)}, In: agg, Cond: c}
		return f
	}
	return agg
}

// sizeAgg fills in the output columns and estimates of an aggregation.
func (p *planner) sizeAgg(agg *HashAgg) {
	in := agg.In.Base()
	agg.Cols = itemIDs(agg.Groups)
	var work []Expr
	groups := 1.0
	for _, g := range agg.Groups {
		work = append(work, g.X)
		groups *= p.distinct(g.X)
	}
	for _, a := range agg.Aggs {
		agg.Cols = append(agg.Cols, a.ID)
		work = append(work, a.Arg)
	}
	agg.Rows = math.Max(1, math.Min(groups, in.Rows))
	agg.Start = in.Cost + in.Rows*(p.evalCost(work...)+float64(len(work))*perOp)
	if size := agg.Rows * p.width(agg.Cols); size > float64(p.opts.workMem()) {
		agg.Start += 2 * seqPage * in.Rows * p.width(in.Cols) / 8192
	}
	agg.Cost = agg.Start + agg.Rows*perTuple
}

// semiJoin is a condition with EXISTS or IN that is run as a join: each row is
// kept if the subquery has a matching row, or with anti set if it has none.
type semiJoin struct {
	from  Source
	where []Expr // conditions inside of the subquery
	on    []Expr // conditions that connect it with the outer query
	anti  bool
}

// semiJoins finds conditions that can become semi joins and returns them and the
// remaining ones.
func (p *planner) semiJoins(q *Query) ([]semiJoin, []Expr) {
	if q.From == nil {
		return nil, q.Where
	}
	var out []semiJoin
	var rest []Expr
	for _, c := range q.Where {
		if s, ok := toSemiJoin(c); ok {
			out = append(out, s)
		} else {
			rest = append(rest, c)
		}
	}
	return out, rest
}

func toSemiJoin(c Expr) (semiJoin, bool) {
	var j semiJoin
	if n, ok := c.(*Not); ok {
		c, j.anti = n.X, true
	}
	s, ok := c.(*Subquery)
	if !ok || s.Kind == "scalar" || s.Kind == "in" && (j.anti || hasSubquery(s.X)) {
		return j, false // NOT IN is not an anti join: NULLs make it unknown
	}
	q := s.Query
	if q.Grouped || q.Limit != nil || q.Offset != nil || q.From == nil {
		return j, false
	}
	outer := ColSet{}
	for _, c := range s.Outer {
		outer[c.ID] = true
	}
	correlated := func(e Expr) bool {
		for id := range columnsOf(e) {
			if outer[id] {
				return true
			}
		}
		return false
	}
	if len(s.Outer) > 0 && sourceUses(q.From, outer) {
		return j, false
	}
	j.from = q.From
	for _, w := range q.Where {
		switch {
		case !correlated(w):
			j.where = append(j.where, w)
		case hasSubquery(w):
			return j, false
		default:
			j.on = append(j.on, w)
		}
	}
	if s.Kind == "in" {
		if item := q.Items[0].X; correlated(item) || hasSubquery(item) {
			return j, false
		}
		j.on = append(j.on, &Cmp{"=", s.X, q.Items[0].X})
	}
	return j, true
}

// sourceUses reports whether a FROM item contains a column of a set.
func sourceUses(s Source, set ColSet) bool {
	q := &Query{From: s}
	p := &planner{info: map[ColID]colInfo{}, used: ColSet{}}
	p.collect(q)
	for id := range p.used {
		if set[id] {
			return true
		}
	}
	return false
}

// sortLimit returns how many sorted rows are needed, or 0 if that is not known
// or everything is.
func sortLimit(q *Query) int64 {
	get := func(e Expr) (int64, bool) {
		if e == nil {
			return 0, true
		}
		c, ok := e.(*Const)
		return c.value(), ok && !c.V.IsNull()
	}
	if q.Limit == nil {
		return 0
	}
	n, ok := get(q.Limit)
	off, ok2 := get(q.Offset)
	if !ok || !ok2 || n <= 0 || off < 0 || n+off < 0 || n+off > 1<<30 {
		return 0
	}
	return n + off
}

func (c *Const) value() int64 {
	if c == nil {
		return 0
	}
	return c.V.Int()
}

// input plans FROM and WHERE.
func (p *planner) input(q *Query, where []Expr, semi []semiJoin) *relation {
	if q.From == nil {
		one := &ValuesScan{Info: Info{Rows: 1, Cost: perTuple}, Rows: [][]Expr{{}}}
		return p.filtered(&relation{rows: 1, paths: []Node{one}}, where)
	}
	if p.opts.Naive {
		return &relation{paths: []Node{p.naive(q.From, where)}}
	}
	r := p.block(q.From, where)
	for _, s := range semi {
		p.sourceSubqueries(s.from)
		p.planSubqueries(s.where...)
		inner := p.block(s.from, s.where)
		kind := SemiJoin
		if s.anti {
			kind = AntiJoin
		}
		out := p.joined(r, inner, s.on, kind)
		p.joinPaths(out, r, inner, s.on, kind)
		r = out
	}
	return r
}

// naive follows the query as written.
func (p *planner) naive(s Source, where []Expr) Node {
	var n Node
	switch s := s.(type) {
	case *Rel:
		return &SeqScan{Info: Info{Cols: s.IDs()}, Rel: s, Filter: conjunction(where)}
	case *SubSource:
		n = p.query(s.Query)
	case *Values:
		n = &ValuesScan{Info: Info{Cols: s.Cols}, Rows: s.Rows}
	case *Series:
		n = &SeriesScan{Info: Info{Cols: s.IDs()}, Series: s}
	case *JoinSource:
		kind := InnerJoin
		if s.Outer {
			kind = LeftJoin
		}
		n = &NestLoop{Info: Info{Cols: s.IDs()}, Kind: kind, Left: p.naive(s.Left, nil),
			Right: p.naive(s.Right, nil), Cond: conjunction(s.On)}
	}
	if c := conjunction(where); c != nil {
		n = &Filter{Info: Info{Cols: n.Base().Cols}, In: n, Cond: c}
	}
	return n
}
