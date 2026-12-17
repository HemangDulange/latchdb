package index

import (
	"bytes"
	"fmt"

	"github.com/HemangDulange/latchdb/internal/storage"
)

// Info describes a checked tree.
type Info struct {
	Height, Entries           int
	Inner, Leaves, Free       int
	EmptyLeaves, LeafUsedPart int // percent of leaf space in use
}

// Check verifies the whole tree: page layout, key order within and between
// pages, separators, levels, and that every page of the file is either in the
// tree or on the free list, exactly once. Nobody may change the tree meanwhile.
func (t *Tree) Check() (Info, error) {
	seen := map[storage.PageNo]bool{metaPage: true}
	info, err := t.checkNodes(seen)
	if err != nil {
		return info, fmt.Errorf("index %d: %w", t.file, err)
	}
	meta, err := t.pool.RLatch(t.id(metaPage))
	if err != nil {
		return info, err
	}
	mp := append(storage.Page(nil), meta.Page()...)
	t.pool.RUnlatch(meta)
	if mp.Type() != storage.PageTreeMeta {
		return info, fmt.Errorf("index %d: page 0 is a %v", t.file, mp.Type())
	}
	for n := mp.Link(); n != 0; {
		if seen[n] {
			return info, fmt.Errorf("index %d: free page %d is used twice", t.file, n)
		}
		seen[n] = true
		info.Free++
		f, err := t.pool.RLatch(t.id(n))
		if err != nil {
			return info, err
		}
		typ, next := f.Page().Type(), f.Page().Link()
		t.pool.RUnlatch(f)
		if typ != storage.PageFree {
			return info, fmt.Errorf("index %d: page %d on the free list is a %v", t.file, n, typ)
		}
		n = next
	}
	if uint32(info.Free) != mp.Word(metaFree) || uint32(len(seen)) != mp.Word(metaPages) {
		return info, fmt.Errorf("index %d: found %d pages, %d free; the meta page says %d and %d",
			t.file, len(seen), info.Free, mp.Word(metaPages), mp.Word(metaFree))
	}
	return info, nil
}

// CheckNodes verifies the tree itself while other threads may be using it. It
// cannot account for pages: one that was visited may be freed by a merge and
// then be reused in a part of the tree that is visited later.
func (t *Tree) CheckNodes() (Info, error) { return t.checkNodes(nil) }

func (t *Tree) checkNodes(seen map[storage.PageNo]bool) (Info, error) {
	root, err := t.pool.RLatch(t.id(rootPage))
	if err != nil {
		return Info{}, err
	}
	info := Info{Height: root.Page().Level() + 1}
	used := 0
	err = t.checkNode(root, root.Page().Level(), nil, nil, seen, &info, &used)
	if info.Leaves > 0 {
		info.LeafUsedPart = used * 100 / (info.Leaves * storage.Usable)
	}
	return info, err
}

// checkNode verifies a latched page and everything below it, and releases it.
// Holding the latch keeps the set of children fixed.
func (t *Tree) checkNode(f *storage.Frame, level int, lower, upper []byte,
	seen map[storage.PageNo]bool, info *Info, used *int) error {
	defer t.pool.RUnlatch(f)
	p, no := f.Page(), f.ID().No
	if seen[no] {
		return fmt.Errorf("page %d is reachable twice", no)
	}
	if seen != nil {
		seen[no] = true
	}
	if p.Type() != storage.PageTree || p.Level() != level {
		return fmt.Errorf("page %d is a %v of level %d, want level %d", no, p.Type(), p.Level(), level)
	}
	if err := p.CheckLayout(); err != nil {
		return fmt.Errorf("page %d: %w", no, err)
	}
	prev := lower
	for i := range p.NumSlots() {
		k := nodeKey(p, i)
		if i > 0 && bytes.Compare(prev, k) >= 0 {
			return fmt.Errorf("page %d: key %d is out of order", no, i)
		}
		if lower != nil && bytes.Compare(k, lower) < 0 || upper != nil && bytes.Compare(k, upper) >= 0 {
			return fmt.Errorf("page %d: key %d is outside the range its parent gives", no, i)
		}
		prev = k
	}
	if level == 0 {
		info.Leaves++
		info.Entries += p.NumSlots()
		*used += p.Used()
		if p.NumSlots() == 0 && no != rootPage {
			info.EmptyLeaves++
		}
		return nil
	}
	info.Inner++
	if no == rootPage && p.NumSlots() == 0 {
		return fmt.Errorf("the root has a single child")
	}
	for i := -1; i < p.NumSlots(); i++ {
		lo, hi := lower, upper
		if i >= 0 {
			lo = innerKey(p.Cell(i))
		}
		if i+1 < p.NumSlots() {
			hi = innerKey(p.Cell(i + 1))
		}
		c, err := t.pool.RLatch(t.id(child(p, i)))
		if err != nil {
			return err
		}
		if err := t.checkNode(c, level-1, lo, hi, seen, info, used); err != nil {
			return err
		}
	}
	return nil
}
