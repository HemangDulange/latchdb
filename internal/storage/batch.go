package storage

import "slices"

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
}

// NewBatch starts a batch.
func (p *Pool) NewBatch() *Batch { return &Batch{pool: p} }

// Latch pins a page and latches it exclusively.
func (b *Batch) Latch(id PageID) (*Frame, error) {
	f, err := b.pool.Fetch(id)
	if err != nil {
		return nil, err
	}
	f.latch.Lock()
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
	f.latch.Lock()
	clear(f.page)
	b.pages = append(b.pages, batchPage{f: f, fresh: true})
	return f, nil
}

func (b *Batch) find(f *Frame) int {
	return slices.IndexFunc(b.pages, func(h batchPage) bool { return h.f == f })
}

// Modify returns a latched page for changing.
func (b *Batch) Modify(f *Frame) Page {
	b.pages[b.find(f)].modified = true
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

// Commit publishes the changes and releases all pages.
func (b *Batch) Commit() error {
	for i := range b.pages {
		if h := &b.pages[i]; h.modified || h.fresh {
			h.f.dirty.Store(true)
		}
	}
	b.release()
	return nil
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
		f.latch.Unlock()
		b.pool.Unpin(f)
	}
	b.pages = b.pages[:0]
}
