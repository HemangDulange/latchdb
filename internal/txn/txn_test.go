package txn

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/HemangDulange/latchdb/internal/index"
	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/storage"
	"github.com/HemangDulange/latchdb/internal/testseed"
	"github.com/HemangDulange/latchdb/internal/vfs"
)

// kv is a table of integer pairs with a unique index on the key.
type kv struct {
	db *DB
	t  *Table
}

func openKV(t testing.TB, sim vfs.FS, opts Options) (*kv, error) {
	db, _, err := Open(sim, opts)
	if err != nil {
		return nil, err
	}
	k := &kv{db: db}
	f, err := db.Pool.RLatch(sysPage(0))
	if err != nil {
		return nil, err
	}
	next := storage.FileID(f.Page().Word(sysFile))
	db.Pool.RUnlatch(f)
	if next == FirstUserFile+2 {
		k.t = &Table{Heap: storage.OpenHeap(db.Pool, FirstUserFile),
			Indexes: []*Index{{Tree: index.Open(db.Pool, FirstUserFile+1), Unique: true, Name: "kv_pkey"}}}
		return k, nil
	}
	for i := range storage.FileID(2) {
		if err := db.dropFile(FirstUserFile + i); err != nil {
			return nil, err
		}
	}
	h, err := storage.CreateHeap(db.Pool, FirstUserFile)
	if err != nil {
		return nil, err
	}
	tree, err := index.Create(db.Pool, FirstUserFile+1)
	if err != nil {
		return nil, err
	}
	for ; next < FirstUserFile+2; next++ {
		if _, err := db.NewFileID(); err != nil {
			return nil, err
		}
	}
	k.t = &Table{Heap: h, Indexes: []*Index{{Tree: tree, Unique: true, Name: "kv_pkey"}}}
	return k, db.Checkpoint()
}

func newKV(t testing.TB, seed uint64) *kv {
	t.Helper()
	k, err := openKV(t, vfs.NewSim(seed), Options{PoolPages: 64})
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func kvRow(key, val int64) []byte {
	return binary.LittleEndian.AppendUint64(binary.LittleEndian.AppendUint64(nil, uint64(key)), uint64(val))
}

func kvParse(b []byte) (key, val int64) {
	return int64(binary.LittleEndian.Uint64(b)), int64(binary.LittleEndian.Uint64(b[8:]))
}

func kvKeys(key int64) []Key { return []Key{{Bytes: index.AppendInt(nil, key, false)}} }

func kvKeysOf(row []byte) ([]Key, error) {
	k, _ := kvParse(row)
	return kvKeys(k), nil
}

func (k *kv) insert(tx *Tx, key, val int64) error {
	_, err := tx.View().Insert(k.t, kvRow(key, val), kvKeys(key))
	return err
}

// find returns the row with a key through the index.
func (k *kv) find(v View, key int64) (rid storage.RID, val int64, ok bool, err error) {
	lo := index.AppendInt(nil, key, false)
	s := v.IndexScan(k.t, k.t.Indexes[0], index.Range{Lo: lo, Hi: index.PrefixEnd(lo)}, false)
	for s.Next() {
		if ok {
			return rid, val, ok, fmt.Errorf("two visible rows with key %d", key)
		}
		_, val = kvParse(s.Row())
		rid, ok = s.RID(), true
	}
	return rid, val, ok, s.Err()
}

func (k *kv) get(tx *Tx, key int64) (int64, bool, error) {
	_, val, ok, err := k.find(tx.View(), key)
	return val, ok, err
}

// set changes the value of a key and reports whether there was such a row.
func (k *kv) set(tx *Tx, key, val int64) (bool, error) {
	v := tx.View()
	rid, _, ok, err := k.find(v, key)
	if err != nil || !ok {
		return false, err
	}
	_, ok, err = v.Update(k.t, rid, kvKeys(key), kvRow(key, val), kvKeys(key))
	return ok, err
}

func (k *kv) remove(tx *Tx, key int64) (bool, error) {
	v := tx.View()
	rid, _, ok, err := k.find(v, key)
	if err != nil || !ok {
		return false, err
	}
	return v.Delete(k.t, rid, kvKeys(key))
}

// all reads the whole table with a heap scan.
func (k *kv) all(tx *Tx) (map[int64]int64, error) {
	out := map[int64]int64{}
	s := tx.View().Scan(k.t)
	for s.Next() {
		key, val := kvParse(s.Row())
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("two visible rows with key %d", key)
		}
		out[key] = val
	}
	return out, s.Err()
}

