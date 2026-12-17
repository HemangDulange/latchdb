# Progress

- [x] Phase 1: Storage (VFS, simulated disk, pages, buffer pool, heap, B+tree)
- [ ] Phase 2: Durability (log, group commit, checkpoints, recovery)
- [ ] Phase 3: Transactions (MVCC, isolation levels, deadlocks, vacuum)
- [ ] Phase 4: SQL (lexer, parser, catalog, types, executor)
- [ ] Phase 5: Optimizer (statistics, cost model, join ordering, spilling)
- [ ] Phase 6: Server and shell (PostgreSQL wire protocol, tools)
- [ ] Phase 7: Crash lab (WebAssembly demo page)
- [ ] Phase 8: Finish (benchmarks, docs, CI, release)

## Notes for next session

- Run the tests with `go test -race ./...` (about 2 minutes). Replay a seed with `LATCHDB_SEED=<n>`.
- `storage.Batch` is the only way to change a page. Phase 2 makes `Batch.Commit` write one atomic log record for all pages of the batch, and uses `Pool.SetBeforeWrite` for the write-ahead rule.
