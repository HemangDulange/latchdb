package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/HemangDulange/latchdb/internal/storage"
	"github.com/HemangDulange/latchdb/internal/vfs"
)

// Reader walks over the records of a log from a given position to the end of
// the valid part.
type Reader struct {
	fs      vfs.FS
	segSize uint64
	pos     LSN
	data    []byte // the current segment
	seg     uint64
	rec     Record
	err     error
}

// NewReader returns a reader starting at the record at from.
func NewReader(fsys vfs.FS, opts Options, from LSN) (*Reader, error) {
	if err := opts.fill(); err != nil {
		return nil, err
	}
	r := &Reader{fs: fsys, segSize: uint64(opts.SegmentSize), pos: from}
	ok, err := r.load(from / r.segSize)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("segment %d is missing or damaged: %w", from/r.segSize, ErrDamaged)
	}
	return r, nil
}

// load reads a segment. It returns false if there is no valid one.
func (r *Reader) load(n uint64) (bool, error) {
	f, err := r.fs.Open(segmentName(n), false)
	if errors.Is(err, vfs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	size, err := f.Size()
	if err != nil {
		return false, err
	}
	if size < segmentHeader {
		return false, nil
	}
	data := make([]byte, min(size, int64(r.segSize)))
	if _, err := f.ReadAt(data, 0); err != nil && err != io.EOF {
		return false, err
	}
	if binary.LittleEndian.Uint32(data) != segmentMagic || binary.LittleEndian.Uint64(data[8:]) != n ||
		binary.LittleEndian.Uint32(data[4:]) != segmentCRC(data) {
		return false, nil
	}
	r.data, r.seg = data, n
	return true, nil
}

// Next reads the next record. It returns false at the end of the log, which is
// the first place without a complete record. What follows was never confirmed
// as durable.
func (r *Reader) Next() bool {
	for r.err == nil {
		off := r.pos - r.seg*r.segSize
		if off > uint64(len(r.data)) {
			return false
		}
		rest := r.data[off:]
		if len(rest) < recordHeader {
			return false
		}
		n := binary.LittleEndian.Uint32(rest)
		if n < recordHeader || uint64(n) > uint64(len(rest)) {
			return false
		}
		rec := rest[:n]
		if binary.LittleEndian.Uint32(rec[4:]) != recordCRC(rec) || binary.LittleEndian.Uint64(rec[8:]) != r.pos {
			return false
		}
		if r.rec, r.err = decodeRecord(rec); r.err != nil {
			return false
		}
		if r.rec.Kind != KindSegmentEnd {
			r.pos = r.rec.End
			return true
		}
		ok, err := r.load(r.seg + 1)
		if err != nil || !ok {
			r.err = err
			return false
		}
		r.pos = r.seg*r.segSize + segmentHeader
	}
	return false
}

// Record returns the current record. Its slices stay valid.
func (r *Reader) Record() Record { return r.rec }

// Pos returns the position after the current record.
func (r *Reader) Pos() LSN { return r.pos }

// Err returns an error other than reaching the end.
func (r *Reader) Err() error { return r.err }

// FirstRecord returns the position of the first record in a directory's log.
func FirstRecord(fsys vfs.FS, opts Options) (LSN, error) {
	if err := opts.fill(); err != nil {
		return 0, err
	}
	segs, err := Segments(fsys)
	if err != nil {
		return 0, err
	}
	if len(segs) == 0 {
		return 0, fmt.Errorf("no log segments: %w", vfs.ErrNotExist)
	}
	return segs[0]*uint64(opts.SegmentSize) + segmentHeader, nil
}

// FindEnd returns the position after the last valid record.
func FindEnd(fsys vfs.FS, opts Options, from LSN) (LSN, error) {
	r, err := NewReader(fsys, opts, from)
	if err != nil {
		return 0, err
	}
	for r.Next() {
	}
	return r.Pos(), r.Err()
}

// Redo repeats every change in the log from a position on. It calls after for
// each record once its pages are done.
//
// Every page changed after the redo point was logged in full the first time. So
// redo starts each page from that copy and never depends on what is in the data
// file, which may be old, new or torn.
func Redo(fsys vfs.FS, opts Options, from LSN, pool *storage.Pool, after func(Record) error) error {
	r, err := NewReader(fsys, opts, from)
	if err != nil {
		return err
	}
	seen := map[storage.PageID]bool{}
	for r.Next() {
		rec := r.Record()
		b := pool.NewBatch()
		for _, c := range rec.Changes {
			if !c.Full && !seen[c.ID] {
				b.CommitHint()
				return fmt.Errorf("page %v changes at %d without a full copy before: %w", c.ID, rec.Start, ErrDamaged)
			}
			seen[c.ID] = true
			var f *storage.Frame
			if c.Full {
				f, err = b.New(c.ID)
			} else {
				f, err = b.Latch(c.ID)
			}
			if err != nil {
				b.CommitHint()
				return err
			}
			p := b.Modify(f)
			c.Apply(p)
			p.SetLSN(rec.End)
		}
		if err := b.Commit(); err != nil {
			return err
		}
		if err := after(rec); err != nil {
			return err
		}
	}
	return r.Err()
}
