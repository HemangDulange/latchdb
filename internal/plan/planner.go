package plan

// Options influence planning.
type Options struct {
	// Naive turns off all optimization: tables are read in full and joined in the
	// written order with nested loops. It serves as a reference in tests.
	Naive bool
}

// planner plans one statement.
type planner struct {
	opts Options
	next ColID
	num  int
}

// Build makes a plan for a bound statement.
func Build(b *Bound, opts Options) *Plan {
	p := &planner{opts: opts, next: ColID(b.NumIDs)}
	root := p.query(b.Query)
	p.number(root)
	b.NumIDs = int(p.next)
	return &Plan{Bound: b, Root: root, Nodes: p.num}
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
	if q.From != nil {
		p.sourceSubqueries(q.From)
	}
	p.planSubqueries(q.Where...)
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

	n := p.input(q)
	if q.Grouped {
		agg := &HashAgg{In: n, Groups: q.Groups, Aggs: q.Aggs}
		agg.Cols = itemIDs(q.Groups)
		for _, a := range q.Aggs {
			agg.Cols = append(agg.Cols, a.ID)
		}
		n = agg
		if c := conjunction(q.Having); c != nil {
			n = &Filter{Info: Info{Cols: agg.Cols}, In: n, Cond: c}
		}
	}
	proj := &Project{Info: Info{Cols: itemIDs(q.Items)}, In: n}
	for _, it := range q.Items {
		proj.Exprs = append(proj.Exprs, it.X)
	}
	n = proj
	if q.Distinct {
		agg := &HashAgg{Info: Info{Cols: proj.Cols}, In: n}
		for _, it := range q.Items {
			agg.Groups = append(agg.Groups, Item{&Col{ID: it.ID, T: it.X.Type(), Name: it.Name}, it.ID, it.Name})
		}
		n = agg
	}
	if len(q.Order) > 0 {
		n = &Sort{Info: Info{Cols: proj.Cols}, In: n, Keys: q.Order, Limit: sortLimit(q)}
	}
	if q.Limit != nil || q.Offset != nil {
		n = &Limit{Info: Info{Cols: proj.Cols}, In: n, Count: q.Limit, Offset: q.Offset}
	}
	if q.Visible < len(q.Items) { // drop the columns that only served for sorting
		top := &Project{Info: Info{Cols: q.ids()}, In: n}
		for _, it := range q.Items[:q.Visible] {
			top.Exprs = append(top.Exprs, &Col{ID: it.ID, T: it.X.Type(), Name: it.Name})
		}
		n = top
	}
	return n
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
func (p *planner) input(q *Query) Node {
	if q.From == nil {
		n := Node(&ValuesScan{Rows: [][]Expr{{}}})
		if c := conjunction(q.Where); c != nil {
			n = &Filter{In: n, Cond: c}
		}
		return n
	}
	return p.naive(q.From, q.Where)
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
