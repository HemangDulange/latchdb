package storage

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// ErrPoolExhausted means every frame stayed pinned for the whole wait limit.
var ErrPoolExhausted = errors.New("buffer pool exhausted: every frame is pinned")

// Frame is a buffer pool slot holding one page.
//
// A caller must hold a pin to use a frame at all, the latch in shared mode to
// read its page and the latch in exclusive mode to change it.
type Frame struct {
	latch sync.RWMutex
	io    sync.Mutex // held while the page is written, so a flush can wait for it
	page  Page
	pins  atomic.Int32 // raised only with the pool locked
	ref   atomic.Bool  // used since the clock hand last passed
	dirty atomic.Bool

	// The fields below change only while the frame is unpinned.
	id      PageID
	mapped  bool
	ready   chan struct{} // closed when the page has been read
	loadErr error
}

// ID returns which page the frame holds.
func (f *Frame) ID() PageID { return f.id }

// Page returns the page for reading. Changes go through Batch.Modify.
func (f *Frame) Page() Page { return f.page }

// Pool is a fixed-size cache of pages with clock eviction.
type Pool struct {
	store *Store

	mu     sync.Mutex
	frames []*Frame
	table  map[PageID]*Frame
	hand   int

	// beforeWrite runs before a dirty page is written, with the page's LSN. The
	// log uses it to enforce the write-ahead rule.
	beforeWrite func(lsn uint64) error
	logger      Logger
	waitLimit   time.Duration

	hits, misses, evictions, writes atomic.Int64
}

// PoolStats are lifetime counters of a pool.
type PoolStats struct {
	Hits, Misses, Evictions, Writes int64
}

// NewPool returns a pool of n frames.
func NewPool(store *Store, n int) *Pool {
	slab := make([]byte, n*PageSize)
	p := &Pool{store: store, table: make(map[PageID]*Frame, n), waitLimit: 2 * time.Second}
	for i := range n {
		p.frames = append(p.frames, &Frame{page: Page(slab[i*PageSize : (i+1)*PageSize : (i+1)*PageSize])})
	}
	return p
}

// Store returns the store under the pool.
func (p *Pool) Store() *Store { return p.store }

// Size returns the number of frames.
func (p *Pool) Size() int { return len(p.frames) }

// SetBeforeWrite installs the hook that runs before a dirty page is written.
// It must be called before the pool is shared.
func (p *Pool) SetBeforeWrite(fn func(lsn uint64) error) { p.beforeWrite = fn }

// SetLogger makes every batch that commits from now on write a log record. It
// must be called before the pool is shared.
func (p *Pool) SetLogger(l Logger) { p.logger = l }

// Stats returns the pool's counters.
func (p *Pool) Stats() PoolStats {
	return PoolStats{p.hits.Load(), p.misses.Load(), p.evictions.Load(), p.writes.Load()}
}

// Fetch pins a page, reading it if needed. The caller must Unpin it.
func (p *Pool) Fetch(id PageID) (*Frame, error) { return p.fetch(id, true) }

func (p *Pool) fetch(id PageID, read bool) (*Frame, error) {
	var deadline time.Time
	for {
		p.mu.Lock()
		if f, ok := p.table[id]; ok {
			f.pins.Add(1)
			f.ref.Store(true)
			p.mu.Unlock()
			p.hits.Add(1)
			<-f.ready
			if err := f.loadErr; err != nil {
				f.pins.Add(-1)
				return nil, err
			}
			return f, nil
		}
		f, err := p.claim()
		if err != nil {
			return nil, err
		}
		if f == nil { // the pool was unlocked, or nothing is free
			now := time.Now()
			if deadline.IsZero() {
				deadline = now.Add(p.waitLimit)
			} else if now.After(deadline) {
				return nil, ErrPoolExhausted
			}
			continue
		}
		f.id, f.mapped, f.loadErr = id, true, nil
		f.ready = make(chan struct{})
		f.pins.Store(1)
		f.ref.Store(true)
		p.table[id] = f
		p.mu.Unlock()
		p.misses.Add(1)
		if read {
			err = p.store.ReadPage(id, f.page)
		} else {
			clear(f.page)
		}
		if err != nil {
			p.mu.Lock()
			delete(p.table, id)
			f.mapped, f.loadErr = false, err
			p.mu.Unlock()
			close(f.ready)
			f.pins.Add(-1)
			return nil, err
		}
		close(f.ready)
		return f, nil
	}
}

