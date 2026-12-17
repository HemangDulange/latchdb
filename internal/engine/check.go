package engine

import (
	"fmt"
	"sort"

	"github.com/HemangDulange/latchdb/internal/catalog"
	"github.com/HemangDulange/latchdb/internal/sql"
	"github.com/HemangDulange/latchdb/internal/storage"
	"github.com/HemangDulange/latchdb/internal/txn"
)

// Report is the result of Check.
type Report struct {
	Lines    []string // one per table and index
	Problems []string
}

// Check verifies every page, the structure of every table and index, and that
// tables and indexes agree with each other. Nobody may use the database
// meanwhile.
func (e *Engine) Check() (Report, error) {
	var r Report
	cat, err := e.Catalog()
	if err != nil {
		return r, err
	}
	var names []string
	for n := range cat.Tables {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		e.checkTable(cat.Tables[n], &r)
	}
	return r, nil
}

func (e *Engine) checkTable(t *catalog.Table, r *Report) {
	bad := func(format string, args ...any) {
		if len(r.Problems) < 100 {
			r.Problems = append(r.Problems, fmt.Sprintf("table %s: ", t.Name)+fmt.Sprintf(format, args...))
		}
	}
	versions, err := t.Store.Heap.Check()
	if err != nil {
		bad("%v", err)
		return
	}
	pages, err := t.Store.Heap.Pages()
	if err != nil {
		bad("%v", err)
		return
	}
	r.Lines = append(r.Lines, fmt.Sprintf("table %s: %d pages, %d row versions", t.Name, pages, versions))

	// Each version that counts must be in every index under its key, and each
	// index entry must point to a version with that key.
	type place struct {
		index int
		rid   storage.RID
	}
	keys := map[place]string{}
	row := make([]sql.Datum, len(t.Columns))
	err = e.DB.EachVersion(t.Store, func(v txn.RowVersion) error {
		rid, live := v.RID, v.Live
		if err := t.DecodeRow(v.Row, row, nil); err != nil {
			bad("row at %v: %v", rid, err)
			return nil
		}
		for i, c := range t.Columns {
			if live && c.NotNull && row[i].IsNull() {
				bad("row at %v has a NULL in column %s", rid, c.Name)
			}
		}
		for i, k := range t.Keys(row) {
			keys[place{i, rid}] = string(k.Bytes)
			if !live {
				continue
			}
			if ok, err := txn.HasEntry(t.Store.Indexes[i], k, rid); err != nil {
				return err
			} else if !ok {
				bad("row at %v is missing from index %s", rid, t.Indexes[i].Name)
			}
		}
		return nil
	})
	if err != nil {
		bad("%v", err)
	}
	for i, ix := range t.Indexes {
		info, err := ix.Store.Tree.Check()
		if err != nil {
			bad("%v", err)
			continue
		}
		r.Lines = append(r.Lines, fmt.Sprintf("index %s: %d entries, height %d, %d leaf pages %d%% full, %d free pages",
			ix.Name, info.Entries, info.Height, info.Leaves, info.LeafUsedPart, info.Free))
		err = txn.EachEntry(ix.Store, func(key []byte, rid storage.RID) error {
			if want, ok := keys[place{i, rid}]; !ok {
				bad("index %s points to %v, where there is no row", ix.Name, rid)
			} else if want != string(key) {
				bad("index %s has the wrong key for the row at %v", ix.Name, rid)
			}
			return nil
		})
		if err != nil {
			bad("%v", err)
		}
	}
}
