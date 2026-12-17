# Decisions

One line each: what was chosen, and why.

## Process
- Eight queued "Continue" messages and the "Ship it" message arrived while Phase 1 was running. Each "Continue" was taken as the go-ahead for one phase, and shipping waits until all phases are done, so that nothing unfinished is published.
- The module path is `github.com/HemangDulange/latchdb`, the repository named in the "Ship it" message.
- Commits use the workspace's configured git identity, because no email address was given.
- Randomized tests take a fresh seed on each run and print it; `LATCHDB_SEED` replays it. Single-threaded tests replay exactly. Tests with real goroutines replay the same operations, but the scheduler decides the interleaving.

## Phase 1: storage
- A database is a directory with one file per table or index, not one big file: dropping a relation is deleting a file, and a scan is page 0 to n.
- A simulated crash keeps a random subset of unsynced writes in random order, torn at 512-byte sectors, because a sector is the unit that disks write atomically.
- Unsynced name changes survive as a prefix, because real file systems journal them in order.
- After a failed sync the simulated disk drops some of the pending writes for good, as Linux does, so retrying a sync can never look like a fix.
- The checksum covers the page's file and number, which also catches pages written to the wrong place.
- An all-zero page is valid: the file system creates those when a later page is written first.
- A victim of eviction is never waited for, only tried, because its owner may be waiting for a latch that the evicting thread holds.
- All page changes go through a batch that latches everything first and cannot fail once it starts changing pages; the log will use the same boundary for its atomic records.
- The free-space map is a hint with one byte per page; a damaged map page is rebuilt from the heap.
- Tuples must fit in a page (8164 bytes). There is no out-of-line storage for large values.
- B+tree leaves have no sibling links. A scan copies a leaf and descends again for the next key range: one extra descent per leaf, in exchange for simple merges, no deadlocks in backward scans and immediate reuse of merged pages.
- The B+tree root never moves, so nothing outside the index needs to know about a root split.
- A split or merge changes one level at a time, and the tree is valid after each step.
- Pages merge below 25% full, and only if the result is at most 75% full, to avoid splitting again at once.
- Pages split 90/10 at the right edge, so increasing keys fill pages well.
- An index entry may be at most a quarter of a page (2034 bytes), which guarantees that one split makes enough room.
- NULL sorts last in indexes, as in PostgreSQL.

## Phase 2: durability
- Log records hold byte-range differences of pages, computed by comparing before and after. One generic redo routine then covers every kind of change, and a B+tree split is one record with all its pages.
- Redo takes every page from its full image in the log and never reads the old page, so torn pages need no special case.
- The unused middle of a page is zeroed when its full image is logged, so that the image can leave it out without redo ending up with different bytes.
- An LSN is segment number times segment size plus offset, and a record never crosses segments, so a reader always knows where to look.
- Recovery cuts off everything behind the last valid record before writing new ones, because a stale record could later line up with a new one.
- The log is synced once before redo starts: after a killed process the log may only be in the operating system's cache, and data pages must not overtake it.
- A page is marked dirty before its change is logged, so a checkpoint starting in between cannot miss it.
- Committing sets two bits in a commit-log page, and those bits travel in the commit record. Commit status thus needs no recovery code of its own.
- Transaction numbers are 64 bits wide and reserved 1024 at a time, so there is no wraparound and no number is reused after a crash.
- Any failed checkpoint stops the database, because a failed sync may have dropped writes. The crash harness found that a failed sync of the control file did not do so at first; its seeds are regression tests.
- The free-space map is not logged. A torn map page fails its checksum and is rebuilt.
- The build tag `latchdb_nosync` turns off log syncs. A test builds it and expects the crash harness to report lost commits.
- `go test` does 20,000 single-threaded crash runs; under `-race` it does 2,000, because those harnesses have one thread each and the detector makes them ten times slower.

## Phase 3: transactions
- Every row version carries the number and statement of its creator and deleter. Rollback changes no rows: versions of a transaction without a commit record simply do not count.
- Updates always write a new version and new index entries. There is no counterpart to PostgreSQL's heap-only tuples.
- Commit status is kept in memory as a copy of the commit log (2 bits per transaction), because almost every row read needs it. Hint bits in rows would have to be logged.
- Snapshot isolation is the default, where PostgreSQL has READ COMMITTED: the specification asks for it. `SHOW transaction_isolation` calls it "repeatable read", which is PostgreSQL's name for the same guarantee.
- SERIALIZABLE checks at commit whether a concurrent committed transaction wrote into anything that was read. The commit order is then a valid serial order. This can abort more than PostgreSQL's SSI does, but is much simpler to argue about.
- Read-only transactions are never aborted. That is only right because commits become visible in exactly their log order, so each snapshot is a prefix of the commit order.
- The check includes writers at any isolation level, so a SERIALIZABLE transaction is protected from non-serializable ones too.
- After 1,000 keys or ranges in one index a transaction counts as having touched all of it, which bounds memory.
- Deadlocks are found when a transaction starts to wait, by walking the wait-for graph. There is no timeout, and the transaction that closes the cycle is the victim.
- Inserting a key whose old row was deleted by a concurrent commit but is still visible to the inserter fails with 40001. PostgreSQL allows it, and the transaction then sees two rows with the same primary key. The history test found this.
- The history test replays by seed; two transactions waiting for the same row may still wake up in either order.

