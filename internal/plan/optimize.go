package plan

import (
	"math"
	"math/bits"

	"github.com/HemangDulange/latchdb/internal/catalog"
	"github.com/HemangDulange/latchdb/internal/sql"
)

// The optimizer works on blocks: sets of inputs that are joined by inner joins,
// with all their conditions. Within a block any join order gives the same
// result, and the best one is found by dynamic programming over subsets. A left
// join is an input of the block around it and has blocks of its own below.

// maxDP is the largest block for which all join orders are tried. Larger blocks
// are joined greedily.
const maxDP = 10

// relation is a set of rows the optimizer can produce in several ways.
type relation struct {
	cols  ColSet
	rows  float64
	paths []Node
	base  *baseRel // set if it is a single table
}

type baseRel struct {
	rel   *Rel
	conds []Expr
	pages float64
	rows  float64 // before conditions
	cols  []ColID // wanted columns
}

// add offers a way to produce the relation. It is dropped if another one costs
// no more and gives rows in an order at least as useful.
func (p *planner) add(r *relation, n Node) {
	if p.opts.Random != nil {
		// Any plan must give the right result, so tests pick one at random.
		r.paths = append(r.paths, n)
		if len(r.paths) > 1 {
			r.paths = r.paths[p.opts.Random.IntN(len(r.paths)):][:1]
		}
		return
	}
	i := n.Base()
	if p.opts.Worst {
		if len(r.paths) == 0 || i.Cost > r.paths[0].Base().Cost {
			r.paths = []Node{n}
		}
		return
	}
	kept := r.paths[:0:0]
	for _, o := range r.paths {
		oi := o.Base()
		if oi.Cost <= i.Cost && oi.Start <= i.Start*1.01 && covers(oi.Order, i.Order) {
			return
		}
		if !(i.Cost <= oi.Cost && i.Start <= oi.Start*1.01 && covers(i.Order, oi.Order)) {
			kept = append(kept, o)
		}
	}
	r.paths = append(kept, n)
}

// best returns the cheapest path.
func (r *relation) best() Node {
	b := r.paths[0]
	for _, n := range r.paths[1:] {
		if n.Base().Cost < b.Base().Cost {
			b = n
		}
	}
	return b
}

// covers reports whether rows sorted by have are also sorted by want.
func covers(have, want []SortKey) bool {
	if len(want) > len(have) {
		return false
	}
	for i, w := range want {
		if h := have[i]; h.ID != w.ID || h.Desc != w.Desc || h.NullsFirst != w.NullsFirst {
			return false
		}
	}
	return true
}

// block optimizes a FROM item together with conditions on it.
func (p *planner) block(s Source, conds []Expr) *relation {
	var items []*relation
	var sources []Source
	known := conds // every condition that holds for the result, as far as found
	var flatten func(Source)
	flatten = func(s Source) {
		if j, ok := s.(*JoinSource); ok {
			if j.Outer {
				// If a condition cannot be true for the NULLs that stand for a
				// missing partner, the join may as well be an inner join.
				right := ColSet{}
				right.add(j.Right.IDs())
				for _, c := range known {
					if rejectsNulls(c, right) {
						j = &JoinSource{Left: j.Left, Right: j.Right, On: j.On}
						break
					}
				}
			}
			if !j.Outer {
				conds = append(conds[:len(conds):len(conds)], j.On...)
				flatten(j.Left)
				flatten(j.Right)
				return
			}
			s = j
		}
		sources = append(sources, s)
	}
	// Turning one join into an inner one adds conditions that can do the same for
	// another one, so repeat until nothing changes.
	given := conds
	for {
		sources, conds = nil, given
		flatten(s)
		if len(conds) == len(known) {
			break
		}
		known = conds
	}

	// Give each condition to the only input it uses, if there is just one.
	own := make([][]Expr, len(sources))
	var joins, loose []Expr
	sets := make([]ColSet, len(sources))
	for i, s := range sources {
		sets[i] = ColSet{}
		sets[i].add(s.IDs())
	}
	for _, c := range conds {
		used := columnsOf(c)
		hit, count := 0, 0
		for i, set := range sets {
			for id := range used {
				if set[id] {
					hit = i
					count++
					break
				}
			}
		}
		switch count {
		case 0:
			loose = append(loose, c)
		case 1:
			own[hit] = append(own[hit], c)
		default:
			joins = append(joins, c)
		}
	}
	for i, s := range sources {
		items = append(items, p.item(s, own[i]))
	}
	all := ColSet{}
	all.add(s.IDs())
	out := p.joinOrder(items, joins, all)
	if len(loose) > 0 {
		out = p.filtered(out, loose)
	}
	return out
}

