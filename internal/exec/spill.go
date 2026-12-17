package exec

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"sync/atomic"

	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/sql"
	"github.com/HemangDulange/latchdb/internal/vfs"
)

// Temp hands out temporary files for rows that do not fit in memory. Their
// content is never synced and does not survive a restart.
type Temp struct {
	fs      vfs.FS
	next    atomic.Int64
	written atomic.Int64
}

const tempPrefix = "tmp-"

// NewTemp returns a source of temporary files and deletes those a crash has
// left behind.
func NewTemp(fsys vfs.FS) (*Temp, error) {
	names, err := fsys.List()
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		if strings.HasPrefix(n, tempPrefix) {
			if err := fsys.Remove(n); err != nil {
				return nil, err
			}
		}
	}
	return &Temp{fs: fsys}, nil
}

// Written returns the number of bytes written to temporary files so far.
func (t *Temp) Written() int64 { return t.written.Load() }

// rowFile is a temporary file of rows that is written once, from start to end,
// and can then be read any number of times.
type rowFile struct {
	t    *Temp
	name string
	f    vfs.File
	buf  []byte
	size int64
	rows int64
}

const spillBuffer = 32 << 10

func (t *Temp) create() (*rowFile, error) {
	name := fmt.Sprintf("%s%d", tempPrefix, t.next.Add(1))
	f, err := t.fs.Open(name, true)
	if err != nil {
		return nil, err
	}
	return &rowFile{t: t, name: name, f: f}, nil
}

func (r *rowFile) flush() error {
	if len(r.buf) == 0 {
		return nil
	}
	if _, err := r.f.WriteAt(r.buf, r.size); err != nil {
		return err
	}
	r.size += int64(len(r.buf))
	r.t.written.Add(int64(len(r.buf)))
	r.buf = r.buf[:0]
	return nil
}

// add appends a row: its length, then for each value a type byte and the value.
func (r *rowFile) add(row Row) error {
	at := len(r.buf)
	r.buf = append(r.buf, 0, 0, 0, 0)
	for _, d := range row {
		switch {
		case d.IsNull():
			r.buf = append(r.buf, 0xff)
		case d.Type() == sql.Text || d.Type() == sql.Unknown:
			r.buf = append(r.buf, byte(d.Type()))
			r.buf = binary.AppendUvarint(r.buf, uint64(len(d.Str())))
			r.buf = append(r.buf, d.Str()...)
		default:
			r.buf = append(r.buf, byte(d.Type()))
			r.buf = binary.LittleEndian.AppendUint64(r.buf, uint64(d.Int()))
		}
	}
	binary.LittleEndian.PutUint32(r.buf[at:], uint32(len(r.buf)-at-4))
	r.rows++
	if len(r.buf) >= spillBuffer {
		return r.flush()
	}
	return nil
}

// remove deletes the file. It is safe on nil and to call twice.
func (r *rowFile) remove() {
	if r == nil || r.f == nil {
		return
	}
	_ = r.f.Close()
	_ = r.t.fs.Remove(r.name)
	r.f, r.buf = nil, nil
}

// rowReader reads a rowFile from the start.
type rowReader struct {
	r    *rowFile
	off  int64
	buf  []byte
	at   int
	full bool
}

func (r *rowFile) reader() (*rowReader, error) {
	if err := r.flush(); err != nil {
		return nil, err
	}
	r.buf = nil
	return &rowReader{r: r}, nil
}

// fill makes at least n bytes available.
func (r *rowReader) fill(n int) (bool, error) {
	for len(r.buf)-r.at < n {
		if r.full {
			return false, nil
		}
		rest := append([]byte(nil), r.buf[r.at:]...)
		chunk := make([]byte, max(spillBuffer, n))
		got, err := r.r.f.ReadAt(chunk, r.off)
		if err != nil && !errors.Is(err, io.EOF) {
			return false, err
		}
		r.full = got < len(chunk)
		r.off += int64(got)
		r.buf, r.at = append(rest, chunk[:got]...), 0
	}
	return true, nil
}

// next reads the next row into row, or returns false at the end.
func (r *rowReader) next(row Row) (bool, error) {
	ok, err := r.fill(4)
	if !ok || err != nil {
		return false, err
	}
	n := int(binary.LittleEndian.Uint32(r.buf[r.at:]))
	if ok, err = r.fill(4 + n); err != nil {
		return false, err
	}
	bad := func() (bool, error) {
		return false, pgerr.New(pgerr.DataCorrupted, "temporary file %s is damaged", r.r.name)
	}
	if !ok {
		return bad()
	}
	b := r.buf[r.at+4 : r.at+4+n]
	r.at += 4 + n
	for i := range row {
		if len(b) == 0 {
			return bad()
		}
		t := b[0]
		b = b[1:]
		switch {
		case t == 0xff:
			row[i] = sql.Null
		case sql.Type(t) == sql.Text || sql.Type(t) == sql.Unknown:
			l, w := binary.Uvarint(b)
			if w <= 0 || uint64(len(b)-w) < l {
				return bad()
			}
			s := string(b[w : w+int(l)])
			if row[i] = sql.NewText(s); sql.Type(t) == sql.Unknown {
				row[i] = sql.NewUnknown(s)
			}
			b = b[w+int(l):]
		default:
			if len(b) < 8 {
				return bad()
			}
			v := binary.LittleEndian.Uint64(b)
			if sql.Type(t) == sql.Float8 {
				row[i] = sql.NewFloat(math.Float64frombits(v))
			} else {
				row[i] = sql.NewInt(sql.Type(t), int64(v))
			}
			b = b[8:]
		}
	}
	return true, nil
}

// rowSize estimates the memory a kept row takes.
func rowSize(r Row) int {
	n := 48
	for _, d := range r {
		n += d.Size()
	}
	return n
}

func kb(n int64) string { return fmt.Sprintf("%dkB", (n+1023)/1024) }

// partitions is how many files a hash operator divides rows into when they do
// not fit in memory. A part that is still too large is divided again with
// another hash function, up to maxDepth times. Beyond that the rows must share
// a few keys, which no further division would separate.
const (
	partitions = 16
	maxDepth   = 5
)

func partitionOf(key []byte, depth int) int {
	h := uint64(14695981039346656037) + uint64(depth)*0x9e3779b97f4a7c15
	for _, c := range key {
		h = (h ^ uint64(c)) * 1099511628211
	}
	h ^= h >> 32
	h *= 0xd6e8feb86659fd93
	return int(h>>40) % partitions
}
