package index

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/HemangDulange/latchdb/internal/storage"
	"github.com/HemangDulange/latchdb/internal/testseed"
	"github.com/HemangDulange/latchdb/internal/vfs"
)

// TestKeyOrder checks on random rows that byte order equals column order and
// that keys decode to what was encoded.
func TestKeyOrder(t *testing.T) {
	rng := testseed.Rand(testseed.Get(t))
	floats := []float64{0, math.Copysign(0, -1), math.Inf(1), math.Inf(-1), math.NaN(), 1, -1, math.MaxFloat64, -math.SmallestNonzeroFloat64}
	texts := []string{"", "\x00", "a", "a\x00", "a\x00b", "a\x01", "ab", "\xff", "\xff\x00", "é"}
	type col struct {
		null bool
		kind int
		i    int64
		f    float64
		s    string
	}
	gen := func(kind int) col {
		c := col{kind: kind, null: rng.IntN(5) == 0}
		switch kind {
		case 0:
			c.i = int64(rng.Uint64()) >> rng.IntN(64)
		case 1:
			c.f = floats[rng.IntN(len(floats))]
			if rng.IntN(2) == 0 {
				c.f = rng.NormFloat64()
			}
		case 2:
			c.s = texts[rng.IntN(len(texts))] + texts[rng.IntN(len(texts))]
		case 3:
			c.i = int64(rng.IntN(2))
		}
		return c
	}
	order := func(a, b col) int {
		if a.null || b.null {
			return map[bool]int{true: 1}[a.null] - map[bool]int{true: 1}[b.null]
		}
		switch a.kind {
		case 1:
			if a.f != a.f || b.f != b.f { // NaN is the largest here, but cmp says smallest
				return -cmp.Compare(a.f, b.f)
			}
			return cmp.Compare(a.f, b.f)
		case 2:
			return strings.Compare(a.s, b.s)
		}
		return cmp.Compare(a.i, b.i)
	}
	encode := func(cols []col, desc []bool) []byte {
		var k []byte
		for i, c := range cols {
			switch {
			case c.null:
				k = AppendNull(k, desc[i])
			case c.kind == 0:
				k = AppendInt(k, c.i, desc[i])
			case c.kind == 1:
				k = AppendFloat(k, c.f, desc[i])
			case c.kind == 2:
				k = AppendText(k, c.s, desc[i])
			default:
				k = AppendBool(k, c.i == 1, desc[i])
			}
		}
		return k
	}
	for n := 0; n < 100000; n++ {
		cols := 1 + rng.IntN(3)
		var a, b []col
		var desc []bool
		want := 0
		for range cols {
			kind := rng.IntN(4)
			x, y := gen(kind), gen(kind)
			if rng.IntN(2) == 0 {
				y = x
			}
			a, b, desc = append(a, x), append(b, y), append(desc, rng.IntN(2) == 0)
			if d := order(x, y); want == 0 {
				want = d
				if desc[len(desc)-1] {
					want = -d
				}
			}
		}
		ka, kb := encode(a, desc), encode(b, desc)
		if got := bytes.Compare(ka, kb); got != want {
			t.Fatalf("%+v and %+v desc %v: key order %d, want %d", a, b, desc, got, want)
		}
		d := NewDecoder(ka)
		for i, c := range a {
			null, err := d.Null(desc[i])
			got := col{null: null, kind: c.kind}
			if err == nil && !null {
				switch c.kind {
				case 0:
					got.i, err = d.Int(desc[i])
				case 1:
					got.f, err = d.Float(desc[i])
				case 2:
					got.s, err = d.Text(desc[i])
				case 3:
					var v bool
					if v, err = d.Bool(desc[i]); v {
						got.i = 1
					}
				}
			}
			if err != nil || null != c.null || order(got, c) != 0 {
				t.Fatalf("decoded %+v, want %+v: %v", got, c, err)
			}
		}
		if len(d.Rest()) != 0 {
			t.Fatal("bytes left over")
		}
	}
	rid := storage.RID{Page: 77, Slot: 9}
	head, got, err := SplitRID(AppendRID([]byte("k"), rid))
	if err != nil || got != rid || string(head) != "k" {
		t.Fatal(head, got, err)
	}
	if !bytes.Equal(PrefixEnd([]byte{1, 0xff, 0xff}), []byte{2}) || PrefixEnd([]byte{0xff}) != nil {
		t.Fatal("PrefixEnd is wrong")
	}
}

