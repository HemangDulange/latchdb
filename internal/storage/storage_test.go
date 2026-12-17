package storage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/HemangDulange/latchdb/internal/testseed"
	"github.com/HemangDulange/latchdb/internal/vfs"
)

func randBytes(rng *rand.Rand, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(rng.Uint32())
	}
	return b
}

// TestPageModel runs random heap and index style operations on a page against
// plain slices.
func TestPageModel(t *testing.T) {
	rng := testseed.Rand(testseed.Get(t))
	for run := 0; run < 200; run++ {
		p := make(Page, PageSize)
		p.Init(PageHeap)
		ordered := run%2 == 0
		var model [][]byte // nil is an unused slot
		maxLen := 1 + rng.IntN(2000)
		for i := 0; i < 300; i++ {
			data := randBytes(rng, 1+rng.IntN(maxLen))
			switch op := rng.IntN(10); {
			case ordered && op < 6:
				if p.Free() < len(data)+SlotSize {
					continue
				}
				at := rng.IntN(len(model) + 1)
				copy(p.InsertCell(at, len(data)), data)
				model = append(model[:at], append([][]byte{data}, model[at:]...)...)
			case ordered && len(model) > 0:
				at := rng.IntN(len(model))
				p.DeleteCell(at)
				model = append(model[:at], model[at+1:]...)
			case !ordered && op < 5:
				if p.Room() < len(data) {
					continue
				}
				at := p.AddTuple(data)
				if at == len(model) {
					model = append(model, data)
				} else if model[at] != nil {
					t.Fatalf("slot %d was reused while in use", at)
				} else {
					model[at] = data
				}
			case !ordered && len(model) > 0:
				at := rng.IntN(len(model))
				if model[at] == nil {
					continue
				}
				if op < 8 {
					p.KillTuple(at)
					model[at] = nil
					for len(model) > 0 && model[len(model)-1] == nil {
						model = model[:len(model)-1]
					}
				} else if p.ReplaceTuple(at, data) {
					model[at] = data
				} else if p.Free()+len(model[at]) >= len(data) {
					t.Fatal("a replacement that fits was refused")
				}
			}
			if err := p.CheckLayout(); err != nil {
				t.Fatal(err)
			}
			if p.NumSlots() != len(model) {
				t.Fatalf("%d slots, want %d", p.NumSlots(), len(model))
			}
			for j, want := range model {
				if !bytes.Equal(p.Cell(j), want) || (p.Cell(j) == nil) != (want == nil) {
					t.Fatalf("slot %d differs", j)
				}
			}
		}
	}
}

func TestChecksum(t *testing.T) {
	rng := testseed.Rand(testseed.Get(t))
	id := PageID{3, 7}
	p := Page(randBytes(rng, PageSize))
	p.Seal(id)
	if err := p.Verify(id); err != nil {
		t.Fatal(err)
	}
	if err := p.Verify(PageID{3, 8}); !errors.Is(err, ErrChecksum) {
		t.Fatal("a page written to the wrong place was accepted")
	}
	for i := 0; i < 2000; i++ {
		at, bit := rng.IntN(PageSize), byte(1)<<rng.IntN(8)
		p[at] ^= bit
		if err := p.Verify(id); !errors.Is(err, ErrChecksum) {
			t.Fatalf("flipped bit at %d was not noticed", at)
		}
		p[at] ^= bit
	}
	if err := make(Page, PageSize).Verify(id); err != nil {
		t.Fatalf("a page of zeros must be valid: %v", err)
	}
}

func newPool(t testing.TB, seed uint64, frames int) (*vfs.Sim, *Pool) {
	t.Helper()
	sim := vfs.NewSim(seed)
	return sim, NewPool(NewStore(sim), frames)
}