func (k *kv) must(t testing.TB, fn func(tx *Tx) error) {
	t.Helper()
	tx := k.db.Begin(SnapshotIsolation)
	err := fn(tx)
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		t.Fatal(err)
	}
}

func (k *kv) fill(t testing.TB, n int64, val int64) {
	t.Helper()
	k.must(t, func(tx *Tx) error {
		for i := range n {
			if err := k.insert(tx, i, val); err != nil {
				return err
			}
		}
		return nil
	})
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if pgerr.CodeOf(err) != code {
		t.Fatalf("got %v, want SQLSTATE %s", err, code)
	}
}

func wantVal(t *testing.T, k *kv, tx *Tx, key, want int64) {
	t.Helper()
	if v, ok, err := k.get(tx, key); err != nil || !ok || v != want {
		t.Fatalf("key %d is %d (found %v, err %v), want %d", key, v, ok, err, want)
	}
}

var levels = []Isolation{SnapshotIsolation, Serializable}

func TestNoDirtyOrNonRepeatableRead(t *testing.T) {
	for _, level := range levels {
		k := newKV(t, 1)
		k.fill(t, 3, 10)
		reader, writer := k.db.Begin(level), k.db.Begin(level)
		wantVal(t, k, reader, 1, 10)
		if _, err := k.set(writer, 1, 11); err != nil {
			t.Fatal(err)
		}
		if err := k.insert(writer, 99, 1); err != nil {
			t.Fatal(err)
		}
		wantVal(t, k, writer, 1, 11) // own write
		wantVal(t, k, reader, 1, 10) // no dirty read
		if err := writer.Commit(); err != nil {
			t.Fatal(err)
		}
		wantVal(t, k, reader, 1, 10) // no non-repeatable read
		if rows, err := k.all(reader); err != nil || len(rows) != 3 {
			t.Fatalf("a phantom appeared: %v %v", rows, err)
		}
		if err := reader.Commit(); err != nil { // read-only, so never aborted
			t.Fatal(err)
		}
		late := k.db.Begin(level)
		wantVal(t, k, late, 1, 11)
		// A rollback leaves nothing behind.
		if _, err := k.set(late, 1, 12); err != nil {
			t.Fatal(err)
		}
		if _, err := k.remove(late, 2); err != nil {
			t.Fatal(err)
		}
		if err := late.Rollback(); err != nil {
			t.Fatal(err)
		}
		last := k.db.Begin(level)
		wantVal(t, k, last, 1, 11)
		wantVal(t, k, last, 2, 10)
		_ = last.Rollback()
	}
}

func TestNoLostUpdate(t *testing.T) {
	for _, level := range levels {
		k := newKV(t, 1)
		k.fill(t, 1, 100)
		a, b := k.db.Begin(level), k.db.Begin(level)
		wantVal(t, k, a, 0, 100)
		wantVal(t, k, b, 0, 100)
		if _, err := k.set(a, 0, 110); err != nil {
			t.Fatal(err)
		}
		// b waits for a, which commits, so b must fail.
		waiting := make(chan struct{})
		k.db.onWait = func(*Tx) { close(waiting) }
		done := make(chan error)
		go func() {
			_, err := k.set(b, 0, 120)
			done <- err
		}()
		<-waiting
		if err := a.Commit(); err != nil {
			t.Fatal(err)
		}
		wantCode(t, <-done, pgerr.SerializationFailure)
		_ = b.Rollback()
		// If a rolls back instead, b goes ahead.
		a, b = k.db.Begin(level), k.db.Begin(level)
		if _, err := k.set(a, 0, 1); err != nil {
			t.Fatal(err)
		}
		waiting = make(chan struct{})
		go func() {
			_, err := k.set(b, 0, 130)
			done <- err
		}()
		<-waiting
		_ = a.Rollback()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if err := b.Commit(); err != nil {
			t.Fatal(err)
		}
		k.db.onWait = nil
		c := k.db.Begin(level)
		wantVal(t, k, c, 0, 130)
		_ = c.Rollback()
	}
}

