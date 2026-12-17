//go:build latchdb_nosync

package wal

import "github.com/HemangDulange/latchdb/internal/vfs"

// SyncEnabled is false in this build: the log claims to be durable without
// syncing. It is only for checking that the crash tests notice.
const SyncEnabled = false

func syncFile(vfs.File) error { return nil }
