package exec

import (
	"container/heap"
	"fmt"
	"sort"

	"github.com/HemangDulange/latchdb/internal/plan"
)

// sorter sorts its input. Rows that do not fit in memory are written to disk in
// sorted runs, which are then merged. If only the first few rows are needed, it
// keeps just those.
type sorter struct {
	c    *Context
	n    *plan.Sort
	in   operator
	keys []sortKey
	rows []Row
	mem  int
	at   int
	runs []*rowFile
	mrg  *merger
}

// maxFanIn is how many runs are merged at once.
const maxFanIn = 32

func newSort(c *Context, n *plan.Sort) operator {
	return &sorter{c: c, n: n, in: c.build(n.In), keys: sortKeys(n.Keys, layout(n.In))}
}

func (s *sorter) Open() error {
	s.release()
	if err := s.in.Open(); err != nil {
		return err
	}
	if s.n.Limit > 0 && s.n.Limit <= 10000 {
		return s.top(int(s.n.Limit))
	}
	total := int64(0)
	for {
		r, err := s.in.Next()
		if err != nil {
			return err
		}
		if r == nil {
			break
		}
		s.rows = append(s.rows, copyRow(r))
		size := rowSize(r)
		s.mem += size
		total += int64(size)
		if s.mem > s.c.Plan.WorkMem {
			if err := s.spill(); err != nil {
				return err
			}
		}
	}
	if len(s.runs) == 0 {
		s.sortRows()
		s.c.note(s.n, fmt.Sprintf("Sort Method: in memory, %s", kb(total)))
		return nil
	}
	if err := s.spill(); err != nil {
		return err
	}
	disk := int64(0)
	for _, r := range s.runs {
		disk += r.size + int64(len(r.buf))
	}
	s.c.note(s.n, fmt.Sprintf("Sort Method: external merge of %d runs, %s on disk", len(s.runs), kb(disk)))
	for len(s.runs) > maxFanIn {
		if err := s.mergePass(); err != nil {
			return err
		}
	}
	var err error
	s.mrg, err = newMerger(s.runs, s.keys, len(s.n.Cols))
	return err
}

func (s *sorter) sortRows() {
	sort.SliceStable(s.rows, func(i, j int) bool { return compareBy(s.keys, s.rows[i], s.rows[j]) < 0 })
}

// spill writes the rows in memory to disk as a sorted run.
func (s *sorter) spill() error {
	if len(s.rows) == 0 {
		return nil
	}
	s.sortRows()
	f, err := s.c.Temp.create()
	if err != nil {
		return err
	}
	s.runs = append(s.runs, f)
	for _, r := range s.rows {
		if err := f.add(r); err != nil {
			return err
		}
	}
	err = f.flush()
	clear(s.rows)
	s.rows, s.mem = s.rows[:0], 0
	return err
}

// mergePass merges the first runs into one.
func (s *sorter) mergePass() error {
	m, err := newMerger(s.runs[:maxFanIn], s.keys, len(s.n.Cols))
	if err != nil {
		return err
	}
	out, err := s.c.Temp.create()
	if err != nil {
		return err
	}
	old := s.runs[:maxFanIn]
	s.runs = append(s.runs[maxFanIn:len(s.runs):len(s.runs)], out)
	defer func() {
		for _, r := range old {
			r.remove()
		}
	}()
	for {
		r, err := m.next()
		if err != nil {
			return err
		}
		if r == nil {
			return out.flush()
		}
		if err := s.c.poll(); err != nil {
			return err
		}
		if err := out.add(r); err != nil {
			return err
		}
	}
}

func (s *sorter) Next() (Row, error) {
	if s.mrg != nil {
		return s.mrg.next()
	}
	if s.at == len(s.rows) {
		return nil, nil
	}
	s.at++
	return s.rows[s.at-1], nil
}

func (s *sorter) release() {
	for _, r := range s.runs {
		r.remove()
	}
	s.rows, s.runs, s.mrg, s.at, s.mem = nil, nil, nil, 0, 0
}

func (s *sorter) Close() {
	s.release()
	s.in.Close()
}

// topRows is a heap with the largest of the kept rows on top.
type topRows struct {
	keys []sortKey
	rows []Row
	seq  []int // order of arrival, so that equal rows keep it
}

func (t *topRows) Len() int { return len(t.rows) }
func (t *topRows) Less(i, j int) bool {
	if c := compareBy(t.keys, t.rows[i], t.rows[j]); c != 0 {
		return c > 0
	}
	return t.seq[i] > t.seq[j]
}
func (t *topRows) Swap(i, j int) {
	t.rows[i], t.rows[j] = t.rows[j], t.rows[i]
	t.seq[i], t.seq[j] = t.seq[j], t.seq[i]
}
func (t *topRows) Push(any) {}
func (t *topRows) Pop() any {
	n := len(t.rows) - 1
	r := t.rows[n]
	t.rows, t.seq = t.rows[:n], t.seq[:n]
	return r
}

// top keeps the first n rows in sort order.
func (s *sorter) top(n int) error {
	t := &topRows{keys: s.keys}
	for i := 0; ; i++ {
		r, err := s.in.Next()
		if err != nil {
			return err
		}
		if r == nil {
			break
		}
		if len(t.rows) < n {
			t.rows, t.seq = append(t.rows, copyRow(r)), append(t.seq, i)
			heap.Fix(t, len(t.rows)-1)
		} else if compareBy(s.keys, r, t.rows[0]) < 0 {
			copy(t.rows[0], r)
			t.seq[0] = i
			heap.Fix(t, 0)
		}
	}
	s.rows = make([]Row, len(t.rows))
	for i := len(s.rows) - 1; i >= 0; i-- {
		s.rows[i] = heap.Pop(t).(Row)
	}
	s.c.note(s.n, fmt.Sprintf("Sort Method: top %d", n))
	return nil
}

// merger merges sorted runs.
type merger struct {
	keys []sortKey
	in   []*rowReader
	rows []Row
	heap []int // indexes of runs that have a row, smallest row first
	out  Row
}

func newMerger(runs []*rowFile, keys []sortKey, width int) (*merger, error) {
	m := &merger{keys: keys, out: make(Row, width)}
	for i, f := range runs {
		r, err := f.reader()
		if err != nil {
			return nil, err
		}
		m.in = append(m.in, r)
		row := make(Row, width)
		m.rows = append(m.rows, row)
		ok, err := r.next(row)
		if err != nil {
			return nil, err
		}
		if ok {
			m.heap = append(m.heap, i)
		}
	}
	heap.Init(m)
	return m, nil
}

func (m *merger) Len() int { return len(m.heap) }
func (m *merger) Less(i, j int) bool {
	a, b := m.heap[i], m.heap[j]
	if c := compareBy(m.keys, m.rows[a], m.rows[b]); c != 0 {
		return c < 0
	}
	return a < b
}
func (m *merger) Swap(i, j int) { m.heap[i], m.heap[j] = m.heap[j], m.heap[i] }
func (m *merger) Push(any)      {}
func (m *merger) Pop() any {
	m.heap = m.heap[:len(m.heap)-1]
	return nil
}

// next returns the smallest row of all runs.
func (m *merger) next() (Row, error) {
	if len(m.heap) == 0 {
		return nil, nil
	}
	i := m.heap[0]
	m.out, m.rows[i] = m.rows[i], m.out
	ok, err := m.in[i].next(m.rows[i])
	if err != nil {
		return nil, err
	}
	if ok {
		heap.Fix(m, 0)
	} else {
		heap.Pop(m)
	}
	return m.out, nil
}