// rejectsNulls reports whether a condition can only be true if some column of a
// set is not NULL.
func rejectsNulls(e Expr, set ColSet) bool {
	var strict func(Expr) bool // NULL in the set's columns makes e NULL
	strict = func(e Expr) bool {
		switch e := e.(type) {
		case *Col:
			return set[e.ID]
		case *Arith:
			return strict(e.L) || strict(e.R)
		case *Neg:
			return strict(e.X)
		case *Cast:
			return strict(e.X)
		case *Cmp:
			return strict(e.L) || strict(e.R)
		case *Like:
			return strict(e.X) || strict(e.Pattern)
		case *In:
			return strict(e.X)
		case *Not:
			return strict(e.X)
		case *Func:
			if e.Def.Lazy != nil {
				return false
			}
			for _, a := range e.Args {
				if strict(a) {
					return true
				}
			}
		}
		return false
	}
	switch e := e.(type) {
	case *And:
		return rejectsNulls(e.L, set) || rejectsNulls(e.R, set)
	case *Or:
		return rejectsNulls(e.L, set) && rejectsNulls(e.R, set)
	case *Not:
		if n, ok := e.X.(*IsNull); ok {
			return strict(n.X)
		}
	}
	return strict(e)
}

// filtered puts conditions on top of every path.
func (p *planner) filtered(r *relation, conds []Expr) *relation {
	if len(conds) == 0 {
		return r
	}
	out := &relation{cols: r.cols, rows: r.rows}
	for _, c := range conds {
		out.rows *= p.selectivity(c)
	}
	for _, n := range r.paths {
		i := n.Base()
		f := &Filter{In: n, Cond: conjunction(conds)}
		f.Info = Info{Cols: i.Cols, Rows: out.rows, Start: i.Start, Cost: i.Cost + i.Rows*p.evalCost(conds...), Order: i.Order}
		p.add(out, f)
	}
	return out
}

// evalCost estimates the cost of evaluating conditions for one row.
func (p *planner) evalCost(conds ...Expr) float64 {
	c := 0.0
	for _, e := range conds {
		if e == nil {
			continue
		}
		walk(e, func(x Expr) {
			switch x := x.(type) {
			case *Col, *Const:
			case *Subquery:
				if len(x.Outer) == 0 {
					c += perOp // run once; looked up afterwards
				} else if x.Plan != nil {
					c += perSubplan + x.Plan.Base().Cost
				}
			default:
				c += perOp
			}
		})
	}
	return c
}

// item optimizes a single input of a block.
func (p *planner) item(s Source, conds []Expr) *relation {
	switch s := s.(type) {
	case *Rel:
		return p.table(s, conds)
	case *SubSource:
		n := p.subSource(s.Query, conds)
		r := &relation{cols: ColSet{}, rows: n.Base().Rows}
		r.cols.add(n.Base().Cols)
		r.paths = []Node{n}
		return r
	case *Values:
		n := &ValuesScan{Rows: s.Rows}
		n.Info = Info{Cols: s.Cols, Rows: float64(len(s.Rows)), Cost: float64(len(s.Rows)) * perTuple}
		r := &relation{cols: ColSet{}, rows: n.Info.Rows, paths: []Node{n}}
		r.cols.add(s.Cols)
		return p.filtered(r, conds)
	case *Series:
		n := &SeriesScan{Series: s}
		rows := 1000.0
		if a, ok := constOf(s.From); ok {
			if b, ok := constOf(s.To); ok {
				if c, ok := constOf(s.Step); ok && c.Int() != 0 {
					rows = math.Max(0, math.Floor((float64(b.Int())-float64(a.Int()))/float64(c.Int()))+1)
				}
			}
		}
		n.Info = Info{Cols: s.IDs(), Rows: rows, Cost: rows * perTuple}
		p.info[s.Col] = colInfo{rows: rows, stats: &catalog.ColumnStats{Distinct: math.Max(1, rows)}}
		r := &relation{cols: ColSet{s.Col: true}, rows: rows, paths: []Node{n}}
		return p.filtered(r, conds)
	case *JoinSource:
		return p.leftJoin(s, conds)
	}
	panic("plan: unexpected source")
}

