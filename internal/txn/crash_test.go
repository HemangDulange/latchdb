package txn

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"runtime/debug"
	"strconv"
	"sync"
	"testing"

	"github.com/HemangDulange/latchdb/internal/index"
	"github.com/HemangDulange/latchdb/internal/storage"
	"github.com/HemangDulange/latchdb/internal/testseed"
	"github.com/HemangDulange/latchdb/internal/vfs"
	"github.com/HemangDulange/latchdb/internal/wal"
)

// rawXID and finish are transactions without isolation, for testing the log and
// recovery by themselves.
func (db *DB) rawXID() (XID, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.newXID()
}

func (db *DB) finish(x XID, st Status, drops []storage.FileID) error {
	lsn, err := db.logOutcome(x, st, drops)
	if err == nil && st == Committed {
		err = db.Log.FlushCommit(lsn)
	}
	if err == nil {
		db.sys.outcomes.set(x, st)
	}
	return err
}

// The crash tests drive the storage engine the way transactions do: rows tagged
// with a transaction number go into a heap and an index, then the transaction
// is committed. The harness remembers what was acknowledged. After each crash
// it checks that exactly the acknowledged transactions are there, as a whole.

type crashHarness struct {
	seed  uint64
	rng   *rand.Rand
	sim   *vfs.Sim
	opts  Options
	db    *DB
	heap  *storage.Heap
	tree  *index.Tree
	nth   uint64
	acked map[XID][]uint64        // rows of each acknowledged transaction
	maybe map[XID][]uint64        // commits whose call failed, so either outcome is right
	files map[storage.FileID]XID  // side files: created by an acknowledged transaction
	gone  map[storage.FileID]bool // side files whose drop was acknowledged

	redoCrashes, checkpoints int
}

func rowBytes(x XID, key uint64) []byte {
	b := binary.LittleEndian.AppendUint64(nil, uint64(x))
	b = binary.LittleEndian.AppendUint64(b, key)
	return append(b, bytes.Repeat([]byte{byte(key)}, int(key*7919%400))...)
}

func rowKey(key uint64) []byte {
	return append(index.AppendInt(nil, int64(key*2654435761%1000003), false), binary.BigEndian.AppendUint64(nil, key)...)
}

func newCrashHarness(seed uint64) *crashHarness {
	return &crashHarness{
		seed: seed, rng: testseed.Rand(seed), sim: vfs.NewSim(seed ^ 0xabcdef),
		opts:  Options{PoolPages: 24, CheckpointBytes: -1, Log: wal.Options{SegmentSize: wal.MinSegmentSize}},
		acked: map[XID][]uint64{}, maybe: map[XID][]uint64{},
		files: map[storage.FileID]XID{}, gone: map[storage.FileID]bool{},
	}
}

// powerFailure reports whether an error is the expected result of a crash.
func powerFailure(err error) bool {
	return errors.Is(err, vfs.ErrCrashed) || errors.Is(err, vfs.ErrInjected)
}

// setup opens the database and makes the two main relations if needed.
func (h *crashHarness) setup() error {
	db, _, err := Open(h.sim, h.opts)
	if err != nil {
		return err
	}
	h.db = db
	f, err := db.Pool.RLatch(sysPage(0))
	if err != nil {
		return err
	}
	next := storage.FileID(f.Page().Word(sysFile))
	db.Pool.RUnlatch(f)
	if next < FirstUserFile+2 { // not done yet, or a crash came in between
		for f := range storage.FileID(2) {
			if err := db.dropFile(FirstUserFile + f); err != nil {
				return err
			}
		}
		if h.heap, err = storage.CreateHeap(db.Pool, FirstUserFile); err != nil {
			return err
		}
		if h.tree, err = index.Create(db.Pool, FirstUserFile+1); err != nil {
			return err
		}
		for range FirstUserFile + 2 - next {
			if _, err := db.NewFileID(); err != nil {
				return err
			}
		}
		return db.Checkpoint()
	}
	h.heap = storage.OpenHeap(db.Pool, FirstUserFile)
	h.tree = index.Open(db.Pool, FirstUserFile+1)
	return nil
}