// TestPoolModel hammers a small pool from several goroutines. Each page holds a
// counter that must equal the number of increments made.
func TestPoolModel(t *testing.T) {
	seed := testseed.Get(t)
	_, pool := newPool(t, seed, 24)
	var lsn struct {
		sync.Mutex
		flushed uint64
	}
	pool.SetBeforeWrite(func(l uint64) error {
		lsn.Lock()
		defer lsn.Unlock()
		lsn.flushed = max(lsn.flushed, l)
		return nil
	})
	const pages, workers, rounds = 100, 8, 3000
	for n := range PageNo(pages) {
		b := pool.NewBatch()
		f, err := b.New(PageID{1, n})
		if err != nil {
			t.Fatal(err)
		}
		b.Modify(f).Init(PageHeapMeta)
		if err := b.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	counts := make([][pages]uint32, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := testseed.Rand(seed + uint64(w))
			for i := range rounds {
				n := PageNo(rng.IntN(pages))
				if rng.IntN(3) == 0 {
					f, err := pool.RLatch(PageID{1, n})
					if err != nil {
						t.Error(err)
						return
					}
					if f.Page().Word(0) < counts[w][n] {
						t.Errorf("page %d went back in time", n)
					}
					pool.RUnlatch(f)
					continue
				}
				b := pool.NewBatch()
				f, err := b.Latch(PageID{1, n})
				if err != nil {
					t.Error(err)
					return
				}
				p := b.Modify(f)
				p.SetWord(0, p.Word(0)+1)
				p.SetLSN(p.LSN() + 1)
				counts[w][n]++
				if err := b.Commit(); err != nil {
					t.Error(err)
				}
				if w == 0 && i%200 == 0 {
					if err := pool.FlushAll(); err != nil {
						t.Error(err)
					}
				}
			}
		}()
	}
	wg.Wait()
	if err := pool.FlushAll(); err != nil {
		t.Fatal(err)
	}
	for _, f := range pool.Frames() {
		if f.Pins != 0 || f.Dirty {
			t.Fatalf("frame left pinned or dirty: %+v", f)
		}
	}
	buf := make(Page, PageSize)
	var top uint64
	for n := range PageNo(pages) {
		if err := pool.Store().ReadPage(PageID{1, n}, buf); err != nil {
			t.Fatal(err)
		}
		want := uint32(0)
		for w := range counts {
			want += counts[w][n]
		}
		if buf.Word(0) != want {
			t.Fatalf("page %d counts %d, want %d", n, buf.Word(0), want)
		}
		top = max(top, buf.LSN())
	}
	if lsn.flushed != top {
		t.Fatalf("a page with LSN %d was written, but the hook saw only %d", top, lsn.flushed)
	}
	if st := pool.Stats(); st.Evictions == 0 || st.Hits == 0 {
		t.Fatalf("the pool was not under pressure: %+v", st)
	}
}

func TestPoolLimits(t *testing.T) {
	sim, pool := newPool(t, 1, 4)
	pool.waitLimit = 20 * time.Millisecond
	hookErr := errors.New("log is stuck")
	fail := false
	pool.SetBeforeWrite(func(uint64) error {
		if fail {
			return hookErr
		}
		return nil
	})
	b := pool.NewBatch()
	for n := range PageNo(4) {
		f, err := b.New(PageID{1, n})
		if err != nil {
			t.Fatal(err)
		}
		b.Modify(f).Init(PageHeap)
	}
	if _, err := pool.Fetch(PageID{1, 9}); !errors.Is(err, ErrPoolExhausted) {
		t.Fatalf("want exhaustion, got %v", err)
	}
	if err := b.Commit(); err != nil {
		t.Fatal(err)
	}
	fail = true
	if _, err := pool.Fetch(PageID{1, 9}); !errors.Is(err, hookErr) {
		t.Fatalf("a page was evicted although its log record could not be flushed: %v", err)
	}
	if sim.Stats().Writes != 0 {
		t.Fatal("a page was written before its log record")
	}
	fail = false
	if _, err := pool.Fetch(PageID{1, 9}); !errors.Is(err, ErrPastEnd) {
		t.Fatalf("want past end, got %v", err)
	}
	sim.FailSync(1)
	if err := pool.FlushAll(); err != nil {
		t.Fatal(err)
	}
	if err := pool.Store().Sync(); !errors.Is(err, vfs.ErrInjected) {
		t.Fatalf("want the injected error, got %v", err)
	}
	if err := pool.Store().Sync(); err == nil {
		t.Fatal("the store kept going after a failed sync")
	}
	if err := pool.Store().WritePage(PageID{1, 0}, make(Page, PageSize)); err == nil {
		t.Fatal("the store accepted a write after a failed sync")
	}
}

