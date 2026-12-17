// Package index provides B+tree indexes and the key encoding they use.
package index

import (
	"encoding/binary"
	"errors"
	"math"

	"github.com/HemangDulange/latchdb/internal/storage"
)

// Keys are byte strings whose order under bytes.Compare equals the SQL order of
// the column values they encode. Each column is a tag byte followed by its
// value; concatenating columns gives a multi-column key. NULL sorts after every
// value, as in PostgreSQL. A descending column has all its bytes inverted.
const (
	tagValue = 0x01
	tagNull  = 0x02
)

// ErrBadKey means a key does not decode.
var ErrBadKey = errors.New("index key is malformed")

// invert flips the bytes of a column that was appended after position from.
func invert(b []byte, from int, desc bool) []byte {
	if desc {
		for i := from; i < len(b); i++ {
			b[i] = ^b[i]
		}
	}
	return b
}

// AppendNull appends a NULL.
func AppendNull(b []byte, desc bool) []byte {
	return invert(append(b, tagNull), len(b), desc)
}

// AppendInt appends an integer, or a timestamp in microseconds.
func AppendInt(b []byte, v int64, desc bool) []byte {
	out := binary.BigEndian.AppendUint64(append(b, tagValue), uint64(v)^1<<63)
	return invert(out, len(b), desc)
}

// AppendFloat appends a float. NaN sorts above everything else and the two
// zeros are equal, as in PostgreSQL.
func AppendFloat(b []byte, v float64, desc bool) []byte {
	if v == 0 {
		v = 0 // turns -0 into +0
	}
	if v != v {
		v = math.NaN()
	}
	u := math.Float64bits(v)
	if u>>63 == 1 {
		u = ^u
	} else {
		u ^= 1 << 63
	}
	return invert(binary.BigEndian.AppendUint64(append(b, tagValue), u), len(b), desc)
}

// AppendBool appends a boolean; false sorts first.
func AppendBool(b []byte, v bool, desc bool) []byte {
	c := byte(0)
	if v {
		c = 1
	}
	return invert(append(b, tagValue, c), len(b), desc)
}

// AppendText appends a string. A zero byte is written as 00 FF and the string
// ends with 00 01, so a string sorts before its extensions.
func AppendText(b []byte, v string, desc bool) []byte {
	out := append(b, tagValue)
	for i := 0; i < len(v); i++ {
		out = append(out, v[i])
		if v[i] == 0 {
			out = append(out, 0xff)
		}
	}
	return invert(append(out, 0, 1), len(b), desc)
}

// AppendRID appends a tuple address, which makes equal keys distinct.
func AppendRID(b []byte, r storage.RID) []byte {
	b = binary.BigEndian.AppendUint32(b, uint32(r.Page))
	return binary.BigEndian.AppendUint16(b, r.Slot)
}

// RIDSize is the length of what AppendRID appends.
const RIDSize = 6

// SplitRID separates a key from the tuple address at its end.
func SplitRID(b []byte) ([]byte, storage.RID, error) {
	if len(b) < RIDSize {
		return nil, storage.RID{}, ErrBadKey
	}
	at := len(b) - RIDSize
	return b[:at], storage.RID{
		Page: storage.PageNo(binary.BigEndian.Uint32(b[at:])),
		Slot: binary.BigEndian.Uint16(b[at+4:]),
	}, nil
}

// Decoder reads columns back from a key.
type Decoder struct{ rest []byte }

// NewDecoder returns a decoder for a key.
func NewDecoder(b []byte) *Decoder { return &Decoder{b} }

// Rest returns what has not been decoded yet.
func (d *Decoder) Rest() []byte { return d.rest }

// take returns the next n bytes of a column.
func (d *Decoder) take(n int, desc bool) ([]byte, error) {
	if len(d.rest) < n {
		return nil, ErrBadKey
	}
	out := invert(append([]byte(nil), d.rest[:n]...), 0, desc)
	d.rest = d.rest[n:]
	return out, nil
}

// Null reads a column's tag and reports whether the column is NULL. It must be
// called before the method that reads the value.
func (d *Decoder) Null(desc bool) (bool, error) {
	t, err := d.take(1, desc)
	if err != nil || t[0] != tagNull && t[0] != tagValue {
		return false, ErrBadKey
	}
	return t[0] == tagNull, nil
}

// Int reads an integer.
func (d *Decoder) Int(desc bool) (int64, error) {
	b, err := d.take(8, desc)
	if err != nil {
		return 0, err
	}
	return int64(binary.BigEndian.Uint64(b) ^ 1<<63), nil
}

// Float reads a float.
func (d *Decoder) Float(desc bool) (float64, error) {
	b, err := d.take(8, desc)
	if err != nil {
		return 0, err
	}
	u := binary.BigEndian.Uint64(b)
	if u>>63 == 1 {
		u ^= 1 << 63
	} else {
		u = ^u
	}
	return math.Float64frombits(u), nil
}

// Bool reads a boolean.
func (d *Decoder) Bool(desc bool) (bool, error) {
	b, err := d.take(1, desc)
	if err != nil {
		return false, err
	}
	return b[0] != 0, nil
}

// Text reads a string.
func (d *Decoder) Text(desc bool) (string, error) {
	var out []byte
	for {
		c, err := d.take(1, desc)
		if err != nil {
			return "", err
		}
		if c[0] != 0 {
			out = append(out, c[0])
			continue
		}
		if c, err = d.take(1, desc); err != nil {
			return "", err
		}
		switch c[0] {
		case 1:
			return string(out), nil
		case 0xff:
			out = append(out, 0)
		default:
			return "", ErrBadKey
		}
	}
}

// PrefixEnd returns the smallest key greater than every key that starts with
// prefix, or nil if there is none.
func PrefixEnd(prefix []byte) []byte {
	end := append([]byte(nil), prefix...)
	for i := len(end) - 1; i >= 0; i-- {
		if end[i] != 0xff {
			end[i]++
			return end[:i+1]
		}
	}
	return nil
}
