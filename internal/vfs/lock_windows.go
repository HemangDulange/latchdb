//go:build windows

package vfs

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Lock makes sure that no other process uses the directory. The operating
// system releases the lock when the process ends, however that happens.
func (d *Disk) Lock() error {
	name, err := syscall.UTF16PtrFromString(filepath.Join(d.dir, "lock"))
	if err != nil {
		return err
	}
	// A file opened without any sharing cannot be opened a second time.
	h, err := syscall.CreateFile(name, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return fmt.Errorf("database %s is in use by another process", d.dir)
	}
	d.lock = os.NewFile(uintptr(h), "lock") // kept open, as closing it releases the lock
	return nil
}
