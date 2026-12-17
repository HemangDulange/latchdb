package storage

import (
	"errors"
	"fmt"
	"sync/atomic"
)

// A heap file is laid out as
//
//	page 0            meta page: word 0 is the number of pages in use
//	page 1            free-space map for the next fsmSpan pages
//	pages 2 .. 8001   tuples
//	page 8002         free-space map for the next fsmSpan pages, and so on
//
// The map holds one byte per page: its free room divided by fsmUnit. The map is
// only a hint and changes to it are not logged. A wrong entry costs a wasted look
// at a page and is corrected then, and a damaged map page is rebuilt from the
// pages it describes.
const (
	fsmSpan = 8000
	fsmUnit = 32

	// MaxTuple is the largest tuple a heap can store.
	MaxTuple = Usable - SlotSize
)

// Errors returned by heaps.
var (
	ErrTupleTooLarge = errors.New("tuple does not fit in a page")
	ErrNoTuple       = errors.New("no such tuple")
	ErrNoRoom        = errors.New("page has no room for the new tuple")
)

// RID is the address of a tuple.
type RID struct {
	Page PageNo
	Slot uint16
}

func (r RID) String() string { return fmt.Sprintf("(%d,%d)", r.Page, r.Slot) }

// Less orders RIDs by position.
func (r RID) Less(o RID) bool {
	return r.Page < o.Page || r.Page == o.Page && r.Slot < o.Slot
}

// Heap is an unordered file of tuples. All methods may be used concurrently.
type Heap struct {
	pool   *Pool
	file   FileID
	target atomic.Uint32 // page of the last insert, tried first
}

// CreateHeap makes a new heap in an empty file.
func CreateHeap(pool *Pool, file FileID) (*Heap, error) {
	if err := pool.store.Create(file); err != nil {
		return nil, err
	}
	b := pool.NewBatch()
	defer b.Abort()
	f, err := b.New(PageID{file, 0})
	if err != nil {
		return nil, err
	}
	p := b.Modify(f)
	p.Init(PageHeapMeta)
	p.SetWord(0, 1)
	if err := b.Commit(); err != nil {
		return nil, err
	}
	return OpenHeap(pool, file), nil
}

// OpenHeap returns an existing heap.
func OpenHeap(pool *Pool, file FileID) *Heap { return &Heap{pool: pool, file: file} }

// File returns the heap's file.
func (h *Heap) File() FileID { return h.file }

func (h *Heap) id(n PageNo) PageID { return PageID{h.file, n} }

func isMapPage(n PageNo) bool      { return n%(fsmSpan+1) == 1 }
func isDataPage(n PageNo) bool     { return n > 0 && !isMapPage(n) }
func mapPageOf(n PageNo) PageNo    { return (n-2)/(fsmSpan+1)*(fsmSpan+1) + 1 }
func roomClass(room int) byte      { return byte(min(255, max(0, room)/fsmUnit)) }
func (h *Heap) setTarget(n PageNo) { h.target.Store(uint32(n)) }

// Pages returns the number of pages in use, including the meta and map pages.
func (h *Heap) Pages() (PageNo, error) {
	f, err := h.pool.RLatch(h.id(0))
	if err != nil {
		return 0, err
	}
	defer h.pool.RUnlatch(f)
	if t := f.Page().Type(); t != PageHeapMeta {
		return 0, fmt.Errorf("file %d is not a heap: page 0 has type %v", h.file, t)
	}
	return PageNo(f.Page().Word(0)), nil
}

// Insert stores a tuple and returns its address.
func (h *Heap) Insert(data []byte) (RID, error) {
	if len(data) > MaxTuple {
		return RID{}, ErrTupleTooLarge
	}
	for {
		n := PageNo(h.target.Load())
		if n == 0 {
			var err error
			if n, err = h.search(len(data)); err != nil {
				return RID{}, err
			}
		}
		if n == 0 {
			return h.extend(data)
		}
		b := h.pool.NewBatch()
		f, err := b.Latch(h.id(n))
		if err != nil {
			return RID{}, err
		}
		before := f.Page().Room()
		if before < len(data) {
			b.Abort()
			h.target.CompareAndSwap(uint32(n), 0)
			if err := h.setRoom(n, before); err != nil {
				return RID{}, err
			}
			continue
		}
		p := b.Modify(f)
		slot := p.AddTuple(data)
		after := p.Room()
		if err := b.Commit(); err != nil {
			return RID{}, err
		}
		h.setTarget(n)
		if roomClass(before) != roomClass(after) {
			if err := h.setRoom(n, after); err != nil {
				return RID{}, err
			}
		}
		return RID{n, uint16(slot)}, nil
	}
}