// subSource plans a subquery in FROM. Conditions on it move inside if they can.
func (p *planner) subSource(q *Query, conds []Expr) Node {
	if !q.Grouped && !q.Distinct && q.Limit == nil && q.Offset == nil {
		items := map[ColID]Expr{}
		for _, it := range q.Items {
			items[it.ID] = it.X
		}
		inner := *q
		inner.Where = inner.Where[:len(inner.Where):len(inner.Where)]
		for _, c := range conds {
			if hasSubquery(c) { // its own reference to the columns cannot be replaced
				return p.subFilter(q, conds)
			}
			inner.Where = append(inner.Where, rewrite(c, func(e Expr) (Expr, bool) {
				if c, ok := e.(*Col); ok {
					if x, ok := items[c.ID]; ok {
						return x, true
					}
					return c, true
				}
				return e, false
			}))
		}
		return p.query(&inner)
	}
	return p.subFilter(q, conds)
}

func (p *planner) subFilter(q *Query, conds []Expr) Node {
	n := p.query(q)
	if len(conds) == 0 {
		return n
	}
	r := &relation{rows: n.Base().Rows, paths: []Node{n}}
	return p.filtered(r, conds).paths[0]
}

// --- single tables ---

func (p *planner) table(r *Rel, conds []Expr) *relation {
	rows, pages := tableSize(r.Table)
	b := &baseRel{rel: r, conds: conds, pages: pages, rows: rows}
	for i, id := range r.Cols {
		in := colInfo{rows: rows}
		if r.Table.Stats != nil {
			in.stats = &r.Table.Stats.Columns[i]
		}
		p.info[id] = in
		if p.used[id] {
			b.cols = append(b.cols, id)
		}
	}
	if r.RowID != 0 {
		b.cols = append(b.cols, r.RowID)
	}
	out := &relation{cols: ColSet{}, rows: rows, base: b}
	out.cols.add(r.IDs())
	for _, c := range conds {
		out.rows *= p.selectivity(c)
	}
	seq := &SeqScan{Rel: r, Filter: conjunction(conds)}
	seq.Info = Info{Cols: b.cols, Rows: out.rows, Cost: pages*seqPage + rows*(perTuple+p.evalCost(conds...))}
	p.add(out, seq)
	if !p.opts.NoIndex {
		for _, ix := range r.Table.Indexes {
			p.indexPaths(out, ix)
		}
	}
	return out
}

// bound is a condition on one column that an index can use.
type bound struct {
	col  ColID
	op   string
	val  Expr
	cond Expr
}

// indexable recognizes conditions of the form column, operator, value, where the
// value does not depend on the same table.
func indexable(c Expr, r *Rel) (bound, bool) {
	e, ok := c.(*Cmp)
	if !ok || e.Op == "<>" || hasSubquery(c) {
		return bound{}, false
	}
	own := ColSet{}
	own.add(r.IDs())
	try := func(l, v Expr, op string) (bound, bool) {
		col, ok := l.(*Col)
		if !ok || !own[col.ID] {
			return bound{}, false
		}
		for id := range columnsOf(v) {
			if own[id] {
				return bound{}, false
			}
		}
		// An integer column has no entries to look up for a fraction.
		if col.T != v.Type() && !(col.T.IsInt() && v.Type().IsInt()) && col.T != sql.Float8 {
			return bound{}, false
		}
		return bound{col.ID, op, v, c}, true
	}
	if b, ok := try(e.L, e.R, e.Op); ok {
		return b, true
	}
	return try(e.R, e.L, flip(e.Op))
}

