package exec

import (
	"fmt"

	"github.com/HemangDulange/latchdb/internal/plan"
	"github.com/HemangDulange/latchdb/internal/sql"
)

// hashJoin builds a hash table of the right input and looks up each left row. If
// the right input does not fit in memory, both inputs are divided by the hash of
// their keys into files, and each pair of files is joined by itself.
type hashJoin struct {
	c           *Context
	n           *plan.HashJoin
	left, right operator
	lk, rk      []plan.Eval
	floats      []bool // compare this key as a float, because one side is one
	cond        plan.Eval
	nl, nr      int

	table map[string][]Row
	probe func() (Row, error) // the next left row to look up
	row   Row
	have  bool
	match []Row
	hit   bool
	buf   []byte
	todo  []joinPart // pairs of files still to be joined
	parts int
	cur   joinPart
}

type joinPart struct {
	left, right *rowFile
	depth       int
}

func newHashJoin(c *Context, n *plan.HashJoin) operator {
	j := &hashJoin{c: c, n: n, left: c.build(n.Left), right: c.build(n.Right)}
	ll, rl := layout(n.Left), layout(n.Right)
	for i := range n.LeftKeys {
		j.lk = append(j.lk, plan.Compile(n.LeftKeys[i], ll))
		j.rk = append(j.rk, plan.Compile(n.RightKeys[i], rl))
		j.floats = append(j.floats, n.LeftKeys[i].Type() == sql.Float8 || n.RightKeys[i].Type() == sql.Float8)
	}
	j.nl, j.nr = len(ll), len(rl)
	if n.Cond != nil {
		j.cond = plan.Compile(n.Cond, plan.LayoutOf(append(append([]plan.ColID(nil), n.Left.Base().Cols...), n.Right.Base().Cols...)))
	}
	j.row = make(Row, j.nl+j.nr)
	return j
}

// key computes the hash key of a row in j.buf. It returns false if a key is
// NULL, as such a row has no match.
func (j *hashJoin) key(evals []plan.Eval, r Row) (bool, error) {
	j.buf = j.buf[:0]
	for i, e := range evals {
		v, err := e(j.c.env, r)
		if err != nil || v.IsNull() {
			return false, err
		}
		if j.floats[i] {
			v = toFloat(v)
		}
		j.buf = appendHashKey(j.buf, v)
	}
	return true, nil
}

func (j *hashJoin) Open() error {
	j.release()
	if err := j.right.Open(); err != nil {
		return err
	}
	if err := j.left.Open(); err != nil {
		return err
	}
	return j.start(j.right.Next, j.left.Next, 0)
}

// start builds the table from one source of rows and prepares to probe with
// another one. If the table gets too large, both are divided into files.
func (j *hashJoin) start(build, probe func() (Row, error), depth int) error {
	j.table, j.have = map[string][]Row{}, false
	mem := 0
	var inner []*rowFile
	for {
		r, err := build()
		if err != nil {
			return err
		}
		if r == nil {
			break
		}
		ok, err := j.key(j.rk, r)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if inner != nil {
			if err := inner[partitionOf(j.buf, depth)].add(r); err != nil {
				return err
			}
			continue
		}
		j.table[string(j.buf)] = append(j.table[string(j.buf)], copyRow(r))
		if mem += rowSize(r) + len(j.buf); mem <= j.c.Plan.WorkMem || depth >= maxDepth {
			continue
		}
		if inner, err = j.files(); err != nil {
			return err
		}
		for k, rows := range j.table {
			f := inner[partitionOf([]byte(k), depth)]
			for _, r := range rows {
				if err := f.add(r); err != nil {
					return err
				}
			}
		}
		j.table = nil
	}
	if inner == nil {
		if j.parts == 0 {
			j.c.note(j.n, fmt.Sprintf("Memory: %s", kb(int64(mem))))
		}
		j.probe = probe
		return nil
	}
	outer, err := j.files()
	if err != nil {
		return err
	}
	for i := range inner {
		j.todo = append(j.todo, joinPart{outer[i], inner[i], depth + 1})
	}
	j.parts += partitions
	j.c.note(j.n, fmt.Sprintf("Partitions: %d on disk", j.parts))
	for {
		r, err := probe()
		if err != nil {
			return err
		}
		if r == nil {
			break
		}
		// A row without a match is still needed in left and anti joins. With a NULL
		// key it can go to any part.
		if ok, err := j.key(j.lk, r); err != nil {
			return err
		} else if !ok && (j.n.Kind == plan.InnerJoin || j.n.Kind == plan.SemiJoin) {
			continue
		}
		if err := outer[partitionOf(j.buf, depth)].add(r); err != nil {
			return err
		}
	}
	return j.nextPart()
}

