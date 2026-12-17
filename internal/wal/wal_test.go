package wal

import (
	"bytes"
	"encoding/binary"
	"errors"
	"sync"
	"testing"

	"github.com/HemangDulange/latchdb/internal/storage"
	"github.com/HemangDulange/latchdb/internal/testseed"
	"github.com/HemangDulange/latchdb/internal/vfs"
)

// TestChangeRoundTrip checks that a logged difference turns the old page into
// the new one, apart from the checksum and LSN, which are not logged.
func TestChangeRoundTrip(t *testing.T) {
	rng := testseed.Rand(testseed.Get(t))
	id := storage.PageID{File: 9, No: 4}
	for range 5000 {
		old := make(storage.Page, storage.PageSize)
		for i := range old {
			if rng.IntN(3) == 0 {
				old[i] = byte(rng.IntN(4))
			}
		}
		page := append(storage.Page(nil), old...)
		for range rng.IntN(12) {
			at, n := rng.IntN(storage.PageSize), 1+rng.IntN(60)
			if rng.IntN(4) == 0 {
				at = rng.IntN(30)
			}
			for i := at; i < min(at+n, storage.PageSize); i++ {
				page[i] = byte(rng.IntN(4))
			}
		}
		full := rng.IntN(4) == 0
		rec := beginRecord(nil, KindPages, 1, []byte("info"))
		rec = appendChange(rec, id, page, old, full)
		sealRecord(rec, 77)
		r, err := decodeRecord(rec)
		if err != nil || r.Start != 77 || string(r.Info) != "info" || r.Changes[0].ID != id || r.Changes[0].Full != full {
			t.Fatalf("%+v %v", r, err)
		}
		got := append(storage.Page(nil), old...)
		if full { // must not depend on the old content
			for i := range got {
				got[i] = byte(rng.Uint32())
			}
		}
		r.Changes[0].Apply(got)
		if !bytes.Equal(got[16:], page[16:]) || !bytes.Equal(got[4:8], page[4:8]) {
			t.Fatal("the change does not reproduce the page")
		}
		// Damaged records must be refused or decode to something, never panic.
		rec[recordHeader+rng.IntN(len(rec)-recordHeader)] ^= 1 << rng.IntN(8)
		_, _ = decodeRecord(rec[:recordHeader+rng.IntN(len(rec)-recordHeader+1)])
	}
}

// TestLogConcurrent appends from many threads across segment ends and reads
// everything back in order.
func TestLogConcurrent(t *testing.T) {
	for _, noGroup := range []bool{false, true} {
		sim := vfs.NewSim(1)
		opts := Options{SegmentSize: MinSegmentSize, NoGroupCommit: noGroup}
		l, err := Create(sim, opts)
		if err != nil {
			t.Fatal(err)
		}
		first := l.End()
		const workers, each = 8, 1500
		var wg sync.WaitGroup
		for w := range uint32(workers) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				last := LSN(0)
				for i := range uint32(each) {
					info := binary.LittleEndian.AppendUint32(nil, w)
					info = binary.LittleEndian.AppendUint32(info, i)
					end, err := l.append(KindAbort, append(info, make([]byte, i%100)...), nil)
					if err != nil || end <= last {
						t.Error(end, last, err)
						return
					}
					last = end
					if i%10 == 0 {
						if err := l.FlushCommit(end); err != nil || l.Durable() < end {
							t.Error("flush returned before the record was durable", err)
							return
						}
					}
				}
			}()
		}
		wg.Wait()
		if err := l.Flush(l.End()); err != nil {
			t.Fatal(err)
		}
		r, err := NewReader(sim, opts, first)
		if err != nil {
			t.Fatal(err)
		}
		next := make([]uint32, workers)
		for r.Next() {
			w, i := binary.LittleEndian.Uint32(r.Record().Info), binary.LittleEndian.Uint32(r.Record().Info[4:])
			if next[w] != i {
				t.Fatalf("worker %d: record %d, want %d", w, i, next[w])
			}
			next[w]++
		}
		for _, n := range next {
			if n != each {
				t.Fatalf("read %v, want %d each: %v", next, each, r.Err())
			}
		}
		if segs, _ := Segments(sim); len(segs) < 3 {
			t.Fatalf("only %d segments", len(segs))
		}
		syncs, _ := l.Stats()
		t.Logf("no group commit=%v: %d syncs for %d flushes", noGroup, syncs, workers*each/10)
	}
}

// TestControlSurvivesTornWrite spoils one copy of the control file.
func TestControlSurvivesTornWrite(t *testing.T) {
	sim := vfs.NewSim(1)
	if _, err := ReadControl(sim); !errors.Is(err, ErrNoControl) {
		t.Fatal(err)
	}
	for seq := uint64(1); seq <= 5; seq++ {
		if err := WriteControl(sim, Control{Seq: seq, Redo: seq * 100, SegmentSize: MinSegmentSize}); err != nil {
			t.Fatal(err)
		}
	}
	if c, err := ReadControl(sim); err != nil || c.Seq != 5 || c.Redo != 500 {
		t.Fatal(c, err)
	}
	if err := sim.FlipBit(ControlName, vfs.SectorSize+17, 1); err != nil { // copy of number 5
		t.Fatal(err)
	}
	if c, err := ReadControl(sim); err != nil || c.Seq != 4 || c.Redo != 400 {
		t.Fatal(c, err)
	}
}

// BenchmarkAppendChange encodes a typical change: a new tuple in a heap page
// touches the header, a slot and some bytes near the end.
func BenchmarkAppendChange(b *testing.B) {
	old := make(storage.Page, storage.PageSize)
	old.Init(storage.PageHeap)
	for old.Room() > 4000 {
		old.AddTuple(bytes.Repeat([]byte{7}, 60))
	}
	page := append(storage.Page(nil), old...)
	page.AddTuple(bytes.Repeat([]byte{9}, 60))
	var buf []byte
	for b.Loop() {
		buf = appendChange(buf[:0], storage.PageID{File: 1, No: 2}, page, old, false)
	}
}
