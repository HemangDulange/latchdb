package index

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"github.com/HemangDulange/latchdb/internal/storage"
)

// A leaf cell is a 2-byte key length, the key and the value. An inner cell is a
// 4-byte child page number and a separator key: the child holds keys that are
// at least the separator. Keys below the first separator are in the page's
// link, the leftmost child.

func leafKey(c []byte) []byte   { return c[2 : 2+int(binary.LittleEndian.Uint16(c))] }
func leafValue(c []byte) []byte { return c[2+int(binary.LittleEndian.Uint16(c)):] }
func innerKey(c []byte) []byte  { return c[4:] }
func innerChild(c []byte) storage.PageNo {
	return storage.PageNo(binary.LittleEndian.Uint32(c))
}

func nodeKey(p storage.Page, i int) []byte {
	if p.Level() == 0 {
		return leafKey(p.Cell(i))
	}
	return innerKey(p.Cell(i))
}

// child returns child number i, where -1 is the leftmost one.
func child(p storage.Page, i int) storage.PageNo {
	if i < 0 {
		return p.Link()
	}
	return innerChild(p.Cell(i))
}

// lowerBound returns the first position whose key is at least key.
func lowerBound(p storage.Page, key []byte) int {
	lo, hi := 0, p.NumSlots()
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if bytes.Compare(nodeKey(p, mid), key) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

// find returns the position of key and whether it is there.
func find(p storage.Page, key []byte) (int, bool) {
	i := lowerBound(p, key)
	return i, i < p.NumSlots() && bytes.Equal(nodeKey(p, i), key)
}

func leafCellSize(key, val []byte) int { return 2 + len(key) + len(val) }
func innerCellSize(key []byte) int     { return 4 + len(key) }

func fits(p storage.Page, cell int) bool { return p.Free() >= cell+storage.SlotSize }

func putLeafCell(p storage.Page, i int, key, val []byte) {
	c := p.InsertCell(i, leafCellSize(key, val))
	binary.LittleEndian.PutUint16(c, uint16(len(key)))
	copy(c[2:], key)
	copy(c[2+len(key):], val)
}

func putInnerCell(p storage.Page, i int, key []byte, no storage.PageNo) {
	c := p.InsertCell(i, innerCellSize(key))
	binary.LittleEndian.PutUint32(c, uint32(no))
	copy(c[4:], key)
}

func copyCells(dst, src storage.Page, from, to int) {
	for i := from; i < to; i++ {
		c := src.Cell(i)
		copy(dst.InsertCell(dst.NumSlots(), len(c)), c)
	}
}

func initNode(p storage.Page, level int) {
	p.Init(storage.PageTree)
	p.SetLevel(level)
}

// splitPoint picks the first cell of the right half. Normally the halves have
// about the same number of bytes. When the tree grows at its right edge, as it
// does with increasing keys, the left half is kept 90% full instead, because
// nothing will be added to it later. Both halves of an inner page keep at least
// one key besides the one that moves up.
func splitPoint(p storage.Page, rightEdge bool) int {
	target := p.Used() / 2
	if rightEdge {
		target = p.Used() * 9 / 10
	}
	last, used := p.NumSlots()-1, 0
	if p.Level() > 0 {
		last--
	}
	for i := range last {
		used += len(p.Cell(i)) + storage.SlotSize
		if used >= target {
			return i + 1
		}
	}
	return last
}

// separator returns the shortest key s with left < s <= right.
func separator(left, right []byte) []byte {
	i := 0
	for i < len(left) && left[i] == right[i] {
		i++
	}
	return right[:i+1]
}

// DescribeNode writes the content of a tree page as text. Keys are shown as
// quoted bytes.
func DescribeNode(p storage.Page) []string {
	var out []string
	if p.Level() > 0 {
		out = append(out, fmt.Sprintf("level %d, keys below the first one: page %d", p.Level(), p.Link()))
	}
	for i := range p.NumSlots() {
		if p.Level() > 0 {
			out = append(out, fmt.Sprintf("key from %q: page %d", nodeKey(p, i), child(p, i)))
			continue
		}
		k := nodeKey(p, i)
		if key, rid, err := SplitRID(k); err == nil {
			out = append(out, fmt.Sprintf("key %q: row %v", key, rid))
		} else {
			out = append(out, fmt.Sprintf("key %q", k))
		}
	}
	return out
}

// NodeInfo describes a page of a tree for display.
type NodeInfo struct {
	Page     storage.PageNo
	Level    int
	Keys     int
	Used     int    // percent of the page
	First    []byte // smallest key on the page, without a row address; nil if empty
	Children []storage.PageNo
}

// Nodes returns the pages of a tree level by level from the root, at most limit.
func (t *Tree) Nodes(limit int) ([]NodeInfo, error) {
	var out []NodeInfo
	queue := []storage.PageNo{rootPage}
	for len(queue) > 0 && len(out) < limit {
		f, err := t.pool.RLatch(t.id(queue[0]))
		if err != nil {
			return nil, err
		}
		p := f.Page()
		n := NodeInfo{Page: queue[0], Level: p.Level(), Keys: p.NumSlots(), Used: p.Used() * 100 / storage.Usable}
		if p.NumSlots() > 0 {
			k := nodeKey(p, 0)
			if p.Level() == 0 && len(k) >= RIDSize {
				k = k[:len(k)-RIDSize]
			}
			n.First = append([]byte(nil), k...)
		}
		if p.Level() > 0 {
			for i := -1; i < p.NumSlots(); i++ {
				n.Children = append(n.Children, child(p, i))
			}
		}
		t.pool.RUnlatch(f)
		out = append(out, n)
		queue = append(queue[1:], n.Children...)
	}
	return out, nil
}