// extend adds a page and stores the tuple there.
func (h *Heap) extend(data []byte) (RID, error) {
	b := h.pool.NewBatch()
	defer b.Abort()
	meta, err := b.Latch(h.id(0))
	if err != nil {
		return RID{}, err
	}
	n := PageNo(meta.Page().Word(0))
	var fsm *Frame
	if isMapPage(n) {
		if fsm, err = b.New(h.id(n)); err != nil {
			return RID{}, err
		}
		n++
	}
	f, err := b.New(h.id(n))
	if err != nil {
		return RID{}, err
	}
	if fsm != nil {
		b.Modify(fsm).Init(PageFSM)
	}
	p := b.Modify(f)
	p.Init(PageHeap)
	slot := p.AddTuple(data)
	room := p.Room()
	b.Modify(meta).SetWord(0, uint32(n)+1)
	if err := b.Commit(); err != nil {
		return RID{}, err
	}
	h.setTarget(n)
	return RID{n, uint16(slot)}, h.setRoom(n, room)
}

// search finds a page that should have room for size bytes, or 0.
func (h *Heap) search(size int) (PageNo, error) {
	need := (size + fsmUnit - 1) / fsmUnit
	if need > 255 {
		return 0, nil
	}
	pages, err := h.Pages()
	if err != nil {
		return 0, err
	}
	for m := PageNo(1); m < pages; m += fsmSpan + 1 {
		f, err := h.pool.RLatch(h.id(m))
		if errors.Is(err, ErrChecksum) {
			if err = h.rebuildMap(m); err == nil {
				f, err = h.pool.RLatch(h.id(m))
			}
		}
		if err != nil {
			return 0, err
		}
		found := PageNo(0)
		for i, c := range f.Page()[HeaderSize:][:min(fsmSpan, int(pages-m-1))] {
			if int(c) >= need && c > 0 {
				found = m + 1 + PageNo(i)
				break
			}
		}
		h.pool.RUnlatch(f)
		if found != 0 {
			return found, nil
		}
	}
	return 0, nil
}

// setRoom records the free room of a page in the map.
func (h *Heap) setRoom(n PageNo, room int) error {
	m := mapPageOf(n)
	b := h.pool.NewBatch()
	defer b.Abort()
	f, err := b.Latch(h.id(m))
	if errors.Is(err, ErrChecksum) {
		return h.rebuildMap(m)
	}
	if err != nil {
		return err
	}
	at, c := HeaderSize+int(n-m-1), roomClass(room)
	if f.Page()[at] == c {
		return nil
	}
	b.Modify(f)[at] = c
	b.CommitHint()
	return nil
}

// rebuildMap recreates one map page from the pages it describes.
func (h *Heap) rebuildMap(m PageNo) error {
	pages, err := h.Pages()
	if err != nil {
		return err
	}
	var rooms [fsmSpan]byte
	for n := m + 1; n < pages && n <= m+fsmSpan; n++ {
		f, err := h.pool.RLatch(h.id(n))
		if err != nil {
			return err
		}
		rooms[n-m-1] = roomClass(f.Page().Room())
		h.pool.RUnlatch(f)
	}
	b := h.pool.NewBatch()
	defer b.Abort()
	f, err := b.New(h.id(m))
	if err != nil {
		return err
	}
	p := b.Modify(f)
	p.Init(PageFSM)
	copy(p[HeaderSize:], rooms[:])
	b.CommitHint()
	return nil
}

// tuple checks that an address points to a tuple on a latched page.
func tuple(p Page, rid RID) ([]byte, error) {
	if p.Type() != PageHeap || int(rid.Slot) >= p.NumSlots() {
		return nil, ErrNoTuple
	}
	if c := p.Cell(int(rid.Slot)); c != nil {
		return c, nil
	}
	return nil, ErrNoTuple
}

// Get appends the tuple at rid to buf.
func (h *Heap) Get(rid RID, buf []byte) ([]byte, error) {
	err := h.View(rid, func(data []byte) { buf = append(buf, data...) })
	return buf, err
}

// View calls fn with the tuple at rid. The slice is only valid during the call,
// and fn must not use the heap.
func (h *Heap) View(rid RID, fn func([]byte)) error {
	if !isDataPage(rid.Page) {
		return ErrNoTuple
	}
	f, err := h.pool.RLatch(h.id(rid.Page))
	if errors.Is(err, ErrPastEnd) {
		return ErrNoTuple
	}
	if err != nil {
		return err
	}
	defer h.pool.RUnlatch(f)
	data, err := tuple(f.Page(), rid)
	if err == nil {
		fn(data)
	}
	return err
}