func newTree(t testing.TB, seed uint64, frames int) (*vfs.Sim, *storage.Pool, *Tree) {
	t.Helper()
	sim := vfs.NewSim(seed)
	pool := storage.NewPool(storage.NewStore(sim), frames)
	tree, err := Create(pool, 1)
	if err != nil {
		t.Fatal(err)
	}
	return sim, pool, tree
}

// keySets are the shapes of keys the tree is tested with.
var keySets = []struct {
	name   string
	n      int
	key    func(rng *rand.Rand, i int) []byte
	maxVal int
}{
	{"int", 40000, func(_ *rand.Rand, i int) []byte { return AppendInt(nil, int64(i), false) }, 12},
	{"multi-column", 30000, func(rng *rand.Rand, i int) []byte {
		k := AppendInt(nil, int64(rng.IntN(50)), true)
		k = AppendText(k, fmt.Sprintf("name-%d", rng.IntN(300)), false)
		return AppendInt(k, int64(i), false)
	}, 8},
	{"variable", 8000, func(rng *rand.Rand, i int) []byte {
		k := make([]byte, rng.IntN(60))
		if rng.IntN(20) == 0 {
			k = make([]byte, rng.IntN(MaxEntry-100))
		}
		for j := range k {
			k[j] = byte(rng.IntN(3)) // few symbols, so long shared prefixes are common
		}
		return binary.BigEndian.AppendUint32(k, uint32(i))
	}, 80},
	{"huge", 1500, func(rng *rand.Rand, i int) []byte {
		k := bytes.Repeat([]byte("p"), MaxEntry-4-rng.IntN(200))
		return binary.BigEndian.AppendUint32(k, uint32(i)) // only the end differs, so separators are huge too
	}, 4},
}

// TestTreeModel is the main check of the B+tree: more than a million random
// operations against an in-memory reference, with a full structure check every
// few thousand operations.
func TestTreeModel(t *testing.T) {
	seed := testseed.Get(t)
	total := 0
	for _, set := range keySets {
		ops := 320000
		if set.name == "huge" {
			ops = 60000
		}
		total += ops
		t.Run(set.name, func(t *testing.T) { runTreeModel(t, seed, ops, set.n, set.maxVal, set.key) })
	}
	t.Logf("%d operations", total)
	if total < 1_000_000 {
		t.Fatalf("only %d operations, want at least a million", total)
	}
}

// TestTreeModelRegressions replays seeds that once failed.
func TestTreeModelRegressions(t *testing.T) {
	for _, r := range []struct {
		seed uint64
		set  string
		ops  int
		why  string
	}{
		{4458111547548241708, "huge", 60000, "inner pages without keys kept empty leaves alive"},
	} {
		for _, set := range keySets {
			if set.name == r.set {
				testseed.Announce(t, r.seed)
				runTreeModel(t, r.seed, r.ops, set.n, set.maxVal, set.key)
			}
		}
	}
}

