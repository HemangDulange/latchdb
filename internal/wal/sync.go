//go:build !latchdb_nosync

package wal

import "github.com/HemangDulange/latchdb/internal/vfs"

// SyncEnabled is false only in the test build that proves that the crash tests
// notice missing syncs.
const SyncEnabled = true

func syncFile(f vfs.File) error { return f.Sync() }