// indexScan builds a scan of an index from the conditions that match its
// columns. It returns nil if none does and none is needed for the order.
func (p *planner) indexScan(b *baseRel, ix *catalog.Index, conds []Expr, reverse bool) *IndexScan {
	var bounds []bound
	for _, c := range conds {
		if bd, ok := indexable(c, b.rel); ok {
			bounds = append(bounds, bd)
		}
	}
	n := &IndexScan{Rel: b.rel, Index: ix, Reverse: reverse}
	used := map[Expr]bool{}
	at := 0
	for ; at < len(ix.Columns); at++ {
		id := b.rel.Cols[ix.Columns[at].Pos]
		var eq *bound
		for i := range bounds {
			if bounds[i].col == id && bounds[i].op == "=" {
				eq = &bounds[i]
				break
			}
		}
		if eq == nil {
			break
		}
		n.Eq = append(n.Eq, eq.val)
		n.conds = append(n.conds, eq.cond)
		used[eq.cond] = true
	}
	if at < len(ix.Columns) {
		id := b.rel.Cols[ix.Columns[at].Pos]
		for _, bd := range bounds {
			if bd.col != id {
				continue
			}
			switch {
			case n.Lo == nil && (bd.op == ">" || bd.op == ">="):
				n.Lo, n.LoExcl = bd.val, bd.op == ">"
			case n.Hi == nil && (bd.op == "<" || bd.op == "<="):
				n.Hi, n.HiExcl = bd.val, bd.op == "<"
			default:
				continue
			}
			n.conds = append(n.conds, bd.cond)
			used[bd.cond] = true
		}
	}
	var rest []Expr
	for _, c := range conds {
		if !used[c] {
			rest = append(rest, c)
		}
	}
	n.Filter = conjunction(rest)

	// Columns with a fixed value do not matter for the order of the rest.
	for _, c := range ix.Columns[len(n.Eq):] {
		desc := c.Desc != reverse
		n.Order = append(n.Order, SortKey{ID: b.rel.Cols[c.Pos], Desc: desc, NullsFirst: desc})
	}

	// Cost: the share of the index and the heap pages that are read. If rows are
	// stored in index order, neighboring entries point to the same pages.
	sel := 1.0
	for _, c := range n.conds {
		sel *= p.selectivity(c)
	}
	rows := b.rows * sel
	order := 0.0
	if st := p.info[b.rel.Cols[ix.Columns[0].Pos]].stats; st != nil {
		order = st.Order * st.Order
	}
	scattered := math.Min(rows, b.pages) * randomPage
	if rows > b.pages { // pages may have to be fetched more than once
		scattered = b.pages*randomPage + (rows-b.pages)*perTuple
	}
	inOrder := sel * b.pages * seqPage
	height := math.Max(1, math.Ceil(math.Log(math.Max(2, b.rows))/math.Log(200)))
	n.Start = height * 0.05
	n.Rows = rows
	for _, c := range rest {
		n.Rows *= p.selectivity(c)
	}
	n.Cost = n.Start + randomPage*math.Min(1, rows) + order*inOrder + (1-order)*scattered +
		rows*(perEntry+perTuple+p.evalCost(rest...))
	n.Cols = b.cols
	return n
}

func (p *planner) indexPaths(out *relation, ix *catalog.Index) {
	for _, reverse := range []bool{false, true} {
		n := p.indexScan(out.base, ix, out.base.conds, reverse)
		n.Rows = out.rows
		if len(n.conds) > 0 || !p.opts.Worst {
			p.add(out, n)
		}
	}
}

// --- joins ---

// joinOrder joins the inputs of a block.
func (p *planner) joinOrder(items []*relation, conds []Expr, all ColSet) *relation {
	if len(items) == 1 {
		return p.filtered(items[0], conds)
	}
	if len(items) > maxDP {
		return p.greedy(items, conds, all)
	}
	n := len(items)
	table := make([]*relation, 1<<n)
	for i, it := range items {
		table[1<<i] = it
	}
	for set := 1; set < 1<<n; set++ {
		if bits.OnesCount(uint(set)) < 2 {
			continue
		}
		// Pairs without a condition between them are only tried if there is no
		// other way to build this set.
		for _, crossing := range []bool{false, true} {
			for left := (set - 1) & set; left > 0; left = (left - 1) & set {
				l, r := table[left], table[set&^left]
				if l == nil || r == nil {
					continue
				}
				on := between(conds, l.cols, r.cols, all)
				if len(on) == 0 && !crossing {
					continue
				}
				if table[set] == nil {
					table[set] = p.joined(l, r, on, InnerJoin)
				}
				p.joinPaths(table[set], l, r, on, InnerJoin)
			}
			if table[set] != nil {
				break
			}
		}
	}
	return table[1<<n-1]
}

