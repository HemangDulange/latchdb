// Package lab runs the engine on the simulated disk and describes its inner
// state. It is the part of the crash lab web page that is written in Go.
package lab

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/HemangDulange/latchdb/internal/catalog"
	"github.com/HemangDulange/latchdb/internal/engine"
	"github.com/HemangDulange/latchdb/internal/index"
	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/sql"
	"github.com/HemangDulange/latchdb/internal/storage"
	"github.com/HemangDulange/latchdb/internal/txn"
	"github.com/HemangDulange/latchdb/internal/vfs"
	"github.com/HemangDulange/latchdb/internal/wal"
)

const (
	poolPages   = 32 // small, so that eviction can be watched
	maxRows     = 200
	maxRecords  = 160
	maxNodes    = 80
	queryLimit  = 15 * time.Second
	segmentSize = 256 << 10
)

// Sample is what a new lab contains.
const Sample = `CREATE TABLE accounts (id INTEGER PRIMARY KEY, owner TEXT NOT NULL, balance INTEGER NOT NULL);
INSERT INTO accounts VALUES (1, 'Ada', 100), (2, 'Grace', 200), (3, 'Edsger', 80), (4, 'Barbara', 310);
CREATE TABLE doctors (name TEXT PRIMARY KEY, on_call BOOLEAN NOT NULL);
INSERT INTO doctors VALUES ('Amira', true), ('Bruno', true);
CREATE TABLE parcels (code TEXT PRIMARY KEY, weight DOUBLE PRECISION);
INSERT INTO parcels SELECT 'parcel ' || substr((1000000 + g * 7919 % 100003)::text, 2) || ' from the north depot, shelf ' || (g % 40)::text, (g % 90) / 4.0 FROM generate_series(1, 60) g;
ANALYZE`

// Lab is a database on a simulated disk with some sessions.
type Lab struct {
	sim      *vfs.Sim
	e        *engine.Engine
	mu       sync.Mutex // guards sessions
	sessions map[string]*engine.Session
	redone   []wal.Record // what the last recovery replayed
}

// New makes a lab with the sample tables. Everything random follows from the
// seed.
func New(seed uint64) (*Lab, error) {
	l := &Lab{sim: vfs.NewSim(seed)}
	if _, err := l.open(); err != nil {
		return nil, err
	}
	if _, err := l.session("setup").Query(Sample); err != nil {
		return nil, err
	}
	if err := l.e.DB.Checkpoint(); err != nil {
		return nil, err
	}
	// A first small change, so that the log is not empty.
	_, err := l.session("setup").Query("UPDATE accounts SET balance = 250 WHERE id = 2")
	delete(l.sessions, "setup")
	return l, err
}

func (l *Lab) open() (txn.Recovery, error) {
	l.redone = nil
	opts := engine.Options{Options: txn.Options{PoolPages: poolPages, CheckpointBytes: 4 * segmentSize,
		OnRedo: func(r wal.Record) { l.redone = append(l.redone, r) }}}
	opts.Log.SegmentSize = segmentSize
	e, rec, err := engine.Open(l.sim, opts)
	if err == nil {
		l.mu.Lock()
		l.e, l.sessions = e, map[string]*engine.Session{}
		l.mu.Unlock()
	}
	return rec, err
}

func (l *Lab) session(name string) *engine.Session {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.sessions[name]
	if s == nil {
		s = l.e.NewSession()
		s.Profile, s.Label = true, name
		l.sessions[name] = s
	}
	return s
}

// Error is an error as the page shows it.
type Error struct {
	Code, Message, Detail, Hint string
	Position                    int
}

func toError(err error) *Error {
	e := pgerr.From(err)
	return &Error{e.Code, e.Message, e.Detail, e.Hint, e.Position}
}

// Result is the outcome of one statement.
type Result struct {
	Columns []string
	Numeric []bool
	Rows    [][]*string // nil is NULL
	Total   int         // rows there were, which can be more than in Rows
	Tag     string
	Plan    string // JSON, empty if the statement has no plan
	Ms      float64
}

// Reply is the answer to Exec.
type Reply struct {
	Results []Result
	Error   *Error
	Status  string // transaction status: I, T or E
	XID     uint64
}

// Exec runs statements in a session. It may block while another session holds a
// lock, so it must run in its own goroutine.
func (l *Lab) Exec(name, query string) Reply {
	s := l.session(name)
	start := time.Now()
	s.Canceled = func() bool { return time.Since(start) > queryLimit }
	var out Reply
	stmts, err := engine.Parse(query)
	for _, p := range stmts {
		// Like the shell, run each statement as a transaction of its own unless
		// BEGIN says otherwise.
		var r Result
		if r, err = run(s, p); err != nil {
			break
		}
		out.Results = append(out.Results, r)
	}
	if err != nil {
		out.Error = toError(err)
	}
	out.Status = string(s.Status())
	if tx := s.Tx(); tx != nil {
		out.XID = uint64(tx.XID())
	}
	return out
}

