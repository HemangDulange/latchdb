// Package wal implements the write-ahead log, checkpoint bookkeeping and redo.
//
// The log is a sequence of records in segment files of a fixed maximum size. An
// LSN is a position in that sequence: segment number times segment size, plus
// the offset in the segment. A record never crosses a segment boundary.
package wal

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math/bits"

	"github.com/HemangDulange/latchdb/internal/storage"
)

// LSN is a position in the log. Zero is before everything.
type LSN = uint64

// Kind is the type of a record.
type Kind uint8

// The record kinds.
const (
	KindPages      = Kind(storage.KindPages)
	KindCommit     = Kind(2)  // page changes plus the commit of a transaction
	KindAbort      = Kind(3)  // page changes plus the abort of a transaction
	KindCheckpoint = Kind(4)  // marks the end of a checkpoint
	KindSegmentEnd = Kind(15) // the log continues in the next segment
)

func (k Kind) String() string {
	switch k {
	case KindPages:
		return "pages"
	case KindCommit:
		return "commit"
	case KindAbort:
		return "abort"
	case KindCheckpoint:
		return "checkpoint"
	case KindSegmentEnd:
		return "segment-end"
	}
	return fmt.Sprintf("kind-%d", uint8(k))
}

// ErrDamaged means the log contradicts itself where it should be intact.
var ErrDamaged = errors.New("log is damaged")

// Record layout: total length u32, CRC32C u32 of everything else including the
// length, LSN of the record's start u64, kind u8, page count u8, info length
// u16, info, page changes.
const recordHeader = 20

// A page change is the file u32, page u32, flags u8, range count u16, then for
// each range its offset u16, length u16 and bytes. A change marked full applies
// to a page of zeros; otherwise it applies to the page's previous content.
const (
	changeHeader = 11
	rangeHeader  = 4
	flagFull     = 1
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// Change is a decoded page change.
type Change struct {
	ID     storage.PageID
	Full   bool
	Ranges []Range
}

// Range is a run of bytes to store in a page.
type Range struct {
	Off  int
	Data []byte
}

// Size returns the number of page bytes the change stores.
func (c Change) Size() int {
	n := 0
	for _, r := range c.Ranges {
		n += len(r.Data)
	}
	return n
}

// Apply makes the change to a page.
func (c Change) Apply(p storage.Page) {
	if c.Full {
		clear(p)
	}
	for _, r := range c.Ranges {
		copy(p[r.Off:], r.Data)
	}
}

// Record is a decoded log record.
type Record struct {
	Start, End LSN // End is the position after the record, and the pages' LSN
	Kind       Kind
	Info       []byte
	Changes    []Change
}

// diffBlock is the size of the blocks that are compared at once. It divides the
// page size.
const diffBlock = 256

var zeroPage = make(storage.Page, storage.PageSize)

// The page checksum and LSN are not logged: redo sets them itself.
const (
	checksumEnd = 4
	lsnStart    = 8
	lsnEnd      = 16
)

// appendChange encodes the difference between old and page.
func appendChange(b []byte, id storage.PageID, page, old storage.Page, full bool) []byte {
	flags := byte(0)
	if full {
		old, flags = zeroPage, flagFull
	}
	b = binary.LittleEndian.AppendUint32(b, uint32(id.File))
	b = binary.LittleEndian.AppendUint32(b, uint32(id.No))
	b = append(b, flags, 0, 0)
	count, countAt := 0, len(b)-2
	emit := func(from, to int) {
		b = binary.LittleEndian.AppendUint16(b, uint16(from))
		b = binary.LittleEndian.AppendUint16(b, uint16(to-from))
		b = append(b, page[from:to]...)
		count++
	}
	// Bytes 4 to 8 and the rest after the LSN are compared a word at a time.
	// Ranges closer than 8 bytes are joined, as a new range costs 4 bytes.
	from, to := -1, 0
	for at := checksumEnd; at < storage.PageSize; {
		// Most of a page is unchanged, so skip whole blocks where possible.
		if at%diffBlock == 0 && bytes.Equal(page[at:at+diffBlock], old[at:at+diffBlock]) {
			at += diffBlock
			continue
		}
		if at == lsnStart {
			at = lsnEnd
		}
		n := 8 - at%8
		var d uint64
		if n == 8 {
			d = binary.LittleEndian.Uint64(page[at:]) ^ binary.LittleEndian.Uint64(old[at:])
		} else {
			d = uint64(binary.LittleEndian.Uint32(page[at:]) ^ binary.LittleEndian.Uint32(old[at:]))
		}
		if d != 0 {
			lo := at + bits.TrailingZeros64(d)/8
			hi := at + (71-bits.LeadingZeros64(d))/8
			if from >= 0 && (lo-to >= 8 || to <= lsnStart && lo >= lsnEnd) {
				emit(from, to)
				from = -1
			}
			if from < 0 {
				from = lo
			}
			to = hi
		}
		at += n
	}
	if from >= 0 {
		emit(from, to)
	}
	binary.LittleEndian.PutUint16(b[countAt:], uint16(count))
	return b
}

// beginRecord appends a record header to be completed by sealRecord.
func beginRecord(b []byte, kind Kind, pages int, info []byte) []byte {
	var h [recordHeader]byte
	h[16], h[17] = byte(kind), byte(pages)
	binary.LittleEndian.PutUint16(h[18:], uint16(len(info)))
	return append(append(b, h[:]...), info...)
}

func sealRecord(rec []byte, start LSN) {
	binary.LittleEndian.PutUint32(rec, uint32(len(rec)))
	binary.LittleEndian.PutUint64(rec[8:], start)
	binary.LittleEndian.PutUint32(rec[4:], recordCRC(rec))
}

func recordCRC(rec []byte) uint32 {
	return crc32.Update(crc32.Checksum(rec[:4], castagnoli), castagnoli, rec[8:])
}

// decodeRecord parses a record whose checksum is correct.
func decodeRecord(rec []byte) (Record, error) {
	bad := func() (Record, error) { return Record{}, fmt.Errorf("record does not decode: %w", ErrDamaged) }
	r := Record{Start: binary.LittleEndian.Uint64(rec[8:]), Kind: Kind(rec[16])}
	r.End = r.Start + uint64(len(rec))
	pages, info := int(rec[17]), int(binary.LittleEndian.Uint16(rec[18:]))
	b := rec[recordHeader:]
	if len(b) < info {
		return bad()
	}
	r.Info, b = b[:info:info], b[info:]
	for range pages {
		if len(b) < changeHeader {
			return bad()
		}
		c := Change{ID: storage.PageID{
			File: storage.FileID(binary.LittleEndian.Uint32(b)),
			No:   storage.PageNo(binary.LittleEndian.Uint32(b[4:])),
		}, Full: b[8]&flagFull != 0}
		ranges := int(binary.LittleEndian.Uint16(b[9:]))
		b = b[changeHeader:]
		for range ranges {
			if len(b) < rangeHeader {
				return bad()
			}
			off, n := int(binary.LittleEndian.Uint16(b)), int(binary.LittleEndian.Uint16(b[2:]))
			b = b[rangeHeader:]
			if len(b) < n || off+n > storage.PageSize {
				return bad()
			}
			c.Ranges = append(c.Ranges, Range{off, b[:n:n]})
			b = b[n:]
		}
		r.Changes = append(r.Changes, c)
	}
	if len(b) != 0 {
		return bad()
	}
	return r, nil
}
