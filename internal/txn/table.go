package txn

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/maphash"

	"github.com/HemangDulange/latchdb/internal/index"
	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/storage"
)

// A stored tuple is a version of a row with this header:
//
//	0  xmin u64  transaction that created the version
//	8  xmax u64  transaction that deleted or replaced it, 0 if none
//	16 cmin u32  statement of xmin that created it
//	20 cmax u32  statement of xmax that deleted it
//
// A deletion by a transaction that did not commit does not count, so nothing
// has to be undone on rollback.
const versionHeader = 24

// MaxRow is the largest row a table can store.
const MaxRow = storage.MaxTuple - versionHeader

type version struct {
	xmin, xmax XID
	cmin, cmax uint32
}

func readVersion(b []byte) version {
	return version{
		XID(binary.LittleEndian.Uint64(b)), XID(binary.LittleEndian.Uint64(b[8:])),
		binary.LittleEndian.Uint32(b[16:]), binary.LittleEndian.Uint32(b[20:]),
	}
}

// Index is a B+tree on a table. Its entries are a column key followed by the
// address of a row version, with no value.
type Index struct {
	Tree   *index.Tree
	Unique bool
	Name   string // for error messages
}

// Table is a heap of row versions with its indexes.
type Table struct {
	Heap    *storage.Heap
	Indexes []*Index
}

// ID returns the number that identifies the table.
func (t *Table) ID() storage.FileID { return t.Heap.File() }

// Key is a row's key in one index.
type Key struct {
	Bytes   []byte
	HasNull bool // keys with NULLs never count as duplicates
}

func keyBytes(keys []Key) [][]byte {
	out := make([][]byte, len(keys))
	for i, k := range keys {
		out[i] = k.Bytes
	}
	return out
}

// View is what one statement sees.
type View struct {
	tx  *Tx
	cmd uint32
}

// Tx returns the view's transaction.
func (v View) Tx() *Tx { return v.tx }

// sees reports whether a row version exists for the view.
func (v View) sees(r version) bool {
	tx := v.tx
	if r.xmin == tx.xid {
		if r.cmin >= v.cmd {
			return false
		}
	} else if !tx.snap.Sees(r.xmin) || tx.db.StatusOf(r.xmin) != Committed {
		return false
	}
	if r.xmax == 0 {
		return true
	}
	if r.xmax == tx.xid {
		return r.cmax >= v.cmd
	}
	return !tx.snap.Sees(r.xmax) || tx.db.StatusOf(r.xmax) != Committed
}

// TableScan walks over the visible rows of a table.
type TableScan struct {
	v View
	s *storage.HeapScan
}

// Scan reads a whole table.
func (v View) Scan(t *Table) *TableScan {
	v.tx.readTable(t.ID())
	return &TableScan{v, t.Heap.Scan()}
}

// Next advances to the next visible row.
func (s *TableScan) Next() bool {
	for s.s.Next() {
		if s.v.sees(readVersion(s.s.Tuple())) {
			return true
		}
	}
	return false
}

// RID returns the address of the current row version.
func (s *TableScan) RID() storage.RID { return s.s.RID() }

// Row returns the current row, which is valid until the next call to Next.
func (s *TableScan) Row() []byte { return s.s.Tuple()[versionHeader:] }

// Err returns the error that ended the scan early, if any.
func (s *TableScan) Err() error { return s.s.Err() }

// IndexScan walks over the visible rows in a range of an index.
type IndexScan struct {
	v   View
	t   *Table
	c   *index.Cursor
	rid storage.RID
	buf []byte
	err error
}

// IndexScan reads the rows whose key is in a range, in key order or backwards.
func (v View) IndexScan(t *Table, ix *Index, r index.Range, reverse bool) *IndexScan {
	v.tx.readRange(ix.Tree.File(), r)
	return &IndexScan{v: v, t: t, c: ix.Tree.Scan(r, reverse)}
}

