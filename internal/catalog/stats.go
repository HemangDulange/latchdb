package catalog

import (
	"encoding/json"
	"unicode/utf8"

	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/sql"
)

// Stats describe a table's content as of the last ANALYZE.
type Stats struct {
	Rows    float64
	Pages   float64
	Columns []ColumnStats
}

// ColumnStats describe one column.
type ColumnStats struct {
	NullFrac float64
	Distinct float64 // estimated number of different values
	Width    float64 // average size in bytes
	Common   []Common
	// Bounds divide the values that are not in Common into parts with the same
	// number of rows: an equi-depth histogram.
	Bounds []sql.Datum
	// Order is how well the order of rows in the table follows the values, from
	// -1 to 1. Index scans over well-ordered columns read few pages.
	Order float64
}

// Common is a frequent value.
type Common struct {
	Value sql.Datum
	Frac  float64 // share of all rows
}

// Limits that keep the statistics of a column within a row.
const (
	MaxCommon = 24
	MaxBounds = 65
	maxSample = 40 // longer texts are cut in bounds and never count as common
)

type jsonColumn struct {
	NullFrac, Distinct, Width, Order float64
	Common                           []string  `json:",omitempty"`
	Fracs                            []float64 `json:",omitempty"`
	Bounds                           []string  `json:",omitempty"`
}

type jsonTable struct{ Rows, Pages float64 }

// encode returns the text stored for each position: -1 is the table itself.
func (s *Stats) encode() (map[int]string, error) {
	out := map[int]string{}
	b, err := json.Marshal(jsonTable{s.Rows, s.Pages})
	if err != nil {
		return nil, err
	}
	out[-1] = string(b)
	for i, c := range s.Columns {
		jc := jsonColumn{NullFrac: c.NullFrac, Distinct: c.Distinct, Width: c.Width, Order: c.Order}
		for _, m := range c.Common {
			if v := m.Value.String(); len(v) <= maxSample {
				jc.Common = append(jc.Common, v)
				jc.Fracs = append(jc.Fracs, m.Frac)
			}
		}
		for _, d := range c.Bounds {
			v := d.String()
			for len(v) > maxSample || !utf8.ValidString(v) {
				v = v[:min(len(v)-1, maxSample)]
			}
			jc.Bounds = append(jc.Bounds, v)
		}
		if b, err = json.Marshal(jc); err != nil {
			return nil, err
		}
		out[i] = string(b)
	}
	return out, nil
}

// addStats reads one stored piece of statistics.
func (t *Table) addStats(pos int, s string) error {
	if t.Stats == nil {
		t.Stats = &Stats{Columns: make([]ColumnStats, len(t.Columns))}
	}
	bad := pgerr.New(pgerr.DataCorrupted, "statistics of table %q are malformed", t.Name)
	if pos < 0 {
		var j jsonTable
		if err := json.Unmarshal([]byte(s), &j); err != nil {
			return bad
		}
		t.Stats.Rows, t.Stats.Pages = j.Rows, j.Pages
		return nil
	}
	var jc jsonColumn
	if err := json.Unmarshal([]byte(s), &jc); err != nil || pos >= len(t.Columns) || len(jc.Common) != len(jc.Fracs) {
		return bad
	}
	c := ColumnStats{NullFrac: jc.NullFrac, Distinct: jc.Distinct, Width: jc.Width, Order: jc.Order}
	for k, v := range jc.Common {
		d, err := sql.ParseText(v, t.Columns[pos].Type)
		if err != nil {
			return bad
		}
		c.Common = append(c.Common, Common{d, jc.Fracs[k]})
	}
	for _, v := range jc.Bounds {
		d, err := sql.ParseText(v, t.Columns[pos].Type)
		if err != nil {
			return bad
		}
		c.Bounds = append(c.Bounds, d)
	}
	t.Stats.Columns[pos] = c
	return nil
}
