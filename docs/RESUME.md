# Resume bullets

Every number here comes from [bench/results](../bench/results). Commit rates were measured on a two-core cloud machine whose disk syncs in 0.04 to 0.07 ms. If you quote them in an interview, say so.

**LatchDB** | Go, TypeScript, WebAssembly | [github.com/HemangDulange/latchdb](https://github.com/HemangDulange/latchdb) | [live demo](https://hemangdulange.github.io/latchdb/)

## Backend

- Built a SQL database server in Go that speaks the PostgreSQL wire protocol using only the standard library, and verified it end to end with psql, pgx and psycopg, including prepared statements, errors and transactions.
- Raised durable throughput from 12,194 to 36,258 commits per second with 8 clients through group commit, 2.3 times the rate of SQLite (pure-Go build, full sync) on the same machine.
- Killed the running server 120 times with `kill -9` under concurrent writes and lost none of 10,373 confirmed transactions; tests run on Linux and Windows in GitHub Actions.

## Database and systems

- Wrote a storage engine from scratch in Go, with 8 KB pages, a buffer pool, concurrent B+trees and a write-ahead log, and proved it on a fault-injecting simulated disk: 20,000 power failures and 246,274 confirmed commits, with none lost.
- Implemented MVCC with snapshot isolation and SERIALIZABLE, and checked 20,000 random concurrent histories by brute force: each one matched a serial order.
- Profiled the commit path and made page comparison for the log 5.7 times as fast (2,878 to 508 ns), which raised commits per second with 32 clients by 32%.

## Data engineering

- Built a cost-based SQL optimizer with histograms and join ordering by dynamic programming; its plan for a three-table join took 6.4 ms, while the worst plan it considered was stopped after 60 seconds.
- Implemented hash and merge joins, external sort and hash aggregation that spill to disk, and tested them on tables at least five times the size of a 16 MB buffer pool.
- Validated query results against SQLite on 30,000 random queries, each run with four different plans, with no differences; a grouped join of 200,000 rows ran in 26.6 ms against 219.7 ms on SQLite.
