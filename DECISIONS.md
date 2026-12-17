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