// claim finds a frame to reuse. It is called with the pool locked. On success
// it returns an unmapped, unpinned frame and the pool is still locked. If it
// returns nil the pool has been unlocked and the caller must start again.
func (p *Pool) claim() (*Frame, error) {
	for range 2*len(p.frames) + 1 {
		at := p.hand
		f := p.frames[at]
		p.hand = (at + 1) % len(p.frames)
		if f.pins.Load() > 0 {
			continue
		}
		if !f.mapped {
			return f, nil
		}
		if f.ref.Swap(false) {
			continue
		}
		if !f.dirty.Load() {
			delete(p.table, f.id)
			f.mapped = false
			p.evictions.Add(1)
			return f, nil
		}
		// Write the page with the pool unlocked. The page stays in the table, so
		// nobody can read a stale copy from disk meanwhile.
		f.pins.Add(1)
		p.mu.Unlock()
		done, err := p.flush(f, false)
		f.pins.Add(-1)
		if err != nil {
			return nil, err
		}
		if done {
			p.mu.Lock()
			p.hand = at // the frame is now clean, so try it first
			p.mu.Unlock()
		}
		return nil, nil
	}
	p.mu.Unlock()
	time.Sleep(20 * time.Microsecond)
	return nil, nil
}

// Unpin releases a pin.
func (p *Pool) Unpin(f *Frame) {
	if f.pins.Add(-1) < 0 {
		panic("storage: frame unpinned twice")
	}
}

// RLatch pins a page and latches it for reading.
func (p *Pool) RLatch(id PageID) (*Frame, error) {
	f, err := p.Fetch(id)
	if err != nil {
		return nil, err
	}
	f.latch.RLock()
	return f, nil
}

// RUnlatch undoes RLatch.
func (p *Pool) RUnlatch(f *Frame) {
	f.latch.RUnlock()
	p.Unpin(f)
}

var pageBufs = sync.Pool{New: func() any { b := make([]byte, PageSize); return &b }}

// flush writes a pinned frame if it is dirty. With wait unset it gives up,
// returning false, rather than wait for a latch: the caller may hold latches
// that the owner is waiting for.
func (p *Pool) flush(f *Frame, wait bool) (bool, error) {
	if wait {
		f.io.Lock()
	} else if !f.io.TryLock() {
		return false, nil
	}
	defer f.io.Unlock()
	if !f.dirty.Load() {
		return true, nil
	}
	if wait {
		f.latch.RLock()
	} else if !f.latch.TryRLock() {
		return false, nil
	}
	b := pageBufs.Get().(*[]byte)
	defer pageBufs.Put(b)
	buf := Page(*b)
	copy(buf, f.page)
	f.dirty.Store(false)
	f.latch.RUnlock()
	var err error
	if p.beforeWrite != nil {
		err = p.beforeWrite(buf.LSN())
	}
	if err == nil {
		err = p.store.WritePage(f.id, buf)
	}
	if err != nil {
		f.dirty.Store(true)
		return false, err
	}
	p.writes.Add(1)
	return true, nil
}

// FlushAll writes every page that is dirty when it is called. It does not sync.
func (p *Pool) FlushAll() error {
	for _, f := range p.frames {
		p.mu.Lock()
		if !f.mapped {
			p.mu.Unlock()
			continue
		}
		f.pins.Add(1)
		p.mu.Unlock()
		<-f.ready
		var err error
		if f.loadErr == nil {
			_, err = p.flush(f, true)
		}
		f.pins.Add(-1)
		if err != nil {
			return err
		}
	}
	return nil
}

// DropFile forgets all pages of a file without writing them. The caller makes
// sure that nobody uses the file any more.
func (p *Pool) DropFile(id FileID) error {
	for _, f := range p.frames {
		for start := time.Now(); ; {
			p.mu.Lock()
			if !f.mapped || f.id.File != id {
				p.mu.Unlock()
				break
			}
			if f.pins.Load() == 0 {
				delete(p.table, f.id)
				f.mapped = false
				f.dirty.Store(false)
				p.mu.Unlock()
				break
			}
			p.mu.Unlock()
			// A checkpoint or an eviction may hold a short pin.
			if time.Since(start) > p.waitLimit {
				return fmt.Errorf("drop file %d: page %v is still in use", id, f.id)
			}
			time.Sleep(20 * time.Microsecond)
		}
	}
	return nil
}

// FrameInfo describes one frame for monitoring.
type FrameInfo struct {
	ID                  PageID
	Type                PageType
	Used, Dirty, Recent bool
	Pins                int
	LSN                 uint64
}

// Frames describes every frame of the pool.
func (p *Pool) Frames() []FrameInfo {
	out := make([]FrameInfo, len(p.frames))
	for i, f := range p.frames {
		p.mu.Lock()
		if !f.mapped {
			p.mu.Unlock()
			continue
		}
		f.pins.Add(1)
		p.mu.Unlock()
		<-f.ready
		f.latch.RLock()
		out[i] = FrameInfo{ID: f.id, Type: f.page.Type(), Used: f.loadErr == nil, Dirty: f.dirty.Load(),
			Recent: f.ref.Load(), Pins: int(f.pins.Load()) - 1, LSN: f.page.LSN()}
		f.latch.RUnlock()
		f.pins.Add(-1)
	}
	return out
}
