package sql

import (
	"math"
	"strings"
	"testing"

	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/testseed"
)

var samples = []string{
	`SELECT a.b, count(*), sum(DISTINCT x) AS "Total" FROM t a LEFT JOIN u ON a.id = u.id WHERE x > 1.5e3 AND NOT y GROUP BY 1 HAVING count(*) > 2 ORDER BY 2 DESC NULLS LAST LIMIT 10 OFFSET 5`,
	`INSERT INTO t (a, b) VALUES (1, 'it''s'), (DEFAULT, $1) RETURNING *`,
	`UPDATE t SET a = a + 1, b = DEFAULT WHERE c IN (1,2,3) OR d NOT BETWEEN 1 AND 2`,
	`DELETE FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.id = t.id) AND x IS NOT NULL`,
	`CREATE TABLE IF NOT EXISTS t (id BIGINT PRIMARY KEY, n DOUBLE PRECISION DEFAULT 1 + 2 NOT NULL, s TEXT UNIQUE, UNIQUE (n, s))`,
	`CREATE UNIQUE INDEX i ON t (a DESC, b); DROP INDEX IF EXISTS i; BEGIN ISOLATION LEVEL SERIALIZABLE; COMMIT`,
	`SELECT CASE WHEN a THEN 1 ELSE 2 END, x::text || 'é', CAST(y AS bigint), -3 % 2, $1 FROM (SELECT * FROM t) q (a, x), generate_series(1, 10) g /* c /* nested */ */ -- end`,
	`EXPLAIN (ANALYZE, FORMAT JSON) SELECT x LIKE 'a%' , (SELECT max(y) FROM t) FROM ((t JOIN u USING (id)) CROSS JOIN v)`,
	`VALUES (1, 'a'), (2, NULL); SET TIME ZONE 'UTC'; SHOW server_version; VACUUM ANALYZE t; SELECT timestamp '2024-01-02 03:04:05.6'`,
}

func TestParseSamples(t *testing.T) {
	for _, s := range samples {
		if _, err := Parse(s); err != nil {
			t.Errorf("%s\n%v", s, err)
		}
	}
}

func TestParseErrors(t *testing.T) {
	for _, c := range []struct {
		q, code string
		pos     int
	}{
		{"SELEC 1", pgerr.SyntaxError, 1},
		{"SELECT 1 +", pgerr.SyntaxError, 11},
		{"SELECT * FROM t WHERE", pgerr.SyntaxError, 22},
		{"SELECT 'abc", pgerr.SyntaxError, 8},
		{"SELECT 1 1", pgerr.SyntaxError, 10},
		{"SELECT 12abc", pgerr.SyntaxError, 8},
		{"SELECT a FROM t ORDER a", pgerr.SyntaxError, 23},
		{"CREATE TABLE t (a blob)", pgerr.UndefinedObject, 19},
		{"SELECT 1 UNION SELECT 2", pgerr.FeatureNotSupported, 10},
		{"SELECT " + strings.Repeat("(", 2000) + "1" + strings.Repeat(")", 2000), pgerr.StatementTooComplex, -1},
		{"SELECT 1" + strings.Repeat("+1", 5000), pgerr.StatementTooComplex, -1},
		{"SELECT 1 < 2 < 3", pgerr.SyntaxError, 14},
	} {
		_, err := Parse(c.q)
		e := pgerr.From(err)
		if err == nil || e.Code != c.code || c.pos >= 0 && e.Position != c.pos {
			t.Errorf("%.40s: got %v at %d, want %s at %d", c.q, err, e.Position, c.code, c.pos)
		}
	}
}

// parseAny parses any input and fails the test if that panics.
func parseAny(t *testing.T, in string) {
	defer func() {
		if p := recover(); p != nil {
			t.Fatalf("parser panicked on %q: %v", in, p)
		}
	}()
	if _, err := Parse(in); err != nil && pgerr.CodeOf(err) == pgerr.InternalError {
		t.Fatalf("%q gave an internal error: %v", in, err)
	}
	_, _ = ParseExpr(in)
}

// TestParserNeverPanics feeds the parser random bytes, random tokens and
// damaged statements.
func TestParserNeverPanics(t *testing.T) {
	rng := testseed.Rand(testseed.Get(t))
	var words []string
	for _, s := range samples {
		words = append(words, strings.Fields(s)...)
	}
	for w := range reserved {
		words = append(words, w)
	}
	words = append(words, "(", ")", ",", ";", "'", `"`, "$", "$1", ".", "::", "||", "/*", "--", "1e", "0x", "é", "\x00", "\xff", "e'\\")
	n := 400000
	if testseed.Race {
		n = 60000
	}
	for i := range n {
		var in string
		switch i % 3 {
		case 0:
			b := make([]byte, rng.IntN(40))
			for j := range b {
				b[j] = byte(rng.Uint32())
			}
			in = string(b)
		case 1:
			var b strings.Builder
			for range rng.IntN(25) {
				b.WriteString(words[rng.IntN(len(words))])
				if rng.IntN(4) > 0 {
					b.WriteByte(' ')
				}
			}
			in = b.String()
		default:
			b := []byte(samples[rng.IntN(len(samples))])
			for range 1 + rng.IntN(3) {
				at := rng.IntN(len(b))
				switch rng.IntN(3) {
				case 0:
					b[at] = byte(rng.Uint32())
				case 1:
					b = append(b[:at], b[min(len(b), at+rng.IntN(10)):]...)
				default:
					b = append(b[:at], append([]byte(words[rng.IntN(len(words))]), b[at:]...)...)
				}
				if len(b) == 0 {
					b = []byte(" ")
				}
			}
			in = string(b)
		}
		parseAny(t, in)
	}
}

func FuzzParse(f *testing.F) {
	for _, s := range samples {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) { parseAny(t, in) })
}

func TestFormatFloat(t *testing.T) {
	for _, c := range []struct {
		f float64
		s string
	}{
		{0, "0"}, {1, "1"}, {-1.5, "-1.5"}, {0.1, "0.1"}, {1e14, "100000000000000"}, {1e15, "1e+15"}, {123456789012345678, "1.2345678901234568e+17"},
		{0.0001, "0.0001"}, {0.00001, "1e-05"}, {math.Inf(-1), "-Infinity"}, {math.NaN(), "NaN"}, {1.0 / 3, "0.3333333333333333"},
	} {
		if got := FormatFloat(c.f); got != c.s {
			t.Errorf("%v: got %s, want %s", c.f, got, c.s)
		}
	}
}
