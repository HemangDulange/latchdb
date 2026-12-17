package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/HemangDulange/latchdb/internal/storage"
	"github.com/HemangDulange/latchdb/internal/vfs"
)

const (
	segmentMagic = 0x4c574254 // "TBWL"
	// segmentHeader holds the magic u32, a CRC32C u32 and the segment number u64.
	segmentHeader = 16
	// DefaultSegmentSize is the size at which a new segment is started.
	DefaultSegmentSize = 16 << 20
	// MinSegmentSize leaves room for the largest possible record.
	MinSegmentSize = 64 << 10
	// maxBuffer is how much may wait in memory before it is written.
	maxBuffer = 4 << 20
)

// Options configure a log.
type Options struct {
	SegmentSize int
	// NoGroupCommit makes every Flush write and sync on its own, one after the
	// other. It exists to measure what group commit gains.
	NoGroupCommit bool
}

// Log is the write side of the log.
type Log struct {
	fs   vfs.FS
	opts Options

	mu       sync.Mutex
	cond     *sync.Cond
	seg      uint64 // current segment number
	file     vfs.File
	buf      []byte // records not yet written
	bufStart LSN    // position of buf[0]
	durable  LSN    // everything before this is on disk
	flushing bool   // a thread is writing with the log unlocked
	spare    []byte
	redo     LSN // pages not changed since this point are logged in full
	failed   error

	end   atomic.Uint64 // position after the last record
	syncs atomic.Int64
	bytes atomic.Int64
}

func segmentName(n uint64) string { return fmt.Sprintf("wal-%016x", n) }

func (l *Log) segOf(p LSN) uint64    { return p / uint64(l.opts.SegmentSize) }
func (l *Log) segStart(n uint64) LSN { return n * uint64(l.opts.SegmentSize) }

