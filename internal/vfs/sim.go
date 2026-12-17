package vfs

import (
	"fmt"
	"io"
	"math/rand/v2"
	"sort"
	"sync"
)

// SectorSize is the unit the simulated disk writes atomically. A larger write
// can be torn at any sector boundary.
const SectorSize = 512

// Sim is a seeded simulated disk held in memory.
//
// It keeps two copies of each file: what the program sees, and what is safely
// on the platter. Writes go to the first copy and to a list of pending
// operations; Sync moves that list to the platter. When the power fails, each
// pending operation may be kept, lost or torn at a sector boundary, and the
// kept ones may land in any order. All choices come from the seed, so a
// single-threaded run with the same seed always fails in the same way.
type Sim struct {
	mu  sync.Mutex
	rng *rand.Rand

	names   map[string]*inode // what the program sees
	durable map[string]*inode // what survives a crash
	nameLog []nameOp          // name changes since the last SyncDir, in order
	inodes  int               // number of inodes ever created

	epoch      int // increases at every restart, which invalidates old handles
	crashed    bool
	ops        int // operations that change the disk, since the last restart
	crashAt    int
	syncs      int
	failSyncAt int
	readFail   float64
	stats      SimStats
}

// SimStats counts the work done by a simulated disk over its whole life.
type SimStats struct {
	Reads, Writes, Syncs, Crashes int
	BytesWritten                  int64
}

// CrashReport says what happened to unsynced operations in a power failure.
type CrashReport struct {
	Kept, Torn, Lost     int // writes and truncates
	NamesKept, NamesLost int // creates, removes and renames
	Reordered            bool
}

type inode struct {
	id      int
	live    []byte
	disk    []byte
	pending []diskOp
	open    int // handles opened since the last restart and not closed
}

// diskOp is a write of data at off or, if truncate is set, a resize to off.
type diskOp struct {
	truncate bool
	off      int64
	data     []byte
}

// nameOp points name at node, or removes it if node is nil. A rename is
// recorded as a single operation with a second name to remove.
type nameOp struct {
	name   string
	node   *inode
	remove string
}

// NewSim returns an empty simulated disk.
func NewSim(seed uint64) *Sim {
	return &Sim{
		rng:     rand.New(rand.NewPCG(seed, 0x6c617463686462)),
		names:   map[string]*inode{},
		durable: map[string]*inode{},
	}
}

// CrashAtOp makes the power fail during the nth disk-changing operation from
// now (1 is the next one). Writes, truncates, syncs, creates, removes, renames
// and directory syncs all count. Zero cancels a planned crash.
func (s *Sim) CrashAtOp(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n <= 0 {
		s.crashAt = 0
		return
	}
	s.crashAt = s.ops + n
}

// FailSync makes the nth file sync from now return an error. As on a real
// operating system, some of the pending writes are then lost for good even
// though the program still sees them, and a later sync does not bring them
// back.
func (s *Sim) FailSync(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failSyncAt = s.syncs + n
}

// FailReads makes each read fail with the given probability.
func (s *Sim) FailReads(p float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readFail = p
}

// Ops returns the number of disk-changing operations since the last restart.
func (s *Sim) Ops() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ops
}

// Stats returns lifetime counters.
func (s *Sim) Stats() SimStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}

// Crash cuts the power now. Every operation fails until Restart.
func (s *Sim) Crash() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.crashed = true
}

// Crashed reports whether the power is out.
func (s *Sim) Crashed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.crashed
}

// Restart brings the disk back with only what reached the platter. If the disk
// was not crashed, Restart behaves like a power failure at this moment. Files
// opened earlier stay unusable.
func (s *Sim) Restart() CrashReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rep CrashReport

	// Name changes are journaled by real file systems, so a prefix of them
	// survives.
	keep := s.rng.IntN(len(s.nameLog) + 1)
	for _, op := range s.nameLog[:keep] {
		op.apply(s.durable)
	}
	rep.NamesKept, rep.NamesLost = keep, len(s.nameLog)-keep
	s.nameLog = nil

	// Every file is settled in creation order, including ones that lose their
	// name, so that the random choices do not depend on map order.
	seen := map[int]*inode{}
	for _, m := range []map[string]*inode{s.names, s.durable} {
		for _, n := range m {
			seen[n.id] = n
		}
	}
	ids := make([]int, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	for _, id := range ids {
		n := seen[id]
		n.settle(s.rng, &rep)
		n.live = append([]byte(nil), n.disk...)
		n.open = 0
	}

	s.names = make(map[string]*inode, len(s.durable))
	for name, n := range s.durable {
		s.names[name] = n
	}
	s.epoch++
	s.crashed = false
	s.ops, s.crashAt = 0, 0
	s.syncs, s.failSyncAt = 0, 0
	s.stats.Crashes++
	return rep
}