// TestHeapModel compares a heap with a map, reopening it now and then.
func TestHeapModel(t *testing.T) { heapModel(t, testseed.Get(t)) }

// TestHeapModelRegressions replays seeds that once failed.
func TestHeapModelRegressions(t *testing.T) {
	for _, seed := range []uint64{
		// The layout check did not expect tuples without any bytes.
		2054774327545292540,
	} {
		testseed.Announce(t, seed)
		heapModel(t, seed)
	}
}

func heapModel(t *testing.T, seed uint64) {
	t.Helper()
	rng := testseed.Rand(seed)
	sim, pool := newPool(t, seed, 16)
	h, err := CreateHeap(pool, 1)
	if err != nil {
		t.Fatal(err)
	}
	model := map[RID][]byte{}
	var rids []RID
	check := func() {
		t.Helper()
		seen := 0
		s := h.Scan()
		var last RID
		for s.Next() {
			if !bytes.Equal(model[s.RID()], s.Tuple()) {
				t.Fatalf("scan: tuple %v differs", s.RID())
			}
			if seen > 0 && !last.Less(s.RID()) {
				t.Fatal("scan out of order")
			}
			last = s.RID()
			seen++
		}
		if n, err := h.Check(); s.Err() != nil || err != nil || seen != len(model) || n != seen {
			t.Fatalf("scan saw %d of %d tuples, check %d: %v %v", seen, len(model), n, s.Err(), err)
		}
	}
	for i := 0; i < 40000; i++ {
		size := rng.IntN(300)
		if rng.IntN(50) == 0 {
			size = rng.IntN(MaxTuple + 1)
		}
		data := randBytes(rng, size)
		// Alternate between growing and shrinking so that space is reused.
		grow := i/8000%2 == 0
		op := rng.IntN(10)
		if len(rids) == 0 || (grow && op < 6) || (!grow && op < 2) {
			rid, err := h.Insert(data)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := model[rid]; ok {
				t.Fatalf("%v is already in use", rid)
			}
			model[rid] = data
			rids = append(rids, rid)
			continue
		}
		at := rng.IntN(len(rids))
		rid := rids[at]
		switch {
		case op < 7:
			err := h.Update(rid, data)
			if err == nil {
				model[rid] = data
			} else if !errors.Is(err, ErrNoRoom) {
				t.Fatal(err)
			}
		case op < 8:
			got, err := h.Get(rid, nil)
			if err != nil || !bytes.Equal(got, model[rid]) {
				t.Fatalf("get %v: %v", rid, err)
			}
		default:
			if err := h.Delete(rid); err != nil {
				t.Fatal(err)
			}
			delete(model, rid)
			rids[at] = rids[len(rids)-1]
			rids = rids[:len(rids)-1]
			if _, err := h.Get(rid, nil); !errors.Is(err, ErrNoTuple) {
				t.Fatalf("deleted tuple: %v", err)
			}
		}
		if i%4000 == 0 {
			check()
			if err := pool.FlushAll(); err != nil {
				t.Fatal(err)
			}
			pool = NewPool(NewStore(sim), 16)
			h = OpenHeap(pool, 1)
		}
	}
	check()
	pages, _ := h.Pages()
	live := 0
	for _, d := range model {
		live += len(d) + SlotSize
	}
	// After shrinking and growing again, freed space must have been reused.
	if int(pages)*PageSize > 6*live+20*PageSize {
		t.Fatalf("%d pages for %d live bytes: free space is not reused", pages, live)
	}
	if _, err := h.Insert(make([]byte, MaxTuple+1)); !errors.Is(err, ErrTupleTooLarge) {
		t.Fatal(err)
	}
	for _, rid := range []RID{{0, 0}, {1, 0}, {pages + 5, 0}, {2, 9999}} {
		if _, err := h.Get(rid, nil); !errors.Is(err, ErrNoTuple) {
			t.Fatalf("get %v: %v", rid, err)
		}
	}
	// Damage the free-space map: the heap must rebuild it.
	if err := pool.FlushAll(); err != nil {
		t.Fatal(err)
	}
	if err := sim.FlipBit(FileName(1), PageSize+500, 3); err != nil {
		t.Fatal(err)
	}
	h = OpenHeap(NewPool(NewStore(sim), 16), 1)
	rid, err := h.Insert([]byte("after damage"))
	if err != nil {
		t.Fatal(err)
	}
	model[rid] = []byte("after damage")
	check()
	if after, _ := h.Pages(); after != pages {
		t.Fatal("the rebuilt map did not know about free space")
	}
	// Damage a tuple page: it must be reported.
	if err := h.pool.FlushAll(); err != nil {
		t.Fatal(err)
	}
	if err := sim.FlipBit(FileName(1), 2*PageSize+500, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenHeap(NewPool(NewStore(sim), 16), 1).Check(); !errors.Is(err, ErrChecksum) {
		t.Fatalf("damage was not reported: %v", err)
	}
}

func TestHeapConcurrent(t *testing.T) {
	seed := testseed.Get(t)
	_, pool := newPool(t, seed, 64)
	h, err := CreateHeap(pool, 1)
	if err != nil {
		t.Fatal(err)
	}
	const workers = 8
	owned := make([]map[RID]uint64, workers)
	var wg sync.WaitGroup
	for w := range workers {
		owned[w] = map[RID]uint64{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := testseed.Rand(seed + uint64(w))
			for i := range 4000 {
				if rng.IntN(3) > 0 {
					v := uint64(w)<<32 | uint64(i)
					data := binary.LittleEndian.AppendUint64(make([]byte, 0, 200), v)
					rid, err := h.Insert(data[:8+rng.IntN(190)])
					if err != nil {
						t.Error(err)
						return
					}
					owned[w][rid] = v
					continue
				}
				for rid, v := range owned[w] {
					got, err := h.Get(rid, nil)
					if err != nil || binary.LittleEndian.Uint64(got) != v {
						t.Errorf("tuple %v of worker %d changed: %v", rid, w, err)
						return
					}
					if err := h.Delete(rid); err != nil {
						t.Error(err)
						return
					}
					delete(owned[w], rid)
					break
				}
			}
		}()
	}
	wg.Wait()
	total := 0
	for w := range owned {
		total += len(owned[w])
	}
	if n, err := h.Check(); err != nil || n != total {
		t.Fatalf("heap has %d tuples, want %d: %v", n, total, err)
	}
}

// TestHeapSecondMapPage fills more pages than one free-space map page covers.
func TestHeapSecondMapPage(t *testing.T) {
	_, pool := newPool(t, 1, 64)
	h, err := CreateHeap(pool, 1)
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, MaxTuple-100)
	const n = fsmSpan + 5
	for i := range n {
		binary.LittleEndian.PutUint32(data, uint32(i))
		rid, err := h.Insert(data)
		if err != nil {
			t.Fatal(err)
		}
		if i >= fsmSpan && rid.Page <= fsmSpan+2 {
			t.Fatalf("tuple %d went to %v", i, rid)
		}
	}
	if got, err := h.Check(); err != nil || got != n {
		t.Fatalf("%d tuples: %v", got, err)
	}
	s, i := h.Scan(), 0
	for ; s.Next(); i++ {
		if got := binary.LittleEndian.Uint32(s.Tuple()); got != uint32(i) {
			t.Fatalf("tuple %d holds %d", i, got)
		}
	}
	if i != n || s.Err() != nil {
		t.Fatalf("scan saw %d: %v", i, s.Err())
	}
	last := RID{fsmSpan + 4, 0}
	if err := h.Delete(last); err != nil {
		t.Fatal(err)
	}
	h.setTarget(0)
	if rid, err := h.Insert(data); err != nil || rid != last {
		t.Fatalf("freed page in the second group was not reused: %v %v", rid, err)
	}
}
