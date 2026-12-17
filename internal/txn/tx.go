package txn

import (
	"bytes"
	"errors"
	"slices"

	"github.com/HemangDulange/latchdb/internal/index"
	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/storage"
)

// Isolation is an isolation level.
type Isolation uint8

// The isolation levels. Snapshot isolation is the default and corresponds to
// PostgreSQL's REPEATABLE READ.
const (
	SnapshotIsolation Isolation = iota
	Serializable
)

func (i Isolation) String() string {
	if i == Serializable {
		return "serializable"
	}
	return "repeatable read"
}

// Tx is a transaction. It is used by one goroutine at a time.
type Tx struct {
	db    *DB
	level Isolation
	snap  *Snapshot // taken at the first statement
	xid   XID       // given out at the first write
	cmd   uint32    // number of the current statement
	label string    // for DB.Transactions
	ended bool
	ddl   bool // changes table definitions

	// Canceled, if set, is asked while the transaction waits for another one. A
	// true result ends the wait with an error. After it changes, call
	// DB.WakeWaiters.
	Canceled func() bool

	locks    []lockID
	waitsFor []*Tx // guarded by the manager's lock

	creates []storage.FileID // files to delete on rollback
	drops   []storage.FileID // files to delete on commit
	reads   readSet
	writes  writeSet
}

// Begin starts a transaction.
func (db *DB) Begin(level Isolation) *Tx { return db.BeginAs(level, "") }

// BeginAs starts a transaction with a name that DB.Transactions shows.
func (db *DB) BeginAs(level Isolation, label string) *Tx {
	tx := &Tx{db: db, level: level, label: label}
	db.mu.Lock()
	db.all[tx] = struct{}{}
	db.mu.Unlock()
	return tx
}

// DB returns the transaction's database.
func (tx *Tx) DB() *DB { return tx.db }

// Level returns the isolation level.
func (tx *Tx) Level() Isolation { return tx.level }

// SetLevel changes the isolation level, which is only possible before the first
// statement.
func (tx *Tx) SetLevel(l Isolation) error {
	if tx.snap != nil && l != tx.level {
		return pgerr.New(pgerr.ActiveTransaction, "SET TRANSACTION ISOLATION LEVEL must be called before any query")
	}
	tx.level = l
	return nil
}

// XID returns the transaction's number, or 0 if it has not written anything.
func (tx *Tx) XID() XID { return tx.xid }

// View starts a statement: it returns a view of the database that includes the
// transaction's earlier statements but not what the new statement writes.
func (tx *Tx) View() View {
	if tx.snap == nil {
		tx.db.mu.Lock()
		tx.snap = tx.db.takeSnapshot()
		tx.db.mu.Unlock()
	}
	tx.cmd++
	return View{tx: tx, cmd: tx.cmd}
}

func (tx *Tx) assignXID() error {
	if tx.xid != 0 {
		return nil
	}
	db := tx.db
	db.mu.Lock()
	defer db.mu.Unlock()
	x, err := db.newXID()
	if err != nil {
		return err
	}
	tx.xid = x
	db.active[x] = tx
	return nil
}

// MarkDDL notes that the transaction changes table definitions.
func (tx *Tx) MarkDDL() { tx.ddl = true }

// Ended reports whether the transaction was committed or rolled back.
func (tx *Tx) Ended() bool { return tx.ended }

// CreateFile returns a new file number that is dropped again if the transaction
// rolls back.
func (tx *Tx) CreateFile() (storage.FileID, error) {
	if err := tx.assignXID(); err != nil {
		return 0, err
	}
	id, err := tx.db.NewFileID()
	if err == nil {
		tx.creates = append(tx.creates, id)
	}
	return id, err
}

// DropFile deletes a file when the transaction commits. The caller holds the
// table's exclusive lock.
func (tx *Tx) DropFile(id storage.FileID) error {
	tx.drops = append(tx.drops, id)
	return tx.assignXID()
}

// Commit makes the transaction durable and visible. If it returns an error the
// transaction has been rolled back, except that after a disk error, which stops
// the database, recovery decides.
func (tx *Tx) Commit() error {
	if tx.ended {
		return errors.New("transaction has already ended")
	}
	db := tx.db
	if tx.xid == 0 {
		// A transaction that only reads has seen the result of a prefix of the
		// commit order, so it is serializable without a check.
		tx.ended = true
		db.mu.Lock()
		db.leave(tx)
		db.mu.Unlock()
		return nil
	}
	db.commitMu.Lock()
	if tx.level == Serializable {
		if err := tx.validate(); err != nil {
			db.commitMu.Unlock()
			_ = tx.Rollback()
			return err
		}
	}
	lsn, err := db.logOutcome(tx.xid, Committed, tx.drops)
	if err != nil {
		db.commitMu.Unlock()
		_ = tx.Rollback()
		return err
	}
	db.prune()
	db.recent = append(db.recent, committed{tx.xid, &tx.writes})
	db.queue = append(db.queue, pending{tx, lsn})
	db.commitMu.Unlock()
	tx.ended = true

	if err := db.Log.FlushCommit(lsn); err != nil {
		db.mu.Lock()
		db.changed.Broadcast() // wake waiters, which will see the error
		db.mu.Unlock()
		return err
	}
	db.publish()
	for _, f := range tx.drops {
		if err := db.dropFile(f); err != nil {
			return err
		}
	}
	return db.maybeCheckpoint()
}