func (j *hashJoin) files() ([]*rowFile, error) {
	var out []*rowFile
	for range partitions {
		f, err := j.c.Temp.create()
		if err != nil {
			for _, f := range out {
				f.remove()
			}
			return nil, err
		}
		out = append(out, f)
	}
	return out, nil
}

// nextPart starts with the next pair of files. Without one left there is nothing
// more to probe with.
func (j *hashJoin) nextPart() error {
	j.cur.left.remove()
	j.cur.right.remove()
	j.cur = joinPart{}
	if len(j.todo) == 0 {
		j.table, j.probe = nil, nil
		return nil
	}
	p := j.todo[len(j.todo)-1]
	j.todo = j.todo[:len(j.todo)-1]
	j.cur = p
	if p.left.rows == 0 { // nothing can come out of this pair
		return j.nextPart()
	}
	read := func(f *rowFile, width int) (func() (Row, error), error) {
		r, err := f.reader()
		row := make(Row, width)
		return func() (Row, error) {
			if ok, err := r.next(row); !ok || err != nil {
				return nil, err
			}
			return row, nil
		}, err
	}
	build, err := read(p.right, j.nr)
	if err != nil {
		return err
	}
	probe, err := read(p.left, j.nl)
	if err != nil {
		return err
	}
	return j.start(build, probe, p.depth)
}

func (j *hashJoin) Next() (Row, error) {
	for {
		if !j.have {
			if j.probe == nil {
				return nil, nil
			}
			l, err := j.probe()
			if err != nil {
				return nil, err
			}
			if l == nil {
				if err := j.nextPart(); err != nil {
					return nil, err
				}
				continue
			}
			if err := j.c.poll(); err != nil {
				return nil, err
			}
			ok, err := j.key(j.lk, l)
			if err != nil {
				return nil, err
			}
			j.match = nil
			if ok {
				j.match = j.table[string(j.buf)]
			}
			copy(j.row, l)
			j.have, j.hit = true, false
		}
		for len(j.match) > 0 {
			r := j.match[0]
			j.match = j.match[1:]
			copy(j.row[j.nl:], r)
			if j.cond != nil {
				v, err := j.cond(j.c.env, j.row)
				if err != nil {
					return nil, err
				}
				if !v.True() {
					continue
				}
			}
			j.hit = true
			switch j.n.Kind {
			case plan.SemiJoin:
				j.have = false
				return j.row[:j.nl], nil
			case plan.AntiJoin:
				j.match = nil
				continue
			}
			return j.row, nil
		}
		j.have = false
		if !j.hit {
			switch j.n.Kind {
			case plan.LeftJoin:
				clear(j.row[j.nl:])
				return j.row, nil
			case plan.AntiJoin:
				return j.row[:j.nl], nil
			}
		}
	}
}

func (j *hashJoin) release() {
	j.cur.left.remove()
	j.cur.right.remove()
	for _, p := range j.todo {
		p.left.remove()
		p.right.remove()
	}
	j.cur, j.todo, j.table, j.probe, j.have, j.parts = joinPart{}, nil, nil, nil, false, 0
}

func (j *hashJoin) Close() {
	j.release()
	j.left.Close()
	j.right.Close()
}

// mergeJoin joins two inputs sorted by their keys. The right rows with the
// current key are kept in memory, since several left rows can have that key.
type mergeJoin struct {
	c           *Context
	n           *plan.MergeJoin
	left, right operator
	lk, rk      []plan.Eval
	cond        plan.Eval
	nl          int
	row         Row

	group   []Row // right rows with equal keys
	key     Row   // their key
	ahead   Row   // the right row after the group
	aheadK  Row
	rDone   bool
	lKey    Row
	have    bool
	matched bool
	at      int // next row of the group, or len(group) if it does not match
}

