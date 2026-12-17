package engine

import (
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
	"strings"

	"github.com/HemangDulange/latchdb/internal/catalog"
	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/plan"
	"github.com/HemangDulange/latchdb/internal/sql"
)

const (
	maxName    = 63
	maxColumns = 1600
	maxIndexed = 32
)

// define runs a statement that changes table definitions. The change becomes
// visible to the transaction itself at once and to others when it commits.
func (s *Session) define(st sql.Statement) (*Result, error) {
	cat, err := s.catalog()
	if err != nil {
		return nil, err
	}
	s.tx.MarkDDL()
	s.ddl = true
	var tag string
	switch st := st.(type) {
	case *sql.CreateTable:
		tag, err = "CREATE TABLE", s.createTable(cat, st)
	case *sql.CreateIndex:
		tag, err = "CREATE INDEX", s.createIndex(cat, st)
	case *sql.DropTable:
		tag, err = "DROP TABLE", s.dropTables(cat, st)
	case *sql.DropIndex:
		tag, err = "DROP INDEX", s.dropIndexes(cat, st)
	default:
		return nil, pgerr.New(pgerr.FeatureNotSupported, "%T is not supported", st)
	}
	if err != nil {
		return nil, err
	}
	if s.local, err = catalog.Load(s.tx.View()); err != nil {
		return nil, err
	}
	return &Result{tag: tag}, nil
}

func checkName(n sql.Name) error {
	if len(n.Text) > maxName {
		return pgerr.At(n.Pos(), "42622", "identifier %q is longer than %d bytes", n.Text, maxName)
	}
	if strings.HasPrefix(n.Text, "latch_") {
		return pgerr.At(n.Pos(), "42939", "name %q is reserved: the prefix \"latch_\" is for system tables", n.Text)
	}
	return nil
}

// freeName makes a name for an index that was not given one.
func freeName(cat *catalog.Catalog, taken map[string]bool, parts ...string) string {
	base := strings.Join(parts, "_")
	suffix := parts[len(parts)-1]
	if len(base) > maxName-3 {
		base = base[:maxName-4-len(suffix)] + "_" + suffix
	}
	name := base
	for i := 1; cat.Exists(name) || taken[name]; i++ {
		name = fmt.Sprintf("%s%d", base, i)
	}
	taken[name] = true
	return name
}

func (s *Session) createTable(cat *catalog.Catalog, st *sql.CreateTable) error {
	name := st.Table.Text
	if err := checkName(st.Table); err != nil {
		return err
	}
	if cat.Exists(name) {
		if st.IfNotExists {
			s.notice("relation %q already exists, skipping", name)
			return nil
		}
		return pgerr.At(st.Table.Pos(), pgerr.DuplicateTable, "relation %q already exists", name)
	}
	if len(st.Columns) > maxColumns {
		return pgerr.New(pgerr.TooManyColumns, "tables can have at most %d columns", maxColumns)
	}
	var cols []catalog.Column
	keys := append([]sql.TableKey(nil), st.Keys...)
	binder := plan.NewBinder(cat, nil, []sql.Datum{})
	for i, c := range st.Columns {
		if len(c.Text) > maxName {
			return pgerr.At(c.Pos(), "42622", "identifier %q is longer than %d bytes", c.Text, maxName)
		}
		for _, o := range st.Columns[:i] {
			if o.Text == c.Text {
				return pgerr.At(c.Pos(), pgerr.DuplicateColumn, "column %q specified more than once", c.Text)
			}
		}
		if c.Default != nil {
			if _, err := binder.BindDefault(c.Default, c.Type, c.Text); err != nil {
				return err
			}
		}
		cols = append(cols, catalog.Column{Name: c.Text, Type: c.Type, NotNull: c.NotNull, Default: c.DefaultSQL})
		if c.PrimaryKey {
			keys = append(keys, sql.TableKey{Primary: true, Columns: []sql.Name{c.Name}})
		}
		if c.Unique {
			keys = append(keys, sql.TableKey{Columns: []sql.Name{c.Name}})
		}
	}
	// Check the keys before creating anything.
	type index struct {
		key  sql.TableKey
		cols []catalog.IndexColumn
	}
	var indexes []index
	primary := false
	for _, k := range keys {
		if k.Primary && primary {
			return pgerr.At(k.Columns[0].Pos(), pgerr.InvalidTableDefinition, "multiple primary keys for table %q are not allowed", name)
		}
		primary = primary || k.Primary
		ic, err := indexColumns(&catalog.Table{Name: name, Columns: cols}, k.Columns, nil)
		if err != nil {
			return err
		}
		for _, c := range ic {
			cols[c.Pos].NotNull = cols[c.Pos].NotNull || k.Primary
		}
		indexes = append(indexes, index{k, ic})
	}
	v := s.tx.View()
	t, err := cat.CreateTable(v, name, cols)
	if err != nil {
		return err
	}
	if err := s.tx.Lock(t.File, true); err != nil {
		return err
	}
	taken := map[string]bool{name: true}
	for _, ix := range indexes {
		in := ix.key.Name
		switch {
		case in != "":
			if cat.Exists(in) || taken[in] {
				return pgerr.New(pgerr.DuplicateTable, "relation %q already exists", in)
			}
			taken[in] = true
		case ix.key.Primary:
			in = freeName(cat, taken, name, "pkey")
		default:
			in = freeName(cat, taken, append(append([]string{name}, columnNames(ix.key.Columns)...), "key")...)
		}
		if err := cat.CreateIndex(v, t, in, ix.cols, true, ix.key.Primary); err != nil {
			return err
		}
	}
	return nil
}

