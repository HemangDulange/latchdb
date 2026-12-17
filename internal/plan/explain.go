package plan

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Measured is what running a node took, for EXPLAIN ANALYZE.
type Measured struct {
	Loops, Rows int64
	Time        time.Duration
	Note        string
}

// describe returns a node's title and its details as name and value pairs.
func describe(n Node) (title string, details [][2]string) {
	add := func(name string, e Expr) {
		if e != nil {
			details = append(details, [2]string{name, Format(e)})
		}
	}
	keys := func(name string, es []Expr) {
		var out []string
		for _, e := range es {
			out = append(out, Format(e))
		}
		if len(out) > 0 {
			details = append(details, [2]string{name, strings.Join(out, ", ")})
		}
	}
	joinKeys := func(name string, l, r []Expr) {
		var es []Expr
		for i := range l {
			es = append(es, &Cmp{"=", l[i], r[i]})
		}
		add(name, conjunction(es))
	}
	on := func(r *Rel) string {
		if r.Alias != r.Table.Name {
			return r.Table.Name + " " + r.Alias
		}
		return r.Table.Name
	}
	switch n := n.(type) {
	case *SeqScan:
		title = "Seq Scan on " + on(n.Rel)
		add("Filter", n.Filter)
	case *IndexScan:
		title = "Index Scan"
		if n.Reverse {
			title += " Backward"
		}
		title += " using " + n.Index.Name + " on " + on(n.Rel)
		add("Index Cond", conjunction(n.conds))
		add("Filter", n.Filter)
	case *ValuesScan:
		if title = "Values Scan"; len(n.Cols) == 0 {
			title = "Result"
		}
	case *SeriesScan:
		title = "Function Scan on generate_series"
		if n.Series.Alias != "generate_series" {
			title += " " + n.Series.Alias
		}
	case *Filter:
		title = "Filter"
		add("Condition", n.Cond)
	case *Project:
		title = "Project"
		keys("Output", n.Exprs)
	case *NestLoop:
		title = "Nested Loop"
		if n.Kind != InnerJoin {
			title += " " + n.Kind.String() + "Join"
		}
		add("Join Filter", n.Cond)
	case *HashJoin:
		title = "Hash " + n.Kind.String() + "Join"
		joinKeys("Hash Cond", n.LeftKeys, n.RightKeys)
		add("Join Filter", n.Cond)
	case *MergeJoin:
		title = "Merge " + n.Kind.String() + "Join"
		joinKeys("Merge Cond", n.LeftKeys, n.RightKeys)
		add("Join Filter", n.Cond)
	case *Sort:
		title = "Sort"
		var out []string
		for _, k := range n.Keys {
			s := k.name
			if k.Desc {
				s += " DESC"
			}
			if k.NullsFirst != k.Desc {
				s += map[bool]string{true: " NULLS FIRST", false: " NULLS LAST"}[k.NullsFirst]
			}
			out = append(out, s)
		}
		details = append(details, [2]string{"Sort Key", strings.Join(out, ", ")})
	case *HashAgg:
		switch title = "HashAggregate"; {
		case len(n.Groups) == 0:
			title = "Aggregate"
		case len(n.Aggs) == 0:
			title = "HashAggregate (distinct)"
		}
		var out []Expr
		for _, g := range n.Groups {
			out = append(out, g.X)
		}
		keys("Group Key", out)
		var aggs []string
		for _, a := range n.Aggs {
			aggs = append(aggs, a.describe(false))
		}
		if len(aggs) > 0 {
			details = append(details, [2]string{"Aggregates", strings.Join(aggs, ", ")})
		}
	case *Limit:
		title = "Limit"
	case *Materialize:
		title = "Materialize"
	}
	return title, details
}

// shown skips nodes that only pass on columns.
func shown(n Node) Node {
	for {
		p, ok := n.(*Project)
		if !ok || len(Subqueries(p)) > 0 {
			return n
		}
		for _, e := range p.Exprs {
			if _, ok := e.(*Col); !ok {
				return n
			}
		}
		n = p.In
	}
}

// Explain writes a plan as text. Stats holds one entry per node, or nothing if
// the plan was not run.
func (p *Plan) Explain(stats []Measured) []string {
	var out []string
	var visit func(n Node, depth int, prefix string)
	visit = func(n Node, depth int, prefix string) {
		n = shown(n)
		title, details := describe(n)
		info := n.Base()
		line := fmt.Sprintf("%s%s  (cost=%.2f rows=%.0f)", prefix, title, info.Cost, max(1, info.Rows))
		pad := strings.Repeat(" ", depth*6)
		if stats != nil {
			if m := stats[info.Num]; m.Loops == 0 {
				line += " (never executed)"
			} else {
				line += fmt.Sprintf(" (actual time=%.3f rows=%d loops=%d)", ms(m.Time), m.Rows, m.Loops)
			}
		}
		arrow := ""
		if depth > 0 {
			arrow = pad[:len(pad)-4] + "->  "
		}
		out = append(out, arrow+line)
		for _, d := range details {
			out = append(out, pad+"  "+d[0]+": "+d[1])
		}
		if stats != nil && stats[info.Num].Note != "" {
			out = append(out, pad+"  "+stats[info.Num].Note)
		}
		for _, in := range n.Inputs() {
			visit(in, depth+1, "")
		}
		for i, s := range Subqueries(n) {
			out = append(out, fmt.Sprintf("%s  SubPlan %d (%s)", pad, i+1, s.Kind))
			visit(s.Plan, depth+1, "")
		}
	}
	prefix := ""
	if p.Kind != "" {
		prefix = strings.ToUpper(p.Kind[:1]) + p.Kind[1:] + " on " + p.Table.Name + ": "
	}
	visit(p.Root, 0, prefix)
	return out
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

type jsonNode struct {
	Node     string            `json:"node"`
	Details  map[string]string `json:"details,omitempty"`
	Rows     float64           `json:"rows"`
	Cost     float64           `json:"cost"`
	Actual   *jsonActual       `json:"actual,omitempty"`
	Subplan  string            `json:"subplan,omitempty"`
	Children []jsonNode        `json:"children,omitempty"`
}

type jsonActual struct {
	Rows  int64   `json:"rows"`
	Loops int64   `json:"loops"`
	Ms    float64 `json:"ms"`
	Note  string  `json:"note,omitempty"`
}

// ExplainJSON writes a plan as a JSON tree.
func (p *Plan) ExplainJSON(stats []Measured) (string, error) {
	var visit func(n Node) jsonNode
	visit = func(n Node) jsonNode {
		n = shown(n)
		title, details := describe(n)
		info := n.Base()
		j := jsonNode{Node: title, Rows: max(1, info.Rows), Cost: info.Cost, Details: map[string]string{}}
		for _, d := range details {
			j.Details[d[0]] = d[1]
		}
		if stats != nil {
			m := stats[info.Num]
			j.Actual = &jsonActual{m.Rows, m.Loops, ms(m.Time), m.Note}
		}
		for _, in := range n.Inputs() {
			j.Children = append(j.Children, visit(in))
		}
		for _, s := range Subqueries(n) {
			c := visit(s.Plan)
			c.Subplan = s.Kind
			j.Children = append(j.Children, c)
		}
		return j
	}
	root := visit(p.Root)
	if p.Kind != "" {
		root = jsonNode{Node: strings.ToUpper(p.Kind[:1]) + p.Kind[1:] + " on " + p.Table.Name, Rows: root.Rows, Cost: root.Cost, Children: []jsonNode{root}}
	}
	b, err := json.MarshalIndent(root, "", "  ")
	return string(b), err
}