// publish makes durable commits visible. They become visible in commit order,
// even if their threads wake up in another order. Otherwise a snapshot could
// see a commit but not one that must come before it.
func (db *DB) publish() {
	db.commitMu.Lock()
	defer db.commitMu.Unlock()
	durable := db.Log.Durable()
	n := 0
	db.mu.Lock()
	defer db.mu.Unlock()
	for n < len(db.queue) && db.queue[n].lsn <= durable {
		tx := db.queue[n].tx
		db.sys.outcomes.set(tx.xid, Committed)
		if tx.ddl {
			db.epoch.Add(1)
		}
		db.leave(tx)
		n++
	}
	db.queue = slices.Delete(db.queue, 0, n)
}

// prune forgets commits that every running transaction sees. commitMu is held.
func (db *DB) prune() {
	h := db.horizon()
	db.recent = slices.DeleteFunc(db.recent, func(c committed) bool { return c.xid < h })
}

// Rollback ends the transaction and discards its changes. It does nothing if
// the transaction has ended.
func (tx *Tx) Rollback() error {
	if tx.ended {
		return nil
	}
	tx.ended = true
	db := tx.db
	var first error
	if tx.xid != 0 {
		// Without this record the transaction still counts as aborted.
		_, first = db.logOutcome(tx.xid, Aborted, nil)
		db.sys.outcomes.set(tx.xid, Aborted)
	}
	for _, f := range tx.creates {
		if err := db.dropFile(f); err != nil && first == nil {
			first = err
		}
	}
	db.mu.Lock()
	db.leave(tx)
	db.mu.Unlock()
	return first
}

// maxTracked is how many keys or ranges of one index a transaction remembers.
// After that it counts as having touched the whole index.
const maxTracked = 1000

// readSet is what a serializable transaction has read.
type readSet struct {
	tables map[storage.FileID]bool
	ranges map[storage.FileID][]index.Range // by index file
}

// writeSet is where a transaction has written. Keys are the index keys of rows
// that were added or removed, without the row address.
type writeSet struct {
	tables map[storage.FileID]bool
	keys   map[storage.FileID][][]byte // by index file
	whole  map[storage.FileID]bool     // indexes with too many keys to remember
}

func (tx *Tx) readTable(t storage.FileID) {
	if tx.level != Serializable {
		return
	}
	if tx.reads.tables == nil {
		tx.reads.tables = map[storage.FileID]bool{}
	}
	tx.reads.tables[t] = true
}

func (tx *Tx) readRange(ix storage.FileID, r index.Range) {
	if tx.level != Serializable {
		return
	}
	if tx.reads.ranges == nil {
		tx.reads.ranges = map[storage.FileID][]index.Range{}
	}
	have := tx.reads.ranges[ix]
	if len(have) >= maxTracked {
		have = []index.Range{{}}
	} else {
		r.Lo, r.Hi = bytes.Clone(r.Lo), bytes.Clone(r.Hi)
		have = append(have, r)
	}
	tx.reads.ranges[ix] = have
}

func (w *writeSet) add(table storage.FileID, indexes []*Index, keys [][]byte) {
	if w.tables == nil {
		w.tables = map[storage.FileID]bool{}
		w.keys = map[storage.FileID][][]byte{}
		w.whole = map[storage.FileID]bool{}
	}
	w.tables[table] = true
	for i, ix := range indexes {
		f := ix.Tree.File()
		if w.whole[f] {
			continue
		}
		if len(w.keys[f]) >= maxTracked {
			w.whole[f] = true
			delete(w.keys, f)
			continue
		}
		w.keys[f] = append(w.keys[f], bytes.Clone(keys[i]))
	}
}

// validate checks that nothing a serializable transaction has read was changed
// by a transaction that committed since its snapshot. Then it would have read
// the same at this moment, so running it as a whole now is a valid serial
// order. commitMu is held.
func (tx *Tx) validate() error {
	for _, c := range tx.db.recent {
		if tx.snap == nil || tx.snap.Sees(c.xid) || !tx.reads.overlaps(c.writes) {
			continue
		}
		return pgerr.New(pgerr.SerializationFailure, "could not serialize access due to read/write dependencies among transactions").
			WithDetail("Transaction %d changed data that this transaction had read.", c.xid).
			WithHint("The transaction might succeed if retried.")
	}
	return nil
}

func (r *readSet) overlaps(w *writeSet) bool {
	for t := range r.tables {
		if w.tables[t] {
			return true
		}
	}
	for f, ranges := range r.ranges {
		if w.whole[f] {
			return true
		}
		for _, k := range w.keys[f] {
			for _, rg := range ranges {
				if inRange(k, rg) {
					return true
				}
			}
		}
	}
	return false
}

// inRange reports whether some index entry for column key k can lie in a range.
// Entries are k followed by a row address, and limits are column prefixes.
func inRange(k []byte, r index.Range) bool {
	if r.Lo != nil && bytes.Compare(k, r.Lo) < 0 {
		return false
	}
	return r.Hi == nil || bytes.Compare(k, r.Hi) < 0 || r.HiIncl && bytes.Equal(k, r.Hi)
}
