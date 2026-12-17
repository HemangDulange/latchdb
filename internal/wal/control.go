package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/HemangDulange/latchdb/internal/vfs"
)

// The control file says where redo starts. It has two copies, each in a sector
// of its own, that are written in turn. A crash can spoil only the copy being
// written, and then the older one still points to a valid, earlier redo point.
const (
	// ControlName is the name of the control file.
	ControlName    = "control"
	controlMagic   = 0x4c415443 // "CTAL"
	controlVersion = 1
	controlSize    = 40
)

// Control is the content of the control file.
type Control struct {
	Seq         uint64 // increases with every write
	Redo        LSN
	SegmentSize int
}

// ErrNoControl means there is no database in the directory.
var ErrNoControl = errors.New("no control file")

// ReadControl returns the newest valid copy.
func ReadControl(fsys vfs.FS) (Control, error) {
	f, err := fsys.Open(ControlName, false)
	if errors.Is(err, vfs.ErrNotExist) {
		return Control{}, ErrNoControl
	}
	if err != nil {
		return Control{}, err
	}
	defer f.Close()
	var best Control
	for i := range int64(2) {
		b := make([]byte, controlSize)
		if _, err := f.ReadAt(b, i*vfs.SectorSize); err == io.EOF {
			continue
		} else if err != nil {
			return Control{}, err
		}
		if binary.LittleEndian.Uint32(b) != controlMagic || binary.LittleEndian.Uint32(b[4:]) != recordCRC(b) {
			continue
		}
		if v := binary.LittleEndian.Uint32(b[32:]); v != controlVersion {
			return Control{}, fmt.Errorf("database format %d is not supported, want %d", v, controlVersion)
		}
		c := Control{
			Seq:         binary.LittleEndian.Uint64(b[8:]),
			Redo:        binary.LittleEndian.Uint64(b[16:]),
			SegmentSize: int(binary.LittleEndian.Uint64(b[24:])),
		}
		if c.Seq > best.Seq {
			best = c
		}
	}
	if best.Seq == 0 {
		return Control{}, ErrNoControl
	}
	return best, nil
}

// WriteControl durably replaces the older copy.
func WriteControl(fsys vfs.FS, c Control) error {
	f, err := fsys.Open(ControlName, true)
	if err != nil {
		return err
	}
	defer f.Close()
	b := make([]byte, controlSize)
	binary.LittleEndian.PutUint32(b, controlMagic)
	binary.LittleEndian.PutUint64(b[8:], c.Seq)
	binary.LittleEndian.PutUint64(b[16:], c.Redo)
	binary.LittleEndian.PutUint64(b[24:], uint64(c.SegmentSize))
	binary.LittleEndian.PutUint32(b[32:], controlVersion)
	binary.LittleEndian.PutUint32(b[4:], recordCRC(b))
	if _, err := f.WriteAt(b, int64(c.Seq%2)*vfs.SectorSize); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return fsys.SyncDir()
}
