package index

import (
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/HemangDulange/latchdb/internal/storage"
)

// MaxEntry is the largest total length of a key and its value. Four entries
// always fit in a page, which guarantees that a split makes enough room.
const MaxEntry = storage.Usable/4 - storage.SlotSize - 4

// underfull is the number of used bytes below which a page tries to merge.
const underfull = storage.Usable / 4

// maxMerged is the most a merged page may hold, so that it does not have to
// split again at once.
const maxMerged = storage.Usable * 3 / 4

const (
	metaPage storage.PageNo = 0
	rootPage storage.PageNo = 1
)

// Meta page words.
const (
	metaPages = iota // pages in use, including the meta page and free pages
	metaFree         // number of free pages; the first one is the page's link
)

// Errors returned by trees.
var (
	ErrDuplicate     = errors.New("key already exists")
	ErrNotFound      = errors.New("key not found")
	ErrEntryTooLarge = errors.New("index entry is too large")
)

// Tree is a B+tree from unique byte-string keys to small values.
//
// Threads descend with latch coupling: a page's latch is held until its child's
// is. Splits and merges each change one level and are complete, valid trees in
// themselves: a split first makes room in the parent, if needed, by splitting
// that. The root never moves; when it splits, its content moves into two new
// children. Latches are taken from the root down, then the meta page, then free
// pages, so there are no deadlocks. Leaves have no sibling links: a scan copies
// a leaf, remembers the range of keys the leaf covers and descends again from
// the root for the next range. Since a page can only be reached through its
// latched parent, a merged page can be reused at once.
type Tree struct {
	pool *storage.Pool
	file storage.FileID

	splits, merges atomic.Int64
}

// Create makes a new tree in an empty file.
func Create(pool *storage.Pool, file storage.FileID) (*Tree, error) {
	if err := pool.Store().Create(file); err != nil {
		return nil, err
	}
	b := pool.NewBatch()
	defer b.Abort()
	meta, err := b.New(storage.PageID{File: file, No: metaPage})
	if err != nil {
		return nil, err
	}
	root, err := b.New(storage.PageID{File: file, No: rootPage})
	if err != nil {
		return nil, err
	}
	p := b.Modify(meta)
	p.Init(storage.PageTreeMeta)
	p.SetWord(metaPages, 2)
	initNode(b.Modify(root), 0)
	if err := b.Commit(); err != nil {
		return nil, err
	}
	return Open(pool, file), nil
}

// Open returns an existing tree.
func Open(pool *storage.Pool, file storage.FileID) *Tree { return &Tree{pool: pool, file: file} }

// File returns the tree's file.
func (t *Tree) File() storage.FileID { return t.file }

func (t *Tree) id(n storage.PageNo) storage.PageID { return storage.PageID{File: t.file, No: n} }

// Splits and Merges count structure changes made through this handle.
func (t *Tree) Splits() int64 { return t.splits.Load() }

// Merges counts page merges made through this handle.
func (t *Tree) Merges() int64 { return t.merges.Load() }

// seek says which path to take down the tree.
type seek struct {
	key  []byte
	mode seekMode
}

type seekMode uint8

const (
	seekKey   seekMode = iota // the leaf where key belongs
	seekBelow                 // the leaf with the last key below key
	seekFirst
	seekLast
)

func (s seek) child(p storage.Page) int {
	switch s.mode {
	case seekFirst:
		return -1
	case seekLast:
		return p.NumSlots() - 1
	}
	i, found := find(p, s.key)
	if found && s.mode == seekKey {
		return i
	}
	return i - 1
}

// spot is where a descent ended.
type spot struct {
	f *storage.Frame
	// The page covers keys from lower (nil: no limit) up to but not including
	// upper. They are only filled in if the caller asked for them.
	lower, upper []byte
	rightEdge    bool // no page of this level is further right
}