// Next advances to the next visible row.
func (s *IndexScan) Next() bool {
	for s.err == nil && s.c.Next() {
		_, rid, err := index.SplitRID(s.c.Key())
		if err != nil {
			s.err = err
			return false
		}
		// Between reading the entry and the row, VACUUM may have removed this
		// version and its place may have been reused. The new row is then too new
		// for this view to see, so it needs no special check.
		s.buf = s.buf[:0]
		seen := false
		err = s.t.Heap.View(rid, func(b []byte) {
			if seen = s.v.sees(readVersion(b)); seen {
				s.buf = append(s.buf, b[versionHeader:]...)
			}
		})
		if errors.Is(err, storage.ErrNoTuple) {
			continue
		}
		if err != nil {
			s.err = err
			return false
		}
		if seen {
			s.rid = rid
			return true
		}
	}
	return false
}

// RID returns the address of the current row version.
func (s *IndexScan) RID() storage.RID { return s.rid }

// Key returns the column key of the current entry.
func (s *IndexScan) Key() []byte { return s.c.Key()[:len(s.c.Key())-index.RIDSize] }

// Row returns the current row, which is valid until the next call to Next.
func (s *IndexScan) Row() []byte { return s.buf }

// Err returns the error that ended the scan early, if any.
func (s *IndexScan) Err() error {
	if s.err != nil {
		return s.err
	}
	return s.c.Err()
}

// Insert adds a row. Keys holds the row's key for each of the table's indexes.
func (v View) Insert(t *Table, row []byte, keys []Key) (storage.RID, error) {
	tx := v.tx
	if len(row) > MaxRow {
		return storage.RID{}, pgerr.New(pgerr.ProgramLimitExceeded, "row is too big: size %d, maximum size %d", len(row), MaxRow)
	}
	for i, k := range keys {
		if len(k.Bytes)+index.RIDSize > index.MaxEntry {
			return storage.RID{}, pgerr.New(pgerr.ProgramLimitExceeded, "index row size %d exceeds maximum %d for index %q",
				len(k.Bytes), index.MaxEntry-index.RIDSize, t.Indexes[i].Name)
		}
	}
	if err := tx.assignXID(); err != nil {
		return storage.RID{}, err
	}
	b := make([]byte, versionHeader, versionHeader+len(row))
	binary.LittleEndian.PutUint64(b, uint64(tx.xid))
	binary.LittleEndian.PutUint32(b[16:], v.cmd)
	rid, err := t.Heap.Insert(append(b, row...))
	if err != nil {
		return rid, err
	}
	for i, ix := range t.Indexes {
		if err := tx.insertKey(t, ix, keys[i], rid); err != nil {
			return rid, err
		}
	}
	tx.writes.add(t.ID(), t.Indexes, keyBytes(keys))
	return rid, nil
}

var uniqSeed = maphash.MakeSeed()

// insertKey adds an index entry, checking uniqueness first. Two transactions
// that insert the same key go through the check one after the other.
func (tx *Tx) insertKey(t *Table, ix *Index, k Key, rid storage.RID) error {
	entry := index.AppendRID(bytes.Clone(k.Bytes), rid)
	if !ix.Unique || k.HasNull {
		return ix.Tree.Insert(entry, nil)
	}
	mu := &tx.db.uniq[maphash.Bytes(uniqSeed, k.Bytes)%uint64(len(tx.db.uniq))]
	for {
		mu.Lock()
		owner, err := tx.findDuplicate(t, ix, k.Bytes)
		if err == nil && owner == 0 {
			err = ix.Tree.Insert(entry, nil)
		}
		mu.Unlock()
		if err != nil || owner == 0 {
			return err
		}
		if err := tx.waitFor(owner); err != nil {
			return err
		}
	}
}

