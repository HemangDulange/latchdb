//go:build !unix && !windows

package vfs

// Lock does nothing where there is only one process.
func (d *Disk) Lock() error { return nil }