// TestWriteSkew: two doctors are on call and each signs off after checking that
// the other one is there.
func TestWriteSkew(t *testing.T) {
	for _, byIndex := range []bool{false, true} {
		for _, level := range levels {
			k := newKV(t, 1)
			k.fill(t, 2, 1)
			onCall := func(tx *Tx) (n int64) {
				if byIndex {
					for key := range int64(2) {
						v, _, err := k.get(tx, key)
						if err != nil {
							t.Fatal(err)
						}
						n += v
					}
					return n
				}
				rows, err := k.all(tx)
				if err != nil {
					t.Fatal(err)
				}
				return rows[0] + rows[1]
			}
			a, b := k.db.Begin(level), k.db.Begin(level)
			if onCall(a) != 2 || onCall(b) != 2 {
				t.Fatal("wrong start")
			}
			if _, err := k.set(a, 0, 0); err != nil {
				t.Fatal(err)
			}
			if _, err := k.set(b, 1, 0); err != nil {
				t.Fatal(err)
			}
			if err := a.Commit(); err != nil {
				t.Fatal(err)
			}
			err := b.Commit()
			after := k.db.Begin(level)
			left := onCall(after)
			_ = after.Rollback()
			if level == SnapshotIsolation {
				if err != nil || left != 0 {
					t.Fatalf("snapshot isolation should allow write skew: %v, %d left", err, left)
				}
				continue
			}
			wantCode(t, err, pgerr.SerializationFailure)
			if left != 1 {
				t.Fatalf("%d doctors on call, want 1", left)
			}
		}
	}
}

// TestSerializablePhantom: a row that appears in a range another transaction
// has read is a conflict, one outside the range is not.
func TestSerializablePhantom(t *testing.T) {
	for _, c := range []struct {
		key  int64
		fail bool
	}{{15, true}, {25, false}} {
		k := newKV(t, 1)
		a, b := k.db.Begin(Serializable), k.db.Begin(SnapshotIsolation)
		r := index.Range{Lo: index.AppendInt(nil, 10, false), Hi: index.AppendInt(nil, 20, false)}
		if s := a.View().IndexScan(k.t, k.t.Indexes[0], r, false); s.Next() || s.Err() != nil {
			t.Fatal("the range should be empty")
		}
		if err := k.insert(b, c.key, 1); err != nil {
			t.Fatal(err)
		}
		if err := b.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := k.insert(a, 100, 1); err != nil {
			t.Fatal(err)
		}
		err := a.Commit()
		if c.fail {
			wantCode(t, err, pgerr.SerializationFailure)
		} else if err != nil {
			t.Fatal(err)
		}
	}
}

func TestDeadlock(t *testing.T) {
	k := newKV(t, 1)
	k.fill(t, 3, 0)
	const n = 3
	var txs []*Tx
	waiting := make(chan *Tx, 10)
	k.db.onWait = func(tx *Tx) { waiting <- tx }
	for i := range int64(n) {
		tx := k.db.Begin(SnapshotIsolation)
		if _, err := k.set(tx, i, i); err != nil {
			t.Fatal(err)
		}
		txs = append(txs, tx)
	}
	done := make(chan error, n)
	for i := range int64(n - 1) { // 0 waits for 1, 1 waits for 2
		go func() {
			_, err := k.set(txs[i], i+1, 9)
			done <- err
		}()
		<-waiting
	}
	_, err := k.set(txs[n-1], 0, 9) // closes the cycle
	wantCode(t, err, pgerr.DeadlockDetected)
	k.db.mu.Lock()
	k.db.onWait = nil
	k.db.mu.Unlock()
	_ = txs[2].Rollback()
	if err := <-done; err != nil { // transaction 1 goes ahead
		t.Fatal(err)
	}
	if err := txs[1].Commit(); err != nil {
		t.Fatal(err)
	}
	wantCode(t, <-done, pgerr.SerializationFailure) // 0 waited for a row that 1 changed
	_ = txs[0].Rollback()

	// The same through table locks.
	a, b := k.db.Begin(SnapshotIsolation), k.db.Begin(SnapshotIsolation)
	for _, tx := range []*Tx{a, b} {
		if err := tx.Lock(k.t.ID(), false); err != nil {
			t.Fatal(err)
		}
	}
	first := make(chan struct{})
	k.db.onWait = func(*Tx) { close(first) }
	go func() { done <- a.Lock(k.t.ID(), true) }()
	<-first
	wantCode(t, b.Lock(k.t.ID(), true), pgerr.DeadlockDetected)
	k.db.onWait = nil
	_ = b.Rollback()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	_ = a.Rollback()
	if len(k.db.locks) != 0 || len(k.db.active) != 0 || len(k.db.all) != 0 {
		t.Fatal("transactions left something behind")
	}
}

