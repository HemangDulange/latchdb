package storage

import (
	"errors"
	"fmt"
	"slices"
)

// PageChange is one page of a committed batch.
type PageChange struct {
	ID   PageID
	Page Page // the page after the change
	Old  Page // the page before the change, or nil if that does not matter
}

// Logger writes batches to the write-ahead log. The record must become durable
// as a whole or not at all.
type Logger interface {
	// LogBatch appends a record and returns its LSN. Kind and info describe the
	// record to the owner of the log. Pages are still latched, so the logger may
	// clear their unused bytes.
	LogBatch(kind uint8, info []byte, pages []PageChange) (lsn uint64, err error)
}

// KindPages is the record kind of a batch that only changes pages.
const KindPages uint8 = 1

// Batch is a set of pages changed as one atomic step. The pages are latched
// exclusively until Commit, so no other thread sees the step half done.
//
// A step first latches every page it needs, which can fail, and only then
// starts changing them, which cannot.
type Batch struct {
	pool  *Pool
	pages []batchPage
}

type batchPage struct {
	f        *Frame
	modified bool
	fresh    bool // made by New, so its old content does not matter
	old      *[]byte
}

// NewBatch starts a batch.
func (p *Pool) NewBatch() *Batch { return &Batch{pool: p} }

// ErrLatchedTwice means that a batch asked for a page it already holds. Intact
// files never lead to that. In damaged ones, a page can be both in use and on
// the free list, and waiting for its latch would never end.
var ErrLatchedTwice = errors.New("page is already part of this change, so the file is damaged")

// lock latches a pinned page that the batch does not hold yet.
func (b *Batch) lock(f *Frame) error {
	if b.find(f) >= 0 {
		b.pool.Unpin(f)
		return fmt.Errorf("page %v: %w", f.id, ErrLatchedTwice)
	}
	f.latch.Lock()
	return nil
}

// Latch pins a page and latches it exclusively.
func (b *Batch) Latch(id PageID) (*Frame, error) {
	f, err := b.pool.Fetch(id)
	if err != nil {
		return nil, err
	}
	if err := b.lock(f); err != nil {
		return nil, err
	}
	b.pages = append(b.pages, batchPage{f: f})
	return f, nil
}

// New latches a page whose old content does not matter, without reading it. The
// page is zeroed, and is part of the batch's changes.
func (b *Batch) New(id PageID) (*Frame, error) {
	f, err := b.pool.fetch(id, false)
	if err != nil {
		return nil, err
	}
	if err := b.lock(f); err != nil {
		return nil, err
	}
	clear(f.page)
	b.pages = append(b.pages, batchPage{f: f, fresh: true})
	return f, nil
}

func (b *Batch) find(f *Frame) int {
	return slices.IndexFunc(b.pages, func(h batchPage) bool { return h.f == f })
}

// Modify returns a latched page for changing.
func (b *Batch) Modify(f *Frame) Page {
	h := &b.pages[b.find(f)]
	if !h.modified && !h.fresh && b.pool.logger != nil {
		h.old = pageBufs.Get().(*[]byte)
		copy(*h.old, f.page)
	}
	h.modified = true
	return f.page
}

// Release gives up a page that was not changed.
func (b *Batch) Release(f *Frame) {
	i := b.find(f)
	if b.pages[i].modified {
		panic("storage: a changed page was released before commit")
	}
	b.pages = slices.Delete(b.pages, i, i+1)
	f.latch.Unlock()
	b.pool.Unpin(f)
}

// Commit logs the changes as one record, publishes them and releases all pages.
// If logging fails the log has stopped for good and no page can reach the disk
// any more.
func (b *Batch) Commit() error {
	_, err := b.CommitRecord(KindPages, nil)
	return err
}

// CommitRecord is Commit with a given record kind and description. It returns
// the LSN of the record, or 0 without a logger.
func (b *Batch) CommitRecord(kind uint8, info []byte) (uint64, error) {
	defer b.release()
	var changes []PageChange
	for i := range b.pages {
		if h := &b.pages[i]; h.modified || h.fresh {
			// The page is marked dirty before it is logged. A checkpoint that
			// starts in between then waits for the latch and writes the page;
			// otherwise it could miss a change that its redo point skips.
			h.f.dirty.Store(true)
			c := PageChange{ID: h.f.id, Page: h.f.page}
			if h.old != nil {
				c.Old = *h.old
			}
			changes = append(changes, c)
		}
	}
	if b.pool.logger == nil || len(changes) == 0 && kind == KindPages {
		return 0, nil
	}
	lsn, err := b.pool.logger.LogBatch(kind, info, changes)
	if err != nil {
		return 0, err
	}
	for _, c := range changes {
		c.Page.SetLSN(lsn)
	}
	return lsn, nil
}

// CommitHint publishes changes without logging them. It is only for pages whose
// content may be lost or damaged by a crash.
func (b *Batch) CommitHint() {
	for i := range b.pages {
		if b.pages[i].modified {
			b.pages[i].f.dirty.Store(true)
		}
	}
	b.release()
}

// Abort releases all pages. It does nothing after Commit, so it can be
// deferred. Nothing may have been changed yet.
func (b *Batch) Abort() {
	for _, h := range b.pages {
		if h.modified {
			panic("storage: a batch was aborted after changing a page")
		}
	}
	b.release()
}

func (b *Batch) release() {
	for i := len(b.pages) - 1; i >= 0; i-- {
		f := b.pages[i].f
		if old := b.pages[i].old; old != nil {
			pageBufs.Put(old)
		}
		f.latch.Unlock()
		b.pool.Unpin(f)
	}
	b.pages = b.pages[:0]
}