func runTreeModel(t *testing.T, seed uint64, ops, n, maxVal int, gen func(*rand.Rand, int) []byte) {
	rng := testseed.Rand(seed)
	sim, pool, tree := newTree(t, seed, 32)
	var keys [][]byte
	for i := range n {
		if k := gen(rng, i); len(k)+maxVal <= MaxEntry {
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, bytes.Compare)
	keys = slices.CompactFunc(keys, bytes.Equal)
	n = len(keys)
	model := make([][]byte, n) // nil means absent
	live, checks := 0, 0
	var splits, merges int64
	full := func() {
		info, err := tree.Check()
		if err != nil {
			t.Fatal(err)
		}
		if info.Entries != live {
			t.Fatalf("tree has %d entries, want %d", info.Entries, live)
		}
		checks++
	}
	for op := 1; op <= ops; op++ {
		// Swing between filling the tree and emptying it completely.
		growing := (op*6/ops)%2 == 0
		i := rng.IntN(n)
		if !growing && live < n/50 && live > 0 {
			for model[i] == nil {
				i = (i + 1) % n
			}
		}
		k := keys[i]
		r := rng.IntN(100)
		switch {
		case r < 20:
			got, err := tree.Get(k, nil)
			if model[i] == nil && !errors.Is(err, ErrNotFound) || model[i] != nil && (err != nil || !bytes.Equal(got, model[i])) {
				t.Fatalf("op %d: get: %x %v, want %x", op, got, err, model[i])
			}
		case r < 22:
			a, b := rng.IntN(n), rng.IntN(n)
			if a > b {
				a, b = b, a
			}
			if rng.IntN(10) > 0 {
				b = min(b, a+200)
			}
			scanModel(t, tree, keys, model, a, b, rng)
		case growing && r < 85 || !growing && r < 30:
			val := make([]byte, rng.IntN(maxVal+1))
			for j := range val {
				val[j] = byte(rng.Uint32())
			}
			if rng.IntN(2) == 0 {
				err := tree.Insert(k, val)
				if model[i] != nil {
					if !errors.Is(err, ErrDuplicate) {
						t.Fatalf("op %d: insert of an existing key: %v", op, err)
					}
					continue
				}
				if err != nil {
					t.Fatalf("op %d: insert: %v", op, err)
				}
			} else if err := tree.Put(k, val); err != nil {
				t.Fatalf("op %d: put: %v", op, err)
			}
			if model[i] == nil {
				live++
			}
			model[i] = val
		default:
			err := tree.Delete(k)
			if model[i] == nil != errors.Is(err, ErrNotFound) || model[i] != nil && err != nil {
				t.Fatalf("op %d: delete: %v", op, err)
			}
			if model[i] != nil {
				live--
			}
			model[i] = nil
		}
		if op%4000 == 0 {
			full()
		}
		if op%50000 == 0 { // start again from what is on disk
			if err := pool.FlushAll(); err != nil {
				t.Fatal(err)
			}
			splits, merges = splits+tree.Splits(), merges+tree.Merges()
			pool = storage.NewPool(storage.NewStore(sim), 32)
			tree = Open(pool, 1)
		}
	}
	scanModel(t, tree, keys, model, 0, n-1, rng)
	for i, v := range model { // empty the tree
		if v != nil {
			if err := tree.Delete(keys[i]); err != nil {
				t.Fatal(err)
			}
			model[i] = nil
			live--
		}
	}
	full()
	info, _ := tree.Check()
	if info.Height != 1 || info.Leaves != 1 {
		t.Fatalf("an emptied tree should be a single page: %+v", info)
	}
	splits, merges = splits+tree.Splits(), merges+tree.Merges()
	if splits < 100 || merges < 100 {
		t.Fatalf("only %d splits and %d merges happened", splits, merges)
	}
	t.Logf("%d keys, %d splits, %d merges, %d structure checks", n, splits, merges, checks)
}

// scanModel scans between two keys and compares with the reference.
func scanModel(t *testing.T, tree *Tree, keys, model [][]byte, a, b int, rng *rand.Rand) {
	t.Helper()
	r := Range{Lo: keys[a], Hi: keys[b], LoExcl: rng.IntN(2) == 0, HiIncl: rng.IntN(2) == 0}
	from, to := a, b+1
	if r.LoExcl {
		from++
	}
	if !r.HiIncl {
		to--
	}
	if rng.IntN(20) == 0 {
		r.Lo, from = nil, 0
	}
	if rng.IntN(20) == 0 {
		r.Hi, to = nil, len(keys)
	}
	if rng.IntN(5) == 0 && r.Lo != nil { // a limit that is not itself a key
		r.Lo, r.LoExcl, from = append(slices.Clone(r.Lo), 0), false, a+1
	}
	var want []int
	for i := from; i < to; i++ {
		if model[i] != nil {
			want = append(want, i)
		}
	}
	reverse := rng.IntN(2) == 0
	if reverse {
		slices.Reverse(want)
	}
	c := tree.Scan(r, reverse)
	for _, i := range want {
		if !c.Next() || !bytes.Equal(c.Key(), keys[i]) || !bytes.Equal(c.Value(), model[i]) {
			t.Fatalf("scan %+v reverse=%v differs at key %d: %v", r, reverse, i, c.Err())
		}
	}
	if c.Next() || c.Next() || c.Err() != nil {
		t.Fatalf("scan %+v reverse=%v returned too much: %v", r, reverse, c.Err())
	}
}

// TestTreeSequential checks that increasing keys fill pages well.
func TestTreeSequential(t *testing.T) {
	_, _, tree := newTree(t, 1, 64)
	for i := range 100000 {
		if err := tree.Insert(AppendInt(nil, int64(i), false), []byte("123456")); err != nil {
			t.Fatal(err)
		}
	}
	info, err := tree.Check()
	if err != nil || info.Entries != 100000 {
		t.Fatal(info, err)
	}
	if info.LeafUsedPart < 85 {
		t.Fatalf("leaves are only %d%% full", info.LeafUsedPart)
	}
	if err := tree.Insert(make([]byte, MaxEntry+1), nil); !errors.Is(err, ErrEntryTooLarge) {
		t.Fatal(err)
	}
}

// TestTreeConcurrent runs writers, scanners and a structure checker at once.
// Each writer owns its keys, so it can check every result exactly. Permanent
// keys are never touched, and every scan must see all of them.
func TestTreeConcurrent(t *testing.T) {
	seed := testseed.Get(t)
	for _, long := range []bool{false, true} {
		t.Run(fmt.Sprintf("long=%v", long), func(t *testing.T) {
			_, _, tree := newTree(t, seed, 96)
			const workers, span, rounds = 8, 1500, 15000
			key := func(i int) []byte {
				// Keys of all workers interleave. The short ones do so in blocks of
				// 500, so that a single worker can empty a page.
				if !long {
					w, n := i%(workers+1), i/(workers+1)
					i = (n/500*(workers+1)+w)*500 + n%500
				}
				k := AppendInt(nil, int64(i), false)
				if long {
					k = append(bytes.Repeat([]byte{'x'}, i*31%700), k...)
				}
				return k
			}
			permanent := map[string]bool{}
			for i := 0; i < span; i += 5 {
				k := key(i*(workers+1) + workers)
				permanent[string(k)] = true
				if err := tree.Insert(k, []byte("p")); err != nil {
					t.Fatal(err)
				}
			}
			var writers, readers sync.WaitGroup
			stop := make(chan struct{})
			live := make([]int, workers)
			for w := range workers {
				writers.Add(1)
				go func() {
					defer writers.Done()
					rng := testseed.Rand(seed + uint64(w))
					mine := map[int]uint32{}
					for op := range rounds {
						i := rng.IntN(span)
						if op/3000%2 == 1 { // work in a narrow area to force merges
							i = op % span
						}
						k := key(i*(workers+1) + w)
						v, have := mine[i]
						grow := op/3000%2 == 0
						var err error
						switch r := rng.IntN(10); {
						case r < 2:
							var got []byte
							got, err = tree.Get(k, nil)
							if !have && errors.Is(err, ErrNotFound) {
								err = nil
							} else if err == nil && (!have || binary.LittleEndian.Uint32(got) != v) {
								t.Errorf("worker %d: wrong value for key %d", w, i)
								return
							}
						case grow && r < 8:
							v := rng.Uint32()
							err = tree.Put(k, binary.LittleEndian.AppendUint32(nil, v))
							mine[i] = v
						default:
							err = tree.Delete(k)
							if !have && errors.Is(err, ErrNotFound) {
								err = nil
							}
							delete(mine, i)
						}
						if err != nil {
							t.Errorf("worker %d: %v", w, err)
							return
						}
					}
					live[w] = len(mine)
				}()
			}
			scans, checks := 0, 0
			readers.Add(2)
			go func() {
				defer readers.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					for _, reverse := range []bool{false, true} {
						c := tree.Scan(Range{}, reverse)
						var last []byte
						found := 0
						for c.Next() {
							if last != nil && bytes.Compare(last, c.Key()) >= 0 != reverse {
								t.Error("scan out of order")
								return
							}
							last = append(last[:0], c.Key()...)
							if permanent[string(last)] {
								found++
							}
						}
						if c.Err() != nil || found != len(permanent) {
							t.Errorf("scan reverse=%v saw %d of %d permanent keys: %v", reverse, found, len(permanent), c.Err())
							return
						}
						scans++
					}
				}
			}()
			go func() {
				defer readers.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					if _, err := tree.CheckNodes(); err != nil {
						t.Error(err)
						return
					}
					checks++
				}
			}()
			writers.Wait()
			close(stop)
			readers.Wait()
			want := len(permanent)
			for _, n := range live {
				want += n
			}
			info, err := tree.Check()
			if err != nil || info.Entries != want {
				t.Fatalf("%d entries, want %d: %v", info.Entries, want, err)
			}
			if scans == 0 || checks == 0 || tree.Splits() == 0 || tree.Merges() == 0 {
				t.Fatalf("%d scans, %d checks, %d splits, %d merges", scans, checks, tree.Splits(), tree.Merges())
			}
			t.Logf("%d scans, %d online checks, %d splits, %d merges", scans, checks, tree.Splits(), tree.Merges())
		})
	}
}

