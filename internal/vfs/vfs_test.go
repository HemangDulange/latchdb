package vfs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/HemangDulange/latchdb/internal/testseed"
)

// TestConformance runs the same random script on both implementations and on a
// plain byte-slice model.
func TestConformance(t *testing.T) {
	seed := testseed.Get(t)
	for _, kind := range []string{"disk", "sim", "overlay"} {
		t.Run(kind, func(t *testing.T) {
			var fsys FS = NewSim(seed)
			if kind == "disk" {
				d, err := NewDisk(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				fsys = d
			}
			if kind == "overlay" {
				fsys = NewOverlay(fsys)
			}
			rng := testseed.Rand(seed)
			model := map[string][]byte{}
			names := []string{"a", "b", "c"}
			for i := 0; i < 3000; i++ {
				name := names[rng.IntN(len(names))]
				_, exists := model[name]
				if rng.IntN(60) == 0 {
					err := fsys.Remove(name)
					if exists != (err == nil) || (!exists && !errors.Is(err, ErrNotExist)) {
						t.Fatalf("remove %s: exists=%v err=%v", name, exists, err)
					}
					delete(model, name)
					continue
				}
				if rng.IntN(60) == 0 && exists {
					to := names[rng.IntN(len(names))]
					if err := fsys.Rename(name, to); err != nil {
						t.Fatal(err)
					}
					data := model[name]
					delete(model, name)
					model[to] = data
					continue
				}
				if f, err := fsys.Open(name, false); exists != (err == nil) {
					t.Fatalf("open %s: exists=%v err=%v", name, exists, err)
				} else if err == nil {
					if err := f.Close(); err != nil {
						t.Fatal(err)
					}
				}
				f, err := fsys.Open(name, true)
				if err != nil {
					t.Fatal(err)
				}
				data := model[name]
				switch rng.IntN(5) {
				case 0, 1:
					op := diskOp{off: int64(rng.IntN(3000)), data: make([]byte, 1+rng.IntN(1500))}
					for j := range op.data {
						op.data[j] = byte(rng.Uint32())
					}
					if _, err := f.WriteAt(op.data, op.off); err != nil {
						t.Fatal(err)
					}
					data = op.apply(data)
				case 2:
					n := rng.IntN(4000)
					if err := f.Truncate(int64(n)); err != nil {
						t.Fatal(err)
					}
					data = resize(data, n)
				case 3:
					if err := f.Sync(); err != nil {
						t.Fatal(err)
					}
					if err := fsys.SyncDir(); err != nil {
						t.Fatal(err)
					}
				case 4:
					off, buf := rng.IntN(4000), make([]byte, 1+rng.IntN(500))
					n, err := f.ReadAt(buf, int64(off))
					want := []byte{}
					if off < len(data) {
						want = data[off:min(len(data), off+len(buf))]
					}
					if !bytes.Equal(buf[:n], want) || (n < len(buf)) != (err == io.EOF) {
						t.Fatalf("read at %d: got %d bytes, err %v, want %d bytes", off, n, err, len(want))
					}
				}
				model[name] = data
				if size, err := f.Size(); err != nil || size != int64(len(data)) {
					t.Fatalf("size %d err %v, want %d", size, err, len(data))
				}
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}
			}
			list, err := fsys.List()
			if err != nil || len(list) != len(model) {
				t.Fatalf("list %v err %v, want %d names", list, err, len(model))
			}
		})
	}
}

// TestOverlayLeavesBaseAlone changes files through an overlay.
func TestOverlayLeavesBaseAlone(t *testing.T) {
	rng := testseed.Rand(testseed.Get(t))
	base := NewSim(1)
	orig := make([]byte, 50000)
	for i := range orig {
		orig[i] = byte(rng.Uint32())
	}
	f, _ := base.Open("f", true)
	if _, err := f.WriteAt(orig, 0); err != nil {
		t.Fatal(err)
	}
	o := NewOverlay(base)
	g, err := o.Open("f", false)
	if err != nil {
		t.Fatal(err)
	}
	model := bytes.Clone(orig)
	for range 2000 {
		op := diskOp{off: int64(rng.IntN(60000)), data: bytes.Repeat([]byte{byte(rng.Uint32())}, rng.IntN(12000))}
		if op.truncate = rng.IntN(10) == 0; op.truncate {
			err = g.Truncate(op.off)
		} else {
			_, err = g.WriteAt(op.data, op.off)
		}
		if err != nil {
			t.Fatal(err)
		}
		if op.truncate || len(op.data) > 0 {
			model = op.apply(model)
		}
		got := make([]byte, len(model))
		if n, err := g.ReadAt(got, 0); n != len(model) || err != nil && err != io.EOF || !bytes.Equal(got, model) {
			t.Fatalf("overlay differs from the model: %d of %d bytes, %v", n, len(model), err)
		}
	}
	got := make([]byte, len(orig))
	if _, err := f.ReadAt(got, 0); err != nil || !bytes.Equal(got, orig) {
		t.Fatal("the base was changed")
	}
}

