package index

import (
	"bytes"

	"github.com/HemangDulange/latchdb/internal/storage"
)

// Range is a set of consecutive keys. A nil limit is open.
type Range struct {
	Lo, Hi []byte
	LoExcl bool // leave out Lo itself
	HiIncl bool // include Hi itself
}

// Cursor walks over a range of keys in either direction. It copies one leaf at
// a time and holds no latch between calls. It sees every key that is there for
// the whole duration of the scan exactly once; keys that come or go meanwhile
// may or may not be seen.
type Cursor struct {
	t       *Tree
	r       Range
	reverse bool
	started bool
	done    bool
	buf     storage.Page
	at      spot
	pos     int
	err     error
}

// Scan returns a cursor before the first entry of the range, or after the last
// one if reverse is set.
func (t *Tree) Scan(r Range, reverse bool) *Cursor {
	return &Cursor{t: t, r: r, reverse: reverse, buf: make(storage.Page, storage.PageSize)}
}

// load copies the leaf that s leads to.
func (c *Cursor) load(s seek) bool {
	at, err := c.t.descend(s, 0, nil, true)
	if err != nil {
		c.err, c.done = err, true
		return false
	}
	copy(c.buf, at.f.Page())
	c.t.pool.RUnlatch(at.f)
	c.at = at
	return true
}

// Next advances the cursor. It returns false at the end or on an error.
func (c *Cursor) Next() bool {
	if c.done {
		return false
	}
	step := 1
	if c.reverse {
		step = -1
	}
	if !c.started {
		c.started = true
		if !c.start() {
			return false
		}
	} else {
		c.pos += step
	}
	for c.pos < 0 || c.pos >= c.buf.NumSlots() {
		s := seek{key: c.at.upper}
		if c.reverse {
			s = seek{key: c.at.lower, mode: seekBelow}
		}
		if s.key == nil || c.beyond(s.key) {
			c.done = true
			return false
		}
		if !c.load(s) {
			return false
		}
		// The new leaf may have grown by a merge, so find the place again.
		c.pos = lowerBound(c.buf, s.key)
		if c.reverse {
			c.pos--
		}
	}
	if c.beyond(c.Key()) {
		c.done = true
		return false
	}
	return true
}

// start loads the first leaf and moves to the first entry of the range.
func (c *Cursor) start() bool {
	if !c.reverse {
		if c.r.Lo == nil {
			return c.load(seek{mode: seekFirst})
		}
		if !c.load(seek{key: c.r.Lo}) {
			return false
		}
		i, found := find(c.buf, c.r.Lo)
		if found && c.r.LoExcl {
			i++
		}
		c.pos = i
		return true
	}
	if c.r.Hi == nil {
		if !c.load(seek{mode: seekLast}) {
			return false
		}
		c.pos = c.buf.NumSlots() - 1
		return true
	}
	s := seek{key: c.r.Hi, mode: seekBelow}
	if c.r.HiIncl {
		s.mode = seekKey
	}
	if !c.load(s) {
		return false
	}
	i, found := find(c.buf, c.r.Hi)
	if !found || !c.r.HiIncl {
		i--
	}
	c.pos = i
	return true
}

// beyond reports whether key is past the far end of the range.
func (c *Cursor) beyond(key []byte) bool {
	if !c.reverse {
		if c.r.Hi == nil {
			return false
		}
		d := bytes.Compare(key, c.r.Hi)
		return d > 0 || d == 0 && !c.r.HiIncl
	}
	if c.r.Lo == nil {
		return false
	}
	d := bytes.Compare(key, c.r.Lo)
	return d < 0 || d == 0 && c.r.LoExcl
}

// Key returns the current key. It is valid until the next call to Next.
func (c *Cursor) Key() []byte { return leafKey(c.buf.Cell(c.pos)) }

// Value returns the current value. It is valid until the next call to Next.
func (c *Cursor) Value() []byte { return leafValue(c.buf.Cell(c.pos)) }

// Err returns the error that ended the scan early, if any.
func (c *Cursor) Err() error { return c.err }