func TestUnique(t *testing.T) {
	k := newKV(t, 1)
	k.fill(t, 2, 0)
	tx := k.db.Begin(SnapshotIsolation)
	wantCode(t, k.insert(tx, 1, 5), pgerr.UniqueViolation)
	_ = tx.Rollback()
	k.must(t, func(tx *Tx) error { // deleting makes room, also in the same transaction
		if _, err := k.remove(tx, 1); err != nil {
			return err
		}
		return k.insert(tx, 1, 6)
	})
	// Many threads insert the same keys: exactly one wins each.
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := map[int64]int{}
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for key := int64(10); key < 110; key++ {
				tx := k.db.Begin(SnapshotIsolation)
				err := k.insert(tx, key, int64(w))
				if err == nil {
					err = tx.Commit()
				}
				if err == nil {
					mu.Lock()
					wins[key]++
					mu.Unlock()
					continue
				}
				_ = tx.Rollback()
				if c := pgerr.CodeOf(err); c != pgerr.UniqueViolation {
					t.Errorf("insert: %v", err)
				}
			}
		}()
	}
	wg.Wait()
	for key := int64(10); key < 110; key++ {
		if wins[key] != 1 {
			t.Fatalf("key %d was inserted %d times", key, wins[key])
		}
	}
}

func TestVacuum(t *testing.T) {
	k := newKV(t, 1)
	k.fill(t, 500, 0)
	vacuum := func() VacuumStats {
		t.Helper()
		var st VacuumStats
		k.must(t, func(tx *Tx) (err error) {
			st, err = tx.Vacuum(k.t, kvKeysOf)
			return err
		})
		return st
	}
	old := k.db.Begin(SnapshotIsolation)
	wantVal(t, k, old, 7, 0)
	for round := int64(1); round <= 5; round++ {
		k.must(t, func(tx *Tx) error {
			for i := range int64(500) {
				if _, err := k.set(tx, i, round); err != nil {
					return err
				}
			}
			return nil
		})
	}
	gone := k.db.Begin(SnapshotIsolation)
	for i := int64(1000); i < 1100; i++ {
		if err := k.insert(gone, i, 0); err != nil {
			t.Fatal(err)
		}
	}
	_ = gone.Rollback()
	// The old snapshot keeps every version that ended after it.
	if st := vacuum(); st.Removed != 100 || st.Dead != 2500 || st.Kept != 500 {
		t.Fatalf("with an old snapshot: %+v", st)
	}
	if rows, err := k.all(old); err != nil || len(rows) != 500 || rows[7] != 0 {
		t.Fatalf("the old snapshot lost rows: %d %v", len(rows), err)
	}
	_ = old.Commit()
	if st := vacuum(); st.Removed != 2500 || st.Dead != 0 || st.Kept != 500 {
		t.Fatalf("after the snapshot ended: %+v", st)
	}
	if info, err := k.t.Indexes[0].Tree.Check(); err != nil || info.Entries != 500 {
		t.Fatalf("the index has %d entries, want 500: %v", info.Entries, err)
	}
	if n, err := k.t.Heap.Check(); err != nil || n != 500 {
		t.Fatalf("the heap has %d versions, want 500: %v", n, err)
	}
	pages, _ := k.t.Heap.Pages()
	for range 10 { // freed space is used again
		k.must(t, func(tx *Tx) error {
			for i := range int64(500) {
				if _, err := k.set(tx, i, 9); err != nil {
					return err
				}
			}
			return nil
		})
		vacuum()
	}
	if after, _ := k.t.Heap.Pages(); after > pages+5 {
		t.Fatalf("the heap grew from %d to %d pages in spite of vacuum", pages, after)
	}
}