// descend walks from the root to the page at the given level. Without a batch
// the page is latched for reading. With one it is latched exclusively and
// belongs to the batch. f is nil if the tree is not that high.
func (t *Tree) descend(s seek, level int, b *storage.Batch, fences bool) (spot, error) {
restart:
	at := spot{rightEdge: true}
	f, err := t.pool.RLatch(t.id(rootPage))
	if err != nil {
		return spot{}, err
	}
	if l := f.Page().Level(); l <= level {
		if l < level {
			t.pool.RUnlatch(f)
			return spot{}, nil
		}
		if b != nil { // swap the shared latch for an exclusive one
			t.pool.RUnlatch(f)
			if f, err = b.Latch(t.id(rootPage)); err != nil {
				return spot{}, err
			}
			if f.Page().Level() != level {
				b.Release(f)
				goto restart
			}
		}
		at.f = f
		return at, nil
	}
	for {
		p := f.Page()
		l := p.Level()
		i := s.child(p)
		if i < p.NumSlots()-1 {
			at.rightEdge = false
		}
		if fences {
			if i >= 0 {
				at.lower = append(at.lower[:0:0], innerKey(p.Cell(i))...)
			}
			if i+1 < p.NumSlots() {
				at.upper = append(at.upper[:0:0], innerKey(p.Cell(i+1))...)
			}
		}
		var next *storage.Frame
		if no := child(p, i); no == f.ID().No {
			// Latching it a second time could wait forever.
			err = fmt.Errorf("index %d is damaged: page %d is its own child", t.file, no)
		} else if b != nil && l == level+1 {
			next, err = b.Latch(t.id(no))
		} else {
			next, err = t.pool.RLatch(t.id(no))
		}
		t.pool.RUnlatch(f)
		if err != nil {
			return spot{}, err
		}
		f = next
		if np := f.Page(); np.Type() != storage.PageTree || np.Level() != l-1 {
			err := fmt.Errorf("index %d is damaged: page %d is a %v of level %d, want level %d",
				t.file, f.ID().No, np.Type(), np.Level(), l-1)
			if b != nil && l == level+1 {
				b.Release(f)
			} else {
				t.pool.RUnlatch(f)
			}
			return spot{}, err
		}
		if l == level+1 {
			at.f = f
			return at, nil
		}
	}
}

// Get appends the value of key to buf.
func (t *Tree) Get(key, buf []byte) ([]byte, error) {
	at, err := t.descend(seek{key: key}, 0, nil, false)
	if err != nil {
		return buf, err
	}
	defer t.pool.RUnlatch(at.f)
	p := at.f.Page()
	i, found := find(p, key)
	if !found {
		return buf, ErrNotFound
	}
	return append(buf, leafValue(p.Cell(i))...), nil
}

// Insert adds a key. It returns ErrDuplicate if the key exists.
func (t *Tree) Insert(key, val []byte) error { return t.put(key, val, false) }

// Put adds a key or replaces its value.
func (t *Tree) Put(key, val []byte) error { return t.put(key, val, true) }

func (t *Tree) put(key, val []byte, replace bool) error {
	if len(key)+len(val) > MaxEntry {
		return ErrEntryTooLarge
	}
	for {
		done, err := t.tryPut(key, val, replace)
		if done || err != nil {
			return err
		}
		if err := t.split(key, 0, leafCellSize(key, val)); err != nil {
			return err
		}
	}
}

// tryPut stores the entry if its leaf has room.
func (t *Tree) tryPut(key, val []byte, replace bool) (bool, error) {
	b := t.pool.NewBatch()
	defer b.Abort()
	at, err := t.descend(seek{key: key}, 0, b, false)
	if err != nil {
		return false, err
	}
	p := at.f.Page()
	i, found := find(p, key)
	need := leafCellSize(key, val)
	if found {
		if !replace {
			return false, ErrDuplicate
		}
		need -= len(p.Cell(i)) + storage.SlotSize
	}
	if !fits(p, need) {
		return false, nil
	}
	b.Modify(at.f)
	if found {
		p.DeleteCell(i)
	}
	putLeafCell(p, i, key, val)
	return true, b.Commit()
}

// Delete removes a key. It returns ErrNotFound if the key does not exist.
func (t *Tree) Delete(key []byte) error {
	b := t.pool.NewBatch()
	defer b.Abort()
	at, err := t.descend(seek{key: key}, 0, b, false)
	if err != nil {
		return err
	}
	i, found := find(at.f.Page(), key)
	if !found {
		return ErrNotFound
	}
	p := b.Modify(at.f)
	p.DeleteCell(i)
	shrink := p.Used() < underfull && at.f.ID().No != rootPage
	if err := b.Commit(); err != nil {
		return err
	}
	if shrink {
		return t.merge(key)
	}
	return nil
}

// alloc latches n pages for new nodes: free pages first, then pages past the
// end. Nothing is changed until finish is called.
func (t *Tree) alloc(b *storage.Batch, n int) (frames []*storage.Frame, finish func(), err error) {
	meta, err := b.Latch(t.id(metaPage))
	if err != nil {
		return nil, nil, err
	}
	mp := meta.Page()
	head, pages, free := mp.Link(), mp.Word(metaPages), mp.Word(metaFree)
	for range n {
		var f *storage.Frame
		if head != 0 {
			if f, err = b.Latch(t.id(head)); err != nil {
				return nil, nil, err
			}
			if f.Page().Type() != storage.PageFree {
				return nil, nil, fmt.Errorf("index %d is damaged: page %d is on the free list but is a %v",
					t.file, head, f.Page().Type())
			}
			head = f.Page().Link()
			free--
		} else {
			if f, err = b.New(t.id(storage.PageNo(pages))); err != nil {
				return nil, nil, err
			}
			pages++
		}
		frames = append(frames, f)
	}
	return frames, func() {
		b.Modify(meta)
		mp.SetLink(head)
		mp.SetWord(metaPages, pages)
		mp.SetWord(metaFree, free)
	}, nil
}

