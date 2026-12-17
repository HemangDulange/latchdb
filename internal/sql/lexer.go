package sql

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/HemangDulange/latchdb/internal/pgerr"
)

type tokenKind uint8

const (
	tokEOF tokenKind = iota
	tokIdent
	tokQuoted // a quoted identifier, which is never a keyword
	tokInt
	tokFloat
	tokString
	tokParam
	tokOp
)

type token struct {
	kind tokenKind
	text string // identifiers in lower case unless quoted, strings unescaped
	pos  int    // 1-based byte position
	end  int    // 1-based byte position after the token
}

type lexer struct {
	src string
	at  int
}

func isIdentStart(c rune) bool { return c == '_' || unicode.IsLetter(c) }
func isIdentPart(c rune) bool  { return isIdentStart(c) || unicode.IsDigit(c) || c == '$' }
func isDigit(c byte) bool      { return c >= '0' && c <= '9' }

func (l *lexer) peek(n int) byte {
	if l.at+n < len(l.src) {
		return l.src[l.at+n]
	}
	return 0
}

func (l *lexer) skipSpace() error {
	for l.at < len(l.src) {
		switch c := l.src[l.at]; {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			l.at++
		case c == '-' && l.peek(1) == '-':
			if i := strings.IndexByte(l.src[l.at:], '\n'); i >= 0 {
				l.at += i
			} else {
				l.at = len(l.src)
			}
		case c == '/' && l.peek(1) == '*':
			start, depth := l.at, 1
			l.at += 2
			for depth > 0 {
				switch {
				case l.at >= len(l.src):
					return pgerr.At(start+1, pgerr.SyntaxError, "unterminated /* comment")
				case l.src[l.at] == '*' && l.peek(1) == '/':
					depth--
					l.at += 2
				case l.src[l.at] == '/' && l.peek(1) == '*':
					depth++
					l.at += 2
				default:
					l.at++
				}
			}
		default:
			return nil
		}
	}
	return nil
}

// next returns the next token.
func (l *lexer) next() (token, error) {
	if err := l.skipSpace(); err != nil {
		return token{}, err
	}
	t := token{pos: l.at + 1}
	err := l.scan(&t)
	t.end = l.at + 1
	return t, err
}

func (l *lexer) scan(t *token) error {
	if l.at >= len(l.src) {
		return nil
	}
	start := l.at
	c := l.src[l.at]
	switch {
	case (c == 'e' || c == 'E') && l.peek(1) == '\'':
		l.at++
		return l.quoted(t, true)
	case c == '\'':
		return l.quoted(t, false)
	case c == '"':
		return l.quotedIdent(t)
	case isDigit(c) || c == '.' && isDigit(l.peek(1)):
		return l.number(t)
	case c == '$' && isDigit(l.peek(1)):
		l.at++
		for isDigit(l.peek(0)) {
			l.at++
		}
		t.kind, t.text = tokParam, l.src[start+1:l.at]
		return nil
	}
	r, size := utf8.DecodeRuneInString(l.src[l.at:])
	if r == utf8.RuneError && size == 1 {
		l.at++
		return pgerr.At(start+1, "22021", "invalid byte sequence for encoding \"UTF8\": 0x%02x", c)
	}
	if isIdentStart(r) {
		for l.at < len(l.src) {
			r, size := utf8.DecodeRuneInString(l.src[l.at:])
			if !isIdentPart(r) || r == utf8.RuneError {
				break
			}
			l.at += size
		}
		t.kind, t.text = tokIdent, strings.ToLower(l.src[start:l.at])
		return nil
	}
	for _, op := range []string{"<=", ">=", "<>", "!=", "||", "::"} {
		if strings.HasPrefix(l.src[l.at:], op) {
			l.at += 2
			if op == "!=" {
				op = "<>"
			}
			t.kind, t.text = tokOp, op
			return nil
		}
	}
	l.at += size
	if strings.IndexByte("+-*/%<>=(),.;[]", c) < 0 {
		return pgerr.At(start+1, pgerr.SyntaxError, "syntax error at or near \"%c\"", r)
	}
	t.kind, t.text = tokOp, string(c)
	return nil
}

func (l *lexer) quoted(t *token, escapes bool) error {
	start := l.at
	l.at++
	var b strings.Builder
	for {
		if l.at >= len(l.src) {
			return pgerr.At(start+1, pgerr.SyntaxError, "unterminated quoted string")
		}
		c := l.src[l.at]
		switch {
		case c == '\'' && l.peek(1) == '\'':
			b.WriteByte('\'')
			l.at += 2
		case c == '\'':
			l.at++
			t.kind, t.text = tokString, b.String()
			if !utf8.ValidString(t.text) {
				return pgerr.At(start+1, "22021", "invalid byte sequence for encoding \"UTF8\"")
			}
			if strings.IndexByte(t.text, 0) >= 0 {
				return pgerr.At(start+1, "22021", "strings cannot contain zero bytes")
			}
			return nil
		case c == '\\' && escapes && l.at+1 < len(l.src):
			switch e := l.peek(1); e {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			default:
				b.WriteByte(e)
			}
			l.at += 2
		default:
			b.WriteByte(c)
			l.at++
		}
	}
}

func (l *lexer) quotedIdent(t *token) error {
	start := l.at
	l.at++
	var b strings.Builder
	for {
		if l.at >= len(l.src) {
			return pgerr.At(start+1, pgerr.SyntaxError, "unterminated quoted identifier")
		}
		c := l.src[l.at]
		if c == '"' {
			if l.peek(1) != '"' {
				l.at++
				break
			}
			l.at++
		}
		b.WriteByte(c)
		l.at++
	}
	t.kind, t.text = tokQuoted, b.String()
	if t.text == "" {
		return pgerr.At(start+1, pgerr.SyntaxError, "zero-length delimited identifier")
	}
	if !utf8.ValidString(t.text) {
		return pgerr.At(start+1, "22021", "invalid byte sequence for encoding \"UTF8\"")
	}
	return nil
}

func (l *lexer) number(t *token) error {
	start := l.at
	t.kind = tokInt
	for isDigit(l.peek(0)) {
		l.at++
	}
	if l.peek(0) == '.' {
		t.kind = tokFloat
		l.at++
		for isDigit(l.peek(0)) {
			l.at++
		}
	}
	if c := l.peek(0); c == 'e' || c == 'E' {
		n := 1
		if s := l.peek(1); s == '+' || s == '-' {
			n = 2
		}
		if isDigit(l.peek(n)) {
			t.kind = tokFloat
			l.at += n
			for isDigit(l.peek(0)) {
				l.at++
			}
		}
	}
	if r, _ := utf8.DecodeRuneInString(l.src[l.at:]); isIdentStart(r) && r != utf8.RuneError {
		return pgerr.At(start+1, pgerr.SyntaxError, "trailing junk after numeric literal at or near %q", l.src[start:l.at+1])
	}
	t.text = l.src[start:l.at]
	return nil
}