func newMergeJoin(c *Context, n *plan.MergeJoin) operator {
	j := &mergeJoin{c: c, n: n, left: c.build(n.Left), right: c.build(n.Right)}
	ll, rl := layout(n.Left), layout(n.Right)
	for i := range n.LeftKeys {
		j.lk = append(j.lk, plan.Compile(n.LeftKeys[i], ll))
		j.rk = append(j.rk, plan.Compile(n.RightKeys[i], rl))
	}
	j.nl = len(ll)
	j.row = make(Row, len(ll)+len(rl))
	j.lKey = make(Row, len(j.lk))
	if n.Cond != nil {
		j.cond = plan.Compile(n.Cond, plan.LayoutOf(append(append([]plan.ColID(nil), n.Left.Base().Cols...), n.Right.Base().Cols...)))
	}
	return j
}

func (j *mergeJoin) Open() error {
	j.group, j.key, j.ahead, j.rDone, j.have = nil, nil, nil, false, false
	if err := j.left.Open(); err != nil {
		return err
	}
	if err := j.right.Open(); err != nil {
		return err
	}
	return j.readRight()
}

func (j *mergeJoin) Close() {
	j.group = nil
	j.left.Close()
	j.right.Close()
}

// readRight reads the next right row whose key has no NULL.
func (j *mergeJoin) readRight() error {
	for {
		r, err := j.right.Next()
		if err != nil {
			return err
		}
		if r == nil {
			j.ahead, j.rDone = nil, true
			return nil
		}
		if err := j.c.poll(); err != nil {
			return err
		}
		k := make(Row, len(j.rk))
		null := false
		for i, e := range j.rk {
			if k[i], err = e(j.c.env, r); err != nil {
				return err
			}
			null = null || k[i].IsNull()
		}
		if !null {
			j.ahead, j.aheadK = copyRow(r), k
			return nil
		}
	}
}

func compareKeys(a, b Row) int {
	for i := range a {
		if c := sql.CompareNulls(a[i], b[i]); c != 0 {
			return c
		}
	}
	return 0
}

// seek moves the group to the key of the current left row. It reports whether
// there are such rows.
func (j *mergeJoin) seek() (bool, error) {
	for _, d := range j.lKey {
		if d.IsNull() {
			return false, nil
		}
	}
	if j.key != nil {
		if c := compareKeys(j.lKey, j.key); c <= 0 {
			return c == 0, nil
		}
	}
	for !j.rDone {
		c := compareKeys(j.aheadK, j.lKey)
		if c > 0 {
			return false, nil
		}
		if c < 0 {
			if err := j.readRight(); err != nil {
				return false, err
			}
			continue
		}
		j.group, j.key = []Row{j.ahead}, j.aheadK
		for {
			if err := j.readRight(); err != nil {
				return false, err
			}
			if j.rDone || compareKeys(j.aheadK, j.key) != 0 {
				return true, nil
			}
			j.group = append(j.group, j.ahead)
		}
	}
	return false, nil
}

func (j *mergeJoin) Next() (Row, error) {
	for {
		if !j.have {
			l, err := j.left.Next()
			if l == nil || err != nil {
				return nil, err
			}
			if err := j.c.poll(); err != nil {
				return nil, err
			}
			for i, e := range j.lk {
				if j.lKey[i], err = e(j.c.env, l); err != nil {
					return nil, err
				}
			}
			copy(j.row, l)
			ok, err := j.seek()
			if err != nil {
				return nil, err
			}
			if j.at = 0; !ok {
				j.at = len(j.group)
			}
			j.have, j.matched = true, false
		}
		for j.at < len(j.group) {
			copy(j.row[j.nl:], j.group[j.at])
			j.at++
			if j.cond != nil {
				v, err := j.cond(j.c.env, j.row)
				if err != nil {
					return nil, err
				}
				if !v.True() {
					continue
				}
			}
			j.matched = true
			return j.row, nil
		}
		j.have = false
		if !j.matched && j.n.Kind == plan.LeftJoin {
			clear(j.row[j.nl:])
			return j.row, nil
		}
	}
}