// transaction runs one random transaction. The map writes are guarded by mu so
// that several workers can share the harness.
func (h *crashHarness) transaction(rng *rand.Rand, mu *sync.Mutex) error {
	x, err := h.db.rawXID()
	if err != nil {
		return err
	}
	var rows []uint64
	n := 1 + rng.IntN(6)
	if rng.IntN(20) == 0 {
		n = 60
	}
	for range n {
		mu.Lock()
		h.nth++
		key := h.nth
		mu.Unlock()
		rid, err := h.heap.Insert(rowBytes(x, key))
		if err != nil {
			return err
		}
		if err := h.tree.Insert(rowKey(key), index.AppendRID(nil, rid)); err != nil {
			return err
		}
		rows = append(rows, key)
	}
	// Some transactions also create a file, or drop one made earlier.
	var created storage.FileID
	var drops []storage.FileID
	if rng.IntN(15) == 0 {
		if created, err = h.db.NewFileID(); err != nil {
			return err
		}
		side, err := storage.CreateHeap(h.db.Pool, created)
		if err != nil {
			return err
		}
		if _, err := side.Insert(rowBytes(x, uint64(created))); err != nil {
			return err
		}
	}
	mu.Lock()
	for f := range h.files {
		if rng.IntN(20) == 0 && len(drops) == 0 {
			drops = append(drops, f)
			delete(h.files, f)
		}
	}
	mu.Unlock()
	if rng.IntN(5) == 0 && len(drops) == 0 {
		if created != 0 {
			if err := h.db.dropFile(created); err != nil {
				return err
			}
		}
		return h.db.finish(x, Aborted, nil)
	}
	if err := h.db.finish(x, Committed, drops); err != nil {
		mu.Lock()
		defer mu.Unlock()
		h.maybe[x] = rows
		return err
	}
	mu.Lock()
	h.acked[x] = rows
	if created != 0 {
		h.files[created] = x
	}
	for _, f := range drops {
		h.gone[f] = true
	}
	mu.Unlock()
	for _, f := range drops {
		if err := h.db.dropFile(f); err != nil {
			return err
		}
	}
	return nil
}

// verify compares the recovered database with what was acknowledged.
func (h *crashHarness) verify() error {
	seen := map[XID]map[uint64]storage.RID{}
	status := map[XID]Status{}
	s := h.heap.Scan()
	for s.Next() {
		x := XID(binary.LittleEndian.Uint64(s.Tuple()))
		key := binary.LittleEndian.Uint64(s.Tuple()[8:])
		if !bytes.Equal(s.Tuple(), rowBytes(x, key)) {
			return fmt.Errorf("row %d has wrong content", key)
		}
		if seen[x] == nil {
			seen[x], status[x] = map[uint64]storage.RID{}, h.db.StatusOf(x)
		}
		seen[x][key] = s.RID()
	}
	if s.Err() != nil {
		return s.Err()
	}
	for x, rows := range h.acked {
		if h.db.StatusOf(x) != Committed {
			return fmt.Errorf("LOST: transaction %d was acknowledged but is not committed", x)
		}
		if len(seen[x]) != len(rows) {
			return fmt.Errorf("LOST: transaction %d has %d of %d rows", x, len(seen[x]), len(rows))
		}
		for _, key := range rows {
			v, err := h.tree.Get(rowKey(key), nil)
			if err != nil {
				return fmt.Errorf("LOST: index entry of row %d: %w", key, err)
			}
			if _, rid, err := index.SplitRID(v); err != nil || rid != seen[x][key] {
				return fmt.Errorf("index entry of row %d points to %v, the row is at %v", key, rid, seen[x][key])
			}
		}
	}
	for x, st := range status {
		if st != Committed || h.acked[x] != nil {
			continue
		}
		rows, ok := h.maybe[x]
		if !ok {
			return fmt.Errorf("DIRTY: transaction %d never asked to commit but counts as committed", x)
		}
		if len(seen[x]) != len(rows) {
			return fmt.Errorf("PARTIAL: transaction %d has %d of %d rows", x, len(seen[x]), len(rows))
		}
		h.acked[x] = rows // from now on it must stay
	}
	// What was undecided is decided now.
	for x := range h.maybe {
		if h.acked[x] == nil && status[x] == Committed {
			h.acked[x] = h.maybe[x]
		}
	}
	h.maybe = map[XID][]uint64{}
	if _, err := h.heap.Check(); err != nil {
		return err
	}
	if _, err := h.tree.Check(); err != nil {
		return err
	}
	for f, x := range h.files {
		side := storage.OpenHeap(h.db.Pool, f).Scan()
		if !side.Next() || !bytes.Equal(side.Tuple(), rowBytes(x, uint64(f))) {
			return fmt.Errorf("LOST: file %d of an acknowledged transaction: %v", f, side.Err())
		}
	}
	return nil
}