func run(s *engine.Session, p *engine.Prepared) (Result, error) {
	var out Result
	start := time.Now()
	r, err := s.Execute(p, nil)
	if err != nil {
		return out, s.Finish(err)
	}
	defer r.Close()
	for _, c := range r.Cols {
		out.Columns = append(out.Columns, c.Name)
		out.Numeric = append(out.Numeric, c.Type.IsNumber())
	}
	for {
		row, err := r.Next()
		if err != nil {
			return out, s.Finish(err)
		}
		if row == nil {
			break
		}
		if out.Total++; out.Total <= maxRows {
			cells := make([]*string, len(row))
			for i, d := range row {
				if !d.IsNull() {
					v := d.String()
					cells[i] = &v
				}
			}
			out.Rows = append(out.Rows, cells)
		}
	}
	out.Tag = r.Tag()
	if out.Plan, err = r.Plan(); err != nil {
		return out, s.Finish(err)
	}
	err = s.Finish(nil)
	out.Ms = float64(time.Since(start).Microseconds()) / 1000
	return out, err
}

// Change is one page in a log record.
type Change struct {
	Page  string // "file/page"
	Of    string // the table or index
	Full  bool
	Bytes int
}

// Record is a log record.
type Record struct {
	LSN     uint64
	Size    int
	Kind    string
	XID     uint64 // of commits and aborts
	Durable bool
	Changes []Change
}

// Frame is a slot of the buffer pool.
type Frame struct {
	Page, Of, Type string
	Used, Dirty    bool
	Recent         bool
}

// Node is a page of an index.
type Node struct {
	Page     uint32
	Level    int
	Keys     int
	Used     int
	First    string
	Children []uint32
}

// Index is an index with its pages.
type Index struct {
	Name, Table string
	Entries     int
	Height      int
	Nodes       []Node
	More        int // pages left out
	Splits      int64
}

// State is everything the page shows besides query results.
type State struct {
	Log         []Record
	LogEnd      uint64
	Durable     uint64
	Redo        uint64
	Frames      []Frame
	Indexes     []Index
	Evictions   int64
	DiskWrites  int
	DiskSyncs   int
	Checkpoints int64
	Open        []OpenTx
}

// OpenTx is a transaction in progress.
type OpenTx struct {
	Session string
	XID     uint64
	Waiting bool
}

// names maps files to the tables and indexes in them.
func (l *Lab) names() (map[storage.FileID]string, *catalog.Catalog, error) {
	cat, err := l.e.Catalog()
	if err != nil {
		return nil, nil, err
	}
	out := map[storage.FileID]string{txn.SystemFile: "commit log"}
	for _, t := range cat.Tables {
		out[t.File] = t.Name
	}
	for _, ix := range cat.Indexes {
		out[ix.File] = ix.Name
	}
	return out, cat, nil
}

func describe(r wal.Record, names map[storage.FileID]string, durable bool) Record {
	out := Record{LSN: r.Start, Size: int(r.End - r.Start), Kind: r.Kind.String(), Durable: durable}
	if r.Kind == wal.KindCommit || r.Kind == wal.KindAbort {
		if x, _, err := txn.DecodeCommit(r.Info); err == nil {
			out.XID = uint64(x)
		}
	}
	for _, c := range r.Changes {
		of := names[c.ID.File]
		if of == "" {
			of = storage.FileName(c.ID.File)
		}
		out.Changes = append(out.Changes, Change{c.ID.String(), of, c.Full, c.Size()})
	}
	return out
}

// records returns the end of the log, including what is only in memory.
func (l *Lab) records() ([]wal.Record, uint64, error) {
	opts := wal.Options{SegmentSize: segmentSize}
	from, err := wal.FirstRecord(l.sim, opts)
	if err != nil {
		return nil, 0, err
	}
	r, err := wal.NewReader(l.sim, opts, from)
	if err != nil {
		return nil, 0, err
	}
	var out []wal.Record
	for r.Next() {
		out = append(out, r.Record())
	}
	if r.Err() != nil {
		return nil, 0, r.Err()
	}
	pending, err := l.e.DB.Log.Pending()
	if err != nil {
		return nil, 0, err
	}
	for _, p := range pending {
		if p.Start >= r.Pos() {
			out = append(out, p)
		}
	}
	return out, l.e.DB.Log.Durable(), nil
}

