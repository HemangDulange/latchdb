// Package pgwire serves sessions over the PostgreSQL wire protocol, version 3.
package pgwire

import (
	"encoding/binary"
	"math"
	"strconv"

	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/sql"
)

// PostgreSQL's numbers for types.
const (
	oidBool        = 16
	oidInt8        = 20
	oidInt2        = 21
	oidInt4        = 23
	oidText        = 25
	oidFloat4      = 700
	oidFloat8      = 701
	oidUnknown     = 705
	oidBpchar      = 1042
	oidVarchar     = 1043
	oidDate        = 1082
	oidTimestamp   = 1114
	oidTimestamptz = 1184
	oidNumeric     = 1700
)

// epoch is 2000-01-01, where PostgreSQL's binary timestamps start, in
// microseconds since 1970.
const epoch = 946684800_000000

func oidOf(t sql.Type) uint32 {
	switch t {
	case sql.Int4:
		return oidInt4
	case sql.Int8:
		return oidInt8
	case sql.Float8:
		return oidFloat8
	case sql.Bool:
		return oidBool
	case sql.Timestamp:
		return oidTimestamp
	}
	return oidText
}

func sizeOf(t sql.Type) int16 {
	switch t {
	case sql.Int4:
		return 4
	case sql.Int8, sql.Float8, sql.Timestamp:
		return 8
	case sql.Bool:
		return 1
	}
	return -1
}

// typeOfOID returns the type to use for a parameter declared by a client.
func typeOfOID(oid uint32) (sql.Type, bool) {
	switch oid {
	case 0, oidUnknown:
		return sql.Unknown, true
	case oidBool:
		return sql.Bool, true
	case oidInt2, oidInt4:
		return sql.Int4, true
	case oidInt8:
		return sql.Int8, true
	case oidFloat4, oidFloat8, oidNumeric:
		return sql.Float8, true
	case oidText, oidVarchar, oidBpchar:
		return sql.Text, true
	case oidTimestamp, oidTimestamptz, oidDate:
		return sql.Timestamp, true
	}
	return sql.Unknown, false
}

// encode appends a value that is not NULL in text or binary format.
func encode(b []byte, d sql.Datum, binaryFormat bool) []byte {
	if !binaryFormat {
		switch d.Type() {
		case sql.Int4, sql.Int8:
			return strconv.AppendInt(b, d.Int(), 10)
		case sql.Text, sql.Unknown:
			return append(b, d.Str()...)
		}
		return append(b, d.String()...)
	}
	switch d.Type() {
	case sql.Int4:
		return binary.BigEndian.AppendUint32(b, uint32(d.Int()))
	case sql.Int8:
		return binary.BigEndian.AppendUint64(b, uint64(d.Int()))
	case sql.Float8:
		return binary.BigEndian.AppendUint64(b, math.Float64bits(d.Float()))
	case sql.Bool:
		return append(b, byte(d.Int()))
	case sql.Timestamp:
		return binary.BigEndian.AppendUint64(b, uint64(d.Int()-epoch))
	}
	return append(b, d.Str()...)
}

// decode reads a parameter. Oid is the type the client declared, which can be
// narrower than t.
func decode(b []byte, t sql.Type, oid uint32, binaryFormat bool) (sql.Datum, error) {
	if !binaryFormat {
		return sql.ParseText(string(b), t)
	}
	bad := func() (sql.Datum, error) {
		return sql.Null, pgerr.New(pgerr.InvalidBinary, "incorrect binary data format for a parameter of type %v", t)
	}
	var v sql.Datum
	switch oid {
	case oidDate:
		if len(b) != 4 {
			return bad()
		}
		return sql.NewTime(int64(int32(binary.BigEndian.Uint32(b)))*86400_000000 + epoch), nil
	case oidFloat4:
		if len(b) != 4 {
			return bad()
		}
		return sql.NewFloat(float64(math.Float32frombits(binary.BigEndian.Uint32(b)))), nil
	case oidNumeric:
		return sql.Null, pgerr.New(pgerr.FeatureNotSupported, "binary format for numeric parameters is not supported")
	}
	switch t {
	case sql.Int4, sql.Int8:
		switch len(b) {
		case 2:
			v = sql.NewInt(t, int64(int16(binary.BigEndian.Uint16(b))))
		case 4:
			v = sql.NewInt(t, int64(int32(binary.BigEndian.Uint32(b))))
		case 8:
			v = sql.NewInt8(int64(binary.BigEndian.Uint64(b)))
		default:
			return bad()
		}
		return sql.Cast(v, t)
	case sql.Float8:
		if len(b) != 8 {
			return bad()
		}
		return sql.NewFloat(math.Float64frombits(binary.BigEndian.Uint64(b))), nil
	case sql.Bool:
		if len(b) != 1 {
			return bad()
		}
		return sql.NewBool(b[0] != 0), nil
	case sql.Timestamp:
		if len(b) != 8 {
			return bad()
		}
		return sql.NewTime(int64(binary.BigEndian.Uint64(b)) + epoch), nil
	}
	return sql.ParseText(string(b), sql.Text)
}