// findDuplicate looks for a row with the same key that is there no matter how
// recently it was committed. If that depends on a running transaction, it
// returns that transaction's number.
func (tx *Tx) findDuplicate(t *Table, ix *Index, key []byte) (XID, error) {
	db := tx.db
	c := ix.Tree.Scan(index.Range{Lo: key, Hi: index.PrefixEnd(key)}, false)
	for c.Next() {
		_, rid, err := index.SplitRID(c.Key())
		if err != nil {
			return 0, err
		}
		var r version
		err = t.Heap.View(rid, func(b []byte) { r = readVersion(b) })
		if errors.Is(err, storage.ErrNoTuple) {
			continue
		}
		if err != nil {
			return 0, err
		}
		// VACUUM deletes an index entry before it frees the row's place. If the
		// entry is still there now, the version read above belongs to it.
		if _, err := ix.Tree.Get(c.Key(), nil); errors.Is(err, index.ErrNotFound) {
			continue
		} else if err != nil {
			return 0, err
		}
		if r.xmin != tx.xid {
			if db.running(r.xmin) {
				return r.xmin, nil
			}
			if db.StatusOf(r.xmin) != Committed {
				continue
			}
		}
		if r.xmax != 0 {
			if r.xmax == tx.xid {
				continue
			}
			if db.running(r.xmax) {
				return r.xmax, nil
			}
			if db.StatusOf(r.xmax) == Committed {
				// The key is free, but if this transaction still sees the old row it
				// would then see two rows with the same key.
				if !tx.snap.Sees(r.xmax) && (r.xmin == tx.xid || tx.snap.Sees(r.xmin)) {
					return 0, pgerr.New(pgerr.SerializationFailure, "could not serialize access due to concurrent delete").
						WithHint("The transaction might succeed if retried.")
				}
				continue
			}
		}
		return 0, pgerr.New(pgerr.UniqueViolation, "duplicate key value violates unique constraint %q", ix.Name)
	}
	return 0, c.Err()
}

// errBusy means another running transaction has deleted the row version.
type errBusy struct{ xid XID }

func (errBusy) Error() string { return "row is being changed" }

// errOwn means this statement has already deleted the row version.
var errOwn = errors.New("row was already changed by this statement")