// greedy repeatedly joins the pair with the smallest result.
func (p *planner) greedy(items []*relation, conds []Expr, all ColSet) *relation {
	items = append([]*relation(nil), items...)
	for len(items) > 1 {
		bi, bj, best, bestCross := 0, 1, math.Inf(1), true
		for i := range items {
			for j := i + 1; j < len(items); j++ {
				on := between(conds, items[i].cols, items[j].cols, all)
				rows := p.joinRows(items[i], items[j], on, InnerJoin)
				cross := len(on) == 0
				if bestCross && !cross || cross == bestCross && rows < best {
					bi, bj, best, bestCross = i, j, rows, cross
				}
			}
		}
		l, r := items[bi], items[bj]
		on := between(conds, l.cols, r.cols, all)
		out := p.joined(l, r, on, InnerJoin)
		p.joinPaths(out, l, r, on, InnerJoin)
		p.joinPaths(out, r, l, on, InnerJoin)
		items[bi] = out
		items = append(items[:bj], items[bj+1:]...)
	}
	return items[0]
}

// between returns the conditions that can be checked once two relations are
// joined but not before. All holds the columns of the whole block: a column that
// is not among them comes from an enclosing query and is always available.
func between(conds []Expr, l, r, all ColSet) []Expr {
	var out []Expr
	for _, c := range conds {
		inL, inR, later := false, false, false
		for id := range columnsOf(c) {
			switch {
			case l[id]:
				inL = true
			case r[id]:
				inR = true
			case all[id]:
				later = true
			}
		}
		if inL && inR && !later {
			out = append(out, c)
		}
	}
	return out
}

func (p *planner) joinRows(l, r *relation, on []Expr, kind JoinKind) float64 {
	sel := 1.0
	for _, c := range on {
		sel *= p.selectivity(c)
	}
	rows := l.rows * r.rows * sel
	switch kind {
	case LeftJoin:
		return math.Max(rows, l.rows)
	case SemiJoin:
		return math.Min(l.rows, math.Max(1, rows))
	case AntiJoin:
		return math.Max(1, l.rows-rows)
	}
	return rows
}

// joined returns a relation for a join, without paths.
func (p *planner) joined(l, r *relation, on []Expr, kind JoinKind) *relation {
	out := &relation{cols: ColSet{}, rows: p.joinRows(l, r, on, kind)}
	for id := range l.cols {
		out.cols[id] = true
	}
	if kind == InnerJoin || kind == LeftJoin {
		for id := range r.cols {
			out.cols[id] = true
		}
	}
	return out
}

// equalities finds conditions of the form left expression = right expression.
func equalities(on []Expr, l, r ColSet) (lk, rk, rest []Expr) {
	side := func(e Expr, s ColSet) bool { // uses the side's columns and no others of the join
		any := false
		for id := range columnsOf(e) {
			if l[id] || r[id] {
				if !s[id] {
					return false
				}
				any = true
			}
		}
		return any && !hasSubquery(e)
	}
	for _, c := range on {
		if e, ok := c.(*Cmp); ok && e.Op == "=" {
			if side(e.L, l) && side(e.R, r) {
				lk, rk = append(lk, e.L), append(rk, e.R)
				continue
			}
			if side(e.R, l) && side(e.L, r) {
				lk, rk = append(lk, e.R), append(rk, e.L)
				continue
			}
		}
		rest = append(rest, c)
	}
	return lk, rk, rest
}

