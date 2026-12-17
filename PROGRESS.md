# Progress

- [x] Phase 1: Storage (VFS, simulated disk, pages, buffer pool, heap, B+tree)
- [x] Phase 2: Durability (log, group commit, checkpoints, recovery)
- [x] Phase 3: Transactions (MVCC, isolation levels, deadlocks, vacuum)
- [ ] Phase 4: SQL (lexer, parser, catalog, types, executor)
- [ ] Phase 5: Optimizer (statistics, cost model, join ordering, spilling)
- [ ] Phase 6: Server and shell (PostgreSQL wire protocol, tools)
- [ ] Phase 7: Crash lab (WebAssembly demo page)
- [ ] Phase 8: Finish (benchmarks, docs, CI, release)

## Notes for next session

- Run `go test ./...` (full crash runs) and `go test -race ./...` (fewer crash runs). Replay a seed with `LATCHDB_SEED=<n>`.
- `txn.Open` opens a database, `DB.Begin` starts a transaction, and `Tx.View` gives each statement its view. `txn.Table` joins a heap with its indexes; the caller computes index keys.
- Phase 4 builds the catalog on ordinary tables. Table locks (`Tx.Lock`) protect definitions.
