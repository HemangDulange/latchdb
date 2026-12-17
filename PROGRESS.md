# Progress

- [x] Phase 1: Storage (VFS, simulated disk, pages, buffer pool, heap, B+tree)
- [x] Phase 2: Durability (log, group commit, checkpoints, recovery)
- [ ] Phase 3: Transactions (MVCC, isolation levels, deadlocks, vacuum)
- [ ] Phase 4: SQL (lexer, parser, catalog, types, executor)
- [ ] Phase 5: Optimizer (statistics, cost model, join ordering, spilling)
- [ ] Phase 6: Server and shell (PostgreSQL wire protocol, tools)
- [ ] Phase 7: Crash lab (WebAssembly demo page)
- [ ] Phase 8: Finish (benchmarks, docs, CI, release)

## Notes for next session

- Run `go test ./...` (full crash runs) and `go test -race ./...` (fewer crash runs). Replay a seed with `LATCHDB_SEED=<n>`.
- `storage.Batch` is the only way to change a page; `Commit` writes one atomic log record.
- `txn.Open` creates or recovers a database. `newXID` and `finish` are the hooks for real transactions in Phase 3.