// TestConcurrentInvariants runs transfers between accounts, vacuum and readers
// with real threads. The total must be the same in every snapshot.
func TestConcurrentInvariants(t *testing.T) {
	seed := testseed.Get(t)
	for _, level := range levels {
		k := newKV(t, seed)
		const accounts, workers, each = 20, 8, 400
		k.fill(t, accounts, 100)
		var wg, background sync.WaitGroup
		stop := make(chan struct{})
		for w := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rng := testseed.Rand(seed + uint64(w))
				for done := 0; done < each; {
					tx := k.db.Begin(level)
					from, to := rng.Int64N(accounts), rng.Int64N(accounts)
					if from == to {
						_ = tx.Rollback()
						continue
					}
					err := func() error {
						a, _, err := k.get(tx, from)
						if err != nil {
							return err
						}
						b, _, err := k.get(tx, to)
						if err != nil {
							return err
						}
						if _, err := k.set(tx, from, a-1); err != nil {
							return err
						}
						_, err = k.set(tx, to, b+1)
						return err
					}()
					if err == nil && rng.IntN(10) > 0 {
						err = tx.Commit()
					}
					_ = tx.Rollback()
					switch pgerr.CodeOf(err) {
					case "":
						done++
					case pgerr.SerializationFailure, pgerr.DeadlockDetected:
					default:
						t.Error(err)
						return
					}
				}
			}()
		}
		background.Add(2)
		go func() {
			defer background.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				tx := k.db.Begin(SnapshotIsolation)
				if _, err := tx.Vacuum(k.t, kvKeysOf); err != nil {
					t.Error(err)
				}
				_ = tx.Commit()
			}
		}()
		go func() {
			defer background.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				tx := k.db.Begin(level)
				rows, err := k.all(tx)
				sum, byIndex := int64(0), int64(0)
				for _, v := range rows {
					sum += v
				}
				for key := range int64(accounts) {
					v, _, gerr := k.get(tx, key)
					err = errors.Join(err, gerr)
					byIndex += v
				}
				if err = errors.Join(err, tx.Commit()); err != nil || sum != accounts*100 || byIndex != sum {
					t.Errorf("a snapshot has a total of %d (%d by index): %v", sum, byIndex, err)
					return
				}
			}
		}()
		wg.Wait()
		close(stop)
		background.Wait()
		if len(k.db.recent) > 1000 {
			t.Errorf("%d old commits were never forgotten", len(k.db.recent))
		}
	}
}

// --- random histories checked by brute force ---

type histOp struct {
	kind     string // get, set, add, insert, delete, sum, count
	key, val int64
	got      string // what the transaction observed
}

type histTx struct {
	ops       []histOp
	committed bool
}

// apply runs an operation on a plain map and returns what it observes.
func (o histOp) apply(m map[int64]int64) string {
	v, ok := m[o.key]
	switch o.kind {
	case "get":
		return fmt.Sprint(v, ok)
	case "set":
		if ok {
			m[o.key] = o.val
		}
		return fmt.Sprint(ok)
	case "add": // a read followed by a write that depends on it
		if ok {
			m[o.key] = v + o.val
		}
		return fmt.Sprint(v, ok)
	case "insert":
		if !ok {
			m[o.key] = o.val
		}
		return "inserted" // a duplicate aborts the transaction instead
	case "delete":
		delete(m, o.key)
		return fmt.Sprint(ok)
	case "sum":
		s := int64(0)
		for _, v := range m {
			s += v
		}
		return fmt.Sprint(s, len(m))
	default: // count of keys up to key
		n := 0
		for k := range m {
			if k <= o.key {
				n++
			}
		}
		return fmt.Sprint(n)
	}
}

func (k *kv) run(tx *Tx, o histOp) (string, error) {
	switch o.kind {
	case "get":
		v, ok, err := k.get(tx, o.key)
		return fmt.Sprint(v, ok), err
	case "set":
		ok, err := k.set(tx, o.key, o.val)
		return fmt.Sprint(ok), err
	case "add":
		v, ok, err := k.get(tx, o.key)
		if err == nil && ok {
			_, err = k.set(tx, o.key, v+o.val)
		}
		return fmt.Sprint(v, ok), err
	case "insert":
		return "inserted", k.insert(tx, o.key, o.val)
	case "delete":
		ok, err := k.remove(tx, o.key)
		return fmt.Sprint(ok), err
	case "sum":
		m, err := k.all(tx)
		s := int64(0)
		for _, v := range m {
			s += v
		}
		return fmt.Sprint(s, len(m)), err
	default:
		s := tx.View().IndexScan(k.t, k.t.Indexes[0], index.Range{Hi: index.PrefixEnd(index.AppendInt(nil, o.key, false))}, false)
		n := 0
		for s.Next() {
			n++
		}
		return fmt.Sprint(n), s.Err()
	}
}

