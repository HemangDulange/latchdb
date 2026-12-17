package txn

import (
	"sort"
	"sync"
	"sync/atomic"

	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/storage"
	"github.com/HemangDulange/latchdb/internal/wal"
)

// manager holds the state shared by all transactions. Its lock is never held
// while waiting for a latch that a waiting transaction could own: transactions
// wait for each other only with no latch held.
type manager struct {
	mu      sync.Mutex
	changed *sync.Cond       // a transaction ended or a lock was taken or released
	active  map[XID]*Tx      // transactions with a number that have not ended
	all     map[*Tx]struct{} // every transaction that has not ended
	locks   map[lockID]*lock
	onWait  func(*Tx) // test hook: called before a transaction waits
	epoch   atomic.Uint64

	// commitMu makes checking a transaction and logging its commit one step. The
	// order in which transactions pass it is the commit order.
	commitMu sync.Mutex
	recent   []committed // commits that some running transaction does not see
	queue    []pending   // logged commits that are not durable or not visible yet

	uniq [256]sync.Mutex // guards checking and inserting a unique key, by hash
}

type committed struct {
	xid    XID
	writes *writeSet
}

type pending struct {
	tx  *Tx
	lsn wal.LSN
}

func (m *manager) init() {
	m.changed = sync.NewCond(&m.mu)
	m.active = map[XID]*Tx{}
	m.all = map[*Tx]struct{}{}
	m.locks = map[lockID]*lock{}
}

// Snapshot says which transactions count as finished for a reader.
type Snapshot struct {
	min    XID   // every transaction below min had ended
	max    XID   // no transaction from max on had started
	active []XID // those in between that were still running, sorted
}

// Sees reports whether a transaction had ended when the snapshot was taken.
func (s *Snapshot) Sees(x XID) bool {
	if x < s.min {
		return true
	}
	if x >= s.max {
		return false
	}
	i := sort.Search(len(s.active), func(i int) bool { return s.active[i] >= x })
	return i == len(s.active) || s.active[i] != x
}

// takeSnapshot is called with the manager locked.
func (db *DB) takeSnapshot() *Snapshot {
	s := &Snapshot{min: db.sys.next, max: db.sys.next}
	for x := range db.active {
		s.active = append(s.active, x)
		s.min = min(s.min, x)
	}
	sort.Slice(s.active, func(i, j int) bool { return s.active[i] < s.active[j] })
	return s
}

// Epoch changes whenever a transaction that changed table definitions becomes
// visible, before its locks are released.
func (db *DB) Epoch() uint64 { return db.epoch.Load() }

// horizon returns a number such that every current and future snapshot sees all
// transactions below it.
func (db *DB) horizon() XID {
	db.mu.Lock()
	defer db.mu.Unlock()
	h := db.sys.next
	for x := range db.active {
		h = min(h, x)
	}
	for tx := range db.all {
		if tx.snap != nil {
			h = min(h, tx.snap.min)
		}
	}
	return h
}

type lockID struct {
	file storage.FileID
	kind uint8
}

type lock struct {
	holders map[*Tx]bool // true means exclusive
	waiting int          // transactions waiting for it
	first   *Tx          // one that waits for exclusive access; newcomers queue behind it
}

// Lock takes a lock on a table until the end of the transaction. Reading and
// writing rows takes it shared. Changing the table's definition takes it
// exclusively.
func (tx *Tx) Lock(file storage.FileID, exclusive bool) error {
	return tx.lock(lockID{file, 0}, exclusive)
}

func (tx *Tx) lock(id lockID, exclusive bool) error {
	db := tx.db
	db.mu.Lock()
	defer db.mu.Unlock()
	l := db.locks[id]
	if l == nil {
		l = &lock{holders: map[*Tx]bool{}}
		db.locks[id] = l
	}
	held, have := l.holders[tx]
	if have && (held || !exclusive) {
		return nil
	}
	blockers := func() []*Tx {
		var out []*Tx
		for h, x := range l.holders {
			if h != tx && (exclusive || x) {
				out = append(out, h)
			}
		}
		// Someone waiting for exclusive access goes first, or it might wait
		// forever.
		if !exclusive && l.first != nil && l.first != tx {
			out = append(out, l.first)
		}
		return out
	}
	if exclusive && l.first == nil {
		l.first = tx
	}
	l.waiting++
	defer func() {
		l.waiting--
		if l.first == tx {
			l.first = nil
			db.changed.Broadcast()
		}
		db.dropLock(id, l)
	}()
	if err := tx.wait(blockers); err != nil {
		return err
	}
	l.holders[tx] = exclusive
	if !have {
		tx.locks = append(tx.locks, id)
	}
	return nil
}

// dropLock forgets a lock that nobody holds or waits for.
func (m *manager) dropLock(id lockID, l *lock) {
	if len(l.holders) == 0 && l.waiting == 0 {
		delete(m.locks, id)
	}
}

// wait blocks until blockers returns nothing. The manager is locked. It fails
// at once if the wait would close a cycle.
func (tx *Tx) wait(blockers func() []*Tx) error {
	db := tx.db
	defer func() { tx.waitsFor = nil }()
	for {
		tx.waitsFor = blockers()
		if len(tx.waitsFor) == 0 {
			return nil
		}
		if err := db.Log.Err(); err != nil {
			return err
		}
		if tx.Canceled != nil && tx.Canceled() {
			return pgerr.New(pgerr.QueryCanceled, "canceling statement due to user request")
		}
		if tx.inCycle() {
			return pgerr.New(pgerr.DeadlockDetected, "deadlock detected").
				WithHint("Retry the transaction.")
		}
		if db.onWait != nil {
			db.onWait(tx)
		}
		db.changed.Wait()
	}
}

// WakeWaiters makes waiting transactions look again whether they were canceled.
func (db *DB) WakeWaiters() {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.changed.Broadcast()
}

// TxInfo describes a running transaction.
type TxInfo struct {
	Label   string
	XID     XID
	Waiting bool
}

// Transactions lists the transactions that have not ended.
func (db *DB) Transactions() []TxInfo {
	db.mu.Lock()
	defer db.mu.Unlock()
	var out []TxInfo
	for tx := range db.all {
		out = append(out, TxInfo{tx.label, tx.xid, len(tx.waitsFor) > 0})
	}
	return out
}

// inCycle reports whether the transaction waits, directly or not, for itself.
func (tx *Tx) inCycle() bool {
	seen := map[*Tx]bool{}
	var visit func(*Tx) bool
	visit = func(t *Tx) bool {
		for _, next := range t.waitsFor {
			if next == tx {
				return true
			}
			if !seen[next] {
				seen[next] = true
				if visit(next) {
					return true
				}
			}
		}
		return false
	}
	return visit(tx)
}

// waitFor blocks until another transaction has ended.
func (tx *Tx) waitFor(x XID) error {
	db := tx.db
	db.mu.Lock()
	defer db.mu.Unlock()
	return tx.wait(func() []*Tx {
		if other := db.active[x]; other != nil {
			return []*Tx{other}
		}
		return nil
	})
}

// running reports whether a transaction has not ended yet.
func (db *DB) running(x XID) bool {
	if db.StatusOf(x) != Unknown {
		return false
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.active[x] != nil
}

// leave removes an ended transaction. The manager is locked.
func (db *DB) leave(tx *Tx) {
	delete(db.active, tx.xid)
	delete(db.all, tx)
	for _, id := range tx.locks {
		l := db.locks[id]
		delete(l.holders, tx)
		db.dropLock(id, l)
	}
	tx.locks = nil
	db.changed.Broadcast()
}