// joinPaths adds all ways to join l with r, where l is on the left.
func (p *planner) joinPaths(out, l, r *relation, on []Expr, kind JoinKind) {
	joinInfo := func(a, b Node) Info {
		i := Info{Cols: a.Base().Cols, Rows: out.rows}
		if kind == InnerJoin || kind == LeftJoin {
			i.Cols = append(append([]ColID(nil), a.Base().Cols...), b.Base().Cols...)
		}
		return i
	}
	lk, rk, rest := equalities(on, l.cols, r.cols)
	inner := r.best()
	ri := inner.Base()

	// Nested loop. The right side's rows are kept in memory, unless reading them
	// again is as cheap.
	if !p.opts.NoNestLoop || len(lk) == 0 {
		repeat := inner
		switch inner.(type) {
		case *ValuesScan, *SeriesScan, *Materialize:
		default:
			m := &Materialize{In: inner}
			m.Info = *ri
			m.Cost += ri.Rows * perOp
			repeat = m
		}
		for _, a := range l.paths {
			li := a.Base()
			n := &NestLoop{Kind: kind, Left: a, Right: repeat, Cond: conjunction(on), Info: joinInfo(a, inner)}
			n.Start = li.Start + ri.Cost
			n.Cost = li.Cost + repeat.Base().Cost + li.Rows*ri.Rows*(perOp+p.evalCost(on...)) + out.rows*perTuple
			n.Order = li.Order
			p.add(out, n)
		}
	}

	// Nested loop with an index lookup on the right for each row on the left.
	if b := r.base; b != nil && !p.opts.NoIndex && !p.opts.NoNestLoop {
		for _, ix := range b.rel.Table.Indexes {
			p.lookupPath(out, l, r, ix, on, kind, joinInfo)
		}
	}
	if len(lk) == 0 {
		return
	}

	if !p.opts.NoHash {
		build := ri.Rows * p.width(ri.Cols)
		for _, a := range l.paths {
			li := a.Base()
			n := &HashJoin{Kind: kind, Left: a, Right: inner, LeftKeys: lk, RightKeys: rk, Cond: conjunction(rest), Info: joinInfo(a, inner)}
			keys := float64(len(lk)) * perOp
			n.Start = li.Start + ri.Cost + ri.Rows*(keys+perTuple)
			n.Cost = li.Cost + ri.Cost + ri.Rows*(keys+perTuple) + li.Rows*keys + out.rows*(perTuple+p.evalCost(rest...))
			if build > float64(p.opts.workMem()) { // both sides go to disk and back once
				n.Cost += 2 * seqPage * (build + li.Rows*p.width(li.Cols)) / 8192
			}
			p.add(out, n)
		}
	}

	if !p.opts.NoMerge && kind != SemiJoin && kind != AntiJoin {
		lo, ok := columnOrder(lk)
		ro, ok2 := columnOrder(rk)
		for i := range lk {
			a, b := lk[i].Type(), rk[i].Type()
			ok = ok && (a == b || a.IsInt() && b.IsInt())
		}
		if ok && ok2 {
			a, b := p.sorted(l, lo, 0), p.sorted(r, ro, 0)
			li, ri := a.Base(), b.Base()
			n := &MergeJoin{Kind: kind, Left: a, Right: b, LeftKeys: lk, RightKeys: rk, Cond: conjunction(rest), Info: joinInfo(a, b)}
			n.Start = li.Start + ri.Start
			n.Cost = li.Cost + ri.Cost + (li.Rows+ri.Rows)*float64(len(lk))*perOp + out.rows*(perTuple+p.evalCost(rest...))
			n.Order = lo
			p.add(out, n)
		}
	}
}

// columnOrder turns plain columns into an ascending sort order.
func columnOrder(keys []Expr) ([]SortKey, bool) {
	var out []SortKey
	for _, k := range keys {
		c, ok := k.(*Col)
		if !ok {
			return nil, false
		}
		out = append(out, SortKey{ID: c.ID, name: c.Name})
	}
	return out, true
}

