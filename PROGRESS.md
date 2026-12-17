# Progress

- [x] Phase 1: Storage (VFS, simulated disk, pages, buffer pool, heap, B+tree)
- [x] Phase 2: Durability (log, group commit, checkpoints, recovery)
- [x] Phase 3: Transactions (MVCC, isolation levels, deadlocks, vacuum)
- [x] Phase 4: SQL (lexer, parser, catalog, types, executor)
- [x] Phase 5: Optimizer (statistics, cost model, join ordering, spilling)
- [ ] Phase 6: Server and shell (PostgreSQL wire protocol, tools)
- [ ] Phase 7: Crash lab (WebAssembly demo page)
- [ ] Phase 8: Finish (benchmarks, docs, CI, release)

## Notes for next session

- Run `go test ./...` (full random runs) and `go test -race ./...` (smaller ones). Replay a seed with `LATCHDB_SEED=<n>`.
- The path of a statement: `sql.Parse`, `plan.Binder` (names and types), `plan.Build` (optimizer), `exec.Context.Run` (operators), all driven by `engine.Session`.
- `go run ./bench -only plans` rewrites `bench/results/plans.json`.
- Phase 6 puts the wire protocol on top of `engine.Session`: `Parse`, `Describe`, `Execute`, then `Finish` at each Sync.
