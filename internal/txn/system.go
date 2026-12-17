package txn

import (
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/HemangDulange/latchdb/internal/storage"
	"github.com/HemangDulange/latchdb/internal/wal"
)

// XID numbers transactions that write. Numbers are never reused, and with 64
// bits they do not run out.
type XID uint64

// Status is the outcome of a transaction as recorded in the commit log.
type Status uint8

// The outcomes. A transaction without an entry is in progress or, if the
// database was restarted since, aborted.
const (
	Unknown Status = iota
	Committed
	Aborted
)

// Page 0 of the system file holds counters. The pages after it are the commit
// log: two bits per transaction.
const (
	systemMagic = 0x4c444231 // "1BDL"

	sysMagic    = 0 // words of page 0
	sysFile     = 1 // next file number
	sysXID      = 2 // transaction numbers below this may have been used (two words)
	sysLogEnd   = 4 // pages in the file
	xidsPerPage = storage.Usable * 4
	// xidReserve is how many transaction numbers are set aside with one log
	// record. After a crash the unused ones are skipped.
	xidReserve = 1024
)

type sysState struct {
	next     XID // next transaction number, guarded by DB.mu
	reserved XID // numbers below this are set aside
	outcomes outcomes
}

// outcomes is a copy of the commit log in memory, as nearly every row that is
// read needs a lookup.
type outcomes struct {
	grow  sync.Mutex
	pages atomic.Pointer[[]*outcomePage]
}

type outcomePage [storage.Usable / 4]atomic.Uint32

func (o *outcomes) place(x XID) (word *atomic.Uint32, shift uint) {
	n, i := uint64(x)/uint64(xidsPerPage), uint64(x)%uint64(xidsPerPage)
	pages := o.pages.Load()
	if pages == nil || n >= uint64(len(*pages)) {
		return nil, 0
	}
	return &(*pages)[n][i/16], uint(i%16) * 2
}

func (o *outcomes) get(x XID) Status {
	w, shift := o.place(x)
	if w == nil {
		return Unknown
	}
	return Status(w.Load() >> shift & 3)
}

func (o *outcomes) set(x XID, st Status) {
	w, shift := o.place(x)
	w.Or(uint32(st) << shift)
}

func (o *outcomes) add(p *outcomePage) {
	o.grow.Lock()
	defer o.grow.Unlock()
	var next []*outcomePage
	if old := o.pages.Load(); old != nil {
		next = append(next, *old...)
	}
	next = append(next, p)
	o.pages.Store(&next)
}

func sysPage(n storage.PageNo) storage.PageID { return storage.PageID{File: SystemFile, No: n} }

func xidPlace(x XID) (page storage.PageNo, at int, shift uint) {
	i := int(uint64(x) % uint64(xidsPerPage))
	return storage.PageNo(uint64(x)/uint64(xidsPerPage)) + 1, storage.HeaderSize + i/4, uint(i%4) * 2
}

func (db *DB) createSystem() error {
	if err := db.Store.Create(SystemFile); err != nil {
		return err
	}
	b := db.Pool.NewBatch()
	defer b.Abort()
	f, err := b.New(sysPage(0))
	if err != nil {
		return err
	}
	p := b.Modify(f)
	p.Init(storage.PageSystem)
	p.SetWord(sysMagic, systemMagic)
	p.SetWord(sysFile, uint32(FirstUserFile))
	p.SetWord(sysXID, 1)
	p.SetWord(sysLogEnd, 1)
	if err := b.Commit(); err != nil {
		return err
	}
	db.sys.next, db.sys.reserved = 1, 1
	return nil
}

func (db *DB) openSystem() error {
	f, err := db.Pool.RLatch(sysPage(0))
	if err != nil {
		return err
	}
	defer db.Pool.RUnlatch(f)
	p := f.Page()
	if p.Type() != storage.PageSystem || p.Word(sysMagic) != systemMagic {
		return fmt.Errorf("file %d is not a system file", SystemFile)
	}
	x := XID(p.Word(sysXID)) | XID(p.Word(sysXID+1))<<32
	db.sys.next, db.sys.reserved = x, x
	for n := storage.PageNo(1); n < storage.PageNo(p.Word(sysLogEnd)); n++ {
		c, err := db.Pool.RLatch(sysPage(n))
		if err != nil {
			return err
		}
		o := new(outcomePage)
		for i := range o {
			o[i].Store(c.Page().Word(i))
		}
		db.Pool.RUnlatch(c)
		db.sys.outcomes.add(o)
	}
	return nil
}

// NewFileID returns an unused file number. Numbers are never used twice, so log
// records of a dropped table cannot be mistaken for those of a newer one.
func (db *DB) NewFileID() (storage.FileID, error) {
	b := db.Pool.NewBatch()
	defer b.Abort()
	f, err := b.Latch(sysPage(0))
	if err != nil {
		return 0, err
	}
	p := b.Modify(f)
	id := p.Word(sysFile)
	p.SetWord(sysFile, id+1)
	return storage.FileID(id), b.Commit()
}

// newXID returns the next transaction number. DB.mu is held.
func (db *DB) newXID() (XID, error) {
	if db.sys.next == db.sys.reserved {
		if err := db.reserveXIDs(db.sys.reserved + xidReserve); err != nil {
			return 0, err
		}
	}
	x := db.sys.next
	db.sys.next++
	return x, nil
}

// reserveXIDs logs that numbers below end may be in use and makes room for them
// in the commit log.
func (db *DB) reserveXIDs(end XID) error {
	b := db.Pool.NewBatch()
	defer b.Abort()
	f, err := b.Latch(sysPage(0))
	if err != nil {
		return err
	}
	have := storage.PageNo(f.Page().Word(sysLogEnd))
	last, _, _ := xidPlace(end - 1)
	var fresh []*storage.Frame
	for n := have; n <= last; n++ {
		c, err := b.New(sysPage(n))
		if err != nil {
			return err
		}
		fresh = append(fresh, c)
	}
	for _, c := range fresh {
		b.Modify(c).Init(storage.PageCommitLog)
	}
	p := b.Modify(f)
	p.SetWord(sysXID, uint32(end))
	p.SetWord(sysXID+1, uint32(end>>32))
	p.SetWord(sysLogEnd, max(uint32(have), uint32(last)+1))
	if err := b.Commit(); err != nil {
		return err
	}
	for range fresh {
		db.sys.outcomes.add(new(outcomePage))
	}
	db.sys.reserved = end
	return nil
}

// StatusOf returns the outcome of a transaction, or Unknown if it has none yet
// or was cut off by a crash.
func (db *DB) StatusOf(x XID) Status { return db.sys.outcomes.get(x) }

// logOutcome writes the outcome of a transaction to the commit log as a single
// log record and returns the record's LSN. It does not flush the log.
func (db *DB) logOutcome(x XID, st Status, drops []storage.FileID) (wal.LSN, error) {
	n, at, shift := xidPlace(x)
	b := db.Pool.NewBatch()
	defer b.Abort()
	f, err := b.Latch(sysPage(n))
	if err != nil {
		return 0, err
	}
	b.Modify(f)[at] |= byte(st) << shift
	kind := wal.KindAbort
	if st == Committed {
		kind = wal.KindCommit
	}
	return b.CommitRecord(uint8(kind), encodeCommit(x, drops))
}
