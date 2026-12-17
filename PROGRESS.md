# Progress

- [x] Phase 1: Storage (VFS, simulated disk, pages, buffer pool, heap, B+tree)
- [x] Phase 2: Durability (log, group commit, checkpoints, recovery)
- [x] Phase 3: Transactions (MVCC, isolation levels, deadlocks, vacuum)
- [x] Phase 4: SQL (lexer, parser, catalog, types, executor)
- [x] Phase 5: Optimizer (statistics, cost model, join ordering, spilling)
- [x] Phase 6: Server and shell (PostgreSQL wire protocol, tools)
- [x] Phase 7: Crash lab (WebAssembly demo page)
- [x] Phase 8: Finish (benchmarks, docs, CI, release)

## Notes for next session

- All phases are done. Run `go test ./...` (full random runs, a few minutes) and `go test -race ./...` (smaller ones). Replay a seed with `LATCHDB_SEED=<n>`.
- Web: `cd web && npm ci && npm run build && npx playwright test`. The build also writes `web/dist/crash-lab.html`.
- After new measurements, put the output of `go run ./bench -tables` into README.md and update the numbers in docs/INTERVIEW.md and docs/RESUME.md. `TestReadmeNumbers` checks only the README.
- The commit figures come from `bench/results/commit-runs`, three runs before and three after the last optimization.
- Pushing to main runs the tests and deploys the crash lab. Pushing a tag such as `v1.0.1` builds a release with `latchdb.exe`. Publishing a release with a new tag on GitHub's website does the same.
- Ideas, not started: caching plans of prepared statements, which would help most with short queries.