// TestTreeReadErrors makes disk reads fail at random. An operation that returns
// an error must leave the tree valid, with no latch or pin left behind.
func TestTreeReadErrors(t *testing.T) {
	seed := testseed.Get(t)
	rng := testseed.Rand(seed)
	sim, pool, tree := newTree(t, seed, 12)
	model := map[int]bool{}
	failed := 0
	for op := range 60000 {
		sim.FailReads(0.02)
		i := rng.IntN(6000)
		k := append(AppendInt(nil, int64(i), false), bytes.Repeat([]byte{7}, i%90)...)
		grow := op/10000%2 == 0
		if rng.IntN(10) < 7 == grow {
			err := tree.Insert(k, nil)
			switch {
			case err == nil:
				model[i] = true
			case errors.Is(err, vfs.ErrInjected):
				failed++
			case !errors.Is(err, ErrDuplicate) || !model[i]:
				t.Fatal(err)
			}
		} else {
			err := tree.Delete(k)
			switch {
			case errors.Is(err, vfs.ErrInjected):
				// The key itself may be gone already: the error can come from the
				// merge that follows.
				failed++
				sim.FailReads(0)
				_, gerr := tree.Get(k, nil)
				if gerr == nil != model[i] && gerr == nil {
					t.Fatal("a failed delete added a key")
				}
				model[i] = gerr == nil
			case err != nil && (!errors.Is(err, ErrNotFound) || model[i]):
				t.Fatal(err)
			default:
				delete(model, i)
			}
		}
		if !model[i] {
			delete(model, i)
		}
		if op%2000 == 0 {
			sim.FailReads(0)
			info, err := tree.Check()
			if err != nil || info.Entries != len(model) {
				t.Fatalf("op %d: %d entries, want %d: %v", op, info.Entries, len(model), err)
			}
			for _, f := range pool.Frames() {
				if f.Pins != 0 {
					t.Fatalf("op %d: frame left pinned: %+v", op, f)
				}
			}
		}
	}
	if failed < 100 {
		t.Fatalf("only %d operations failed", failed)
	}
}