// free puts a latched page on the free list. The meta page is latched by the
// caller.
func (t *Tree) free(b *storage.Batch, meta, f *storage.Frame) {
	mp, p := b.Modify(meta), b.Modify(f)
	p.Init(storage.PageFree)
	p.SetLink(mp.Link())
	mp.SetLink(f.ID().No)
	mp.SetWord(metaFree, mp.Word(metaFree)+1)
}

// split makes room for a cell of need bytes in the page at the given level
// where key belongs.
func (t *Tree) split(key []byte, level, need int) error {
	for {
		parentNeed, err := t.splitOnce(key, level, need)
		if parentNeed == 0 || err != nil {
			return err
		}
		if err := t.split(key, level+1, parentNeed); err != nil {
			return err
		}
	}
}

// splitOnce splits one page. If the parent has no room for the separator, it
// changes nothing and returns the room the parent needs.
func (t *Tree) splitOnce(key []byte, level, need int) (parentNeed int, err error) {
	b := t.pool.NewBatch()
	defer b.Abort()
	s := seek{key: key}
	at, err := t.descend(s, level+1, b, false)
	if err != nil {
		return 0, err
	}
	if at.f == nil {
		return 0, t.splitRoot(key, level, need)
	}
	parent := at.f
	pp := parent.Page()
	pos := s.child(pp)
	left, err := b.Latch(t.id(child(pp, pos)))
	if err != nil {
		return 0, err
	}
	lp := left.Page()
	if fits(lp, need) {
		return 0, nil
	}
	edge := at.rightEdge && pos == pp.NumSlots()-1 && lowerBound(lp, key) == lp.NumSlots()
	mid := splitPoint(lp, edge)
	sep := t.separatorAt(lp, mid)
	if !fits(pp, innerCellSize(sep)) {
		return innerCellSize(sep), nil
	}
	frames, finish, err := t.alloc(b, 1)
	if err != nil {
		return 0, err
	}
	finish()
	right := frames[0]
	b.Modify(parent)
	b.Modify(left)
	distribute(lp, mid, lp, b.Modify(right))
	putInnerCell(pp, pos+1, sep, right.ID().No)
	t.splits.Add(1)
	return 0, b.Commit()
}

// separatorAt returns a copy of the key that divides a page split at mid.
func (t *Tree) separatorAt(p storage.Page, mid int) []byte {
	if p.Level() == 0 {
		return append([]byte(nil), separator(leafKey(p.Cell(mid-1)), leafKey(p.Cell(mid)))...)
	}
	return append([]byte(nil), innerKey(p.Cell(mid))...)
}

// distribute moves the cells of src into left and right, which are initialized
// first. Either may be src itself. In an inner page the middle key moves up to
// the parent and its child becomes the leftmost child of the right page.
func distribute(src storage.Page, mid int, left, right storage.Page) {
	old := append(storage.Page(nil), src...)
	level := old.Level()
	initNode(left, level)
	initNode(right, level)
	copyCells(left, old, 0, mid)
	if level == 0 {
		copyCells(right, old, mid, old.NumSlots())
		return
	}
	left.SetLink(old.Link())
	right.SetLink(innerChild(old.Cell(mid)))
	copyCells(right, old, mid+1, old.NumSlots())
}

// splitRoot moves the content of the root into two new children.
func (t *Tree) splitRoot(key []byte, level, need int) error {
	b := t.pool.NewBatch()
	defer b.Abort()
	root, err := b.Latch(t.id(rootPage))
	if err != nil {
		return err
	}
	p := root.Page()
	if p.Level() != level || fits(p, need) {
		return nil // another thread was faster
	}
	mid := splitPoint(p, lowerBound(p, key) == p.NumSlots())
	sep := t.separatorAt(p, mid)
	frames, finish, err := t.alloc(b, 2)
	if err != nil {
		return err
	}
	finish()
	b.Modify(root)
	distribute(p, mid, b.Modify(frames[0]), b.Modify(frames[1]))
	initNode(p, level+1)
	p.SetLink(frames[0].ID().No)
	putInnerCell(p, 0, sep, frames[1].ID().No)
	t.splits.Add(1)
	return b.Commit()
}

