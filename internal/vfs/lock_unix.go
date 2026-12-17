//go:build unix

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
	f, err := os.OpenFile(filepath.Join(d.dir, "lock"), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return fmt.Errorf("database %s is in use by another process", d.dir)
	}
	d.lock = f // kept open, as closing it releases the lock
	return nil
}