// State describes the database.
func (l *Lab) State() (State, error) {
	var st State
	names, cat, err := l.names()
	if err != nil {
		return st, err
	}
	recs, durable, err := l.records()
	if err != nil {
		return st, err
	}
	// What lies before the redo point is no longer needed.
	for len(recs) > 0 && recs[0].Start < l.e.DB.Log.Redo() {
		recs = recs[1:]
	}
	if len(recs) > maxRecords {
		recs = recs[len(recs)-maxRecords:]
	}
	for _, r := range recs {
		st.Log = append(st.Log, describe(r, names, r.End <= durable))
	}
	db := l.e.DB
	st.LogEnd, st.Durable, st.Redo = db.Log.End(), durable, db.Log.Redo()
	st.Checkpoints = db.Checkpoints()
	for _, f := range db.Pool.Frames() {
		of := names[f.ID.File]
		if !f.Used {
			st.Frames = append(st.Frames, Frame{})
			continue
		}
		st.Frames = append(st.Frames, Frame{Page: f.ID.String(), Of: of, Type: f.Type.String(), Used: true, Dirty: f.Dirty, Recent: f.Recent})
	}
	st.Evictions = db.Pool.Stats().Evictions
	disk := l.sim.Stats()
	st.DiskWrites, st.DiskSyncs = disk.Writes, disk.Syncs
	var order []string
	for n, ix := range cat.Indexes {
		if !ix.Table.System {
			order = append(order, n)
		}
	}
	sort.Strings(order)
	for _, n := range order {
		d, err := describeIndex(cat.Indexes[n])
		if err != nil {
			return st, err
		}
		st.Indexes = append(st.Indexes, d)
	}
	for _, tx := range db.Transactions() {
		st.Open = append(st.Open, OpenTx{Session: tx.Label, XID: uint64(tx.XID), Waiting: tx.Waiting})
	}
	sort.Slice(st.Open, func(i, j int) bool { return st.Open[i].Session < st.Open[j].Session })
	return st, nil
}

func describeIndex(ix *catalog.Index) (Index, error) {
	out := Index{Name: ix.Name, Table: ix.Table.Name}
	info, err := ix.Store.Tree.CheckNodes()
	if err != nil {
		return out, err
	}
	out.Entries, out.Height = info.Entries, info.Height
	nodes, err := ix.Store.Tree.Nodes(maxNodes)
	if err != nil {
		return out, err
	}
	out.More = info.Inner + info.Leaves - len(nodes)
	for _, n := range nodes {
		d := Node{Page: uint32(n.Page), Level: n.Level, Keys: n.Keys, Used: n.Used, First: keyText(ix, n.First)}
		for _, c := range n.Children {
			d.Children = append(d.Children, uint32(c))
		}
		out.Nodes = append(out.Nodes, d)
	}
	return out, nil
}

// keyText decodes an index key. Separators in inner pages can be cut off in the
// middle of a value; then the part that is there is shown.
func keyText(ix *catalog.Index, key []byte) string {
	if len(key) == 0 {
		return ""
	}
	d := index.NewDecoder(key)
	var parts []string
	for _, c := range ix.Columns {
		null, err := d.Null(c.Desc)
		if err != nil {
			break
		}
		var v sql.Datum
		switch t := ix.Table.Columns[c.Pos].Type; {
		case null:
		case t == sql.Text:
			rest := d.Rest()
			var s string
			if s, err = d.Text(c.Desc); err != nil {
				s, err = strings.ToValidUTF8(string(rest), "")+"…", nil
			}
			v = sql.NewText(s)
		case t == sql.Float8:
			var f float64
			f, err = d.Float(c.Desc)
			v = sql.NewFloat(f)
		case t == sql.Bool:
			var b bool
			b, err = d.Bool(c.Desc)
			v = sql.NewBool(b)
		default:
			var i int64
			i, err = d.Int(c.Desc)
			v = sql.NewInt(t, i)
		}
		if err != nil {
			break
		}
		parts = append(parts, v.String())
	}
	if len(parts) == 0 {
		return "…"
	}
	return strings.Join(parts, ", ")
}

// Fate is what became of a row in a crash.
type Fate struct {
	Table   string
	Row     string
	Outcome string // "kept", "lost" or "restored"
	XID     uint64
	Why     string
}

// CrashReport describes a power failure and the recovery after it.
type CrashReport struct {
	// What the disk did with writes that had not been synced.
	Kept, Torn, Lost int
	Reordered        bool
	LogEnd           uint64 // end of the log in memory when the power failed
	LogFound         uint64 // end of the log found on disk
	Redo             uint64
	Replayed         []Record
	LostRecords      []Record
	OpenTx           []OpenTx
	Committed        []uint64 // transactions whose commit record was replayed
	Fates            []Fate
	Ms               float64
}

