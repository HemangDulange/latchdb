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
