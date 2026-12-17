// Package pgerr defines errors that carry a PostgreSQL error code.
package pgerr

import (
	"errors"
	"fmt"
)

// Error is an error as a PostgreSQL client sees it.
type Error struct {
	Code     string // SQLSTATE
	Message  string
	Detail   string
	Hint     string
	Position int // 1-based character position in the query, 0 if unknown
}

func (e *Error) Error() string { return fmt.Sprintf("%s (SQLSTATE %s)", e.Message, e.Code) }

// New returns an error with a code.
func New(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// At returns an error with a code and a position in the query.
func At(pos int, code, format string, args ...any) *Error {
	e := New(code, format, args...)
	e.Position = pos
	return e
}

// WithDetail adds a detail line.
func (e *Error) WithDetail(format string, args ...any) *Error {
	e.Detail = fmt.Sprintf(format, args...)
	return e
}

// WithHint adds a hint.
func (e *Error) WithHint(format string, args ...any) *Error {
	e.Hint = fmt.Sprintf(format, args...)
	return e
}

// From converts any error. One without a code becomes an internal error.
func From(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Code: InternalError, Message: err.Error()}
}

// CodeOf returns the SQLSTATE of an error, or "" for nil.
func CodeOf(err error) string {
	if err == nil {
		return ""
	}
	return From(err).Code
}

// The error codes in use, named as in the PostgreSQL manual.
const (
	ConnectionFailure          = "08006"
	ProtocolViolation          = "08P01"
	FeatureNotSupported        = "0A000"
	CardinalityViolation       = "21000"
	StringTooLong              = "22001"
	NumericOutOfRange          = "22003"
	InvalidDatetimeFormat      = "22007"
	DatetimeOverflow           = "22008"
	DivisionByZero             = "22012"
	InvalidParameterValue      = "22023"
	InvalidEscape              = "22025"
	InvalidTextRepresentation  = "22P02"
	InvalidBinary              = "22P03"
	InvalidRowCountInLimit     = "2201W"
	InvalidRowCountInOffset    = "2201X"
	NotNullViolation           = "23502"
	UniqueViolation            = "23505"
	ActiveTransaction          = "25001"
	ReadOnlyTransaction        = "25006"
	NoActiveTransaction        = "25P01"
	InFailedTransaction        = "25P02"
	InvalidStatementName       = "26000"
	InvalidCursorName          = "34000"
	SerializationFailure       = "40001"
	DeadlockDetected           = "40P01"
	SyntaxError                = "42601"
	AmbiguousColumn            = "42702"
	UndefinedColumn            = "42703"
	UndefinedObject            = "42704"
	DuplicateColumn            = "42701"
	DuplicateAlias             = "42712"
	GroupingError              = "42803"
	DatatypeMismatch           = "42804"
	WrongObjectType            = "42809"
	UndefinedFunction          = "42883"
	UndefinedTable             = "42P01"
	UndefinedParameter         = "42P02"
	DuplicatePreparedStatement = "42P05"
	DuplicateTable             = "42P07"
	InvalidColumnReference     = "42P10"
	InvalidTableDefinition     = "42P16"
	IndeterminateDatatype      = "42P18"
	ProgramLimitExceeded       = "54000"
	StatementTooComplex        = "54001"
	TooManyColumns             = "54011"
	ObjectInUse                = "55006"
	QueryCanceled              = "57014"
	AdminShutdown              = "57P01"
	InternalError              = "XX000"
	DataCorrupted              = "XX001"
)