// runHistory runs a few small transactions, interleaved one operation at a time
// in an order given by the seed. It returns what happened and the final state.
func (k *kv) runHistory(rng *rand.Rand, level Isolation) ([]*histTx, map[int64]int64, map[int64]int64, error) {
	const keys = 4
	start := map[int64]int64{}
	clean := k.db.Begin(SnapshotIsolation)
	if _, err := clean.Vacuum(k.t, kvKeysOf); err != nil { // keeps the runs fast
		return nil, nil, nil, err
	}
	for key := range int64(keys) {
		if _, err := k.remove(clean, key); err != nil {
			return nil, nil, nil, err
		}
		if rng.IntN(4) > 0 {
			start[key] = rng.Int64N(5)
			if err := k.insert(clean, key, start[key]); err != nil {
				return nil, nil, nil, err
			}
		}
	}
	if err := clean.Commit(); err != nil {
		return nil, nil, nil, err
	}

	kinds := []string{"get", "get", "set", "add", "insert", "delete", "sum", "count"}
	n := 2 + rng.IntN(4)
	hist := make([]*histTx, n)
	const (
		idle    = iota // waiting for its next step
		running        // in a step, possibly blocked
		ended
	)
	state := make([]atomic.Int32, n)
	step := make([]chan struct{}, n)
	txs := make([]*Tx, n)
	left := make([]int, n) // steps each transaction still has to start
	for i := range hist {
		hist[i] = &histTx{}
		for range 1 + rng.IntN(4) {
			hist[i].ops = append(hist[i].ops, histOp{kind: kinds[rng.IntN(len(kinds))], key: rng.Int64N(keys), val: 1 + rng.Int64N(9)})
		}
		step[i] = make(chan struct{})
		txs[i] = k.db.Begin(level)
		left[i] = len(hist[i].ops) + 1
	}
	bad := make(chan error, n)
	for i := range hist {
		go func() {
			defer state[i].Store(ended)
			fail := func(err error) {
				_ = txs[i].Rollback()
				switch pgerr.CodeOf(err) {
				case pgerr.SerializationFailure, pgerr.DeadlockDetected, pgerr.UniqueViolation:
				default:
					bad <- err
				}
			}
			for j := range hist[i].ops {
				<-step[i]
				o := &hist[i].ops[j]
				var err error
				if o.got, err = k.run(txs[i], *o); err != nil {
					fail(err)
					return
				}
				state[i].Store(idle)
			}
			<-step[i]
			if err := txs[i].Commit(); err != nil {
				fail(err)
				return
			}
			hist[i].committed = true
		}()
	}
	// settled reports whether no transaction can go on by itself: each one has
	// ended, waits for its next step, or waits for another one that has not ended.
	settled := func() bool {
		k.db.mu.Lock()
		defer k.db.mu.Unlock()
		for i := range n {
			if state[i].Load() == running && !slices.ContainsFunc(txs[i].waitsFor, func(t *Tx) bool {
				_, ok := k.db.all[t]
				return ok
			}) {
				return false
			}
		}
		return true
	}
	for {
		// Let every step that can go on finish first. That makes the history
		// depend only on the seed, unless two transactions wait for the same row.
		for !settled() {
			runtime.Gosched()
		}
		var ready []int
		for i := range n {
			if state[i].Load() == idle && left[i] > 0 {
				ready = append(ready, i)
			}
		}
		if len(ready) == 0 {
			break
		}
		i := ready[rng.IntN(len(ready))]
		left[i]--
		state[i].Store(running)
		step[i] <- struct{}{}
	}
	select {
	case err := <-bad:
		return nil, nil, nil, err
	default:
	}
	for i := range n {
		if state[i].Load() != ended {
			return nil, nil, nil, fmt.Errorf("transaction %d never finished", i)
		}
	}
	check := k.db.Begin(SnapshotIsolation)
	defer check.Rollback()
	final, err := k.all(check)
	return hist, start, final, err
}

