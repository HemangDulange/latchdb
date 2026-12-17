// Package catalog knows the tables and indexes of a database. Their definitions
// are stored in LatchDB's own tables.
package catalog

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/HemangDulange/latchdb/internal/index"
	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/sql"
	"github.com/HemangDulange/latchdb/internal/txn"
)

// A stored row is a bitmap of NULLs followed by the values that are not NULL.
// Integers and timestamps are variable-length, floats take 8 bytes, booleans 1,
// and texts have a length in front.

// EncodeRow appends the stored form of a row to b.
func (t *Table) EncodeRow(b []byte, row []sql.Datum) []byte {
	at := len(b)
	for range (len(row) + 7) / 8 {
		b = append(b, 0)
	}
	for i, d := range row {
		if d.IsNull() {
			b[at+i/8] |= 1 << (i % 8)
			continue
		}
		switch t.Columns[i].Type {
		case sql.Float8:
			b = binary.LittleEndian.AppendUint64(b, math.Float64bits(d.Float()))
		case sql.Bool:
			b = append(b, byte(d.Int()))
		case sql.Text:
			b = binary.AppendUvarint(b, uint64(len(d.Str())))
			b = append(b, d.Str()...)
		default:
			b = binary.AppendVarint(b, d.Int())
		}
	}
	return b
}

// DecodeRow reads a stored row into out. Place says where each column goes, or
// -1 if it is not needed; nil puts all columns in their order.
func (t *Table) DecodeRow(b []byte, out []sql.Datum, place []int) error {
	n := len(t.Columns)
	bits := (n + 7) / 8
	if len(b) < bits {
		return t.malformed()
	}
	nulls, b := b[:bits], b[bits:]
	for i := range n {
		at := i
		if place != nil {
			at = place[i]
		}
		want := at >= 0
		if nulls[i/8]&(1<<(i%8)) != 0 {
			if want {
				out[at] = sql.Null
			}
			continue
		}
		switch typ := t.Columns[i].Type; typ {
		case sql.Float8:
			if len(b) < 8 {
				return t.malformed()
			}
			if want {
				out[at] = sql.NewFloat(math.Float64frombits(binary.LittleEndian.Uint64(b)))
			}
			b = b[8:]
		case sql.Bool:
			if len(b) < 1 {
				return t.malformed()
			}
			if want {
				out[at] = sql.NewBool(b[0] != 0)
			}
			b = b[1:]
		case sql.Text:
			l, w := binary.Uvarint(b)
			if w <= 0 || uint64(len(b)-w) < l {
				return t.malformed()
			}
			if want {
				out[at] = sql.NewText(string(b[w : w+int(l)]))
			}
			b = b[w+int(l):]
		default:
			v, w := binary.Varint(b)
			if w <= 0 {
				return t.malformed()
			}
			if want {
				out[at] = sql.NewInt(typ, v)
			}
			b = b[w:]
		}
	}
	return nil
}

func (t *Table) malformed() error {
	return fmt.Errorf("table %q: %w", t.Name, pgerr.New(pgerr.DataCorrupted, "stored row is malformed"))
}

// AppendKey appends one column value to an index key.
func AppendKey(b []byte, d sql.Datum, desc bool) []byte {
	if d.IsNull() {
		return index.AppendNull(b, desc)
	}
	switch d.Type() {
	case sql.Float8:
		return index.AppendFloat(b, d.Float(), desc)
	case sql.Bool:
		return index.AppendBool(b, d.Bool(), desc)
	case sql.Text:
		return index.AppendText(b, d.Str(), desc)
	}
	return index.AppendInt(b, d.Int(), desc)
}

// Key computes a row's key in an index.
func (ix *Index) Key(row []sql.Datum) txn.Key {
	var k txn.Key
	for _, c := range ix.Columns {
		k.Bytes = AppendKey(k.Bytes, row[c.Pos], c.Desc)
		k.HasNull = k.HasNull || row[c.Pos].IsNull()
	}
	return k
}

// Keys computes a row's key for each index of the table.
func (t *Table) Keys(row []sql.Datum) []txn.Key {
	keys := make([]txn.Key, len(t.Indexes))
	for i, ix := range t.Indexes {
		keys[i] = ix.Key(row)
	}
	return keys
}

// KeysOf is Keys for a row in stored form.
func (t *Table) KeysOf(b []byte) ([]txn.Key, error) {
	row := make([]sql.Datum, len(t.Columns))
	if err := t.DecodeRow(b, row, nil); err != nil {
		return nil, err
	}
	return t.Keys(row), nil
}
