# SQL in LatchDB

LatchDB follows PostgreSQL's behaviour and error codes for the part of SQL it supports. This page says what that part is, and where the results differ from PostgreSQL and from SQLite, which the random tests compare against.

## Supported

- **Types:** `INTEGER`, `BIGINT`, `DOUBLE PRECISION`, `TEXT`, `BOOLEAN`, `TIMESTAMP`, and `NULL` with three-valued logic. `SMALLINT` is stored as `INTEGER`, `REAL` as `DOUBLE PRECISION`, and `VARCHAR` as `TEXT`.
- **Definitions:** `CREATE TABLE` with `PRIMARY KEY`, `UNIQUE`, `NOT NULL` and `DEFAULT`, `CREATE [UNIQUE] INDEX` on one or more columns with `ASC` or `DESC`, `DROP TABLE`, `DROP INDEX`. All of them can be rolled back.
- **Changes:** `INSERT` with `VALUES`, `SELECT` or `DEFAULT VALUES`, `UPDATE`, `DELETE`, each with `RETURNING`.
- **Queries:** `SELECT [DISTINCT]`, inner, left and cross joins with `ON` or `USING`, `WHERE`, `GROUP BY`, `HAVING`, `ORDER BY ... NULLS FIRST/LAST`, `LIMIT`, `OFFSET`, subqueries in `FROM`, scalar, `IN` and `EXISTS` subqueries (correlated or not), `VALUES`, `generate_series`.
- **Aggregates:** `count`, `sum`, `avg`, `min`, `max`, each with `DISTINCT`.
- **Expressions:** arithmetic, comparison, `AND`/`OR`/`NOT`, `||`, `LIKE`, `ILIKE`, `IN`, `BETWEEN`, `CASE`, `CAST` and `::`, `IS [NOT] NULL/TRUE/FALSE/UNKNOWN`, `IS [NOT] DISTINCT FROM`.
- **Functions:** `abs`, `btrim`, `ceil`, `char_length`, `coalesce`, `exp`, `floor`, `greatest`, `least`, `left`, `length`, `ln`, `lower`, `ltrim`, `now`, `nullif`, `octet_length`, `power`, `repeat`, `replace`, `reverse`, `right`, `round`, `rtrim`, `sqrt`, `strpos`, `substring`, `trim`, `upper`, `version`.
- **Transactions:** `BEGIN`, `COMMIT`, `ROLLBACK`, `SET TRANSACTION ISOLATION LEVEL`.
- **Maintenance:** `ANALYZE`, `VACUUM`, `CHECKPOINT`, `EXPLAIN`, `EXPLAIN ANALYZE`, both also with `FORMAT JSON`.
- **Catalog:** the tables `latch_relations`, `latch_columns` and `latch_statistics` can be queried like any other.

Not supported: set operations (`UNION` and so on), common table expressions, window functions, right and full joins, foreign keys, `CHECK`, views, sequences, `ALTER TABLE`, savepoints, `ON CONFLICT`, arrays, JSON, exact decimals, time zones. These give a clear error, mostly with SQLSTATE `0A000`.

## Differences from PostgreSQL

- There is no `NUMERIC` type. A literal with a decimal point is a `DOUBLE PRECISION`. `avg` of integers returns `DOUBLE PRECISION`, and `sum` of `BIGINT` returns `BIGINT` and fails with `22003` if it overflows.
- The default isolation level is snapshot isolation, which PostgreSQL calls `REPEATABLE READ`. `READ COMMITTED` is accepted and gives snapshot isolation.
- Inserting a key whose old row was deleted by a concurrent transaction but is still visible fails with `40001`. PostgreSQL allows it, and the transaction then sees two rows with the same key.
- Text is compared byte by byte, as with PostgreSQL's `C` collation.
- A row must fit in a page: 8,140 bytes. A key in an index can have up to 2,028 bytes.
- A query that groups by the primary key must still name the other columns it selects in `GROUP BY`.
- An aggregate inside a subquery always belongs to that subquery, even if its argument comes from outside.
- `now()` and timestamps without a zone are in UTC.

## Differences from SQLite

The comparison test generates queries that avoid these points, because the two databases answer them differently on purpose.

| Topic | LatchDB (as PostgreSQL) | SQLite |
|---|---|---|
| Division by zero | error `22012` | `NULL` |
| Integer overflow | error `22003` | turns into a float, or an error in `sum` |
| Types | strict, `1 = 'a'` is an error | any value in any column |
| Order of `NULL` | last when ascending | first when ascending |
| `LIKE` | case-sensitive | not case-sensitive by default |
| Booleans | a type, shown as `t` and `f` | the integers 0 and 1 |
| `round(2.5)` | 2 (to even) | 3 (away from zero) |
| Integers in text form | `1.0` is shown as `1` | shown as `1.0` |
| Ungrouped columns | error `42803` | value from some row |
| Rows without `ORDER BY` | any order | any order |

So the generator writes `nullif(x, 0)` for divisors, keeps numbers small, compares only matching types, always writes `NULLS FIRST` or `NULLS LAST`, switches SQLite to case-sensitive `LIKE`, uses floats that are multiples of 1/4 so that the order of addition does not matter, does not return booleans, and compares results without a full `ORDER BY` as sets.