// crash restarts the disk and recovers, sometimes crashing again on the way.
func (h *crashHarness) crash() error {
	h.sim.Restart()
	for range 50 {
		if h.rng.IntN(2) == 0 {
			h.sim.CrashAtOp(1 + h.rng.IntN(40))
		}
		err := h.setup()
		if err == nil {
			h.sim.CrashAtOp(0)
			return nil
		}
		if !powerFailure(err) {
			return fmt.Errorf("recovery failed: %w", err)
		}
		h.redoCrashes++
		h.sim.Restart()
	}
	return errors.New("recovery did not succeed in 50 attempts")
}

// generation works until the power fails, recovers and verifies.
func (h *crashHarness) generation(workers int) error {
	switch h.rng.IntN(12) {
	case 0: // the sync fails instead of the power
		h.sim.FailSync(1 + h.rng.IntN(15))
	case 1: // a crash between operations
		h.sim.CrashAtOp(0)
	default:
		h.sim.CrashAtOp(1 + h.rng.IntN(120))
	}
	limit := 10 + h.rng.IntN(60)
	var mu sync.Mutex
	errs := make(chan error, workers)
	for w := range workers {
		rng := h.rng
		if workers > 1 {
			rng = testseed.Rand(h.rng.Uint64() + uint64(w))
		}
		work := func() (err error) {
			defer catch(&err)
			for range limit {
				if err := h.transaction(rng, &mu); err != nil {
					return err
				}
				if rng.IntN(12) == 0 {
					if err := h.db.Checkpoint(); err != nil {
						return err
					}
				}
			}
			return nil
		}
		if workers == 1 {
			errs <- work()
		} else {
			go func() { errs <- work() }()
		}
	}
	for range workers {
		if err := <-errs; err != nil {
			if !powerFailure(err) {
				return fmt.Errorf("work failed: %w", err)
			}
			if _, err := h.db.rawXID(); err == nil && h.db.Err() == nil && !h.sim.Crashed() {
				return errors.New("the database kept running after a disk error")
			}
		}
	}
	h.checkpoints += int(h.db.Checkpoints())
	if err := h.crash(); err != nil {
		return err
	}
	return h.verify()
}

// catch turns a panic into an error, so that it is reported with its seed.
func catch(err *error) {
	if p := recover(); p != nil {
		*err = fmt.Errorf("panic: %v\n%s", p, debug.Stack())
	}
}

// runCrashes does a number of crash runs. The database is replaced every now
// and then to keep it small.
func runCrashes(seed uint64, runs, workers int) (recoveries, commits int, err error) {
	current := seed
	defer func() {
		if err != nil {
			err = fmt.Errorf("seed %d: %w", current, err)
		}
	}()
	defer catch(&err)
	for done := 0; done < runs; {
		current = seed + uint64(done)
		h := newCrashHarness(current)
		h.sim.CrashAtOp(h.rng.IntN(30)) // sometimes while creating the database
		if err := h.setup(); err != nil {
			if err = h.crash(); err != nil {
				return recoveries, commits, err
			}
			recoveries++
		}
		for g := 0; g < 10 && done < runs; g++ {
			done++
			if err := h.generation(workers); err != nil {
				return recoveries, commits, fmt.Errorf("generation %d: %w", g, err)
			}
		}
		recoveries += h.redoCrashes
		commits += len(h.acked)
	}
	return recoveries, commits, nil
}

