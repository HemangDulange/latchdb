# 30 interview questions about LatchDB

Short answers, each with the file to open if the interviewer wants to see it. Try to answer before reading. [INTERNALS.md](INTERNALS.md) has the longer explanations, and all numbers are from [bench/results](../bench/results).

## The project

**1. What is LatchDB, in two sentences?**
A relational SQL database written from scratch in Go, with its own storage, transactions, optimizer and PostgreSQL-compatible server. It is tested mainly by crashing it on a simulated disk and by comparing it with SQLite.
`cmd/latchdb/main.go`

**2. What happens between typing an `UPDATE` in psql and seeing the answer?**
The protocol layer reads the message, the parser and binder turn it into a checked tree, the optimizer picks a plan, and the executor runs it. The transaction layer writes a new row version and logs the changed pages. At commit, the log is synced, and only then is the answer sent.
`internal/pgwire/server.go`, `internal/engine/session.go`, `internal/txn/tx.go`

**3. Where is it slower than SQLite, and why?**
With a single client: 12,925 against 17,333 commits per second, and 36.1 against 30.2 µs for the slowest 1% of lookups. LatchDB binds and plans a prepared statement again on each execution. Caching plans would be the next thing to try. It wins with many clients, because SQLite allows one writer at a time, and on the join, because SQLite has no hash join.
`bench/load.go`, `bench/sqlite_test.go`

**4. Is that comparison fair?**
It is as fair as I could make it, with limits that I state. Both run in the same process, on the same queries, with every commit synced. But this SQLite is a translation to Go, and the C original is probably faster. The disk also syncs unusually fast.
`bench/sqlite_test.go`

## Storage

**5. What does a page look like?**
It has 8 KB: a header with checksum, type and the position of its last log record, then slots growing up and cells growing down. Rows are addressed by page and slot, so cells can move within the page.
`internal/storage/page.go`

**6. How does the buffer pool decide what to evict?**
With a clock. Each page has a bit that is set when it is used. The hand clears set bits and takes the first unpinned page whose bit is already clear. It approximates "least recently used" without keeping a list in order on every access.
`claim` in `internal/storage/pool.go`

**7. What was tricky about eviction?**
A dirty victim must be written first, and that needs its latch. The evicting thread may hold latches that the victim's owner is waiting for, so waiting could deadlock. It only tries to get the latch and otherwise takes another page.
`flush` in `internal/storage/pool.go`

**8. Latch or lock: what is the difference?**
A latch protects a page in memory for a very short time, and the order of taking them prevents deadlocks. A lock protects a row or table until the transaction ends, and deadlocks between locks must be detected. No thread waits for a transaction while it holds a latch.
`internal/storage/pool.go`, `internal/txn/manager.go`

**9. How can many threads use the B+tree at once?**
Latch coupling: a thread keeps a page latched until it has latched the child. Inner pages are latched for reading, and only the page to be changed is latched exclusively. If a split is needed, the thread starts again and makes room from the top.
`descend` and `split` in `internal/index/btree.go`

**10. Why have the leaves no links to their neighbours?**
Links make forward scans faster but merges and backward scans hard: a thread can arrive at a page that has just been removed. Without links, a page can only be reached through its latched parent. The cost is one walk from the root per leaf.
`internal/index/cursor.go`

**11. How do you compare keys of several columns with mixed types?**
I do not. Each value is encoded so that the order of the bytes is the order of the values: integers with the sign bit flipped, text with an escaped terminator, and all bits inverted for descending columns. The tree only compares bytes.
`internal/index/key.go`

## Durability

**12. What is the write-ahead rule, and where is it enforced?**
No changed page may reach the disk before the log record of that change. Each page stores the position of its last record, and the pool makes the log durable up to there before it writes the page.
`SetBeforeWrite` and `flush` in `internal/storage/pool.go`

**13. How does group commit work?**
One thread writes and syncs the log while later ones wait. When it is done, one of those syncs for everybody who arrived meanwhile. With 8 clients that gave 36,258 commits per second, against 12,194 with a sync for each commit.
`flushTo` in `internal/wal/log.go`

**14. Why does one client gain nothing from it?**
There is nobody to share the sync with. The measurements show it: 12,925 with and 13,021 without, which is no real difference.
`bench/results/commit-runs`

**15. What is a torn page, and what do you do about it?**
A power failure can leave half of a page new and half old. The first change to a page after each checkpoint therefore logs the whole page. Recovery starts from that copy and never reads the one on disk.
`append` in `internal/wal/log.go`, `Redo` in `internal/wal/reader.go`

