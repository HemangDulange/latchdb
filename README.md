# LatchDB

[![Tests](https://github.com/HemangDulange/latchdb/actions/workflows/test.yml/badge.svg)](https://github.com/HemangDulange/latchdb/actions/workflows/test.yml)

A relational SQL database written from scratch in Go: page storage, B+tree indexes, a write-ahead log with crash recovery, MVCC transactions, a cost-based optimizer and a server that speaks the PostgreSQL protocol, so `psql` and ordinary PostgreSQL drivers can connect to it. The engine uses only Go's standard library.

**[Open the crash lab](https://hemangdulange.github.io/latchdb/)**: the real engine runs in your browser. Cut its power in the middle of a transaction and watch it recover.

![The crash lab: a transaction is open, the plug is pulled, the log tears at the last synced record, and recovery replays it](docs/images/crash-lab.gif)

## What was tested

A database is only worth something if it keeps its promises, so most of the work went into trying to break it. These are the results of one full run; its output is in [bench/results/tests.txt](bench/results/tests.txt).

| Promise | How it is checked | Result |
|---|---|---|
| A confirmed commit survives a power failure | A simulated disk loses, reorders and tears unsynced writes at random points, also during recovery | 20,000 crashes and 10,019 more during recovery; 246,274 confirmed commits, none lost, and no uncommitted data |
| The crash test can fail | The same test on a build that skips syncing | Violations found in 161 of 200 runs |
| It holds for the real program | `kill -9` on the server while four clients write | 120 kills, 10,373 confirmed transactions, none lost |
| `SERIALIZABLE` is serializable | Random concurrent histories, each compared with every serial order | 20,000 of 20,000 match one; under snapshot isolation, 134 of 2,000 do not |
| Queries give the right answer | Random queries on random data, compared with SQLite, each with four different plans | 30,000 of 30,000 agree |
| The B+tree is correct | Random operations compared with a reference in memory, with a structure checker | 1,020,000 operations |

Each random test prints its seed, and `LATCHDB_SEED=<seed>` repeats it. Seeds that once failed are permanent regression tests.

## Results

Measured on a cloud machine with two cores of an Intel Xeon and Go 1.24.7. SQLite runs in WAL mode with `synchronous=FULL`, so both databases sync every commit. Both run inside the benchmark's process, with prepared statements.

| Workload | LatchDB | SQLite 3.50.4 | Faster |
|---|---:|---:|---|
| Durable commits per second, 1 client | 12,925 | 17,333 | **SQLite**, 1.3× |
| Durable commits per second, 8 clients | 36,258 | 15,601 | LatchDB, 2.3× |
| Durable commits per second, 32 clients | 44,011 | 14,787 | LatchDB, 3.0× |
| Point lookups per second | 112,981 | 117,834 | about equal |
| Point lookup, median | 7.6 µs | 7.5 µs | about equal |
| Point lookup, 99th percentile | 36.1 µs | 30.2 µs | **SQLite**, 1.2× |
| Range scan, 20,000 rows by key | 3.2 ms | 3.0 ms | **SQLite**, 1.1× |
| Full scan with a filter, 200,000 rows | 9.6 ms | 12.3 ms | LatchDB, 1.3× |
| Join of 200,000 with 2,000 rows, grouped | 26.6 ms | 219.7 ms | LatchDB, 8.3× |
| Sort of 200,000 rows | 211.7 ms | 430.8 ms | LatchDB, 2.0× |

Three things to know when reading this:

- **SQLite is ahead for a single client**, in commits, range scans and slow lookups. It has much less machinery per statement: LatchDB plans a prepared statement again at each execution.
- **This is SQLite translated to Go** (`modernc.org/sqlite`), because the project avoids C. The original C version is probably faster.
- **The disk of this machine syncs in 0.04 to 0.07 ms**, which is unusually fast. Where a sync takes longer, all commit rates are lower, and group commit matters more.

Group commit lets many transactions share one sync:

| Clients | Commits per second with group commit | Without |
|---:|---:|---:|
| 1 | 12,925 | 13,021 |
| 8 | 36,258 | 12,194 |
| 32 | 44,011 | 13,265 |

Recovery time grows with the log that was written since the last checkpoint. A checkpoint starts after 64 MB by default:

| Log to replay | Records | Recovery time |
|---:|---:|---:|
| 10 MB | 88,182 | 93 ms |
| 50 MB | 436,854 | 406 ms |
| 100 MB | 871,692 | 724 ms |
| 200 MB | 1,739,365 | 1,436 ms |

Profiling the commit benchmark showed that after the disk sync the largest cost was comparing the old and new version of each 8 KB page, word by word, to find what to log. Skipping unchanged blocks of 256 bytes first made that comparison 5.7 times as fast. Commits gained 9% to 32%, depending on the number of clients. Each commit rate here is the median of three runs, and the runs before and after took turns:

| Bottleneck fixed: comparing pages for the log | Before | After |
|---|---:|---:|
| One page comparison | 2,878 ns | 508 ns |
| Commits per second, 1 client | 11,901 | 12,925 |
| Commits per second, 8 clients | 33,415 | 36,258 |
| Commits per second, 32 clients | 33,460 | 44,011 |

What the optimizer is worth: its chosen plan against the most expensive plan that it considered, on 1,000 customers, 10,000 orders and 30,000 items:

| Query | Chosen plan | Worst plan |
|---|---:|---:|
| Point lookup | 0.013 ms | 1.4 ms |
| Orders of one customer | 0.154 ms | 4,524 ms |
| Three-way join by city | 3.4 ms | stopped after 60 s |
| Full three-way join | 6.4 ms | stopped after 60 s |
| Latest ten | 0.011 ms | 3.0 ms |

All numbers come from the files in [bench/results](bench/results), and a test fails if the tables here differ from them.

## Try it

On Windows, download `latchdb.exe` from the [latest release](https://github.com/HemangDulange/latchdb/releases/latest) and run it in a terminal:

```
.\latchdb.exe shell
```

To build it yourself you need [Go](https://go.dev/dl/) 1.24 or newer. A C compiler is not needed.

```
git clone https://github.com/HemangDulange/latchdb
cd latchdb
go build ./cmd/latchdb
```

This makes `latchdb`, or `latchdb.exe` on Windows. Start the server, and connect from a second terminal if you have `psql`:

```
./latchdb serve
psql -h 127.0.0.1 -p 5433 latchdb
```

Without `psql`, `./latchdb shell` opens the database directly, when the server is not running. A few statements to start with:

```sql
CREATE TABLE city (id INTEGER PRIMARY KEY, name TEXT NOT NULL, people INTEGER);
INSERT INTO city VALUES (1, 'Ahmedabad', 5600000), (2, 'Surat', 4500000);
SELECT name FROM city WHERE people > 5000000;
EXPLAIN ANALYZE SELECT * FROM city WHERE id = 2;
```

| Command | What it does |
|---|---|
| `latchdb serve` | Answers PostgreSQL clients on 127.0.0.1:5433 |
| `latchdb shell` | Opens a database directly; `.help` lists its commands |
| `latchdb check DIR` | Verifies every page, table and index without changing anything |
| `latchdb wal-dump DIR` | Lists the records of the write-ahead log |
| `latchdb page-dump DIR FILE [PAGE]` | Shows what is in a page |

The database lives in the folder `latchdb-data` unless `-data` says otherwise.

## How it works

```mermaid
flowchart TD
  client["psql, pgx, psycopg"] --> pgwire["pgwire: PostgreSQL protocol"]
  shell["latchdb shell"] --> engine
  lab["Crash lab in the browser"] --> engine
  pgwire --> engine["engine: sessions, definitions, maintenance"]
  engine --> sql["sql: lexer and parser"]
  engine --> plan["plan: binder and optimizer"]
  engine --> exec["exec: operators that stream rows"]
  plan --> catalog["catalog: tables and statistics"]
  exec --> txn["txn: MVCC, locks, commit, recovery"]
  catalog --> txn
  txn --> index["index: B+tree"]
  txn --> storage["storage: pages, buffer pool, heap"]
  index --> storage
  storage --> wal["wal: write-ahead log"]
  storage --> vfs
  wal --> vfs["vfs: file access"]
  vfs --> disk["Real disk"]
  vfs --> sim["Simulated disk that can crash"]
```

All file access goes through one small interface with two implementations. The simulated disk behind the crash tests is also the disk in the browser.

- [docs/INTERNALS.md](docs/INTERNALS.md) explains every design choice and how it differs from PostgreSQL.
- [docs/SQL.md](docs/SQL.md) lists the supported SQL and the differences from PostgreSQL and SQLite.
- [docs/INTERVIEW.md](docs/INTERVIEW.md) answers 30 questions about the code.
- [DECISIONS.md](DECISIONS.md) records each choice with its reason.

## Run the tests

```
go vet ./...
go test ./...
```

This takes a few minutes, because the random tests do their full number of runs. Tests for `psql` and for Python's `psycopg` are skipped if those are not installed. With a C compiler, the race detector works too:

```
go test -race -timeout 20m ./...
```

The crash lab needs [Node.js](https://nodejs.org/) 22.12 or newer, and Google Chrome for its tests:

```
cd web
npm ci
npm run build
npx playwright test
```

The build writes the page to `web/dist`, including `crash-lab.html`, a single file that works by double-clicking it. `npm run dev` starts a development server.

To repeat the measurements, in a Unix shell:

```
go run ./bench
go run ./bench -only commits -cpuprofile commits.prof
LATCHDB_BENCH=1 go test ./bench -run BenchSQLite
go run ./bench -tables
```

## What it is not

LatchDB is a learning project, not a replacement for PostgreSQL. It has no passwords and therefore only listens on the local machine. It has no replication, no backup tool, no exact decimals, and a row must fit in one 8 KB page. [docs/SQL.md](docs/SQL.md) has the full list.

## License

[MIT](LICENSE), Hemang Dulange