func BenchmarkTreeGet(b *testing.B) {
	_, _, tree := newTree(b, 1, 4096)
	const n = 200000
	for i := range n {
		if err := tree.Insert(AppendInt(nil, int64(i), false), []byte("123456")); err != nil {
			b.Fatal(err)
		}
	}
	rng := testseed.Rand(1)
	var k, v []byte
	for b.Loop() {
		k = AppendInt(k[:0], int64(rng.IntN(n)), false)
		var err error
		if v, err = tree.Get(k, v[:0]); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTreeInsert(b *testing.B) {
	_, _, tree := newTree(b, 1, 4096)
	rng := testseed.Rand(1)
	for i := 0; b.Loop(); i++ {
		k := AppendInt(AppendInt(nil, int64(rng.Uint64()), false), int64(i), false)
		if err := tree.Insert(k, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTreeScan(b *testing.B) {
	_, _, tree := newTree(b, 1, 4096)
	for i := range 200000 {
		if err := tree.Insert(AppendInt(nil, int64(i), false), []byte("123456")); err != nil {
			b.Fatal(err)
		}
	}
	c := tree.Scan(Range{}, false)
	for b.Loop() {
		if !c.Next() {
			c = tree.Scan(Range{}, false)
		}
	}
}

// TestTreeDamaged damages a tree so that a page would be used for two things at
// once. Every operation must end, and those that meet the damage must report it
// and leave no latch or pin behind.
func TestTreeDamaged(t *testing.T) {
	key := func(i int) []byte { return append(AppendInt(nil, int64(i), false), bytes.Repeat([]byte{7}, 80)...) }
	for _, c := range []struct {
		name   string
		keys   int // in the tree before the damage
		page   storage.PageNo
		damage func(storage.Page)
	}{
		{"new pages overlap used ones", 20, metaPage, func(p storage.Page) { p.SetWord(metaPages, 1) }},
		{"a used page is on the free list", 20, metaPage, func(p storage.Page) { p.SetLink(rootPage) }},
		{"a page is its own child", 500, rootPage, func(p storage.Page) { p.SetLink(rootPage) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, pool, tree := newTree(t, 1, 64)
			for i := range c.keys {
				if err := tree.Insert(key(i+1000), nil); err != nil {
					t.Fatal(err)
				}
			}
			b := pool.NewBatch()
			f, err := b.Latch(tree.id(c.page))
			if err != nil {
				t.Fatal(err)
			}
			c.damage(b.Modify(f))
			if err := b.Commit(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				var first error
				for i := range 1000 {
					if err := tree.Insert(key(1000-i), nil); err != nil && !errors.Is(err, ErrDuplicate) && first == nil {
						first = err
					}
					_ = tree.Delete(key(i + 1000))
				}
				done <- first
			}()
			select {
			case err := <-done:
				if err == nil || !strings.Contains(err.Error(), "damaged") {
					t.Fatalf("the damage was not reported: %v", err)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("a thread waits for itself")
			}
			for _, f := range pool.Frames() {
				if f.Pins != 0 {
					t.Fatalf("frame left pinned: %+v", f)
				}
			}
		})
	}
}
