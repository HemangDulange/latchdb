# How LatchDB works

This page follows a statement from the client down to the disk and back up after a crash. Each section says what LatchDB does, why, and how PostgreSQL does it. File names are relative to `internal/`.

## The life of a write

`UPDATE accounts SET balance = 0 WHERE id = 1`, sent by `psql`:

1. `pgwire` reads the message and hands the text to a session in `engine`.
2. `sql` turns the text into a syntax tree. `plan` checks names and types against the catalog, then picks the cheapest plan, here a lookup in the primary key.
3. `exec` runs the plan. `txn` marks the old row version as replaced and inserts a new one, with new index entries.
4. Each of these changes modifies pages in the buffer pool and appends a record to the log in memory.
5. At commit, one more record says that the transaction committed. The session waits until the log is synced up to that record.
6. Only then does the client get `UPDATE 1`. The changed pages themselves are written to the data files later.

If the power fails before step 5 is complete, the transaction never happened. If it fails after it, recovery repeats the changes from the log.

## Files and the simulated disk

**A database is a folder** with one file per table or index, log segments, and a control file. Dropping a table deletes its files.

**All file access goes through a small interface** (`vfs/vfs.go`). `vfs/disk.go` is the real disk. `vfs/sim.go` is a disk in memory that can fail on purpose. It remembers which writes have not been synced. When the power "fails", each of those may survive, vanish or be torn at a 512-byte sector, in any order. A seed determines all choices, so a failure can be repeated.

A failed sync is treated as Linux treats it: some of the unsynced data is gone for good, and syncing again will not bring it back. So after any failed sync LatchDB stops, and only recovery continues from there. PostgreSQL has done the same since 2019, after this behaviour of Linux became widely known.

## Pages

**Every file consists of 8 KB pages** (`storage/page.go`), the same size as in PostgreSQL. A page has a header, then an array of slots that grows upward, and cells with the data that grow downward from the end. Other pages refer to a row by page and slot, so a page can move its cells around without anyone noticing.

**Each page has a checksum** over its content, its file and its number. It finds damaged pages, and intact pages in the wrong place. PostgreSQL has checksums too.

## The buffer pool

**A fixed number of pages is kept in memory** (`storage/pool.go`). A page in use is pinned and cannot be evicted. To find a victim, a clock hand goes round: a page that was used since the last round gets a second chance, any other page is evicted. PostgreSQL works the same way, with a counter of up to 5 in place of a single bit.

**The log comes first.** A changed page may only be written after the log has been synced up to that page's last change. The pool asks the log to do that before each write. This is the rule that gives write-ahead logging its name.

**Eviction never waits for a latch.** The thread that needs a free place may itself hold latches that the owner of the victim is waiting for. So it only tries, and moves on to the next page.

## Tables

**A table is a heap**: rows in no particular order (`storage/heap.go`). A free-space map with one byte per page tells where there is room. The map is only a hint and is not logged. If it is wrong, a page is looked at in vain. If it is damaged, it is rebuilt.

**A row must fit in one page.** PostgreSQL moves large values to a separate table (TOAST). LatchDB leaves that out.

## Indexes

**An index is a B+tree** (`index/btree.go`). Keys are encoded so that comparing bytes gives the order of the values, for any mix of types and for descending columns (`index/key.go`). The tree therefore never needs to know about types. The address of the row is part of the key, so all keys are unique even if the values are not.

**Many threads can use a tree at once.** A thread walks down from the root and holds the latch of a page until it has the latch of the child. Readers share latches. A writer takes an exclusive latch only on the page that it changes.

**A split changes one level at a time**, from the top: if the parent has no room for another entry, it is split first. Each step leaves a valid tree and is one log record, with all the pages it touches. A crash in the middle of a split can therefore not leave half of it behind.

**Leaves are not linked to each other.** This is the largest difference from PostgreSQL's trees, which follow Lehman and Yao. A scan copies a leaf, remembers where its range of keys ends, and walks down again from the root for the next range. That costs one walk per leaf. In return, merging pages is simple, backward scans cannot deadlock, and a freed page can be reused at once. PostgreSQL must keep deleted pages until no scan can still arrive there through an old link.

**The root never moves.** When it splits, its content moves to two new children. Nothing outside of the tree needs to know.

## The log

**A log record says which bytes changed in which pages** (`wal/record.go`). It is found by comparing each page with its old version. PostgreSQL logs mostly operations, such as "insert this row", with a separate replay function for each kind. LatchDB has a single replay function for everything, which is easier to get right. The price is the comparison, which was the largest cost in the commit benchmark until unchanged blocks were skipped.

**The first change to a page after a checkpoint logs the whole page.** A crash can tear a page while it is being written: the first half is new and the second is old. Recovery then starts from the copy in the log and never looks at the torn one. PostgreSQL calls this `full_page_writes`.

**Group commit** (`Flush` and `flushTo` in `wal/log.go`): the first thread that wants to commit writes and syncs the log. Threads that arrive meanwhile wait. When the sync ends, one of them syncs for all the others. Nothing is delayed on purpose, and the busier the disk, the larger the groups.

**A checkpoint** (`tryCheckpoint` in `txn/db.go`) notes the current end of the log, writes all changed pages, syncs them, and then stores the noted position in the control file. Recovery starts there, and older log is deleted. Transactions go on meanwhile. The control file has two copies in separate sectors, written in turn, so one is always intact.

## Recovery

**Recovery only repeats, it never undoes** (`recover` in `txn/db.go`):