func (op nameOp) apply(m map[string]*inode) {
	if op.remove != "" {
		delete(m, op.remove)
	}
	if op.node == nil {
		delete(m, op.name)
	} else {
		m[op.name] = op.node
	}
}

// settle decides the fate of each pending operation and applies the survivors.
func (n *inode) settle(rng *rand.Rand, rep *CrashReport) {
	if len(n.pending) == 0 {
		return
	}
	// The odds differ from crash to crash, so that runs where nearly everything
	// or nearly nothing survives are both common.
	var pKeep, pTear float64
	switch rng.IntN(5) {
	case 0:
		pKeep, pTear = 0, 0
	case 1:
		pKeep, pTear = 1, 0
	case 2:
		pKeep, pTear = 0.9, 0.5
	default:
		pKeep, pTear = rng.Float64(), rng.Float64()
	}
	var out []diskOp
	for _, op := range n.pending {
		switch {
		case rng.Float64() < pKeep:
			out = append(out, op)
			rep.Kept++
		case !op.truncate && rng.Float64() < pTear:
			if parts := op.tear(rng); len(parts) > 0 {
				out = append(out, parts...)
				rep.Torn++
			} else {
				rep.Lost++
			}
		default:
			rep.Lost++
		}
	}
	if len(out) > 1 && rng.IntN(2) == 0 {
		rng.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
		rep.Reordered = true
	}
	for _, op := range out {
		n.disk = op.apply(n.disk)
	}
	n.pending = nil
}

// tear returns the part of a write that reached the platter. It is empty if the
// write lies within one sector, because a sector is atomic.
func (op diskOp) tear(rng *rand.Rand) []diskOp {
	var sectors []diskOp
	for pos := 0; pos < len(op.data); {
		off := op.off + int64(pos)
		end := min(pos+SectorSize-int(off%SectorSize), len(op.data))
		sectors = append(sectors, diskOp{off: off, data: op.data[pos:end]})
		pos = end
	}
	if len(sectors) < 2 {
		return nil
	}
	switch rng.IntN(4) {
	case 0: // the first half
		return sectors[:len(sectors)/2]
	case 1: // the second half
		return sectors[len(sectors)/2:]
	case 2: // a prefix that is neither empty nor everything
		return sectors[:1+rng.IntN(len(sectors)-1)]
	default: // any non-empty proper subset
		skip := rng.IntN(len(sectors))
		var out []diskOp
		for i, sec := range sectors {
			if i != skip && rng.IntN(2) == 0 {
				out = append(out, sec)
			}
		}
		return out
	}
}

func (op diskOp) apply(buf []byte) []byte {
	if op.truncate {
		return resize(buf, int(op.off))
	}
	end := int(op.off) + len(op.data)
	if end > len(buf) {
		buf = resize(buf, end)
	}
	copy(buf[op.off:], op.data)
	return buf
}

func resize(buf []byte, n int) []byte {
	if n <= len(buf) {
		return buf[:n]
	}
	if n <= cap(buf) {
		old := len(buf)
		buf = buf[:n]
		clear(buf[old:])
		return buf
	}
	return append(buf, make([]byte, n-len(buf))...)
}

// step counts a disk-changing operation. It reports whether the power fails
// during that operation.
func (s *Sim) step() bool {
	s.ops++
	if s.crashAt != 0 && s.ops >= s.crashAt {
		s.crashed = true
	}
	return s.crashed
}

// Open implements FS.
func (s *Sim) Open(name string, create bool) (File, error) {
	if err := checkName(name); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.crashed {
		return nil, ErrCrashed
	}
	n, ok := s.names[name]
	if !ok {
		if !create {
			return nil, fmt.Errorf("open %s: %w", name, ErrNotExist)
		}
		n = &inode{id: s.inodes}
		s.inodes++
		s.changeName(nameOp{name: name, node: n})
		if s.step() {
			return nil, ErrCrashed
		}
	}
	n.open++
	return &simFile{s: s, n: n, epoch: s.epoch}, nil
}

func (s *Sim) changeName(op nameOp) {
	op.apply(s.names)
	s.nameLog = append(s.nameLog, op)
}

// Remove implements FS.
func (s *Sim) Remove(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.crashed {
		return ErrCrashed
	}
	n, ok := s.names[name]
	if !ok {
		return fmt.Errorf("remove %s: %w", name, ErrNotExist)
	}
	if n.open > 0 {
		return fmt.Errorf("remove %s: %w", name, ErrOpen)
	}
	s.changeName(nameOp{name: name})
	if s.step() {
		return ErrCrashed
	}
	return nil
}