// Segments returns the numbers of the segment files that exist, in order.
func Segments(fsys vfs.FS) ([]uint64, error) {
	names, err := fsys.List()
	if err != nil {
		return nil, err
	}
	var out []uint64
	for _, n := range names {
		if hex, ok := strings.CutPrefix(n, "wal-"); ok {
			if v, err := strconv.ParseUint(hex, 16, 64); err == nil {
				out = append(out, v)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

func (o *Options) fill() error {
	if o.SegmentSize == 0 {
		o.SegmentSize = DefaultSegmentSize
	}
	if o.SegmentSize < MinSegmentSize {
		return fmt.Errorf("log segment size %d is below the minimum of %d", o.SegmentSize, MinSegmentSize)
	}
	return nil
}

// Create starts a new log in a directory without one.
func Create(fsys vfs.FS, opts Options) (*Log, error) {
	if err := opts.fill(); err != nil {
		return nil, err
	}
	l := &Log{fs: fsys, opts: opts}
	l.cond = sync.NewCond(&l.mu)
	if err := l.startSegment(1); err != nil {
		return nil, err
	}
	l.redo = l.end.Load()
	return l, nil
}

// Resume continues a log at end, the position after its last valid record.
// Anything behind it is cut off first. Otherwise a record left over from before
// a crash could later be taken for a part of the new log.
func Resume(fsys vfs.FS, opts Options, redo, end LSN) (*Log, error) {
	if err := opts.fill(); err != nil {
		return nil, err
	}
	l := &Log{fs: fsys, opts: opts, redo: redo}
	l.cond = sync.NewCond(&l.mu)
	l.seg = l.segOf(end)
	segs, err := Segments(fsys)
	if err != nil {
		return nil, err
	}
	removed := false
	for _, n := range slices.Backward(segs) { // last first, so that no gap can appear
		if n > l.seg {
			if err := fsys.Remove(segmentName(n)); err != nil {
				return nil, err
			}
			removed = true
		}
	}
	if removed {
		if err := fsys.SyncDir(); err != nil {
			return nil, err
		}
	}
	if l.file, err = fsys.Open(segmentName(l.seg), false); err != nil {
		return nil, err
	}
	if err := l.file.Truncate(int64(end - l.segStart(l.seg))); err != nil {
		return nil, err
	}
	// This also makes sure that what recovery has read is really on disk and not
	// only in the cache of the operating system.
	if err := l.file.Sync(); err != nil {
		return nil, err
	}
	l.bufStart, l.durable = end, end
	l.end.Store(end)
	return l, nil
}

// startSegment creates a segment file. The log is locked or not yet shared.
func (l *Log) startSegment(n uint64) error {
	f, err := l.fs.Open(segmentName(n), true)
	if err != nil {
		return err
	}
	var h [segmentHeader]byte
	binary.LittleEndian.PutUint32(h[0:], segmentMagic)
	binary.LittleEndian.PutUint64(h[8:], n)
	binary.LittleEndian.PutUint32(h[4:], segmentCRC(h[:]))
	if err := f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.WriteAt(h[:], 0); err != nil {
		return err
	}
	if err := syncFile(f); err != nil {
		return err
	}
	if err := l.fs.SyncDir(); err != nil {
		return err
	}
	if l.file != nil {
		if err := l.file.Close(); err != nil {
			return err
		}
	}
	l.file, l.seg = f, n
	l.bufStart = l.segStart(n) + segmentHeader
	l.durable = l.bufStart
	l.end.Store(l.bufStart)
	return nil
}

func segmentCRC(h []byte) uint32 { return recordCRC(h[:segmentHeader]) }

// Err returns the error that stopped the log, if any.
func (l *Log) Err() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.failed
}

// stop makes the log refuse all further work. The log is locked.
func (l *Log) stop(err error) error {
	if l.failed == nil {
		l.failed = fmt.Errorf("log stopped: %w", err)
		l.cond.Broadcast()
	}
	return l.failed
}

// Stop makes the log refuse all further work because of a failure elsewhere,
// which stops the whole database.
func (l *Log) Stop(err error) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.stop(err)
}

// End returns the position after the last record.
func (l *Log) End() LSN { return l.end.Load() }

// Durable returns the position up to which the log is on disk.
func (l *Log) Durable() LSN {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.durable
}

// Redo returns the point from which pages are logged in full.
func (l *Log) Redo() LSN {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.redo
}

// Stats returns the number of syncs and of bytes logged.
func (l *Log) Stats() (syncs, bytes int64) { return l.syncs.Load(), l.bytes.Load() }

// Pending returns the records that are only in memory so far.
func (l *Log) Pending() ([]Record, error) {
	l.mu.Lock()
	b := append([]byte(nil), l.buf...)
	l.mu.Unlock()
	var out []Record
	for len(b) > 0 {
		n := binary.LittleEndian.Uint32(b)
		r, err := decodeRecord(b[:n])
		if err != nil {
			return nil, err
		}
		out = append(out, r)
		b = b[n:]
	}
	return out, nil
}

// LogBatch implements storage.Logger.
func (l *Log) LogBatch(kind uint8, info []byte, pages []storage.PageChange) (LSN, error) {
	if len(pages) > 255 || len(info) > 1<<16-1 {
		return 0, errors.New("log record has too many parts")
	}
	return l.append(Kind(kind), info, pages)
}

var recBufs = sync.Pool{New: func() any { b := make([]byte, 0, 1024); return &b }}

func (l *Log) append(kind Kind, info []byte, pages []storage.PageChange) (LSN, error) {
	rp := recBufs.Get().(*[]byte)
	defer recBufs.Put(rp)
	redo := l.Redo()
	for {
		// Encode without holding the lock, then make sure that no checkpoint has
		// started meanwhile: it would require full pages.
		rec := beginRecord((*rp)[:0], kind, len(pages), info)
		for _, c := range pages {
			// The LSN must come from the old page: a change may have copied the
			// content of another page, including its LSN.
			full := c.Old == nil || c.Old.LSN() <= redo
			if full {
				c.Page.ClearGap()
			}
			rec = appendChange(rec, c.ID, c.Page, c.Old, full)
		}
		*rp = rec
		if len(rec)+recordHeader+segmentHeader > l.opts.SegmentSize {
			return 0, fmt.Errorf("log record of %d bytes is too large", len(rec))
		}
		l.mu.Lock()
		if l.failed != nil {
			l.mu.Unlock()
			return 0, l.failed
		}
		full := int(l.end.Load()-l.segStart(l.seg))+len(rec)+recordHeader > l.opts.SegmentSize
		if full || len(l.buf) > maxBuffer {
			// Both calls unlock the log while they write, so start again after.
			var err error
			if full { // leave room for the record that ends the segment
				err = l.rotate()
			} else {
				err = l.flushTo(l.end.Load())
			}
			redo = l.redo
			l.mu.Unlock()
			if err != nil {
				return 0, err
			}
			continue
		}
		if l.redo != redo {
			redo = l.redo
			l.mu.Unlock()
			continue
		}
		start := l.end.Load()
		sealRecord(rec, start)
		l.buf = append(l.buf, rec...)
		end := start + uint64(len(rec))
		l.end.Store(end)
		l.bytes.Add(int64(len(rec)))
		l.mu.Unlock()
		return end, nil
	}
}

// rotate ends the current segment and starts the next. All of the old segment
// is durable before the new one exists. The log is locked; it is unlocked while
// flushing, so another thread may rotate first.
func (l *Log) rotate() error {
	seg := l.seg
	if err := l.flushTo(l.end.Load()); err != nil {
		return err
	}
	if l.seg != seg || len(l.buf) > 0 || l.flushing {
		return nil // the caller checks again
	}
	start := l.end.Load()
	rec := beginRecord(nil, KindSegmentEnd, 0, nil)
	sealRecord(rec, start)
	if _, err := l.file.WriteAt(rec, int64(start-l.segStart(seg))); err != nil {
		return l.stop(err)
	}
	l.syncs.Add(1)
	if err := syncFile(l.file); err != nil {
		return l.stop(err)
	}
	if err := l.startSegment(seg + 1); err != nil {
		return l.stop(err)
	}
	return nil
}

// Flush makes the log durable up to a position. Threads that arrive while
// another one is syncing wait, and then one of them syncs for all of them: this
// is group commit.
func (l *Log) Flush(to LSN) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.flushTo(to)
}

// FlushCommit is Flush for the commit of a transaction. Without group commit it
// always pays for a sync of its own.
func (l *Log) FlushCommit(to LSN) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.opts.NoGroupCommit {
		for l.flushing && l.failed == nil {
			l.cond.Wait()
		}
		if l.failed != nil {
			return l.failed
		}
		return l.writeOut()
	}
	return l.flushTo(to)
}