1. Read the control file to learn where to start.
2. Find the end of the log: the last record with a correct checksum and position. Cut off everything behind it.
3. Apply each record to its pages.
4. Take a checkpoint, so that this need not be repeated.

If the power fails during recovery, the control file still has the old starting point, and recovery starts again from the same place.

**Why nothing is undone:** each transaction has two bits in the commit log, which are stored in ordinary pages. The record of a commit sets them. Rows of a transaction without these bits are still in the table, but nobody sees them, and `VACUUM` removes them. PostgreSQL does it the same way. Databases such as MySQL's InnoDB and SQL Server change rows in place and must roll unfinished transactions back.

## Transactions

**Updating a row creates a new version** (`txn/table.go`). Each version carries the number of the transaction that created it and of the one that deleted it. A snapshot (`txn/manager.go`) records which transactions had finished when it was taken. A version is visible if its creator had committed by then and its deleter had not. So readers never wait for writers, and writers never wait for readers.

**Snapshot isolation is the default.** The whole transaction uses one snapshot. If two transactions change the same row, the second waits. When the first commits, the second fails with error `40001` and should be tried again. This prevents lost updates. PostgreSQL calls this level `REPEATABLE READ`, and its default is the weaker `READ COMMITTED`.

**`SERIALIZABLE` prevents write skew too.** In the classic example two doctors each see that the other one is on call, and both sign off. They change different rows, so nothing conflicts. Under `SERIALIZABLE` a transaction also remembers the key ranges and tables it has read. When it commits, LatchDB checks whether a transaction that committed meanwhile wrote into any of them, and if so it fails with `40001` (`validate` in `txn/tx.go`). Everything that commits could thus have run one after another, in the order of the commits.

PostgreSQL uses a different method, serializable snapshot isolation. It looks for a dangerous pattern of two conflicts in a row and allows everything else. It aborts fewer transactions, but is much harder to implement and to explain.

**Commits become visible in the order of the log** (`publish` in `txn/tx.go`), even if their threads wake up in another order. Because of that, transactions that only read are always serializable and never fail.

**Deadlocks are found when the wait begins.** A transaction that is about to wait checks whether it would, through others, be waiting for itself. If so, it fails with `40P01`. PostgreSQL waits for a second first and then checks.

**`VACUUM`** removes versions that no snapshot can see, first from the indexes and then from the table. The server also does this by itself for tables with many changes. Transaction numbers have 64 bits and never run out. PostgreSQL's have 32 bits, so it must regularly "freeze" old rows.

**No hint bits and no heap-only tuples.** PostgreSQL writes into a row that its creator has committed, to save a lookup. LatchDB keeps the status of all transactions in memory instead. PostgreSQL also avoids new index entries if an update changes no indexed column. LatchDB always adds them.

## SQL

**The parser** (`sql/parser.go`) is written by hand, as recursive descent. That makes good error messages simple: each one points to a position in the query.

**The binder** (`plan/bind.go`) finds out what each name means, checks types and reports errors with PostgreSQL's codes. Each column in a query gets a number, and expressions refer to these numbers. The optimizer can therefore move them around freely.

**The catalog** (`catalog/catalog.go`) is stored in three ordinary tables. `CREATE TABLE` can be rolled back because it only inserts rows there.

## The optimizer

**Statistics** (`engine/define.go`, `ANALYZE`): for each column the share of NULLs, the number of different values, up to 24 most common values and a histogram with 64 parts of equal size, from a sample of 30,000 rows. PostgreSQL keeps the same kinds of numbers.

**Costs** (`plan/estimate.go`, `plan/optimize.go`) count pages and rows, with PostgreSQL's constants except one: a random page costs 2 instead of 4 sequential ones, because most pages are in memory.

**The join order** (`joinOrder` in `plan/optimize.go`) is found with dynamic programming. The best plans for two tables are used to find the best for three, and so on, up to 10 tables. Larger queries join the pair with the smallest result first. PostgreSQL does the same for fewer than 12 tables and uses a genetic algorithm above that.

**For each set of tables several plans are kept**, not just the cheapest: one that delivers sorted rows, or its first row sooner, may win later. That is why `ORDER BY id DESC LIMIT 10` reads ten index entries and does not sort.

**Subqueries with `EXISTS` and `IN`** become semi joins if possible, and conditions move as close to the tables as they can.

## Running a plan

**Rows are pulled one at a time** (`exec/exec.go`). Each operator has `Open`, `Next` and `Close`, and asks the one below it for the next row. `LIMIT` just stops asking. PostgreSQL works this way too. Analytical databases pass whole blocks of values and are much faster on large scans.

**What does not fit in memory goes to disk.** A sort writes sorted parts and merges them (`exec/sort.go`). A hash join divides both sides into 16 files by a hash of the key, and then joins the files in pairs (`exec/join.go`). Aggregation works in the same way. Each operator may use 4 MB before it does this.

## The server

`pgwire/server.go` implements version 3 of PostgreSQL's protocol, with simple queries, and with prepared statements in text and binary format. Each connection is a goroutine. PostgreSQL starts a process for each, which is why it is often used with a connection pooler.

There are no passwords. So the server refuses to listen on any address other than the local machine.

## What PostgreSQL has and LatchDB does not

`READ COMMITTED`, savepoints, large values outside of the page, replication, parallel queries, other kinds of indexes, exact decimals, foreign keys, `ALTER TABLE`, users and permissions, and decades of use in production. [SQL.md](SQL.md) lists what is missing from the SQL side.
