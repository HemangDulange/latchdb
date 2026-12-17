# Progress

- [x] Phase 1: Storage (VFS, simulated disk, pages, buffer pool, heap, B+tree)
- [x] Phase 2: Durability (log, group commit, checkpoints, recovery)
- [x] Phase 3: Transactions (MVCC, isolation levels, deadlocks, vacuum)
- [x] Phase 4: SQL (lexer, parser, catalog, types, executor)
- [x] Phase 5: Optimizer (statistics, cost model, join ordering, spilling)
- [x] Phase 6: Server and shell (PostgreSQL wire protocol, tools)
- [ ] Phase 7: Crash lab (WebAssembly demo page)
- [ ] Phase 8: Finish (benchmarks, docs, CI, release)

## Notes for next session

- Run `go test ./...` (full random runs) and `go test -race ./...` (smaller ones). Replay a seed with `LATCHDB_SEED=<n>`.
- `cmd/latchdb/e2e_test.go` builds the program and tests it with psql, pgx, psycopg and `kill -9`.
- Phase 7 compiles the engine to WebAssembly on `vfs.Sim`. `Pool.Frames`, `index.DescribeNode`, `wal.Reader`, `txn.Options.OnRedo` and `EXPLAIN (ANALYZE, FORMAT JSON)` supply the live views.