// lookupPath adds a nested loop that looks up each left row in an index.
func (p *planner) lookupPath(out, l, r *relation, ix *catalog.Index, on []Expr, kind JoinKind, info func(a, b Node) Info) {
	var pushed, rest []Expr
	for _, c := range on {
		if hasSubquery(c) {
			rest = append(rest, c)
		} else {
			pushed = append(pushed, c)
		}
	}
	// Inside of the right side, the left row's columns have other numbers.
	binds := map[ColID]ColID{}
	var bind []Binding
	renamed := make([]Expr, len(pushed))
	for i, c := range pushed {
		renamed[i] = rewrite(c, func(e Expr) (Expr, bool) {
			c, ok := e.(*Col)
			if !ok {
				return e, false
			}
			if !l.cols[c.ID] {
				return e, true
			}
			as, ok := binds[c.ID]
			if !ok {
				as = p.next
				p.next++
				binds[c.ID] = as
				bind = append(bind, Binding{c.ID, as})
				p.info[as] = p.info[c.ID]
			}
			return &Col{ID: as, T: c.T, Name: c.Name}, true
		})
	}
	scan := p.indexScan(r.base, ix, append(r.base.conds[:len(r.base.conds):len(r.base.conds)], renamed...), false)
	uses := false
	for _, c := range scan.conds {
		for _, rc := range renamed {
			uses = uses || c == rc
		}
	}
	if !uses {
		return
	}
	for _, a := range l.paths {
		li := a.Base()
		n := &NestLoop{Kind: kind, Left: a, Right: scan, Bind: bind, Cond: conjunction(rest), Info: info(a, scan)}
		n.Start = li.Start
		n.Cost = li.Cost + li.Rows*(scan.Cost+perTuple) + out.rows*(perTuple+p.evalCost(rest...))
		n.Order = li.Order
		p.add(out, n)
	}
}

// sorted returns the cheapest way to get a relation in an order. Limit, if
// positive, is how many rows will be read.
func (p *planner) sorted(r *relation, order []SortKey, limit int64) Node {
	var best Node
	cost := math.Inf(1)
	for _, n := range r.paths {
		i := n.Base()
		c := i.Cost
		if covers(i.Order, order) {
			if limit > 0 && i.Rows > float64(limit) { // the rest is never produced
				c = i.Start + (i.Cost-i.Start)*float64(limit)/i.Rows
			}
		} else {
			n = p.sort(n, order, limit)
			c = n.Base().Cost
		}
		if c < cost {
			best, cost = n, c
		}
	}
	return best
}

func (p *planner) sort(n Node, order []SortKey, limit int64) Node {
	i := n.Base()
	s := &Sort{In: n, Keys: order, Limit: limit}
	s.Info = Info{Cols: i.Cols, Rows: i.Rows, Order: order}
	rows := math.Max(2, i.Rows)
	depth := math.Log2(rows)
	if limit > 0 {
		s.Rows = math.Min(i.Rows, float64(limit))
		depth = math.Min(depth, math.Log2(float64(limit)+2))
	}
	s.Start = i.Cost + rows*depth*2*perOp
	if size := rows * p.width(i.Cols); limit == 0 && size > float64(p.opts.workMem()) {
		s.Start += 2 * seqPage * size / 8192
	}
	s.Cost = s.Start + s.Rows*perOp
	return s
}

// leftJoin optimizes a left join. Conds come from above, so they apply to its
// result. Those that use only the left side can be checked before the join.
func (p *planner) leftJoin(j *JoinSource, conds []Expr) *relation {
	right := ColSet{}
	right.add(j.Right.IDs())
	usesRight := func(e Expr) bool {
		for id := range columnsOf(e) {
			if right[id] {
				return true
			}
		}
		return false
	}
	var below, above []Expr
	for _, c := range conds {
		if usesRight(c) {
			above = append(above, c)
		} else {
			below = append(below, c)
		}
	}
	left := ColSet{}
	left.add(j.Left.IDs())
	var on, inRight []Expr
	for _, c := range j.On {
		usesLeft := false
		for id := range columnsOf(c) {
			usesLeft = usesLeft || left[id]
		}
		if !usesLeft && usesRight(c) {
			inRight = append(inRight, c)
		} else {
			on = append(on, c)
		}
	}
	l, r := p.block(j.Left, below), p.block(j.Right, inRight)
	out := p.joined(l, r, on, LeftJoin)
	p.joinPaths(out, l, r, on, LeftJoin)
	return p.filtered(out, above)
}
