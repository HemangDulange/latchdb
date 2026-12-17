Build "LatchDB": a relational SQL database written from scratch in Go, with a page-based storage engine, B+tree indexes, write-ahead logging, crash recovery, MVCC transactions, a cost-based optimizer and a server that speaks the PostgreSQL wire protocol. This is a resume project, so proven correctness and honest measured numbers matter more than feature count.

STANDING RULES (apply to every message in this chat)
- I am asleep. Never ask me a question or wait for approval. Make a sensible choice and log it in DECISIONS.md with a one-line reason.
- Work in a folder called latchdb inside your working directory. Do not use my computer, GitHub pushes or any connector until I send the "Ship it" prompt. Commit locally with git on branch main, in small commits.
- First action: save this whole message as SPEC.md, and create PROGRESS.md with a checkbox for each of the 8 phases.
- Do ONE phase per message. Start each message by reading SPEC.md, PROGRESS.md and DECISIONS.md and running the full tests. Fix failures before adding anything.
- A phase is done only when its "Done when" checks pass, and gofmt, go vet ./... and go test -race ./... are all clean. Never delete, skip or weaken a test to get a pass.
- The engine uses only the Go standard library. Outside packages are allowed only in tests: modernc.org/sqlite as the comparison database and github.com/jackc/pgx/v5 as a client.
- No API keys, paid services or GPU. No placeholders, TODOs or stub functions in finished phases.
- Every randomized test prints its seed, and any failing seed can be replayed exactly. Every failing seed you find becomes a permanent regression test.
- Never invent a number. Every figure in the docs must come from a committed benchmark or test. If a target is missed, report the real number.
- Keep each foreground command under 9 minutes and split longer jobs.
- End each phase by updating PROGRESS.md (including "Notes for next session"), committing, and sending me a git bundle named latchdb-phase-N.bundle as a backup. Keep the closing message to 3 lines.

TOOLCHAIN (already confirmed to work in this kind of workspace)
- Go 1.24 with the race detector, GOOS=windows GOARCH=amd64, and GOOS=js GOARCH=wasm using wasm_exec.js from GOROOT/lib/wasm.
- psql is installed. pip install --break-system-packages "psycopg[binary]" works.
- Web: Vite + React + TypeScript, hand-written CSS. Browser tests: Playwright using the installed google-chrome with --no-sandbox.

LAYOUT
cmd/latchdb (server, shell, tools), internal/vfs, storage, wal, txn, index, catalog, sql, plan, exec, pgwire, plus web/, wasm/, bench/, docs/.

STORAGE
- All file access goes through a small VFS interface with two versions: the real disk, and a seeded simulated disk held in memory. The simulated disk can crash at any write or sync, lose unsynced writes, reorder them, and tear a page in half. The simulated disk also powers the browser demo.
- 8 KB slotted pages with CRC32C checksums. Buffer pool with a fixed size, pin counts, clock eviction and dirty tracking.
- Heap files with a free-space map. B+tree indexes with variable-length and multi-column keys, splits, merges and range scans in both directions, safe for concurrent use with page latches.

DURABILITY
- Write-ahead log with LSNs and checksummed records. No dirty page reaches disk before its log record. Commit returns only after the log is synced, with group commit.
- A full page image is logged on the first change after each checkpoint, to repair torn pages. A multi-page B+tree split is one atomic log record.
- Recovery is redo-only: a commit log records each transaction's status, and anything without a commit record counts as aborted. Recovery can itself crash and restart safely. If a sync fails, the database stops rather than continuing.

TRANSACTIONS
- MVCC row versions with snapshot isolation by default. Write-write conflicts abort with SQLSTATE 40001. Deadlocks are detected.
- SERIALIZABLE also records the index ranges and tables each transaction read, and aborts at commit if a concurrent committed transaction wrote into them.
- VACUUM removes versions no snapshot can see.

