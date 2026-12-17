// Package storage holds the page format, the buffer pool and heap files.
package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"slices"
)

// PageSize is the size of every page on disk and in memory.
const PageSize = 8192

// Page header layout, little endian:
//
//	0  crc32c    uint32  over the page's identity and bytes 4 to the end
//	4  type      uint8
//	5  level     uint8   height above the leaves (B+tree pages)
//	6  slots     uint16  entries in the slot array
//	8  lsn       uint64  log position of the last change
//	16 upper     uint16  start of the cell area
//	18 garbage   uint16  dead bytes inside the cell area
//	20 link      uint32  leftmost child, or next free page
//
// The slot array grows up from the header and cells grow down from the end.
// Each slot is an offset and a length. A heap slot with offset 0 is unused.
const (
	HeaderSize = 24
	SlotSize   = 4
	// Usable is the room for slots and cells in a page.
	Usable = PageSize - HeaderSize
)

// PageNo is the position of a page in its file.
type PageNo uint32

// FileID names a relation file.
type FileID uint32

// PageID identifies a page.
type PageID struct {
	File FileID
	No   PageNo
}

func (p PageID) String() string { return fmt.Sprintf("%d/%d", p.File, p.No) }

// PageType says what a page holds. Zero is a page that was never written.
type PageType uint8

// The page types.
const (
	PageNew PageType = iota
	PageHeapMeta
	PageFSM
	PageHeap
	PageTreeMeta
	PageTree
	PageFree
	PageSystem
	PageCommitLog
)

func (t PageType) String() string {
	names := [...]string{"new", "heap-meta", "fsm", "heap", "btree-meta", "btree", "free", "system", "commit-log"}
	if int(t) < len(names) {
		return names[t]
	}
	return fmt.Sprintf("type-%d", uint8(t))
}

// ErrChecksum means a page's content does not match its checksum.
var ErrChecksum = errors.New("page checksum mismatch")

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// Page is the content of one page, always PageSize bytes long.
type Page []byte

func (p Page) u16(off int) int          { return int(binary.LittleEndian.Uint16(p[off:])) }
func (p Page) putU16(off int, v int)    { binary.LittleEndian.PutUint16(p[off:], uint16(v)) }
func (p Page) u32(off int) uint32       { return binary.LittleEndian.Uint32(p[off:]) }
func (p Page) putU32(off int, v uint32) { binary.LittleEndian.PutUint32(p[off:], v) }

// Init clears the page and gives it a type.
func (p Page) Init(t PageType) {
	clear(p)
	p[4] = byte(t)
	p.putU16(16, PageSize)
}

// Type returns the page type.
func (p Page) Type() PageType { return PageType(p[4]) }

// Level returns the height of a B+tree page above the leaves.
func (p Page) Level() int { return int(p[5]) }

// SetLevel sets the height of a B+tree page.
func (p Page) SetLevel(l int) { p[5] = byte(l) }

// LSN returns the log position of the page's last change.
func (p Page) LSN() uint64 { return binary.LittleEndian.Uint64(p[8:]) }

// SetLSN records the log position of a change.
func (p Page) SetLSN(lsn uint64) { binary.LittleEndian.PutUint64(p[8:], lsn) }

// Link returns the leftmost child or the next free page.
func (p Page) Link() PageNo { return PageNo(p.u32(20)) }

// SetLink sets the leftmost child or the next free page.
func (p Page) SetLink(n PageNo) { p.putU32(20, uint32(n)) }

// Word returns the ith 32-bit word after the header, used by meta pages.
func (p Page) Word(i int) uint32 { return p.u32(HeaderSize + 4*i) }

// SetWord sets the ith 32-bit word after the header.
func (p Page) SetWord(i int, v uint32) { p.putU32(HeaderSize+4*i, v) }

// NumSlots returns the length of the slot array.
func (p Page) NumSlots() int { return p.u16(6) }

func (p Page) upper() int   { return p.u16(16) }
func (p Page) garbage() int { return p.u16(18) }
func (p Page) gap() int     { return p.upper() - HeaderSize - SlotSize*p.NumSlots() }

func (p Page) slot(i int) (off, n int) {
	at := HeaderSize + SlotSize*i
	return p.u16(at), p.u16(at + 2)
}

func (p Page) setSlot(i, off, n int) {
	at := HeaderSize + SlotSize*i
	p.putU16(at, off)
	p.putU16(at+2, n)
}

// Cell returns the content of slot i, or nil if the slot is unused. The slice
// points into the page.
func (p Page) Cell(i int) []byte {
	off, n := p.slot(i)
	if off == 0 {
		return nil
	}
	return p[off : off+n : off+n]
}

// Free returns the bytes available for slots and cells, counting dead space.
func (p Page) Free() int { return p.gap() + p.garbage() }

// Used returns the bytes taken by slots and live cells.
func (p Page) Used() int { return Usable - p.Free() }

// ClearGap zeroes the unused bytes between the slots and the cells, so that they
// need not be logged.
func (p Page) ClearGap() {
	if t := p.Type(); t == PageHeap || t == PageTree {
		clear(p[HeaderSize+SlotSize*p.NumSlots() : p.upper()])
	}
}

// alloc takes n bytes from the cell area. The caller has checked that they fit.
func (p Page) alloc(n int) int {
	if p.gap() < n {
		p.compact()
	}
	off := p.upper() - n
	p.putU16(16, off)
	return off
}