func (l *Log) flushTo(to LSN) error {
	for {
		if l.failed != nil {
			return l.failed
		}
		if l.durable >= to {
			return nil
		}
		if l.flushing {
			l.cond.Wait()
			continue
		}
		if err := l.writeOut(); err != nil {
			return err
		}
	}
}

// writeOut writes and syncs everything in the buffer. The log is locked, and
// unlocked during the disk operations.
func (l *Log) writeOut() error {
	l.flushing = true
	out, at, file := l.buf, l.bufStart, l.file
	off := int64(at - l.segStart(l.seg))
	l.buf, l.spare = l.spare[:0], nil
	l.bufStart += uint64(len(out))
	l.mu.Unlock()
	var err error
	if len(out) > 0 {
		_, err = file.WriteAt(out, off)
	}
	if err == nil {
		l.syncs.Add(1)
		err = syncFile(file)
	}
	l.mu.Lock()
	l.flushing = false
	l.spare = out
	if err != nil {
		return l.stop(err)
	}
	l.durable = at + uint64(len(out))
	l.cond.Broadcast()
	return nil
}

// BeginCheckpoint sets a new redo point at the current end of the log. From now
// on the first change to every page logs the whole page.
func (l *Log) BeginCheckpoint() (LSN, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failed != nil {
		return 0, l.failed
	}
	l.redo = l.end.Load()
	return l.redo, nil
}

// EndCheckpoint logs that everything before redo is in the data files, and
// flushes the log.
func (l *Log) EndCheckpoint(redo LSN) error {
	end, err := l.append(KindCheckpoint, binary.LittleEndian.AppendUint64(nil, redo), nil)
	if err != nil {
		return err
	}
	return l.Flush(end)
}

// RemoveBefore deletes segments that lie completely before a position.
func (l *Log) RemoveBefore(p LSN) error {
	segs, err := Segments(l.fs)
	if err != nil {
		return err
	}
	for _, n := range segs {
		if n < l.segOf(p) {
			if err := l.fs.Remove(segmentName(n)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Close closes the current segment without flushing.
func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for l.flushing {
		l.cond.Wait()
	}
	_ = l.stop(errors.New("closed"))
	return l.file.Close()
}