// Delete removes a row that the view sees. If a concurrent transaction has
// changed it, Delete waits for that one to end, and fails if it committed. It
// returns false if the same statement has already deleted the row.
func (v View) Delete(t *Table, rid storage.RID, keys []Key) (bool, error) {
	tx := v.tx
	if err := tx.assignXID(); err != nil {
		return false, err
	}
	for {
		err := t.Heap.Alter(rid, func(b []byte) error {
			r := readVersion(b)
			switch {
			case r.xmax == 0:
				return nil
			case r.xmax == tx.xid:
				return errOwn
			}
			switch tx.db.StatusOf(r.xmax) {
			case Aborted:
				return nil
			case Committed:
				return pgerr.New(pgerr.SerializationFailure, "could not serialize access due to concurrent update").
					WithHint("The transaction might succeed if retried.")
			}
			return errBusy{r.xmax}
		}, func(b []byte) {
			binary.LittleEndian.PutUint64(b[8:], uint64(tx.xid))
			binary.LittleEndian.PutUint32(b[20:], v.cmd)
		})
		var busy errBusy
		if errors.As(err, &busy) {
			if !tx.db.running(busy.xid) && tx.db.StatusOf(busy.xid) == Unknown {
				// It was cut off by a crash, so it counts as aborted. Say so, which
				// also spares later readers this detour.
				tx.db.sys.outcomes.set(busy.xid, Aborted)
				continue
			}
			if err := tx.waitFor(busy.xid); err != nil {
				return false, err
			}
			continue
		}
		if err == errOwn {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		tx.writes.add(t.ID(), t.Indexes, keyBytes(keys))
		return true, nil
	}
}

// Update replaces a row that the view sees with a new version. It behaves like
// Delete followed by Insert.
func (v View) Update(t *Table, rid storage.RID, oldKeys []Key, row []byte, keys []Key) (storage.RID, bool, error) {
	ok, err := v.Delete(t, rid, oldKeys)
	if err != nil || !ok {
		return storage.RID{}, ok, err
	}
	rid, err = v.Insert(t, row, keys)
	return rid, true, err
}

// AddIndexEntries fills a new index of a table that the transaction has locked
// exclusively. Every version that some transaction may still see gets an entry.
// Only rows that exist now can be duplicates.
func (v View) AddIndexEntries(t *Table, ix *Index, key func(row []byte) (Key, error)) error {
	tx := v.tx
	if err := tx.assignXID(); err != nil {
		return err
	}
	s := t.Heap.Scan()
	for s.Next() {
		r := readVersion(s.Tuple())
		if r.xmin != tx.xid && tx.db.StatusOf(r.xmin) != Committed {
			continue
		}
		k, err := key(s.Tuple()[versionHeader:])
		if err != nil {
			return err
		}
		if len(k.Bytes)+index.RIDSize > index.MaxEntry {
			return pgerr.New(pgerr.ProgramLimitExceeded, "index row size %d exceeds maximum %d for index %q",
				len(k.Bytes), index.MaxEntry-index.RIDSize, ix.Name)
		}
		dead := r.xmax == tx.xid || r.xmax != 0 && tx.db.StatusOf(r.xmax) == Committed
		if dead {
			k.HasNull = true // skips the check for duplicates
		}
		if err := tx.insertKey(t, ix, k, s.RID()); err != nil {
			if pgerr.CodeOf(err) == pgerr.UniqueViolation {
				return pgerr.New(pgerr.UniqueViolation, "could not create unique index %q", ix.Name)
			}
			return err
		}
	}
	return s.Err()
}

// VacuumStats says what a vacuum did.
type VacuumStats struct {
	Pages, Removed, Kept, Dead int // Dead versions that someone may still see
}

// Vacuum removes row versions that no transaction can see any more. Keys
// returns a row's key for each index. The caller holds the table's shared lock,
// so other transactions can read and write meanwhile.
func (tx *Tx) Vacuum(t *Table, keys func(row []byte) ([]Key, error)) (VacuumStats, error) {
	var st VacuumStats
	if err := tx.lock(lockID{t.ID(), 1}, true); err != nil { // one vacuum per table
		return st, err
	}
	db := tx.db
	horizon := db.horizon()
	pages, err := t.Heap.Pages()
	if err != nil {
		return st, err
	}
	st.Pages = int(pages)
	s := t.Heap.Scan()
	for s.Next() {
		r := readVersion(s.Tuple())
		xminOK := db.StatusOf(r.xmin) == Committed
		gone := r.xmax != 0 && db.StatusOf(r.xmax) == Committed
		switch {
		case !xminOK && !db.running(r.xmin) && db.StatusOf(r.xmin) != Committed:
		case gone && r.xmax < horizon:
		case gone:
			st.Dead++
			continue
		default:
			st.Kept++
			continue
		}
		ks, err := keys(s.Tuple()[versionHeader:])
		if err != nil {
			return st, err
		}
		for i, ix := range t.Indexes {
			err := ix.Tree.Delete(index.AppendRID(bytes.Clone(ks[i].Bytes), s.RID()))
			if err != nil && !errors.Is(err, index.ErrNotFound) {
				return st, err
			}
		}
		if err := t.Heap.Delete(s.RID()); err != nil {
			return st, err
		}
		st.Removed++
	}
	return st, s.Err()
}

// RowVersion is a stored row version, for inspection.
type RowVersion struct {
	RID        storage.RID
	Xmin, Xmax XID
	Row        []byte
	Live       bool // counts for a new transaction
}

// EachVersion calls fn for every stored row version. It is for looking at a
// database, not for queries.
func (db *DB) EachVersion(t *Table, fn func(RowVersion) error) error {
	s := t.Heap.Scan()
	for s.Next() {
		r := readVersion(s.Tuple())
		live := db.StatusOf(r.xmin) == Committed && (r.xmax == 0 || db.StatusOf(r.xmax) != Committed)
		if err := fn(RowVersion{s.RID(), r.xmin, r.xmax, s.Tuple()[versionHeader:], live}); err != nil {
			return err
		}
	}
	return s.Err()
}

// HasEntry reports whether an index has an entry for a key and row address.
func HasEntry(ix *Index, k Key, rid storage.RID) (bool, error) {
	_, err := ix.Tree.Get(index.AppendRID(bytes.Clone(k.Bytes), rid), nil)
	if errors.Is(err, index.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// EachEntry calls fn for every entry of an index.
func EachEntry(ix *Index, fn func(key []byte, rid storage.RID) error) error {
	c := ix.Tree.Scan(index.Range{}, false)
	for c.Next() {
		key, rid, err := index.SplitRID(c.Key())
		if err != nil {
			return err
		}
		if err := fn(key, rid); err != nil {
			return err
		}
	}
	return c.Err()
}

// DescribeVersion returns the header of a stored row version and the rest.
func DescribeVersion(b []byte) (header string, row []byte) {
	if len(b) < versionHeader {
		return "too short", nil
	}
	r := readVersion(b)
	return fmt.Sprintf("xmin=%d cmin=%d xmax=%d cmax=%d", r.xmin, r.cmin, r.xmax, r.cmax), b[versionHeader:]
}