// TestCrashRecovery is the main durability check: 20,000 simulated
// power failures, each followed by recovery and a comparison with everything
// that was ever acknowledged.
func TestCrashRecovery(t *testing.T) {
	if !wal.SyncEnabled {
		t.Skip("this build does not sync the log; see TestCrashWithoutSync")
	}
	seed := testseed.Get(t)
	const parts = 4
	runs := 20000
	if testseed.Race {
		runs = 2000 // each harness is single-threaded, so there is little for the race detector to see
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	total, commits := 0, 0
	for p := range uint64(parts) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, c, err := runCrashes(seed+p*1_000_000, runs/parts, 1)
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			total, commits = total+r, commits+c
			mu.Unlock()
		}()
	}
	wg.Wait()
	t.Logf("%d crash runs, %d more crashes during recovery, %d acknowledged commits checked", runs, total, commits)
}

// TestCrashRegressions replays harness seeds that once failed.
func TestCrashRegressions(t *testing.T) {
	if !wal.SyncEnabled {
		t.Skip("this build does not sync the log")
	}
	for _, seed := range []uint64{
		// A failed sync of the control file did not stop the database.
		4569817127842763438, 4569817127839763468, 4569817127841763798, 4569817127840764158,
	} {
		testseed.Announce(t, seed)
		if _, _, err := runCrashes(seed, 10, 1); err != nil {
			t.Error(err)
		}
	}
}

// TestCrashConcurrent crashes under several committing threads, which share
// syncs through group commit.
func TestCrashConcurrent(t *testing.T) {
	if !wal.SyncEnabled {
		t.Skip("this build does not sync the log")
	}
	seed := testseed.Get(t)
	runs := 2000
	if testseed.Race {
		runs = 400
	}
	recoveries, commits, err := runCrashes(seed, runs, 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d crash runs, %d more crashes during recovery, %d acknowledged commits checked", runs, recoveries, commits)
}

// TestCheckerNoticesMissingSync builds this package with log syncs turned off
// and expects the same harness to find lost commits. This proves that the crash
// tests can fail.
func TestCheckerNoticesMissingSync(t *testing.T) {
	if !wal.SyncEnabled {
		t.Skip("already in the build without syncs")
	}
	seed := testseed.Get(t)
	cmd := exec.Command("go", "test", "-tags", "latchdb_nosync", "-run", "^TestCrashWithoutSync$", "-count=1", "-timeout", "5m", "-v", ".")
	cmd.Env = append(os.Environ(), testseed.EnvVar+"="+strconv.FormatUint(seed, 10))
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	if err != nil || !bytes.Contains(out, []byte("violations found")) {
		t.Fatalf("the harness did not notice that the log was never synced: %v", err)
	}
}

// TestCrashWithoutSync only runs in the build without log syncs.
func TestCrashWithoutSync(t *testing.T) {
	if wal.SyncEnabled {
		t.Skip("only meaningful with -tags latchdb_nosync")
	}
	seed := testseed.Get(t)
	// This run damages an index in a way that once made a thread wait for a latch
	// of its own. It must end, with a violation.
	if _, _, err := runCrashes(11569316407035193751, 1, 1); !errors.Is(err, storage.ErrLatchedTwice) {
		t.Fatalf("the damaged index was not reported: %v", err)
	}
	lost, example := 0, ""
	const tries = 200
	for i := range uint64(tries) {
		if _, _, err := runCrashes(seed+i, 1, 1); err != nil {
			lost++
			if example == "" {
				example = err.Error()
			}
		}
	}
	if lost == 0 {
		t.Fatal("no violation in a build that never syncs the log")
	}
	t.Logf("%d of %d runs had violations found, for example: %s", lost, tries, example)
}