// TestSimCrash checks the promises the simulated disk makes: synced bytes
// always survive, and each unsynced sector holds its old or its new content.
func TestSimCrash(t *testing.T) {
	seed := testseed.Get(t)
	rng := testseed.Rand(seed)
	var total CrashReport
	reordered := 0
	for run := 0; run < 400; run++ {
		s := NewSim(rng.Uint64())
		f, err := s.Open("f", true)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SyncDir(); err != nil {
			t.Fatal(err)
		}
		const sectors = 64
		base := bytes.Repeat([]byte{1}, sectors*SectorSize)
		if _, err := f.WriteAt(base, 0); err != nil {
			t.Fatal(err)
		}
		if err := f.Sync(); err != nil {
			t.Fatal(err)
		}
		allowed := make([]map[byte]bool, sectors)
		for i := range allowed {
			allowed[i] = map[byte]bool{1: true}
		}
		for v := byte(2); v < 20; v++ {
			at, n := rng.IntN(sectors), 1+rng.IntN(16)
			n = min(n, sectors-at)
			if _, err := f.WriteAt(bytes.Repeat([]byte{v}, n*SectorSize), int64(at*SectorSize)); err != nil {
				t.Fatal(err)
			}
			for i := at; i < at+n; i++ {
				allowed[i][v] = true
			}
		}
		rep := s.Restart()
		total.Kept += rep.Kept
		total.Torn += rep.Torn
		total.Lost += rep.Lost
		if rep.Reordered {
			reordered++
		}
		if _, err := f.Size(); !errors.Is(err, ErrCrashed) {
			t.Fatalf("a handle from before the crash still works: %v", err)
		}
		f, err = s.Open("f", false)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len(base))
		if _, err := f.ReadAt(got, 0); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < sectors; i++ {
			sec := got[i*SectorSize : (i+1)*SectorSize]
			if !allowed[i][sec[0]] || !bytes.Equal(sec, bytes.Repeat(sec[:1], SectorSize)) {
				t.Fatalf("run %d: sector %d holds %d, which was never written there whole", run, i, sec[0])
			}
		}
	}
	if total.Kept == 0 || total.Torn == 0 || total.Lost == 0 || reordered == 0 {
		t.Fatalf("some crash outcome never happened: %+v, %d reordered", total, reordered)
	}
}

func TestSimReplaysExactly(t *testing.T) {
	seed := testseed.Get(t)
	run := func() string {
		s := NewSim(seed)
		rng := testseed.Rand(seed)
		s.CrashAtOp(1 + rng.IntN(200))
		for i := 0; !s.Crashed(); i++ {
			f, err := s.Open(fmt.Sprint("f", rng.IntN(5)), true)
			if err != nil {
				break
			}
			_, _ = f.WriteAt(bytes.Repeat([]byte{byte(i)}, rng.IntN(5000)), int64(rng.IntN(9000)))
			if rng.IntN(10) == 0 {
				_ = f.Sync()
				_ = s.SyncDir()
			}
		}
		rep := s.Restart()
		out := fmt.Sprintf("%+v", rep)
		names, _ := s.List()
		for _, n := range names {
			out += fmt.Sprintf("%s:%x;", n, s.names[n].live)
		}
		return out
	}
	if run() != run() {
		t.Fatal("the same seed gave two different crashes")
	}
}

func TestSimNamesNeedDirSync(t *testing.T) {
	lost := false
	for seed := uint64(0); seed < 50; seed++ {
		s := NewSim(seed)
		f, _ := s.Open("f", true)
		_, _ = f.WriteAt([]byte("x"), 0)
		if err := f.Sync(); err != nil {
			t.Fatal(err)
		}
		s.Restart()
		if _, err := s.Open("f", false); errors.Is(err, ErrNotExist) {
			lost = true
		}
	}
	if !lost {
		t.Fatal("a file whose directory was never synced always survived")
	}
}

func TestSimFailedSyncLosesData(t *testing.T) {
	lost := false
	for seed := uint64(0); seed < 50; seed++ {
		s := NewSim(seed)
		f, _ := s.Open("f", true)
		_ = s.SyncDir()
		s.FailSync(1)
		_, _ = f.WriteAt([]byte("x"), 0)
		if err := f.Sync(); !errors.Is(err, ErrInjected) {
			t.Fatalf("want an injected error, got %v", err)
		}
		if err := f.Sync(); err != nil {
			t.Fatal(err)
		}
		s.Restart()
		f, _ = s.Open("f", false)
		if n, _ := f.Size(); n == 0 {
			lost = true
		}
	}
	if !lost {
		t.Fatal("retrying a failed sync always saved the data, which real systems do not promise")
	}
}

// TestSimRefusesToRemoveOpenFiles checks that the simulated disk is as strict as
// Windows, also after a restart.
func TestSimRefusesToRemoveOpenFiles(t *testing.T) {
	s := NewSim(1)
	open := func(name string) File {
		f, err := s.Open(name, true)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	a, again, b := open("a"), open("a"), open("b")
	if err := s.SyncDir(); err != nil {
		t.Fatal(err)
	}
	_ = a.Close()
	_ = a.Close() // counts once
	if err := s.Remove("a"); !errors.Is(err, ErrOpen) {
		t.Fatalf("removed an open file: %v", err)
	}
	_ = again.Close()
	if err := s.Rename("a", "b"); !errors.Is(err, ErrOpen) {
		t.Fatalf("replaced an open file: %v", err)
	}
	s.Restart() // the program is gone, and its open files with it
	now := open("b")
	_ = b.Close() // a handle from before does not count
	if err := s.Remove("b"); !errors.Is(err, ErrOpen) {
		t.Fatalf("removed an open file: %v", err)
	}
	_ = now.Close()
	for _, name := range []string{"a", "b"} {
		if err := s.Remove(name); err != nil {
			t.Fatal(err)
		}
	}
}
