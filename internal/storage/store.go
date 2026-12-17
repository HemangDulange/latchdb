package storage

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/HemangDulange/latchdb/internal/vfs"
)

// ErrPastEnd means a page lies beyond the end of its file.
var ErrPastEnd = errors.New("page is beyond the end of the file")

// Store maps page numbers to files. After a sync fails, the operating system
// may have dropped the data, so the store refuses all further writes.
type Store struct {
	fs     vfs.FS
	mu     sync.Mutex
	files  map[FileID]*relFile
	failed atomic.Pointer[error]
}

type relFile struct {
	f     vfs.File
	dirty atomic.Bool // written since the last sync
}

// NewStore returns a store over a directory.
func NewStore(fsys vfs.FS) *Store {
	return &Store{fs: fsys, files: map[FileID]*relFile{}}
}

// FileName returns the name of a relation file.
func FileName(id FileID) string { return fmt.Sprintf("rel-%d", id) }

// Err returns the error that stopped the store, if any.
func (s *Store) Err() error {
	if e := s.failed.Load(); e != nil {
		return *e
	}
	return nil
}

func (s *Store) fail(err error) error {
	err = fmt.Errorf("storage stopped: %w", err)
	s.failed.CompareAndSwap(nil, &err)
	return s.Err()
}

func (s *Store) file(id FileID, create bool) (*relFile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rf, ok := s.files[id]; ok {
		return rf, nil
	}
	f, err := s.fs.Open(FileName(id), create)
	if err != nil {
		return nil, err
	}
	rf := &relFile{f: f}
	s.files[id] = rf
	return rf, nil
}

// Create makes sure a relation file exists.
func (s *Store) Create(id FileID) error {
	_, err := s.file(id, true)
	return err
}

// Drop removes a relation file. Dropping a missing file is not an error, so
// that recovery can repeat a drop.
func (s *Store) Drop(id FileID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rf, ok := s.files[id]; ok {
		delete(s.files, id)
		if err := rf.f.Close(); err != nil {
			return err
		}
	}
	if err := s.fs.Remove(FileName(id)); err != nil && !errors.Is(err, vfs.ErrNotExist) {
		return err
	}
	return nil
}

// Files returns the relation files that exist, in order.
func (s *Store) Files() ([]FileID, error) {
	names, err := s.fs.List()
	if err != nil {
		return nil, err
	}
	var ids []FileID
	for _, n := range names {
		if rest, ok := strings.CutPrefix(n, "rel-"); ok {
			if v, err := strconv.ParseUint(rest, 10, 32); err == nil {
				ids = append(ids, FileID(v))
			}
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids, nil
}

// Pages returns the number of pages in a file on disk, counting a partial one.
func (s *Store) Pages(id FileID) (PageNo, error) {
	rf, err := s.file(id, false)
	if err != nil {
		return 0, err
	}
	n, err := rf.f.Size()
	return PageNo((n + PageSize - 1) / PageSize), err
}

// ReadPage reads a page and verifies its checksum.
func (s *Store) ReadPage(id PageID, buf Page) error {
	rf, err := s.file(id.File, false)
	if err != nil {
		return err
	}
	n, err := rf.f.ReadAt(buf, int64(id.No)*PageSize)
	if err != nil && err != io.EOF {
		return fmt.Errorf("read page %v: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("page %v: %w", id, ErrPastEnd)
	}
	clear(buf[n:])
	return buf.Verify(id)
}

// WritePage seals and writes a page. The page becomes durable at the next Sync.
func (s *Store) WritePage(id PageID, buf Page) error {
	if err := s.Err(); err != nil {
		return err
	}
	rf, err := s.file(id.File, true)
	if err != nil {
		return err
	}
	buf.Seal(id)
	if _, err := rf.f.WriteAt(buf, int64(id.No)*PageSize); err != nil {
		return fmt.Errorf("write page %v: %w", id, err)
	}
	rf.dirty.Store(true)
	return nil
}

// Sync makes every page written so far durable.
func (s *Store) Sync() error {
	if err := s.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	var todo []FileID
	for id := range s.files {
		todo = append(todo, id)
	}
	sort.Slice(todo, func(i, j int) bool { return todo[i] < todo[j] })
	files := make([]*relFile, len(todo))
	for i, id := range todo {
		files[i] = s.files[id]
	}
	s.mu.Unlock()
	for i, rf := range files {
		if !rf.dirty.Swap(false) {
			continue
		}
		if err := rf.f.Sync(); err != nil {
			s.mu.Lock()
			dropped := s.files[todo[i]] != rf
			s.mu.Unlock()
			if dropped {
				continue
			}
			return s.fail(err)
		}
	}
	if err := s.fs.SyncDir(); err != nil {
		return s.fail(err)
	}
	return nil
}

// Close closes all files without syncing them.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var first error
	for id, rf := range s.files {
		if err := rf.f.Close(); err != nil && first == nil {
			first = err
		}
		delete(s.files, id)
	}
	return first
}
