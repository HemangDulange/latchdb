// Package txn ties storage and log together: it opens a database, recovers it
// after a crash, takes checkpoints and runs transactions.
package txn

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/HemangDulange/latchdb/internal/storage"
	"github.com/HemangDulange/latchdb/internal/vfs"
	"github.com/HemangDulange/latchdb/internal/wal"
)

// Options configure a database.
type Options struct {
	PoolPages       int   // size of the buffer pool; 0 means 4096 pages (32 MB)
	CheckpointBytes int64 // log written between checkpoints; 0 means 64 MB, negative never
	Background      bool  // checkpoint in a separate goroutine instead of in a commit
	Log             wal.Options
	// Init, if set, fills a new database. A crash before it is done leaves no
	// database behind, so it is all or nothing.
	Init func(*DB) error
	// OnRedo, if set, is called for each record that recovery replays.
	OnRedo func(wal.Record)
}

// SystemFile holds the counters and the commit log. FirstUserFile is the first
// number given to tables and indexes.
const (
	SystemFile    storage.FileID = 1
	FirstUserFile storage.FileID = 16
)

// DB is an open database.
type DB struct {
	fs    vfs.FS
	opts  Options
	Store *storage.Store
	Pool  *storage.Pool
	Log   *wal.Log

	ckpt        sync.Mutex // held during a checkpoint
	ctl         wal.Control
	checkpoints atomic.Int64
	background  sync.WaitGroup

	sys sysState
	manager
}

// Recovery describes what happened when a database was opened.
type Recovery struct {
	Created  bool
	Redo     wal.LSN // where redo started
	End      wal.LSN // where the log ended
	Records  int
	Pages    int // page changes applied
	Commits  []XID
	Duration time.Duration
}

// Open opens the database in a directory, creating or recovering it as needed.
func Open(fsys vfs.FS, opts Options) (*DB, Recovery, error) {
	start := time.Now()
	if opts.PoolPages == 0 {
		opts.PoolPages = 4096
	}
	if opts.CheckpointBytes == 0 {
		opts.CheckpointBytes = 64 << 20
	}
	db := &DB{fs: fsys, opts: opts}
	db.manager.init()
	db.Store = storage.NewStore(fsys)
	db.Pool = storage.NewPool(db.Store, opts.PoolPages)
	ctl, err := wal.ReadControl(fsys)
	var rec Recovery
	switch {
	case errors.Is(err, wal.ErrNoControl):
		rec.Created = true
		err = db.create()
	case err == nil:
		db.ctl = ctl
		db.opts.Log.SegmentSize = ctl.SegmentSize
		rec, err = db.recover()
	}
	if err != nil {
		_ = db.Store.Close()
		return nil, rec, err
	}
	rec.Duration = time.Since(start)
	return db, rec, nil
}

// connect makes the pool obey and write the log.
func (db *DB) connect() {
	db.Pool.SetBeforeWrite(db.Log.Flush)
}

// create makes a new database. The control file is written last, so a crash
// before that leaves a directory that the next attempt starts over with.
func (db *DB) create() error {
	names, err := db.fs.List()
	if err != nil {
		return err
	}
	for _, n := range names {
		if n == wal.ControlName || strings.HasPrefix(n, "wal-") || strings.HasPrefix(n, "rel-") {
			if err := db.fs.Remove(n); err != nil {
				return err
			}
		}
	}
	if err := db.fs.SyncDir(); err != nil {
		return err
	}
	if db.Log, err = wal.Create(db.fs, db.opts.Log); err != nil {
		return err
	}
	if db.opts.Log.SegmentSize == 0 {
		db.opts.Log.SegmentSize = wal.DefaultSegmentSize
	}
	db.ctl.SegmentSize = db.opts.Log.SegmentSize
	db.connect()
	db.Pool.SetLogger(db.Log)
	if err := db.createSystem(); err != nil {
		return err
	}
	if db.opts.Init != nil {
		if err := db.opts.Init(db); err != nil {
			return err
		}
	}
	return db.Checkpoint()
}