// Update replaces a tuple in place. It returns ErrNoRoom, changing nothing, if
// the new content does not fit in the page.
func (h *Heap) Update(rid RID, data []byte) error {
	return h.change(rid, func(p Page) error {
		if !p.ReplaceTuple(int(rid.Slot), data) {
			return ErrNoRoom
		}
		return nil
	})
}

// Delete frees a tuple's slot.
func (h *Heap) Delete(rid RID) error {
	return h.change(rid, func(p Page) error {
		p.KillTuple(int(rid.Slot))
		return nil
	})
}

// Alter changes bytes of a tuple without changing its length. Check sees the
// tuple first and can refuse with an error. Both functions run with the page
// latched and must not use the heap.
func (h *Heap) Alter(rid RID, check func([]byte) error, apply func([]byte)) error {
	if !isDataPage(rid.Page) {
		return ErrNoTuple
	}
	b := h.pool.NewBatch()
	defer b.Abort()
	f, err := b.Latch(h.id(rid.Page))
	if errors.Is(err, ErrPastEnd) {
		return ErrNoTuple
	}
	if err != nil {
		return err
	}
	data, err := tuple(f.Page(), rid)
	if err == nil {
		err = check(data)
	}
	if err != nil {
		return err
	}
	b.Modify(f)
	apply(data)
	return b.Commit()
}

// change runs fn on the page of an existing tuple. If fn fails it must leave
// the page as it was.
func (h *Heap) change(rid RID, fn func(Page) error) error {
	if !isDataPage(rid.Page) {
		return ErrNoTuple
	}
	b := h.pool.NewBatch()
	defer b.Abort()
	f, err := b.Latch(h.id(rid.Page))
	if errors.Is(err, ErrPastEnd) {
		return ErrNoTuple
	}
	if err != nil {
		return err
	}
	if _, err := tuple(f.Page(), rid); err != nil {
		return err
	}
	before := f.Page().Room()
	p := b.Modify(f)
	ferr := fn(p)
	after := p.Room()
	if err := b.Commit(); err != nil {
		return err
	}
	if ferr == nil && roomClass(before) != roomClass(after) {
		return h.setRoom(rid.Page, after)
	}
	return ferr
}

// HeapScan walks all tuples in address order. It copies one page at a time, so
// it holds no latch between calls to Next.
type HeapScan struct {
	h     *Heap
	next  PageNo
	pages PageNo
	buf   Page
	rid   RID
	slot  int
	err   error
}

// Scan starts a scan of the pages that exist now.
func (h *Heap) Scan() *HeapScan {
	s := &HeapScan{h: h, next: 2, buf: make(Page, PageSize)}
	s.buf.Init(PageHeap)
	s.pages, s.err = h.Pages()
	return s
}

// Next advances to the next tuple.
func (s *HeapScan) Next() bool {
	for s.err == nil {
		for s.slot < s.buf.NumSlots() {
			i := s.slot
			s.slot++
			if off, _ := s.buf.slot(i); off != 0 {
				s.rid.Slot = uint16(i)
				return true
			}
		}
		if s.next < s.pages && isMapPage(s.next) {
			s.next++
		}
		if s.next >= s.pages {
			return false
		}
		f, err := s.h.pool.RLatch(s.h.id(s.next))
		if err != nil {
			s.err = err
			return false
		}
		copy(s.buf, f.Page())
		s.h.pool.RUnlatch(f)
		s.rid.Page, s.slot = s.next, 0
		s.next++
	}
	return false
}

// RID returns the address of the current tuple.
func (s *HeapScan) RID() RID { return s.rid }

// Tuple returns the current tuple. It is valid until the next call to Next.
func (s *HeapScan) Tuple() []byte { return s.buf.Cell(int(s.rid.Slot)) }

// Err returns the error that ended the scan early, if any.
func (s *HeapScan) Err() error { return s.err }

// Check verifies the structure of the whole heap and returns the number of
// tuples.
func (h *Heap) Check() (int, error) {
	pages, err := h.Pages()
	if err != nil {
		return 0, err
	}
	tuples := 0
	for n := PageNo(1); n < pages; n++ {
		f, err := h.pool.RLatch(h.id(n))
		if err != nil {
			return 0, err
		}
		p := f.Page()
		if want := map[bool]PageType{true: PageFSM, false: PageHeap}[isMapPage(n)]; p.Type() != want {
			err = fmt.Errorf("has type %v, want %v", p.Type(), want)
		} else if want == PageHeap {
			err = p.CheckLayout()
			for i := range p.NumSlots() {
				if p.Cell(i) != nil {
					tuples++
				}
			}
		}
		h.pool.RUnlatch(f)
		if err != nil {
			return 0, fmt.Errorf("heap page %v: %w", h.id(n), err)
		}
	}
	return tuples, nil
}