SQL
- INTEGER, BIGINT, DOUBLE PRECISION, TEXT, BOOLEAN, TIMESTAMP and NULL with correct three-valued logic.
- CREATE/DROP TABLE and INDEX, PRIMARY KEY, UNIQUE, NOT NULL, DEFAULT, INSERT, UPDATE, DELETE, SELECT with WHERE, inner and left joins, GROUP BY, HAVING, aggregates, DISTINCT, ORDER BY, LIMIT/OFFSET, IN and EXISTS subqueries, BEGIN/COMMIT/ROLLBACK, ANALYZE, VACUUM, EXPLAIN and EXPLAIN ANALYZE.
- Follow PostgreSQL behaviour and error codes. Errors point to the position in the query.

PHASES
1. Storage. VFS, simulated disk, pages, buffer pool, heap, B+tree.
   Done when: at least 1 million random B+tree operations match an in-memory reference, a structure checker passes throughout, and concurrent tests are race-free.
2. Durability. Log, group commit, checkpoints, recovery.
   Done when: at least 10,000 simulated crash runs, at random points and including torn pages and crashes during recovery, lose zero acknowledged commits and show zero uncommitted data. Also prove the test works: turn off syncing in a test-only build and confirm the checker catches it.
3. Transactions. MVCC, both isolation levels, deadlock detection, vacuum.
   Done when: tests show dirty read, non-repeatable read and lost update never happen; write skew happens under snapshot isolation and never under SERIALIZABLE; and at least 5,000 random small concurrent histories under SERIALIZABLE each match some serial order, checked by brute force.
4. SQL. Lexer, parser, catalog, type checking and an iterator-style executor, with the catalog stored in LatchDB's own tables.
   Done when: at least 20,000 random queries over random data give the same results as SQLite. Generate queries that avoid documented differences between the two, and list those in docs/SQL.md. Random input never panics the parser.
5. Optimizer. Table statistics with histograms, cost model, index selection, predicate pushdown, join ordering by dynamic programming, hash join, index nested-loop join, merge join, and external sort and hash aggregation that spill to disk.
   Done when: every plan choice gives identical results on random queries, larger-than-memory sorts and joins work in a 16 MB buffer pool, and benchmarks show the chosen plan against the worst plan.
6. Server and shell. PostgreSQL wire protocol, simple and extended queries, listening on 127.0.0.1 only. Commands: latchdb serve, shell, check (verifies a database file), wal-dump and page-dump.
   Done when: psql, pgx and psycopg all pass end-to-end tests with prepared statements, errors and transactions; killing the real server process with kill -9 during writes at least 100 times loses no acknowledged commit; and the Windows exe builds.
7. Crash lab. A web page running the real engine through WebAssembly on the simulated disk. A SQL editor with results; a visual plan from EXPLAIN ANALYZE; live views of B+tree pages splitting, the buffer pool and the log; two side-by-side sessions with guided lost-update and write-skew examples; and a "Pull the plug" button that crashes mid-transaction, then replays recovery step by step and shows which rows survived and why. Include a guided first-time tour. Give it a distinctive design, dark and light themes, and a usable phone layout. Also produce one self-contained HTML file with the WebAssembly embedded that works by double-clicking it.
   Done when: Playwright tests pass for a query, the plan view, both isolation examples, pull the plug, and the self-contained file opened from file://, and you have looked at desktop and phone screenshots and fixed what looks wrong. Send me the HTML file.
8. Finish. Benchmarks: durable commits per second with 1, 8 and 32 clients, with and without group commit; point lookups per second with p50 and p99 latency; range scan and join times; recovery time against log size; and the same workloads on SQLite with full sync as an honest reference, including where LatchDB loses. Profile and fix the biggest bottleneck, and record before and after. Then write a README with a demo GIF, architecture diagram and results table; docs/INTERNALS.md explaining every design choice simply, including how it differs from PostgreSQL; docs/INTERVIEW.md with 30 likely questions and answers tied to specific files; docs/RESUME.md with 3 bullets each for backend, database/systems and data engineering roles, using only measured numbers; GitHub Actions for tests on Linux and Windows, a GitHub Pages deploy of the crash lab at base path /latchdb/, and a release workflow for the Windows exe; and an MIT license for Hemang Dulange.
   Done when: a fresh clone into a temporary folder builds and passes everything by following only the README. Send me latchdb.exe, the crash lab HTML and the final bundle.

Now do Phase 1.