// version is a row version as it was before the crash.
type version struct {
	table      string
	row        string
	rid        storage.RID
	xmin, xmax uint64
	live       bool // visible to a new transaction before the crash
}

func (l *Lab) versions() ([]version, map[string]bool, error) {
	_, cat, err := l.names()
	if err != nil {
		return nil, nil, err
	}
	var names []string
	for n, t := range cat.Tables {
		if !t.System {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	var out []version
	present := map[string]bool{}
	for _, n := range names {
		t := cat.Tables[n]
		row := make([]sql.Datum, len(t.Columns))
		err := l.e.DB.EachVersion(t.Store, func(v txn.RowVersion) error {
			if err := t.DecodeRow(v.Row, row, nil); err != nil {
				return err
			}
			var cells []string
			for _, d := range row {
				cells = append(cells, d.String())
			}
			out = append(out, version{n, strings.Join(cells, ", "), v.RID, uint64(v.Xmin), uint64(v.Xmax), v.Live})
			present[fmt.Sprint(n, v.RID, v.Xmin)] = true
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
	}
	return out, present, nil
}

// PullPlug cuts the power, restarts the disk and recovers the database. All
// sessions end.
func (l *Lab) PullPlug() (CrashReport, error) {
	var rep CrashReport
	before, _, err := l.versions()
	if err != nil {
		return rep, err
	}
	st, err := l.State()
	if err != nil {
		return rep, err
	}
	names, _, err := l.names()
	if err != nil {
		return rep, err
	}
	recs, _, err := l.records()
	if err != nil {
		return rep, err
	}
	open := map[uint64]string{}
	rep.OpenTx = st.Open
	for _, o := range st.Open {
		if o.XID != 0 {
			open[o.XID] = o.Session
		}
	}
	rep.LogEnd = st.LogEnd

	l.sim.Crash()
	l.e.DB.Log.Stop(vfs.ErrCrashed) // wakes sessions that wait for a lock
	l.e.DB.WakeWaiters()
	disk := l.sim.Restart()
	rep.Kept, rep.Torn, rep.Lost, rep.Reordered = disk.Kept, disk.Torn, disk.Lost, disk.Reordered
	start := time.Now()
	rec, err := l.open()
	if err != nil {
		return rep, fmt.Errorf("recovery: %w", err)
	}
	rep.Ms = float64(time.Since(start).Microseconds()) / 1000
	rep.Redo, rep.LogFound = rec.Redo, rec.End
	for _, r := range l.redone {
		rep.Replayed = append(rep.Replayed, describe(r, names, true))
	}
	for _, r := range recs {
		if r.Start >= rec.End {
			rep.LostRecords = append(rep.LostRecords, describe(r, names, false))
		}
	}
	for _, x := range rec.Commits {
		rep.Committed = append(rep.Committed, uint64(x))
	}

	after, present, err := l.versions()
	if err != nil {
		return rep, err
	}
	live := map[string]bool{}
	for _, v := range after {
		if v.live {
			live[fmt.Sprint(v.table, v.rid, v.xmin)] = true
		}
	}
	for _, v := range before {
		key := fmt.Sprint(v.table, v.rid, v.xmin)
		f := Fate{Table: v.table, Row: v.row, XID: v.xmin}
		session, wasOpen := open[v.xmin]
		deleter, deleting := open[v.xmax]
		switch {
		case wasOpen && live[key]:
			return rep, errors.New("a row of an unfinished transaction survived")
		case wasOpen:
			f.Outcome = "lost"
			f.Why = fmt.Sprintf("Transaction %d in session %s had not committed, so there is no commit record. ", v.xmin, session)
			if present[key] {
				f.Why += "The row did reach the disk, but nobody will ever see it."
			} else {
				f.Why += "The row never reached the disk."
			}
		case v.live && !live[key]:
			return rep, errors.New("a committed row was lost")
		case v.live && deleting:
			f.Outcome, f.XID = "restored", v.xmax
			f.Why = fmt.Sprintf("Transaction %d in session %s had replaced or deleted this row but had not committed, so the old row still counts.", v.xmax, deleter)
		case v.live:
			f.Outcome = "kept"
			f.Why = fmt.Sprintf("Transaction %d committed, and its commit record was synced to disk before the client heard of it.", v.xmin)
		default:
			continue // an old version that was already dead
		}
		rep.Fates = append(rep.Fates, f)
	}
	rank := map[string]int{"lost": 0, "restored": 1, "kept": 2}
	sort.SliceStable(rep.Fates, func(i, j int) bool { return rank[rep.Fates[i].Outcome] < rank[rep.Fates[j].Outcome] })
	return rep, nil
}
