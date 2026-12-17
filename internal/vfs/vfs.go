// Package vfs is the only route from LatchDB to a disk. It has two
// implementations: Disk, which is a directory on the real file system, and Sim,
// a seeded simulated disk held in memory that can lose power.
package vfs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
)

// ErrNotExist is returned (possibly wrapped) when a file is missing.
var ErrNotExist = fs.ErrNotExist

// ErrCrashed is returned by every operation on a simulated disk that has lost
// power, and by every file handle opened before the last restart.
var ErrCrashed = errors.New("vfs: the simulated disk has lost power")

// ErrInjected is the error returned by faults that a test asked for.
var ErrInjected = errors.New("vfs: injected fault")

// ErrOpen is returned by the simulated disk when a file is removed or renamed
// while it is open. Unix allows that and Windows does not, so LatchDB never does
// it, and the simulated disk makes sure of that on every system.
var ErrOpen = errors.New("vfs: file is still open")

// File is an open file. All methods may be called concurrently.
type File interface {
	io.ReaderAt
	// WriteAt writes at an offset, extending the file with zeros if needed. The
	// data is not durable until Sync returns nil.
	io.WriterAt
	Size() (int64, error)
	Truncate(size int64) error
	// Sync makes all completed writes to this file durable.
	Sync() error
	Close() error
}

// FS is a flat directory of files.
type FS interface {
	// Open opens a file for reading and writing, creating it if create is set.
	Open(name string, create bool) (File, error)
	// Remove deletes a file, which must not be open.
	Remove(name string) error
	// Rename atomically replaces newName with oldName. Neither may be open.
	Rename(oldName, newName string) error
	// List returns the names of all files in sorted order.
	List() ([]string, error)
	// SyncDir makes completed creates, removes and renames durable. Syncing a
	// file does not make its name durable.
	SyncDir() error
}

func checkName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\:`) {
		return fmt.Errorf("vfs: invalid file name %q", name)
	}
	return nil
}
