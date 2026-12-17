# Progress

- [x] Phase 1: Storage (VFS, simulated disk, pages, buffer pool, heap, B+tree)
- [x] Phase 2: Durability (log, group commit, checkpoints, recovery)
- [x] Phase 3: Transactions (MVCC, isolation levels, deadlocks, vacuum)
- [x] Phase 4: SQL (lexer, parser, catalog, types, executor)
- [ ] Phase 5: Optimizer (statistics, cost model, join ordering, spilling)
- [ ] Phase 6: Server and shell (PostgreSQL wire protocol, tools)
- [ ] Phase 7: Crash lab (WebAssembly demo page)
- [ ] Phase 8: Finish (benchmarks, docs, CI, release)

## Notes for next session

- Run `go test ./...` (full random runs) and `go test -race ./...` (smaller ones). Replay a seed with `LATCHDB_SEED=<n>`.
- The path of a statement: `sql.Parse`, `plan.Binder` (names and types), `plan.Build` (a tree of nodes), `exec.Context.Run` (operators), all driven by `engine.Session`.
- Phase 5 replaces `planner.input` with a cost-based search. `plan.Options{Naive: true}` keeps today's plans as a reference. `compareWithSQLite` accepts several plan options per query.
