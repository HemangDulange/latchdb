package main

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/HemangDulange/latchdb/internal/catalog"
	"github.com/HemangDulange/latchdb/internal/engine"
	"github.com/HemangDulange/latchdb/internal/index"
	"github.com/HemangDulange/latchdb/internal/sql"
	"github.com/HemangDulange/latchdb/internal/storage"
	"github.com/HemangDulange/latchdb/internal/txn"
	"github.com/HemangDulange/latchdb/internal/vfs"
)

// pageDump shows one page in detail, or a line for every page of a file. It
// reads what is on disk, which can be older than what the log would restore.
func pageDump(args []string) error {
	if len(args) < 2 {
		return errors.New("usage: latchdb page-dump DIR FILE [PAGE]")
	}
	disk, err := dirArg(args)
	if err != nil {
		return err
	}
	id, err := parseFile(args[1])
	if err != nil {
		return fmt.Errorf("%q is not a file number such as rel-20", args[1])
	}
	file := storage.FileID(id)
	store := storage.NewStore(disk)
	pages, err := store.Pages(file)
	if err != nil {
		return err
	}
	// The catalog tells how to read rows. It is loaded in an overlay, like check
	// does, so a damaged database can still be dumped if it opens at all.
	var tab *catalog.Table
	if e, _, err := engine.Open(vfs.NewOverlay(disk), engine.Options{}); err == nil {
		if cat, err := e.Catalog(); err == nil {
			for _, t := range cat.Tables {
				if t.File == file {
					tab = t
					fmt.Printf("%s is table %s\n", storage.FileName(file), t.Name)
				}
			}
			for _, ix := range cat.Indexes {
				if ix.File == file {
					fmt.Printf("%s is index %s on %s\n", storage.FileName(file), ix.Name, ix.Table.Name)
				}
			}
		}
	}
	buf := make(storage.Page, storage.PageSize)
	if len(args) == 2 {
		for n := range pages {
			line := fmt.Sprintf("page %d: ", n)
			if err := store.ReadPage(storage.PageID{File: file, No: n}, buf); err != nil {
				fmt.Println(line + err.Error())
				continue
			}
			line += fmt.Sprintf("%v, lsn %d", buf.Type(), buf.LSN())
			if t := buf.Type(); t == storage.PageHeap || t == storage.PageTree {
				line += fmt.Sprintf(", %d slots, %d bytes free", buf.NumSlots(), buf.Free())
				if t == storage.PageTree {
					line += fmt.Sprintf(", level %d", buf.Level())
				}
			}
			fmt.Println(line)
		}
		return nil
	}
	n, err := strconv.ParseUint(args[2], 10, 32)
	if err != nil {
		return err
	}
	if err := store.ReadPage(storage.PageID{File: file, No: storage.PageNo(n)}, buf); err != nil {
		return err
	}
	fmt.Printf("page %d: %v, lsn %d\n", n, buf.Type(), buf.LSN())
	switch buf.Type() {
	case storage.PageHeap:
		for i := range buf.NumSlots() {
			c := buf.Cell(i)
			if c == nil {
				fmt.Printf("  slot %d: unused\n", i)
				continue
			}
			head, row := txn.DescribeVersion(c)
			text := fmt.Sprintf("%d bytes", len(row))
			if tab != nil {
				vals := make([]sql.Datum, len(tab.Columns))
				if err := tab.DecodeRow(row, vals, nil); err == nil {
					text = ""
					for j, d := range vals {
						if j > 0 {
							text += ", "
						}
						text += d.Literal()
					}
					text = "(" + text + ")"
				}
			}
			fmt.Printf("  slot %d: %s %s\n", i, head, text)
		}
	case storage.PageTree:
		for _, l := range index.DescribeNode(buf) {
			fmt.Println("  " + l)
		}
	default:
		for i := range 8 {
			fmt.Printf("  word %d: %d\n", i, buf.Word(i))
		}
	}
	return nil
}