## Phase 4: SQL
- `modernc.org/sqlite` is pinned to v1.40.1, the newest release tried that builds with Go 1.24. It is imported only by tests.
- Table definitions are kept in three ordinary tables with fixed files. Sessions share an immutable copy in memory that is reloaded when a committed transaction changed a definition.
- `CREATE` and `DROP` are transactional because they only write catalog rows; files are deleted after commit. Files without a catalog row are removed at startup.
- Names start with `latch_` only for system tables, and users cannot change those with SQL.
- There is no `NUMERIC`: decimals are `DOUBLE PRECISION`. This is the largest difference from PostgreSQL and is listed first in docs/SQL.md.
- A prepared statement is bound and planned again on each execution, with the actual values. That gives better plans and cannot go stale when tables change.
- Every column in a query has a number that is unique in the statement. Expressions refer to numbers, not positions, which lets the optimizer reorder joins freely.
- Expressions are compiled to closures once per execution.
- A nested loop passes values to its right side under new column numbers, so that a correlated subquery elsewhere cannot overwrite them.
- Parser nesting is limited to 500 levels, so that hostile input cannot exhaust the stack.
- VACUUM of a table runs in its own transaction, and not inside BEGIN, as in PostgreSQL.

## Phase 5: optimizer
- Inner joins are ordered by dynamic programming over all subsets of up to 10 tables; larger blocks are joined greedily. Pairs without a join condition are only considered where nothing else connects them.
- A left join is never reordered with its surroundings, but it becomes an inner join if a condition above it rejects NULLs.
- `EXISTS`, `NOT EXISTS` and `IN` without grouping or limits run as semi and anti joins. `NOT IN` stays a subquery, because a NULL in its result makes it unknown.
- Plans for one set of tables are kept apart only by cost, start-up cost and sort order. The start-up cost is what makes `ORDER BY ... LIMIT` use an index.
- Costs follow PostgreSQL's constants, except that a random page costs 2 and not 4, because most pages are in memory.
- `ANALYZE` reads the whole table and samples 30,000 rows. It stores up to 24 common values and a histogram of 64 parts per column.
- Sorts, hash joins and aggregations each get 4 MB before they write to temporary files. A part that is still too large is divided again up to five times; after that its rows share a few keys and are handled in memory.
- The right rows of a merge join that share a key are kept in memory, whatever their number.
- Each random query in the SQLite test runs with four plans: the chosen one, two picked at random (one with 2 kB of memory, so that everything spills), and the query as written. The test also fails if a kind of plan node was not exercised.
- The worst plan in the benchmark is the most expensive one that the optimizer itself considers, not an artificial one. Plans that run for more than 60 seconds are stopped and reported as such.

## Phase 6: server and tools
- `github.com/jackc/pgx/v5` is pinned to v5.7.6 for Go 1.24. Like SQLite it is imported only by tests, and a test checks that the program depends on nothing but the standard library.
- The server has no passwords, so it refuses to listen on any address that is not loopback.
- The default port is 5433, next to a PostgreSQL server that may already use 5432.
- For a simple query the last completion message is sent only after the commit is on disk, because clients take it as confirmation.
- A lock on a file in the data directory keeps a second process out. The operating system releases it even after `kill -9`.
- `latchdb check` and `page-dump` recover the database in memory on top of the files, so they never change them.
- The server vacuums and analyzes a table when more than 50 rows plus a fifth of the table have changed, PostgreSQL's rule, looking every 10 seconds.
- Canceling also interrupts a wait for a row or table lock.
- Tests that need `psql` or `psycopg` are skipped where these are not installed, unless `LATCHDB_REQUIRE_CLIENTS` is set, as it is in CI on Linux.
- psql's `\d` commands do not work, because they query PostgreSQL's own catalog tables. The shell has `.tables` and `.schema`.

## Phase 7: crash lab
- The engine runs in the page itself as WebAssembly (1.5 MB compressed), on the same simulated disk as the crash tests. There is no server.
- The part that describes the database's inner state is ordinary Go in `internal/lab`, with normal Go tests; `wasm/` only passes calls through.
- Recovery runs at once when the plug is pulled. The page then walks through what it really did, record by record, instead of playing a canned animation.
- The log strip shows the log since the last checkpoint, because that is exactly what recovery replays.
- The buffer pool has only 32 pages, so that eviction can be watched.
- Queries stop after 15 seconds, because a page cannot do anything else while one computes.
- The engine file is compressed by the build and unpacked by the page, so that it does not depend on the web server's settings. This needs a browser from 2023 or later.
- `crash-lab.html` holds everything, fonts and engine included, and works from the disk.
- Long logs are replayed in at most 24 steps.
- Design: the log is a strip of chart-recorder paper that tears at the last synced byte. Yellow is used for the plug only, crimson for lost data only.

## Phase 8: finish
- The benchmark runs inside of one process, without the network, because that is how SQLite works. The same Go code drives both databases.
- SQLite runs in WAL mode with `synchronous=FULL`, its fastest mode that still syncs every commit, so that the reference is as strong as possible.
- Commit rates before and after the optimization were measured in turn, three times each. A single run before and after had suggested a larger gain than was real, because the machine's speed drifts.
- The page comparison was optimized, not the disk sync, which was the largest share of the commit time but belongs to the machine.
- The README tables are printed by `go run ./bench -tables` from the committed files, and a test compares them.
- The release also contains the crash lab as a single file, which is useful without a network.
- The release is built on Windows, so that the workflow can run the program before it publishes it.
- The demo GIF is filmed by `web/scripts/demo.mjs`, so it can be made again when the page changes.
- Windows refuses to delete an open file. The first run there failed because a test left one open. The simulated disk now refuses it too, so the crash tests prove on every system that the engine closes files first.
- A change that asks for a page it already holds gets an error instead of waiting for itself forever. Only damaged files lead there. GitHub's Ubuntu machine found it in the build without syncing; the seed is a regression test.
- The release workflow also accepts a release that was made on GitHub's website, and a manual start only tries the build.