// serialOrder looks for an order of the committed transactions that explains
// everything they saw and the final state.
func serialOrder(hist []*histTx, start, final map[int64]int64) bool {
	var txs []*histTx
	for _, h := range hist {
		if h.committed {
			txs = append(txs, h)
		}
	}
	var try func(state map[int64]int64, rest []*histTx) bool
	try = func(state map[int64]int64, rest []*histTx) bool {
		if len(rest) == 0 {
			return fmt.Sprint(state) == fmt.Sprint(final)
		}
		for i, h := range rest {
			s := make(map[int64]int64, len(state))
			for k, v := range state {
				s[k] = v
			}
			ok := true
			for _, o := range h.ops {
				if o.kind == "insert" {
					if _, dup := s[o.key]; dup {
						ok = false
						break
					}
				}
				if o.apply(s) != o.got {
					ok = false
					break
				}
			}
			if ok {
				next := append(append([]*histTx(nil), rest[:i]...), rest[i+1:]...)
				if try(s, next) {
					return true
				}
			}
		}
		return false
	}
	return try(start, txs)
}

func describe(hist []*histTx, start, final map[int64]int64) string {
	var b strings.Builder
	fmt.Fprintln(&b, "start", start)
	for i, h := range hist {
		fmt.Fprintf(&b, "T%d committed=%v %+v\n", i, h.committed, h.ops)
	}
	fmt.Fprintln(&b, "final", final)
	return b.String()
}

// TestSerializableHistories checks random concurrent histories by brute force:
// under SERIALIZABLE each must match some serial order. The same generator must
// find histories without a serial order under snapshot isolation, or the test
// would prove nothing.
func TestSerializableHistories(t *testing.T) {
	seed := testseed.Get(t)
	runs := 20000
	if testseed.Race {
		runs = 5000
	}
	committed, aborted := 0, 0
	k := newKV(t, seed)
	for i := range runs {
		one := seed + uint64(i)
		hist, start, final, err := k.runHistory(testseed.Rand(one), Serializable)
		if err != nil {
			t.Fatalf("history seed %d: %v", one, err)
		}
		if !serialOrder(hist, start, final) {
			t.Fatalf("history seed %d has no serial order:\n%s", one, describe(hist, start, final))
		}
		for _, h := range hist {
			if h.committed {
				committed++
			} else {
				aborted++
			}
		}
		if i%500 == 499 {
			k = newKV(t, seed)
		}
	}
	anomalies := 0
	for i := range 2000 {
		hist, start, final, err := k.runHistory(testseed.Rand(seed+uint64(i)), SnapshotIsolation)
		if err != nil {
			t.Fatal(err)
		}
		if !serialOrder(hist, start, final) {
			anomalies++
		}
	}
	if anomalies == 0 {
		t.Fatal("snapshot isolation never showed an anomaly, so the checker proves nothing")
	}
	t.Logf("%d serializable histories with %d committed and %d aborted transactions all have a serial order; %d of 2000 under snapshot isolation do not",
		runs, committed, aborted, anomalies)
}

// TestHistoryRegressions replays histories that once failed.
func TestHistoryRegressions(t *testing.T) {
	for _, seed := range []uint64{
		// A row was deleted and committed elsewhere, then inserted again by a
		// transaction that still saw the old one: it saw both.
		2833241730007156129, 16253469496320934278,
	} {
		testseed.Announce(t, seed)
		for _, level := range levels {
			hist, start, final, err := newKV(t, seed).runHistory(testseed.Rand(seed), level)
			if err != nil {
				t.Fatal(err)
			}
			if level == Serializable && !serialOrder(hist, start, final) {
				t.Fatalf("no serial order:\n%s", describe(hist, start, final))
			}
		}
	}
}

// --- crashes with full transactions ---

// TestTxCrash updates, inserts and deletes through transactions, vacuums,
// crashes, and compares the recovered table with a model of what was
// acknowledged.
func TestTxCrash(t *testing.T) {
	seed := testseed.Get(t)
	runs := 5000
	if testseed.Race {
		runs = 500
	}
	for done := 0; done < runs; {
		one := seed + uint64(done)
		n, err := txCrashRun(t, one, min(10, runs-done))
		if err != nil {
			t.Fatalf("seed %d: %v", one, err)
		}
		done += n
	}
}

// TestTxCrashRegressions replays seeds that once failed.
func TestTxCrashRegressions(t *testing.T) {
	for _, seed := range []uint64{
		// The root of an index took over its last child's content and with it the
		// child's LSN, so it was not logged in full after a checkpoint.
		3173237504106351486,
	} {
		testseed.Announce(t, seed)
		if _, err := txCrashRun(t, seed, 10); err != nil {
			t.Error(err)
		}
	}
}