func columnNames(ns []sql.Name) []string {
	var out []string
	for _, n := range ns {
		out = append(out, n.Text)
	}
	return out
}

func indexColumns(t *catalog.Table, names []sql.Name, desc []bool) ([]catalog.IndexColumn, error) {
	if len(names) > maxIndexed {
		return nil, pgerr.New(pgerr.TooManyColumns, "cannot use more than %d columns in an index", maxIndexed)
	}
	var out []catalog.IndexColumn
	for i, n := range names {
		pos := t.Column(n.Text)
		if pos < 0 {
			return nil, pgerr.At(n.Pos(), pgerr.UndefinedColumn, "column %q does not exist", n.Text)
		}
		for _, o := range out {
			if o.Pos == pos {
				return nil, pgerr.At(n.Pos(), pgerr.DuplicateColumn, "column %q appears twice in index definition", n.Text)
			}
		}
		out = append(out, catalog.IndexColumn{Pos: pos, Desc: desc != nil && desc[i]})
	}
	return out, nil
}

func (s *Session) createIndex(cat *catalog.Catalog, st *sql.CreateIndex) error {
	if st.Index.Text != "" {
		if err := checkName(st.Index); err != nil {
			return err
		}
		if cat.Exists(st.Index.Text) {
			if st.IfNotExists {
				s.notice("relation %q already exists, skipping", st.Index.Text)
				return nil
			}
			return pgerr.At(st.Index.Pos(), pgerr.DuplicateTable, "relation %q already exists", st.Index.Text)
		}
	}
	t, err := s.table(st.Table, true)
	if err != nil {
		return err
	}
	if t.System {
		return pgerr.At(st.Table.Pos(), "42501", "permission denied: %q is a system table", t.Name)
	}
	var names []sql.Name
	var desc []bool
	for _, c := range st.Columns {
		names, desc = append(names, c.Name), append(desc, c.Desc)
	}
	cols, err := indexColumns(t, names, desc)
	if err != nil {
		return err
	}
	name := st.Index.Text
	if name == "" {
		name = freeName(cat, map[string]bool{}, append(append([]string{t.Name}, columnNames(names)...), "idx")...)
	}
	return cat.CreateIndex(s.tx.View(), copyTable(t), name, cols, st.Unique, false)
}

// copyTable makes a private copy that can be changed: the original belongs to a
// catalog that other sessions use.
func copyTable(t *catalog.Table) *catalog.Table {
	c := *t
	c.Indexes = append([]*catalog.Index(nil), t.Indexes...)
	st := *t.Store
	st.Indexes = append(st.Indexes[:0:0], t.Store.Indexes...)
	c.Store = &st
	return &c
}