**16. How does recovery know where the log ends?**
Each record has a checksum and contains its own position. The first record where either is wrong is the end. Everything behind it is cut off, because an old record there could later seem to be valid.
`FindEnd` in `internal/wal/reader.go`

**17. Why is there no undo?**
Changes of unfinished transactions may be in the tables, but nobody can see them. Whether a transaction committed is stored as two bits, and the commit record sets them. Without that record, its rows do not count, and `VACUUM` removes them.
`recover` in `internal/txn/db.go`, `internal/txn/system.go`

**18. What happens if a sync fails?**
The database stops. After a failed sync, Linux may drop the data and report success the next time, so trying again could lose confirmed commits. The crash tests found one place where I had missed this: the control file.
`Stop` in `internal/wal/log.go`, `internal/txn/crash_test.go`

**19. How do you know that recovery works?**
From 20,000 simulated power failures and another 10,019 during recovery. After each, the test compares the database with what was confirmed. To make sure that the test can fail, it also runs on a build without syncing, and found violations in 161 of 200 runs. In addition, the real server was killed 120 times.
`internal/txn/crash_test.go`, `internal/vfs/sim.go`, `cmd/latchdb/e2e_test.go`

**20. `kill -9` and a power failure: is that not the same?**
No. After `kill -9` the operating system still writes what the program gave it, so a missing sync would go unnoticed. Only the simulated disk loses unsynced data. The two tests check different things.
`TestKillNine` in `cmd/latchdb/e2e_test.go`

## Transactions

**21. How does a reader avoid waiting for a writer?**
An update leaves the old version in place and adds a new one. The reader's snapshot says which transactions had finished when it was taken, and it simply ignores all others.
`sees` in `internal/txn/table.go`, `Sees` in `internal/txn/manager.go`

**22. What is write skew, and does snapshot isolation prevent it?**
Two transactions read the same data and then change different rows, and together they break a rule, such as "one doctor must be on call". Snapshot isolation allows that, because no row was changed twice. `SERIALIZABLE` does not. The crash lab shows both.
`TestWriteSkew` in `internal/txn/txn_test.go`

**23. How does your `SERIALIZABLE` work, and what is its weakness?**
A transaction remembers which key ranges and tables it has read. At commit it fails if somebody who committed meanwhile wrote into them. That is simple and correct, but it aborts some transactions that PostgreSQL's method would let through.
`validate` in `internal/txn/tx.go`

**24. How did you test that it is serializable?**
With 20,000 small random histories. For each, the test tries every order of the committed transactions until one gives the same reads and the same final data. As a check of the test itself, 134 of 2,000 histories under snapshot isolation have no such order.
`TestSerializableHistories` in `internal/txn/txn_test.go`

**25. How are deadlocks handled?**
Before a transaction waits, it follows who waits for whom. If the path leads back to itself, it fails with error `40P01`, and the others go on.
`inCycle` in `internal/txn/manager.go`

## Queries

**26. How does the optimizer choose a join order?**
With dynamic programming over sets of tables: the best plans for each smaller set are combined to get those for the larger one. That covers all orders for up to 10 tables. Above that it joins the pair with the smallest result first.
`joinOrder` in `internal/plan/optimize.go`

**27. Why does it keep more than one plan per set?**
A plan that costs more now may deliver its rows in an order that saves a sort later, or its first row sooner, which helps `LIMIT`. Only plans that are worse in every respect are dropped.
`add` in `internal/plan/optimize.go`

**28. What if a join does not fit in memory?**
Both sides are divided into 16 files by a hash of the key. Rows that match are then in files with the same number, which are joined one pair at a time. A part that is still too large is divided again. A test does this with tables at least five times the size of the buffer pool.
`start` in `internal/exec/join.go`, `TestLargerThanMemory` in `internal/engine/optimizer_test.go`

**29. How do you test SQL results without writing expected answers?**
A generator makes random tables and queries, and SQLite gives the expected result. Each of 30,000 queries runs with four different plans, which must all agree. The generator avoids points where the two databases differ on purpose, and those are documented.
`internal/engine/sqlite_test.go`, `docs/SQL.md`

**30. What was the biggest bottleneck, and what would you do next?**
After the sync, it was finding the changed bytes of a page for the log, word by word. Skipping equal blocks of 256 bytes made it 5.7 times as fast, and commits with 32 clients rose from 33,460 to 44,011 per second. Next I would cache plans for prepared statements, since planning now leads the profile of lookups.
`appendChange` in `internal/wal/record.go`