// recover brings the data files to the state at the end of the log. It ends
// with a checkpoint. If it is interrupted, the control file still points to the
// old redo point and the next attempt repeats everything.
func (db *DB) recover() (Recovery, error) {
	rec := Recovery{Redo: db.ctl.Redo}
	end, err := wal.FindEnd(db.fs, db.opts.Log, db.ctl.Redo)
	if err != nil {
		return rec, err
	}
	rec.End = end
	if db.Log, err = wal.Resume(db.fs, db.opts.Log, db.ctl.Redo, end); err != nil {
		return rec, err
	}
	db.connect()
	err = wal.Redo(db.fs, db.opts.Log, db.ctl.Redo, db.Pool, func(r wal.Record) error {
		if r.Kind == wal.KindCheckpoint { // the only record after a clean shutdown
			return nil
		}
		rec.Records++
		rec.Pages += len(r.Changes)
		if db.opts.OnRedo != nil {
			db.opts.OnRedo(r)
		}
		if r.Kind != wal.KindCommit {
			return nil
		}
		xid, drops, err := DecodeCommit(r.Info)
		if err != nil {
			return err
		}
		rec.Commits = append(rec.Commits, xid)
		for _, f := range drops {
			if err := db.dropFile(f); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return rec, fmt.Errorf("recovery: %w", err)
	}
	db.Pool.SetLogger(db.Log)
	if err := db.openSystem(); err != nil {
		return rec, fmt.Errorf("recovery: %w", err)
	}
	return rec, db.Checkpoint()
}

func (db *DB) dropFile(f storage.FileID) error {
	if err := db.Pool.DropFile(f); err != nil {
		return err
	}
	return db.Store.Drop(f)
}

// Checkpoint writes all changed pages to the data files and moves the redo
// point forward. Other work goes on meanwhile. A failed checkpoint stops the
// database: the operating system may have dropped writes that it had accepted.
func (db *DB) Checkpoint() error {
	db.ckpt.Lock()
	defer db.ckpt.Unlock()
	return db.checkpoint()
}

func (db *DB) checkpoint() error {
	if err := db.tryCheckpoint(); err != nil {
		return db.Log.Stop(err)
	}
	return nil
}

func (db *DB) tryCheckpoint() error {
	redo, err := db.Log.BeginCheckpoint()
	if err != nil {
		return err
	}
	if err := db.Pool.FlushAll(); err != nil {
		return err
	}
	if err := db.Store.Sync(); err != nil {
		return err
	}
	if err := db.Log.EndCheckpoint(redo); err != nil {
		return err
	}
	ctl := db.ctl
	ctl.Seq++
	ctl.Redo = redo
	if err := wal.WriteControl(db.fs, ctl); err != nil {
		return err
	}
	db.ctl = ctl
	db.checkpoints.Add(1)
	return db.Log.RemoveBefore(redo)
}

// Checkpoints returns the number of checkpoints since the database was opened.
func (db *DB) Checkpoints() int64 { return db.checkpoints.Load() }

// maybeCheckpoint takes a checkpoint if enough log has piled up.
func (db *DB) maybeCheckpoint() error {
	if db.opts.CheckpointBytes < 0 || int64(db.Log.End()-db.Log.Redo()) < db.opts.CheckpointBytes {
		return nil
	}
	if !db.ckpt.TryLock() {
		return nil
	}
	if !db.opts.Background {
		defer db.ckpt.Unlock()
		return db.checkpoint()
	}
	db.background.Add(1)
	go func() {
		defer db.background.Done()
		defer db.ckpt.Unlock()
		// A failure has stopped the database, which the next commit reports.
		_ = db.checkpoint()
	}()
	return nil
}

// Err returns the error that stopped the database, if any.
func (db *DB) Err() error {
	if err := db.Log.Err(); err != nil {
		return err
	}
	return db.Store.Err()
}

// Close takes a checkpoint and closes all files. If the database has stopped
// because of an error, it only closes them.
func (db *DB) Close() error {
	db.background.Wait()
	err := db.Err()
	if err == nil {
		err = db.Checkpoint()
	}
	if cerr := db.Log.Close(); err == nil {
		err = cerr
	}
	if cerr := db.Store.Close(); err == nil {
		err = cerr
	}
	return err
}

// encodeCommit describes the end of a transaction: its number and the files to
// delete.
func encodeCommit(xid XID, drops []storage.FileID) []byte {
	b := binary.LittleEndian.AppendUint64(nil, uint64(xid))
	for _, f := range drops {
		b = binary.LittleEndian.AppendUint32(b, uint32(f))
	}
	return b
}

// DecodeCommit reads the description of a commit or abort record.
func DecodeCommit(b []byte) (XID, []storage.FileID, error) {
	if len(b) < 8 || len(b)%4 != 0 {
		return 0, nil, fmt.Errorf("commit record: %w", wal.ErrDamaged)
	}
	var drops []storage.FileID
	for rest := b[8:]; len(rest) > 0; rest = rest[4:] {
		drops = append(drops, storage.FileID(binary.LittleEndian.Uint32(rest)))
	}
	return XID(binary.LittleEndian.Uint64(b)), drops, nil
}