// compact moves all live cells to the end of the page.
func (p Page) compact() {
	var old [PageSize]byte
	copy(old[:], p)
	upper := PageSize
	for i := range p.NumSlots() {
		off, n := p.slot(i)
		if off == 0 {
			continue
		}
		upper -= n
		copy(p[upper:], old[off:off+n])
		p.setSlot(i, upper, n)
	}
	p.putU16(16, upper)
	p.putU16(18, 0)
}

func (p Page) release(off, n int) {
	if off == p.upper() {
		p.putU16(16, off+n)
	} else {
		p.putU16(18, p.garbage()+n)
	}
}

// InsertCell makes a cell of n bytes at position i, moving later slots up, and
// returns it for the caller to fill. The caller has checked that Free is at
// least n+SlotSize.
func (p Page) InsertCell(i, n int) []byte {
	if p.gap() < n+SlotSize {
		p.compact()
	}
	count := p.NumSlots()
	at := HeaderSize + SlotSize*i
	copy(p[at+SlotSize:], p[at:HeaderSize+SlotSize*count])
	p.setSlot(i, 0, 0)
	p.putU16(6, count+1)
	off := p.alloc(n)
	p.setSlot(i, off, n)
	return p[off : off+n]
}

// DeleteCell removes slot i, moving later slots down.
func (p Page) DeleteCell(i int) {
	off, n := p.slot(i)
	count := p.NumSlots()
	at := HeaderSize + SlotSize*i
	copy(p[at:], p[at+SlotSize:HeaderSize+SlotSize*count])
	p.putU16(6, count-1)
	p.release(off, n)
}

// Room returns the largest tuple AddTuple can store.
func (p Page) Room() int {
	for i := range p.NumSlots() {
		if off, _ := p.slot(i); off == 0 {
			return p.Free()
		}
	}
	return p.Free() - SlotSize
}

// AddTuple stores data in an unused slot, or a new one, and returns its number.
// The caller has checked Room.
func (p Page) AddTuple(data []byte) int {
	i, count := 0, p.NumSlots()
	for ; i < count; i++ {
		if off, _ := p.slot(i); off == 0 {
			break
		}
	}
	if i == count {
		if p.gap() < SlotSize {
			p.compact()
		}
		p.putU16(6, count+1)
		p.setSlot(i, 0, 0)
	}
	off := p.alloc(len(data))
	copy(p[off:], data)
	p.setSlot(i, off, len(data))
	return i
}

// KillTuple frees slot i without moving other slots. Unused slots at the end of
// the array are given back.
func (p Page) KillTuple(i int) {
	off, n := p.slot(i)
	p.release(off, n)
	p.setSlot(i, 0, 0)
	count := p.NumSlots()
	for count > 0 {
		if off, _ := p.slot(count - 1); off != 0 {
			break
		}
		count--
	}
	p.putU16(6, count)
}

// ReplaceTuple stores new content in slot i. It reports false, changing
// nothing, if the page has no room.
func (p Page) ReplaceTuple(i int, data []byte) bool {
	off, n := p.slot(i)
	if len(data) == n {
		copy(p[off:], data)
		return true
	}
	if p.Free()+n < len(data) {
		return false
	}
	p.release(off, n)
	p.setSlot(i, 0, 0)
	off = p.alloc(len(data))
	copy(p[off:], data)
	p.setSlot(i, off, len(data))
	return true
}

func (p Page) checksum(id PageID) uint32 {
	var b [8]byte
	binary.LittleEndian.PutUint32(b[0:], uint32(id.File))
	binary.LittleEndian.PutUint32(b[4:], uint32(id.No))
	return crc32.Update(crc32.Checksum(b[:], castagnoli), castagnoli, p[4:])
}

// Seal stores the checksum. The page's identity is part of it, so a page
// written to the wrong place is also caught.
func (p Page) Seal(id PageID) { p.putU32(0, p.checksum(id)) }

// Verify checks the checksum. A page of zeros is valid: it is a page the file
// system added when a later page was written first.
func (p Page) Verify(id PageID) error {
	if p.u32(0) == p.checksum(id) {
		return nil
	}
	for _, b := range p {
		if b != 0 {
			return fmt.Errorf("page %v: %w", id, ErrChecksum)
		}
	}
	return nil
}

// CheckLayout verifies that the slots and cells of a slotted page are
// consistent with each other and with the header.
func (p Page) CheckLayout() error {
	count, upper := p.NumSlots(), p.upper()
	if HeaderSize+SlotSize*count > upper || upper > PageSize {
		return fmt.Errorf("slot array of %d entries overlaps the cell area at %d", count, upper)
	}
	type span struct{ off, end int }
	var spans []span
	live := 0
	for i := range count {
		off, n := p.slot(i)
		if off == 0 || n == 0 && off <= PageSize {
			continue // an empty cell takes no space, so its position does not matter
		}
		if off < upper || off+n > PageSize {
			return fmt.Errorf("slot %d points to %d+%d, outside the cell area", i, off, n)
		}
		spans = append(spans, span{off, off + n})
		live += n
	}
	slices.SortFunc(spans, func(a, b span) int {
		if a.off != b.off {
			return a.off - b.off
		}
		return a.end - b.end
	})
	for i := 1; i < len(spans); i++ {
		if spans[i].off < spans[i-1].end {
			return fmt.Errorf("two cells overlap at %d", spans[i].off)
		}
	}
	if live+p.garbage() != PageSize-upper {
		return fmt.Errorf("live %d + garbage %d bytes do not fill the cell area of %d", live, p.garbage(), PageSize-upper)
	}
	return nil
}
