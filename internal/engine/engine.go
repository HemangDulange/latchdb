// Package engine is the database as a client sees it: sessions that run SQL.
package engine

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/HemangDulange/latchdb/internal/catalog"
	"github.com/HemangDulange/latchdb/internal/exec"
	"github.com/HemangDulange/latchdb/internal/plan"
	"github.com/HemangDulange/latchdb/internal/txn"
	"github.com/HemangDulange/latchdb/internal/vfs"
)

// Options configure an engine.
type Options struct {
	txn.Options
	Plan plan.Options
	// Clock returns the current time in microseconds since 1970; nil means the
	// system clock.
	Clock func() int64
}

// Engine is an open database.
type Engine struct {
	DB    *txn.DB
	opts  Options
	cat   atomic.Pointer[catalog.Catalog]
	load  sync.Mutex
	plans atomic.Pointer[plan.Options]
	temp  *exec.Temp
	// changes counts rows written to each table since its last vacuum.
	changes sync.Map // storage.FileID to *atomic.Int64
	// onPlan, if set, sees every plan before it runs; for tests.
	onPlan func(*plan.Plan)
}

// Open opens the database in a directory, creating or recovering it as needed.
func Open(fsys vfs.FS, opts Options) (*Engine, txn.Recovery, error) {
	opts.Init = catalog.Bootstrap
	if opts.Clock == nil {
		opts.Clock = func() int64 { return time.Now().UnixMicro() }
	}
	db, rec, err := txn.Open(fsys, opts.Options)
	if err != nil {
		return nil, rec, err
	}
	e := &Engine{DB: db, opts: opts}
	e.plans.Store(&opts.Plan)
	cat, err := e.Catalog()
	if err == nil {
		e.temp, err = exec.NewTemp(fsys)
	}
	if err == nil {
		_, err = cat.RemoveOrphans(db)
	}
	if err != nil {
		_ = db.Log.Close()
		_ = db.Store.Close()
		return nil, rec, err
	}
	return e, rec, nil
}

// SetPlanOptions changes how later statements are planned.
func (e *Engine) SetPlanOptions(o plan.Options) { e.plans.Store(&o) }

// Catalog returns the committed table definitions.
func (e *Engine) Catalog() (*catalog.Catalog, error) {
	if c := e.cat.Load(); c != nil && c.Epoch == e.DB.Epoch() {
		return c, nil
	}
	e.load.Lock()
	defer e.load.Unlock()
	// The epoch is read first. If definitions change while they are being read,
	// the result counts as outdated and is read again next time.
	epoch := e.DB.Epoch()
	if c := e.cat.Load(); c != nil && c.Epoch == epoch {
		return c, nil
	}
	tx := e.DB.Begin(txn.SnapshotIsolation)
	defer tx.Rollback()
	c, err := catalog.Load(tx.View())
	if err != nil {
		return nil, err
	}
	c.Epoch = epoch
	e.cat.Store(c)
	return c, nil
}

// Close takes a checkpoint and closes the database. All sessions must have
// ended.
func (e *Engine) Close() error { return e.DB.Close() }
