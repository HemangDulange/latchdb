# Progress

- [x] Phase 1: Storage (VFS, simulated disk, pages, buffer pool, heap, B+tree)
- [x] Phase 2: Durability (log, group commit, checkpoints, recovery)
- [x] Phase 3: Transactions (MVCC, isolation levels, deadlocks, vacuum)
- [x] Phase 4: SQL (lexer, parser, catalog, types, executor)
- [x] Phase 5: Optimizer (statistics, cost model, join ordering, spilling)
- [x] Phase 6: Server and shell (PostgreSQL wire protocol, tools)
- [x] Phase 7: Crash lab (WebAssembly demo page)
- [ ] Phase 8: Finish (benchmarks, docs, CI, release)

## Notes for next session

- Run `go test ./...` (full random runs) and `go test -race ./...` (smaller ones). Replay a seed with `LATCHDB_SEED=<n>`.
- Web: `cd web && npm ci && npm run build && npx playwright test`. The build also writes `web/dist/crash-lab.html`.
- Phase 8 adds benchmarks to `bench/`, the documents and the GitHub workflows. Pages needs the base path `/latchdb/`, which is the default in `web/vite.config.ts`.