// merge joins the leaf where key belongs with a neighbor if it is underfull,
// and continues upwards as long as that leaves the parent underfull.
func (t *Tree) merge(key []byte) error {
	for level := 0; ; {
		next, parentNeed, err := t.mergeOnce(key, level)
		if err != nil {
			return err
		}
		if parentNeed > 0 {
			if err := t.split(key, level+1, parentNeed); err != nil {
				return err
			}
		} else if !next {
			return nil
		} else {
			level++
		}
	}
}

// mergeOnce merges one page with a neighbor under the same parent. It reports
// whether the parent should be looked at next.
//
// An inner page that has lost its last key must not stay like that, or its only
// leaf could never be merged. If its neighbors are too full to take it in, it
// takes a child from one of them. The new separator can need more room than
// the parent has; then nothing is changed and parentNeed says how much.
func (t *Tree) mergeOnce(key []byte, level int) (next bool, parentNeed int, err error) {
	b := t.pool.NewBatch()
	defer b.Abort()
	s := seek{key: key}
	at, err := t.descend(s, level+1, b, false)
	if err != nil || at.f == nil {
		return false, 0, err
	}
	parent := at.f
	pp := parent.Page()
	pos := s.child(pp)
	f, err := b.Latch(t.id(child(pp, pos)))
	if err != nil {
		return false, 0, err
	}
	if f.Page().Used() >= underfull {
		return false, 0, nil
	}
	for _, sepAt := range [2]int{pos + 1, pos} { // the right neighbor, then the left one
		if sepAt < 0 || sepAt >= pp.NumSlots() {
			continue
		}
		left, right := f, f
		if sepAt == pos {
			left, err = b.Latch(t.id(child(pp, pos-1)))
		} else {
			right, err = b.Latch(t.id(child(pp, pos+1)))
		}
		if err != nil {
			return false, 0, err
		}
		lp, rp := left.Page(), right.Page()
		sep := innerKey(pp.Cell(sepAt))
		size := lp.Used() + rp.Used()
		if level > 0 {
			size += innerCellSize(sep) + storage.SlotSize
		}
		if empty := f.Page().NumSlots() == 0; size > maxMerged && (!empty || size > storage.Usable) {
			if empty {
				need, err := t.borrow(b, parent, left, right, sepAt)
				return false, need, err
			}
			if sepAt == pos {
				b.Release(left)
			} else {
				b.Release(right)
			}
			continue
		}
		meta, err := b.Latch(t.id(metaPage))
		if err != nil {
			return false, 0, err
		}
		b.Modify(left)
		if level > 0 {
			putInnerCell(lp, lp.NumSlots(), sep, rp.Link())
		}
		copyCells(lp, rp, 0, rp.NumSlots())
		b.Modify(parent).DeleteCell(sepAt)
		t.free(b, meta, right)
		if parent.ID().No == rootPage && pp.NumSlots() == 0 {
			// The root has a single child left, so it takes the child's place.
			copy(pp, lp)
			t.free(b, meta, left)
		}
		t.merges.Add(1)
		next = parent.ID().No != rootPage && pp.Used() < underfull
		return next, 0, b.Commit()
	}
	return false, 0, nil
}

// borrow moves one child between two inner pages, from the full one to the one
// without keys. All three pages are latched.
func (t *Tree) borrow(b *storage.Batch, parent, left, right *storage.Frame, sepAt int) (parentNeed int, err error) {
	pp, lp, rp := parent.Page(), left.Page(), right.Page()
	toLeft := lp.NumSlots() == 0
	moved := 0 // the cell of the full page whose key becomes the new separator
	full := rp
	if !toLeft {
		full, moved = lp, lp.NumSlots()-1
	}
	oldSep := append([]byte(nil), innerKey(pp.Cell(sepAt))...)
	newSep := append([]byte(nil), innerKey(full.Cell(moved))...)
	no := innerChild(full.Cell(moved))
	if pp.Free()+len(oldSep) < len(newSep) {
		return innerCellSize(newSep), nil
	}
	b.Modify(parent)
	b.Modify(left)
	b.Modify(right)
	if toLeft {
		putInnerCell(lp, 0, oldSep, rp.Link())
	} else {
		putInnerCell(rp, 0, oldSep, rp.Link())
	}
	rp.SetLink(no) // in both directions
	full.DeleteCell(moved)
	pp.DeleteCell(sepAt)
	putInnerCell(pp, sepAt, newSep, right.ID().No)
	return 0, b.Commit()
}
