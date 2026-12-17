package catalog

import (
	"fmt"
	"sort"

	"github.com/HemangDulange/latchdb/internal/index"
	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/sql"
	"github.com/HemangDulange/latchdb/internal/storage"
	"github.com/HemangDulange/latchdb/internal/txn"
)

// Column is a table column.
type Column struct {
	Name    string
	Type    sql.Type
	NotNull bool
	Default string // source text of the default expression, or empty
}

// IndexColumn is a column of an index.
type IndexColumn struct {
	Pos  int // position in the table
	Desc bool
}

// Index is an index on a table.
type Index struct {
	Name    string
	File    storage.FileID
	Table   *Table
	Primary bool
	Columns []IndexColumn
	Store   *txn.Index
}

// Table is a table.
type Table struct {
	Name    string
	File    storage.FileID
	System  bool // cannot be changed by users
	Columns []Column
	Indexes []*Index
	Store   *txn.Table
	Stats   *Stats // nil before the first ANALYZE
}

// Column finds a column by name, or returns -1.
func (t *Table) Column(name string) int {
	for i, c := range t.Columns {
		if c.Name == name {
			return i
		}
	}
	return -1
}

// Catalog is the set of tables and indexes as of some moment. It is never
// changed after it is loaded.
type Catalog struct {
	Tables  map[string]*Table
	Indexes map[string]*Index
	Epoch   uint64 // txn.DB.Epoch when it was loaded
}

// The system tables have fixed files.
const (
	relationsFile = txn.FirstUserFile + iota
	relationsIndexFile
	columnsFile
	statisticsFile
	numSystemFiles = iota
)

func systemTable(name string, file storage.FileID, cols ...Column) *Table {
	return &Table{Name: name, File: file, System: true, Columns: cols}
}

// systemTables describes the tables that hold the catalog. Indexes are stored
// as relations with a parent, and their columns as columns whose name is that
// of the table's column.
func systemTables() (relations, columns, statistics *Table) {
	i4 := func(n string) Column { return Column{Name: n, Type: sql.Int4, NotNull: true} }
	tx := func(n string) Column { return Column{Name: n, Type: sql.Text, NotNull: true} }
	bo := func(n string) Column { return Column{Name: n, Type: sql.Bool, NotNull: true} }
	relations = systemTable("latch_relations", relationsFile,
		i4("file"), tx("name"), tx("kind"), i4("parent"), bo("is_unique"), bo("is_primary"))
	relations.Indexes = []*Index{{Name: "latch_relations_name_key", File: relationsIndexFile, Table: relations,
		Columns: []IndexColumn{{Pos: 1}}}}
	columns = systemTable("latch_columns", columnsFile,
		i4("relation"), i4("position"), tx("name"), tx("type"), bo("not_null"), Column{Name: "default_expr", Type: sql.Text}, bo("descending"))
	statistics = systemTable("latch_statistics", statisticsFile, i4("relation"), i4("position"), tx("data"))
	return relations, columns, statistics
}

func (t *Table) open(db *txn.DB) {
	t.Store = &txn.Table{Heap: storage.OpenHeap(db.Pool, t.File)}
	for _, ix := range t.Indexes {
		if ix.Store == nil {
			ix.Store = &txn.Index{Tree: index.Open(db.Pool, ix.File), Unique: ix.Name == "latch_relations_name_key", Name: ix.Name}
		}
		t.Store.Indexes = append(t.Store.Indexes, ix.Store)
	}
}

