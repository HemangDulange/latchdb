package vfs

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"
)

// Overlay shows the files of another file system but keeps all changes in
// memory. It allows recovering and checking a database without touching it.
type Overlay struct {
	mu    sync.Mutex
	base  FS
	files map[string]*overlayFile // nil for a removed file
}

const overlayBlock = 8192

type overlayFile struct {
	mu       sync.Mutex
	base     File // nil for a new file
	baseSize int64
	size     int64
	blocks   map[int64][]byte // changed blocks by number
}

// NewOverlay returns an overlay of base.
func NewOverlay(base FS) *Overlay { return &Overlay{base: base, files: map[string]*overlayFile{}} }

// Open implements FS.
func (o *Overlay) Open(name string, create bool) (File, error) {
	if err := checkName(name); err != nil {
		return nil, err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if f, ok := o.files[name]; ok {
		if f != nil {
			return f, nil
		}
		if !create {
			return nil, fmt.Errorf("open %s: %w", name, ErrNotExist)
		}
	} else {
		b, err := o.base.Open(name, false)
		if err == nil {
			size, err := b.Size()
			if err != nil {
				return nil, err
			}
			f := &overlayFile{base: b, baseSize: size, size: size, blocks: map[int64][]byte{}}
			o.files[name] = f
			return f, nil
		}
		if !errors.Is(err, ErrNotExist) || !create {
			return nil, err
		}
	}
	f := &overlayFile{blocks: map[int64][]byte{}}
	o.files[name] = f
	return f, nil
}

// Remove implements FS.
func (o *Overlay) Remove(name string) error {
	if _, err := o.Open(name, false); err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.files[name] = nil
	return nil
}

// Rename implements FS.
func (o *Overlay) Rename(oldName, newName string) error {
	if _, err := o.Open(oldName, false); err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	f := o.files[oldName]
	o.files[oldName] = nil
	o.files[newName] = f
	return nil
}

// List implements FS.
func (o *Overlay) List() ([]string, error) {
	base, err := o.base.List()
	if err != nil {
		return nil, err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []string
	for _, n := range base {
		if _, changed := o.files[n]; !changed {
			out = append(out, n)
		}
	}
	for n, f := range o.files {
		if f != nil {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

// SyncDir implements FS.
func (o *Overlay) SyncDir() error { return nil }

// block returns a block for reading. The file is locked.
func (f *overlayFile) block(n int64) ([]byte, error) {
	if b := f.blocks[n]; b != nil {
		return b, nil
	}
	b := make([]byte, overlayBlock)
	if at := n * overlayBlock; f.base != nil && at < f.baseSize {
		if _, err := f.base.ReadAt(b[:min(overlayBlock, f.baseSize-at)], at); err != nil && err != io.EOF {
			return nil, err
		}
	}
	return b, nil
}

func (f *overlayFile) ReadAt(p []byte, off int64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	done := 0
	for done < len(p) && off < f.size {
		b, err := f.block(off / overlayBlock)
		if err != nil {
			return done, err
		}
		in := off % overlayBlock
		n := copy(p[done:], b[in:min(overlayBlock, in+f.size-off)])
		done, off = done+n, off+int64(n)
	}
	if done < len(p) {
		return done, io.EOF
	}
	return done, nil
}

func (f *overlayFile) WriteAt(p []byte, off int64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	done := 0
	for done < len(p) {
		n := off / overlayBlock
		b, err := f.block(n)
		if err != nil {
			return done, err
		}
		f.blocks[n] = b
		c := copy(b[off%overlayBlock:], p[done:])
		done, off = done+c, off+int64(c)
	}
	f.size = max(f.size, off)
	return done, nil
}

func (f *overlayFile) Size() (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.size, nil
}

func (f *overlayFile) Truncate(size int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if size < f.size {
		for n := range f.blocks {
			if n*overlayBlock >= size {
				delete(f.blocks, n)
			}
		}
		if size%overlayBlock != 0 { // zero the rest of the last block
			b, err := f.block(size / overlayBlock)
			if err != nil {
				return err
			}
			clear(b[size%overlayBlock:])
			f.blocks[size/overlayBlock] = b
		}
		f.baseSize = min(f.baseSize, size)
	}
	f.size = size
	return nil
}

func (f *overlayFile) Sync() error  { return nil }
func (f *overlayFile) Close() error { return nil }