// Rename implements FS.
func (s *Sim) Rename(oldName, newName string) error {
	if err := checkName(newName); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.crashed {
		return ErrCrashed
	}
	n, ok := s.names[oldName]
	if !ok {
		return fmt.Errorf("rename %s: %w", oldName, ErrNotExist)
	}
	if oldName == newName {
		return nil
	}
	if over := s.names[newName]; n.open > 0 || over != nil && over.open > 0 {
		return fmt.Errorf("rename %s to %s: %w", oldName, newName, ErrOpen)
	}
	s.changeName(nameOp{name: newName, node: n, remove: oldName})
	if s.step() {
		return ErrCrashed
	}
	return nil
}

// List implements FS.
func (s *Sim) List() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.crashed {
		return nil, ErrCrashed
	}
	names := make([]string, 0, len(s.names))
	for name := range s.names {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// SyncDir implements FS.
func (s *Sim) SyncDir() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.crashed || s.step() {
		return ErrCrashed
	}
	for _, op := range s.nameLog {
		op.apply(s.durable)
	}
	s.nameLog = nil
	return nil
}

// FlipBit inverts one bit of a file, both as seen and on the platter, to
// simulate silent corruption.
func (s *Sim) FlipBit(name string, off int64, bit uint) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.names[name]
	if !ok {
		return fmt.Errorf("flip %s: %w", name, ErrNotExist)
	}
	if off < 0 || off >= int64(len(n.live)) {
		return fmt.Errorf("flip %s: offset %d is outside the file", name, off)
	}
	n.live[off] ^= 1 << (bit % 8)
	if off < int64(len(n.disk)) {
		n.disk[off] ^= 1 << (bit % 8)
	}
	return nil
}

type simFile struct {
	s      *Sim
	n      *inode
	epoch  int
	closed bool
}

// usable must be called with the disk locked.
func (f *simFile) usable() error {
	if f.s.crashed || f.epoch != f.s.epoch {
		return ErrCrashed
	}
	if f.closed {
		return fmt.Errorf("vfs: file is closed")
	}
	return nil
}

func (f *simFile) ReadAt(p []byte, off int64) (int, error) {
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	if err := f.usable(); err != nil {
		return 0, err
	}
	f.s.stats.Reads++
	if f.s.readFail > 0 && f.s.rng.Float64() < f.s.readFail {
		return 0, fmt.Errorf("read: %w", ErrInjected)
	}
	if off < 0 {
		return 0, fmt.Errorf("vfs: negative offset")
	}
	if off >= int64(len(f.n.live)) {
		return 0, io.EOF
	}
	c := copy(p, f.n.live[off:])
	if c < len(p) {
		return c, io.EOF
	}
	return c, nil
}

func (f *simFile) WriteAt(p []byte, off int64) (int, error) {
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	if err := f.usable(); err != nil {
		return 0, err
	}
	if off < 0 {
		return 0, fmt.Errorf("vfs: negative offset")
	}
	op := diskOp{off: off, data: append([]byte(nil), p...)}
	f.n.live = op.apply(f.n.live)
	f.n.pending = append(f.n.pending, op)
	f.s.stats.Writes++
	f.s.stats.BytesWritten += int64(len(p))
	if f.s.step() {
		return 0, ErrCrashed
	}
	return len(p), nil
}

func (f *simFile) Size() (int64, error) {
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	if err := f.usable(); err != nil {
		return 0, err
	}
	return int64(len(f.n.live)), nil
}

func (f *simFile) Truncate(size int64) error {
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	if err := f.usable(); err != nil {
		return err
	}
	if size < 0 {
		return fmt.Errorf("vfs: negative size")
	}
	op := diskOp{truncate: true, off: size}
	f.n.live = op.apply(f.n.live)
	f.n.pending = append(f.n.pending, op)
	if f.s.step() {
		return ErrCrashed
	}
	return nil
}

func (f *simFile) Sync() error {
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	if err := f.usable(); err != nil {
		return err
	}
	f.s.stats.Syncs++
	f.s.syncs++
	if f.s.step() {
		return ErrCrashed
	}
	if f.s.failSyncAt != 0 && f.s.syncs == f.s.failSyncAt {
		var rep CrashReport
		f.n.settle(f.s.rng, &rep)
		return fmt.Errorf("sync: %w", ErrInjected)
	}
	for _, op := range f.n.pending {
		f.n.disk = op.apply(f.n.disk)
	}
	f.n.pending = nil
	return nil
}

func (f *simFile) Close() error {
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	if !f.closed && f.epoch == f.s.epoch {
		f.n.open--
	}
	f.closed = true
	return nil
}