// Bootstrap creates the empty system tables in a new database.
func Bootstrap(db *txn.DB) error {
	for i := range storage.FileID(numSystemFiles) {
		id, err := db.NewFileID()
		if err != nil {
			return err
		}
		if id != relationsFile+i {
			return fmt.Errorf("system file has number %d, want %d", id, relationsFile+i)
		}
		if id == relationsIndexFile {
			_, err = index.Create(db.Pool, id)
		} else {
			_, err = storage.CreateHeap(db.Pool, id)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Load reads the catalog as a view sees it.
func Load(v txn.View) (*Catalog, error) {
	db := v.Tx().DB()
	c := &Catalog{Tables: map[string]*Table{}, Indexes: map[string]*Index{}}
	relations, columns, statistics := systemTables()
	tables := map[int64]*Table{}
	for _, t := range []*Table{relations, columns, statistics} {
		t.open(db)
		c.Tables[t.Name] = t
	}
	c.Indexes[relations.Indexes[0].Name] = relations.Indexes[0]
	indexes := map[int64]*Index{}
	parents := map[int64]int64{}
	var order []int64
	err := relations.each(v, func(_ storage.RID, r []sql.Datum) error {
		file, name := r[0].Int(), r[1].Str()
		if r[2].Str() == "table" {
			t := &Table{Name: name, File: storage.FileID(file)}
			tables[file], c.Tables[name] = t, t
			return nil
		}
		ix := &Index{Name: name, File: storage.FileID(file), Primary: r[5].Bool()}
		ix.Store = &txn.Index{Tree: index.Open(db.Pool, ix.File), Unique: r[4].Bool(), Name: name}
		indexes[file], c.Indexes[name], parents[file] = ix, ix, r[3].Int()
		order = append(order, file)
		return nil
	})
	if err != nil {
		return nil, err
	}
	var rows [][]sql.Datum
	err = columns.each(v, func(_ storage.RID, r []sql.Datum) error {
		rows = append(rows, append([]sql.Datum(nil), r...))
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i][1].Int() < rows[j][1].Int() })
	for _, r := range rows {
		t := tables[r[0].Int()]
		if t == nil {
			continue
		}
		typ, ok := sql.TypeByName(r[3].Str())
		if !ok {
			return nil, pgerr.New(pgerr.DataCorrupted, "column %q has unknown type %q", r[2].Str(), r[3].Str())
		}
		t.Columns = append(t.Columns, Column{Name: r[2].Str(), Type: typ, NotNull: r[4].Bool(), Default: r[5].Str()})
	}
	sort.Slice(order, func(i, j int) bool { return order[i] < order[j] })
	for _, file := range order {
		ix := indexes[file]
		if ix.Table = tables[parents[file]]; ix.Table == nil {
			return nil, pgerr.New(pgerr.DataCorrupted, "index %q has no table", ix.Name)
		}
		ix.Table.Indexes = append(ix.Table.Indexes, ix)
	}
	for _, r := range rows {
		if ix := indexes[r[0].Int()]; ix != nil {
			pos := ix.Table.Column(r[2].Str())
			if pos < 0 {
				return nil, pgerr.New(pgerr.DataCorrupted, "index %q has an unknown column %q", ix.Name, r[2].Str())
			}
			ix.Columns = append(ix.Columns, IndexColumn{Pos: pos, Desc: r[6].Bool()})
		}
	}
	for _, t := range tables {
		t.open(db)
	}
	err = statistics.each(v, func(_ storage.RID, r []sql.Datum) error {
		if t := tables[r[0].Int()]; t != nil {
			return t.addStats(int(r[1].Int()), r[2].Str())
		}
		return nil
	})
	return c, err
}

// each calls fn for every row of a table. The row is reused between calls.
func (t *Table) each(v txn.View, fn func(storage.RID, []sql.Datum) error) error {
	row := make([]sql.Datum, len(t.Columns))
	s := v.Scan(t.Store)
	for s.Next() {
		if err := t.DecodeRow(s.Row(), row, nil); err != nil {
			return err
		}
		if err := fn(s.RID(), row); err != nil {
			return err
		}
	}
	return s.Err()
}

func (t *Table) insert(v txn.View, row ...sql.Datum) error {
	_, err := v.Insert(t.Store, t.EncodeRow(nil, row), t.Keys(row))
	return err
}

// deleteWhere removes the rows whose first column has a given value.
func (t *Table) deleteWhere(v txn.View, first int64) error {
	return t.each(v, func(rid storage.RID, r []sql.Datum) error {
		if r[0].Int() != first {
			return nil
		}
		_, err := v.Delete(t.Store, rid, t.Keys(r))
		return err
	})
}

func (c *Catalog) addRelation(v txn.View, file storage.FileID, name, kind string, parent storage.FileID, unique, primary bool) error {
	err := c.Tables["latch_relations"].insert(v, sql.NewInt4(int64(file)), sql.NewText(name), sql.NewText(kind),
		sql.NewInt4(int64(parent)), sql.NewBool(unique), sql.NewBool(primary))
	if pgerr.CodeOf(err) == pgerr.UniqueViolation {
		return pgerr.New(pgerr.DuplicateTable, "relation %q already exists", name)
	}
	return err
}

func (c *Catalog) addColumn(v txn.View, rel storage.FileID, pos int, col Column, desc bool) error {
	def := sql.Null
	if col.Default != "" {
		def = sql.NewText(col.Default)
	}
	return c.Tables["latch_columns"].insert(v, sql.NewInt4(int64(rel)), sql.NewInt4(int64(pos)), sql.NewText(col.Name),
		sql.NewText(col.Type.String()), sql.NewBool(col.NotNull), def, sql.NewBool(desc))
}

// Exists reports whether a table or index has a name.
func (c *Catalog) Exists(name string) bool { return c.Tables[name] != nil || c.Indexes[name] != nil }

// CreateTable makes a table without indexes.
func (c *Catalog) CreateTable(v txn.View, name string, cols []Column) (*Table, error) {
	file, err := v.Tx().CreateFile()
	if err != nil {
		return nil, err
	}
	if _, err := storage.CreateHeap(v.Tx().DB().Pool, file); err != nil {
		return nil, err
	}
	if err := c.addRelation(v, file, name, "table", 0, false, false); err != nil {
		return nil, err
	}
	for i, col := range cols {
		if err := c.addColumn(v, file, i, col, false); err != nil {
			return nil, err
		}
	}
	t := &Table{Name: name, File: file, Columns: cols}
	t.open(v.Tx().DB())
	return t, nil
}

// CreateIndex makes an index and fills it. The caller holds the table's
// exclusive lock.
func (c *Catalog) CreateIndex(v txn.View, t *Table, name string, cols []IndexColumn, unique, primary bool) error {
	db := v.Tx().DB()
	file, err := v.Tx().CreateFile()
	if err != nil {
		return err
	}
	tree, err := index.Create(db.Pool, file)
	if err != nil {
		return err
	}
	if err := c.addRelation(v, file, name, "index", t.File, unique, primary); err != nil {
		return err
	}
	for i, ic := range cols {
		if err := c.addColumn(v, file, i, t.Columns[ic.Pos], ic.Desc); err != nil {
			return err
		}
	}
	ix := &Index{Name: name, File: file, Table: t, Primary: primary, Columns: cols,
		Store: &txn.Index{Tree: tree, Unique: unique, Name: name}}
	row := make([]sql.Datum, len(t.Columns))
	err = v.AddIndexEntries(t.Store, ix.Store, func(b []byte) (txn.Key, error) {
		if err := t.DecodeRow(b, row, nil); err != nil {
			return txn.Key{}, err
		}
		return ix.Key(row), nil
	})
	if err != nil {
		return err
	}
	t.Indexes = append(t.Indexes, ix)
	t.Store.Indexes = append(t.Store.Indexes, ix.Store)
	return nil
}

// DropIndex removes an index. The caller holds the table's exclusive lock.
func (c *Catalog) DropIndex(v txn.View, ix *Index) error {
	for _, name := range []string{"latch_relations", "latch_columns"} {
		if err := c.Tables[name].deleteWhere(v, int64(ix.File)); err != nil {
			return err
		}
	}
	return v.Tx().DropFile(ix.File)
}

// DropTable removes a table with its indexes. The caller holds the table's
// exclusive lock.
func (c *Catalog) DropTable(v txn.View, t *Table) error {
	for _, ix := range t.Indexes {
		if err := c.DropIndex(v, ix); err != nil {
			return err
		}
	}
	for _, name := range []string{"latch_relations", "latch_columns", "latch_statistics"} {
		if err := c.Tables[name].deleteWhere(v, int64(t.File)); err != nil {
			return err
		}
	}
	return v.Tx().DropFile(t.File)
}

// SaveStats replaces a table's statistics.
func (c *Catalog) SaveStats(v txn.View, t *Table, st *Stats) error {
	rel := c.Tables["latch_statistics"]
	if err := rel.deleteWhere(v, int64(t.File)); err != nil {
		return err
	}
	parts, err := st.encode()
	if err != nil {
		return err
	}
	for pos := -1; pos < len(st.Columns); pos++ {
		if err := rel.insert(v, sql.NewInt4(int64(t.File)), sql.NewInt4(int64(pos)), sql.NewText(parts[pos])); err != nil {
			return err
		}
	}
	return nil
}

// RemoveOrphans deletes files that belong to no table or index. They are left
// over when a crash cuts off a transaction that creates a table, or comes
// between the commit of a DROP and the deletion of the file.
func (c *Catalog) RemoveOrphans(db *txn.DB) (int, error) {
	known := map[storage.FileID]bool{txn.SystemFile: true}
	for _, t := range c.Tables {
		known[t.File] = true
	}
	for _, ix := range c.Indexes {
		known[ix.File] = true
	}
	files, err := db.Store.Files()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, f := range files {
		if known[f] {
			continue
		}
		if err := db.Pool.DropFile(f); err != nil {
			return n, err
		}
		if err := db.Store.Drop(f); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