func txCrashRun(t *testing.T, seed uint64, generations int) (int, error) {
	rng := testseed.Rand(seed)
	sim := vfs.NewSim(seed)
	opts := Options{PoolPages: 24, CheckpointBytes: 60000}
	opts.Log.SegmentSize = 64 << 10
	model := map[int64]int64{}
	k, err := openKV(t, sim, opts)
	if err != nil {
		return 0, err
	}
	for range generations {
		sim.CrashAtOp(1 + rng.IntN(150))
		var maybe map[int64]int64 // the state if the last commit made it
		err := func() error {
			for range 200 {
				tx := k.db.Begin(levels[rng.IntN(2)])
				next := map[int64]int64{}
				for a, b := range model {
					next[a] = b
				}
				for range 1 + rng.IntN(8) {
					key, val := rng.Int64N(60), rng.Int64N(1000)
					_, have := next[key]
					var err error
					switch {
					case !have:
						next[key], err = val, k.insert(tx, key, val)
					case rng.IntN(3) == 0:
						delete(next, key)
						_, err = k.remove(tx, key)
					default:
						next[key] = val
						_, err = k.set(tx, key, val)
					}
					if err != nil {
						return err
					}
				}
				if rng.IntN(6) == 0 {
					if err := tx.Rollback(); err != nil {
						return err
					}
					continue
				}
				maybe = next
				if err := tx.Commit(); err != nil {
					return err
				}
				model, maybe = next, nil
				if rng.IntN(25) == 0 {
					v := k.db.Begin(SnapshotIsolation)
					if _, err := v.Vacuum(k.t, kvKeysOf); err != nil {
						return err
					}
					if err := v.Commit(); err != nil {
						return err
					}
				}
			}
			return nil
		}()
		if err != nil && !powerFailure(err) {
			return 0, err
		}
		for {
			sim.Restart()
			if rng.IntN(3) == 0 {
				sim.CrashAtOp(1 + rng.IntN(40))
			}
			k, err = openKV(t, sim, opts)
			if err == nil {
				sim.CrashAtOp(0)
				break
			}
			if !powerFailure(err) {
				return 0, fmt.Errorf("recovery: %w", err)
			}
		}
		tx := k.db.Begin(SnapshotIsolation)
		rows, err := k.all(tx)
		if err != nil {
			return 0, err
		}
		if got := fmt.Sprint(rows); got != fmt.Sprint(model) {
			if maybe == nil || got != fmt.Sprint(maybe) {
				return 0, fmt.Errorf("recovered %s, want %v or %v", got, model, maybe)
			}
			model = maybe
		}
		var keys []int64
		for key := range model {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		for _, key := range keys {
			if v, ok, err := k.get(tx, key); err != nil || !ok || v != model[key] {
				return 0, fmt.Errorf("by index key %d is %d (%v), want %d: %v", key, v, ok, model[key], err)
			}
		}
		_ = tx.Rollback()
		if _, err := k.t.Indexes[0].Tree.Check(); err != nil {
			return 0, err
		}
		if _, err := k.t.Heap.Check(); err != nil {
			return 0, err
		}
	}
	return generations, nil
}

// TestRealDisk runs a database on the real file system, closing and reopening
// it, and once without closing it.
func TestRealDisk(t *testing.T) {
	disk, err := vfs.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	want := map[int64]int64{}
	for round := range int64(4) {
		k, err := openKV(t, disk, Options{PoolPages: 64})
		if err != nil {
			t.Fatal(err)
		}
		tx := k.db.Begin(SnapshotIsolation)
		rows, err := k.all(tx)
		if err != nil || fmt.Sprint(rows) != fmt.Sprint(want) {
			t.Fatalf("round %d: %v, want %v: %v", round, rows, want, err)
		}
		_ = tx.Rollback()
		for i := range int64(50) {
			key := round*100 + i
			k.must(t, func(tx *Tx) error { return k.insert(tx, key, i) })
			want[key] = i
		}
		if round != 1 {
			if err := k.db.Close(); err != nil {
				t.Fatal(err)
			}
			continue
		}
		// Windows cannot delete the directory while these files are open.
		t.Cleanup(func() {
			_ = k.db.Log.Close()
			_ = k.db.Store.Close()
		})
	}
}