func (s *Session) dropTables(cat *catalog.Catalog, st *sql.DropTable) error {
	v := s.tx.View()
	for i, n := range st.Tables {
		if cat.Tables[n.Text] == nil {
			if cat.Indexes[n.Text] != nil {
				return pgerr.At(n.Pos(), pgerr.WrongObjectType, "%q is not a table", n.Text)
			}
			if st.IfExists {
				s.notice("table %q does not exist, skipping", n.Text)
				continue
			}
			return pgerr.At(n.Pos(), pgerr.UndefinedTable, "table %q does not exist", n.Text)
		}
		for _, o := range st.Tables[:i] {
			if o.Text == n.Text {
				return pgerr.At(n.Pos(), pgerr.DuplicateTable, "table %q specified more than once", n.Text)
			}
		}
		t, err := s.table(n, true)
		if err != nil {
			return err
		}
		if t.System {
			return pgerr.At(n.Pos(), "42501", "permission denied: %q is a system table", t.Name)
		}
		if err := cat.DropTable(v, t); err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) dropIndexes(cat *catalog.Catalog, st *sql.DropIndex) error {
	for _, n := range st.Indexes {
		ix := cat.Indexes[n.Text]
		if ix == nil {
			if cat.Tables[n.Text] != nil {
				return pgerr.At(n.Pos(), pgerr.WrongObjectType, "%q is not an index", n.Text)
			}
			if st.IfExists {
				s.notice("index %q does not exist, skipping", n.Text)
				continue
			}
			return pgerr.At(n.Pos(), pgerr.UndefinedObject, "index %q does not exist", n.Text)
		}
		if ix.Table.System {
			return pgerr.At(n.Pos(), "42501", "permission denied: %q belongs to a system table", n.Text)
		}
		if ix.Primary {
			return pgerr.At(n.Pos(), "2BP01", "cannot drop index %q because the primary key of table %q requires it", n.Text, ix.Table.Name)
		}
		t, err := s.table(sql.Name{At: n.At, Text: ix.Table.Name}, true)
		if err != nil {
			return err
		}
		for _, cur := range t.Indexes { // it may have changed before the lock
			if cur.Name == n.Text {
				err = cat.DropIndex(s.tx.View(), cur)
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// tables resolves a list of names, or returns all user tables.
func (s *Session) tables(names []sql.Name, system bool) ([]sql.Name, error) {
	if len(names) > 0 {
		return names, nil
	}
	cat, err := s.catalog()
	if err != nil {
		return nil, err
	}
	for n, t := range cat.Tables {
		if system || !t.System {
			names = append(names, sql.Name{Text: n})
		}
	}
	sort.Slice(names, func(i, j int) bool { return names[i].Text < names[j].Text })
	return names, nil
}

// vacuum handles each table in a transaction of its own.
func (s *Session) vacuum(st *sql.Vacuum) error {
	if s.tx != nil {
		return pgerr.New(pgerr.ActiveTransaction, "VACUUM cannot run inside a transaction block")
	}
	names, err := s.tables(st.Tables, true)
	if err != nil {
		return err
	}
	for _, n := range names {
		s.begin()
		t, err := s.table(n, false)
		if err == nil {
			_, err = s.tx.Vacuum(t.Store, t.KeysOf)
		}
		if err == nil && st.Analyze && !t.System {
			err = s.analyze([]sql.Name{n})
		}
		if err != nil {
			s.rollback()
			if len(st.Tables) == 0 && pgerr.CodeOf(err) == pgerr.UndefinedTable {
				continue // dropped in the meantime
			}
			return err
		}
		if err := s.commit(); err != nil {
			return err
		}
	}
	return nil
}

// sampleRows is how many rows ANALYZE looks at closely.
const sampleRows = 30000

// analyze collects statistics.
func (s *Session) analyze(names []sql.Name) error {
	names, err := s.tables(names, false)
	if err != nil {
		return err
	}
	for _, n := range names {
		t, err := s.table(n, false)
		if err != nil {
			return err
		}
		if t.System {
			continue
		}
		st, err := s.sample(t)
		if err != nil {
			return err
		}
		cat, err := s.catalog()
		if err != nil {
			return err
		}
		s.tx.MarkDDL()
		if err := cat.SaveStats(s.tx.View(), t, st); err != nil {
			return err
		}
	}
	if s.explicit || s.local != nil {
		s.local, err = catalog.Load(s.tx.View())
	}
	return err
}

// sampled is a value with its row's position in the table.
type sampled struct {
	d   sql.Datum
	pos int
}

func (s *Session) sample(t *catalog.Table) (*catalog.Stats, error) {
	rng := rand.New(rand.NewPCG(uint64(t.File), 1)) // the same table gives the same statistics
	cols := make([][]sampled, len(t.Columns))
	row := make([]sql.Datum, len(t.Columns))
	n := 0
	scan := s.tx.View().Scan(t.Store)
	for scan.Next() {
		at := n
		if n++; at >= sampleRows {
			if at = rng.IntN(n); at >= sampleRows {
				continue
			}
		}
		if err := t.DecodeRow(scan.Row(), row, nil); err != nil {
			return nil, err
		}
		for i, d := range row {
			if at == len(cols[i]) {
				cols[i] = append(cols[i], sampled{d, n})
			} else {
				cols[i][at] = sampled{d, n}
			}
		}
	}
	if err := scan.Err(); err != nil {
		return nil, err
	}
	pages, err := t.Store.Heap.Pages()
	if err != nil {
		return nil, err
	}
	st := &catalog.Stats{Rows: float64(n), Pages: float64(pages)}
	for _, c := range cols {
		st.Columns = append(st.Columns, columnStats(c, n))
	}
	return st, nil
}

// columnStats describes a column from a sample of a table with total rows.
func columnStats(sample []sampled, total int) catalog.ColumnStats {
	var c catalog.ColumnStats
	if len(sample) == 0 {
		return c
	}
	all := float64(len(sample))
	var vals []sampled
	width := 0
	for _, v := range sample {
		if !v.d.IsNull() {
			vals = append(vals, v)
			width += 8 + len(v.d.Str())
		}
	}
	c.NullFrac = 1 - float64(len(vals))/all
	if len(vals) == 0 {
		return c
	}
	c.Width = float64(width) / float64(len(vals))
	sort.Slice(vals, func(i, j int) bool {
		if d := sql.Compare(vals[i].d, vals[j].d); d != 0 {
			return d < 0
		}
		return vals[i].pos < vals[j].pos
	})

	// Count runs of equal values.
	type run struct{ from, n int }
	var runs []run
	for i := range vals {
		if i > 0 && sql.Compare(vals[i].d, vals[i-1].d) == 0 {
			runs[len(runs)-1].n++
		} else {
			runs = append(runs, run{i, 1})
		}
	}
	once := 0
	for _, r := range runs {
		if r.n == 1 {
			once++
		}
	}
	// The estimator of Haas and Stokes, as used by PostgreSQL: values seen only
	// once hint at values not seen at all.
	m, d, f1 := float64(len(vals)), float64(len(runs)), float64(once)
	rows := float64(total) * (1 - c.NullFrac)
	if c.Distinct = d; m < rows {
		c.Distinct = min(rows, m*d/(m-f1+f1*m/rows))
	}

	// Values clearly more frequent than the average are kept by themselves.
	byCount := append([]run(nil), runs...)
	sort.SliceStable(byCount, func(i, j int) bool { return byCount[i].n > byCount[j].n })
	common := map[int]bool{}
	for _, r := range byCount {
		if len(common) == catalog.MaxCommon || r.n < 2 || len(runs) > catalog.MaxCommon && float64(r.n) < 1.25*m/d {
			break
		}
		common[r.from] = true
		c.Common = append(c.Common, catalog.Common{Value: vals[r.from].d, Frac: float64(r.n) / all})
	}
	var rest []sql.Datum
	for _, r := range runs {
		if !common[r.from] {
			for i := range r.n {
				rest = append(rest, vals[r.from+i].d)
			}
		}
	}
	if len(rest) >= 2 {
		k := min(catalog.MaxBounds, len(rest))
		for i := range k {
			c.Bounds = append(c.Bounds, rest[i*(len(rest)-1)/(k-1)])
		}
	}

	// Correlation between the order of the values and that of the rows.
	byPos := make([]int, len(vals))
	for i := range byPos {
		byPos[i] = i
	}
	sort.Slice(byPos, func(i, j int) bool { return vals[byPos[i]].pos < vals[byPos[j]].pos })
	var dot float64
	mean := (m - 1) / 2
	for place, i := range byPos {
		dot += (float64(place) - mean) * (float64(i) - mean)
	}
	if v := m * (m*m - 1) / 12; v > 0 {
		c.Order = dot / v
	}
	if math.IsNaN(c.Order) {
		c.Order = 0
	}
	return c
}
