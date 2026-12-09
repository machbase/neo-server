# PostgreSQL Wire Protocol Listener

machbase-neo can accept connections from PostgreSQL client drivers (Go pgx / lib/pq,
JDBC, Python psycopg 3, SQLAlchemy + pandas, ...). The listener is implemented in
this package (`mods/pgwire`) and maps every PostgreSQL session 1:1 to a Machbase (machnet)
connection.

> **Principle: the SQL dialect is Machbase SQL.**
> The goal is to reuse existing PostgreSQL drivers, not to emulate PostgreSQL SQL.
> Statements are forwarded to Machbase as written. PostgreSQL-only syntax
> (`RETURNING`, `ON CONFLICT`, `::type` casts in user queries, `SERIAL`, ...) is
> not translated. Only the small set of driver bootstrap / reflection queries
> that drivers issue on their own is answered by the listener.

Machbase `APPEND` is available through `COPY ... FROM STDIN` (see [COPY](#copy-bulk-load-and-export))
and through neo-client / native APIs.

## Configuration

| Flag | Default | Description |
|---|---|---|
| `--pg-wire-port` | `5655` | TCP port; `-1` disables the listener |
| `--pg-wire-listen-host` | `127.0.0.1` | Listen address |
| `--pg-wire-max-conns` | `100` | Max concurrent sessions (`53300` when exceeded) |
| `--pg-wire-idle-timeout` | `0` | Ends sessions idle outside a transaction (`57P05`); `0` disables |
| `--pg-wire-idle-in-tx-timeout` | `0` | Ends sessions idle inside a transaction (`25P03`); `0` disables |

HCL (`Server.PgWire` block) additionally accepts:

- `AllowInsecureRemote` (bool): allow cleartext passwords from non-loopback
  clients without TLS. By default remote clients must use TLS (`sslmode=require`).
- `Databases` (list): database names accepted in addition to the user name
  (default `machbase`, `machbasedb`).

TLS uses the server certificate of machbase-neo. Only protocol 3.0 is supported.

## Authentication and session parameters

- `user` / `password` are verified by logging in to Machbase with the same
  credentials (cleartext password auth, protected by TLS for remote clients).
- Accepted `database` values: empty, the user name, or a `Databases` entry
  (`machbase`, `machbasedb` by default). Others fail with `3D000`.
- Only UTF-8 is supported. Requesting another `client_encoding` is rejected.
- `server_version` reports `17.12` so that version-checking drivers work.
  `select version()` returns `PostgreSQL 17.12 (Machbase Neo <version>)`.
- Single-value session queries are answered by the listener without reaching
  the engine: `version()`, `current_schema()` (the user name),
  `current_database()` / `current_catalog`, `current_user` / `session_user` /
  `user`, `current_setting('name')`, and `pg_backend_pid()` (an `integer`, the
  process id sent in BackendKeyData). A trailing column alias
  (`SELECT CURRENT_SCHEMA() AS schema`, or `version() v`) is honored as the
  result column name. Only these exact PostgreSQL forms are intercepted;
  Machbase native functions such as `CURRENT_USER()` (returns `SYS`) and
  `DATABASE()` are passed to the engine unchanged, also inside larger queries.
- `statement_timeout`, `lock_timeout`, and `idle_in_transaction_session_timeout`
  accept only zero (`0`, `0ms`, `0s`, ...), at startup, in `SET`, and in
  `RESET`; `SHOW` returns `0`. Nonzero values fail with `0A000`.
- A simple query with several statements is rejected with `0A000`, unless
  every statement is a session control statement handled by the listener
  (`SET`, `RESET`, `SHOW`, `BEGIN`/`COMMIT`, `CLOSE ALL`, `UNLISTEN`,
  `SELECT pg_advisory_unlock_all()`, ...). Such scripts, like the asyncpg pool
  connection reset, run statement by statement.

## Placeholders

| Form | Support |
|---|---|
| `$1`, `$2`, ... | Supported (native PG form, used by pgx, JDBC, psycopg server-side binding) |
| `?` | Supported (Machbase form); `$n` and `?` cannot be mixed in one statement |
| `:name` | Rejected; named binding is done client-side by drivers |

`?` inside string literals, quoted identifiers, and comments is left untouched.

## Transactions

`BEGIN` / `COMMIT` / `ROLLBACK` are forwarded to the Machbase engine, so the
result follows Machbase transaction semantics: transactions are effective only
for LOG tables, and writes to TAG / LOOKUP / VOLATILE tables inside a
transaction block fail with the engine error (2388). The listener tracks the
PostgreSQL transaction status (idle / in transaction / failed): after an error
further statements fail with `25P02`, and `COMMIT` of a failed transaction
rolls back. `SAVEPOINT` / `RELEASE` are accepted;
`ROLLBACK TO SAVEPOINT` fails with `0A000` once a statement that may modify
data ran after the savepoint. Cursors without `HOLD` are closed at transaction
end. Prefer autocommit mode (`isolation_level="AUTOCOMMIT"` in SQLAlchemy,
`autocommit=True` in psycopg, `setAutoCommit(true)` in JDBC).

## Cursors and streaming

- Extended protocol portals with `Execute(maxRows)` (JDBC `setFetchSize`,
  pgx) stream rows.
- `DECLARE ... CURSOR [WITH HOLD] FOR ...`, `FETCH`, `MOVE`, `CLOSE` are supported
  (forward-only, no `SCROLL`). This is used by psycopg named cursors and
  SQLAlchemy `stream_results=True`.
- Limits per session: 900 named prepared statements, 100 open portals/cursors
  (`53400` when exceeded).

## Client examples

Go (pgx):

```go
conn, _ := pgx.Connect(ctx, "postgres://sys:manager@127.0.0.1:5655/machbase?sslmode=disable")
rows, _ := conn.Query(ctx, "select name, time, value from example where name = $1 limit 10", "tag1")
```

JDBC:

```java
Connection c = DriverManager.getConnection(
    "jdbc:postgresql://127.0.0.1:5655/machbase?sslmode=disable", "sys", "manager");
```

Python (psycopg 3):

```python
import psycopg
with psycopg.connect("host=127.0.0.1 port=5655 user=sys password=manager dbname=machbase",
                     autocommit=True) as conn:
    rows = conn.execute("select name, value from example limit 10").fetchall()
```

pandas / SQLAlchemy 2:

```python
import pandas as pd
from sqlalchemy import create_engine
engine = create_engine(
    "postgresql+psycopg://sys:manager@127.0.0.1:5655/machbase",
    isolation_level="AUTOCOMMIT",
    use_native_hstore=False,
)
df = pd.read_sql("select name, time, value from example where name = 'tag1'", engine)
df = pd.read_sql_table("example", engine)            # reflection is supported
for chunk in pd.read_sql("select * from example",
                         engine.connect().execution_options(stream_results=True),
                         chunksize=50_000):
    ...
df.to_sql("example", engine, if_exists="append", index=False)  # existing table only
```

## COPY (bulk load and export)

`COPY ... FROM STDIN` loads rows through the Machbase **Append** API, and
`COPY ... TO STDOUT` streams a query result. Both work with the simple and the
extended query protocol (pgx `CopyFrom`/`CopyTo`, psycopg `cursor.copy()`,
pgJDBC `CopyManager`).

```sql
COPY example (name, time, value) FROM STDIN                      -- text (default)
COPY example FROM STDIN WITH (FORMAT csv, HEADER true)
COPY example FROM STDIN (FORMAT binary)
COPY example (name, value) FROM STDIN (FORMAT csv, ON_ERROR ignore)
COPY example TO STDOUT (FORMAT csv, HEADER)
COPY (select name, value from example where name = 'tag1') TO STDOUT BINARY
```

- Formats: `text`, `csv`, `binary`. Options: `FORMAT`, `DELIMITER`, `NULL`,
  `HEADER` (`true`/`false`/`match`), `QUOTE`, `ESCAPE`, `ENCODING 'UTF8'`,
  `ON_ERROR stop|ignore`; `FREEZE` and `LOG_VERBOSITY` are accepted and
  ignored. The legacy (pre-9.0) option syntax is accepted too.
- Not supported (`0A000`): server files and `PROGRAM`, `WHERE`, `FORCE_*`,
  `DEFAULT`, `OIDS`, other encodings.
- `COPY FROM` appends on a separate Machbase connection that lasts as long as
  the COPY, because Machbase closes a connection on a server-side append
  error. The PG session stays usable after any COPY error.
- `COPY FROM` is **not transactional** (Append is not), even inside
  `BEGIN ... COMMIT`: a failed COPY may have stored part of the rows. The error
  detail reports how many rows were sent.
- Errors include the position (`COPY t, line 3, column name`). Values that are
  too long for a `varchar` column are rejected with `22001`; rows the server
  rejects (e.g. a `NULL` tag name) end the COPY with an error.
- `ON_ERROR ignore` (text/csv) skips rows with conversion errors and reports
  them in a NOTICE.
- Machbase stores an empty string as `NULL`.
- Maximum row size: 128 MB.

pandas `to_sql` with COPY (about 13x faster than the default `INSERT` path):

```python
def pg_copy(table, conn, keys, data_iter):
    with conn.connection.dbapi_connection.cursor() as cur:
        with cur.copy(f"COPY {table.name} ({', '.join(keys)}) FROM STDIN") as cp:
            for row in data_iter:
                cp.write_row(row)

df.to_sql("example", engine, if_exists="append", index=False, method=pg_copy)
```

## Catalog support

The listener answers the catalog queries issued by drivers during bootstrap and
by SQLAlchemy reflection (`has_table`, `get_table_names`, `get_columns`,
`get_pk_constraint`, indexes, ...) from Machbase metadata (`M$SYS_TABLES`,
`M$SYS_COLUMNS`). Tables appear in schema `public`.

Any other `SELECT` / `WITH` statement that reads a PostgreSQL system catalog
(`pg_catalog.*`, `information_schema.*`, or a well-known unqualified name such
as `pg_type`, `pg_class`, `pg_namespace` right after `FROM` / `JOIN`, also in
subqueries) returns an empty result instead of a syntax error. The column names
follow the select list and all columns are `text`. This lets GUI database
tools connect and get past their type, extension, and role lookups, but their
schema browser shows no tables: `pg_catalog` / `information_schema` are not
emulated.

Metadata queries of the following clients are recognized and answered from
Machbase metadata (verified with pgJDBC 42.7.8 and psql 14):

- JDBC `DatabaseMetaData`: `getCatalogs`, `getSchemas`, `getTables`,
  `getColumns`, `getPrimaryKeys` (the tag name column of a tag table),
  `getImportedKeys` / `getExportedKeys` (always empty), `getBestRowIdentifier`,
  and `getTypeInfo`.
- psql: `\dt [pattern]`, `\d name`, `\d+ name`, `\dn`, `\l`, and `\du`. The
  table type is shown as `Machbase log table`, `Machbase tag table`, ...

DBeaver: the PostgreSQL connection type browses the catalogs with queries that
need a full `pg_class` / `pg_attribute` emulation and is not supported. Use a
"Generic" JDBC connection with the pgJDBC driver
(`jdbc:postgresql://host:5655/machbase`); it browses tables and columns
through `DatabaseMetaData`.

asyncpg: the type lookup that asyncpg issues for the unspecified parameter
type of Machbase `VARCHAR` / `JSON` parameters is answered (the type is a
domain over `text`, so pass `str` values), and so is the argument inlining of
`copy_from_query()`.

## Driver compatibility

| Driver | Status |
|---|---|
| pgx v5 (Go) | Verified (simple/extended, text/binary, COPY, cancel) |
| pgJDBC 42.7 (Java) | Verified (incl. `DatabaseMetaData`, `CopyManager`) |
| psycopg 3 + SQLAlchemy 2 + pandas | Verified (`read_sql`, `read_sql_table`, `to_sql`) |
| asyncpg 0.32 | Verified (params, `executemany`, transactions, cursors, COPY, pool) |
| node-postgres `pg` 8.23 + `pg-copy-streams` | Verified, except multi-statement simple queries |
| psql 14 | Verified (queries, meta-commands above) |
| Npgsql 8.0 (.NET) | Verified with `Server Compatibility Mode=NoTypeLoading` (params, types, prepare, batch, transactions, binary COPY import, text COPY export, pool) |
| Grafana 11.6 PostgreSQL data source | Verified (health check, time series and table queries) |

Npgsql loads the server types at startup with a multi-statement `pg_type`
query, which the listener rejects. Add `Server Compatibility Mode=NoTypeLoading`
to the connection string so Npgsql uses its built-in type mapping:

```
Host=127.0.0.1;Port=5655;Username=sys;Password=manager;Database=machbase;Server Compatibility Mode=NoTypeLoading
```

Grafana: add a PostgreSQL data source (host `host:5655`, database `machbase`,
TLS mode `disable` for loopback or a TLS certificate for remote access) and
write queries in Code mode with Machbase SQL. `$__timeFilter()` and
`$__timeFrom()` expand to RFC 3339 strings that Machbase does not accept; use
the nanosecond epoch macros instead:

```sql
SELECT time, value FROM example
WHERE name = 'sensor-1' AND $__unixEpochNanoFilter(time)
ORDER BY time
```

`$__unixEpochNanoFrom()` / `$__unixEpochNanoTo()` work in `BETWEEN`, and
`DATE_TRUNC('minute', time, 10)` aggregates into intervals. The visual query
builder lists no tables because it reads `information_schema`.

The Npgsql and Grafana checks run as Docker tests (`TestDockerNpgsql`,
`TestDockerGrafana`) where Docker is available.

## Observability

- Metrics (`pgwire:*` gauges in server statz): active sessions, sessions,
  auth failures, rejected connections, queries, rows, errors, canceled
  statements, timeouts.
- Logs: session start/end and errors at `DEBUG`, query text at `TRACE`.
- `CancelRequest` is supported (pgx context cancel, JDBC `Statement.cancel`,
  psycopg `cancel()`).
- On shutdown, idle sessions receive `57P01`; running statements are canceled
  after a 5 second grace period.

## Performance (reference, local)

Measured once on a local machine against a real engine; treat the numbers as
relative, not as guarantees.

### Query (read)

Time to fetch all rows of a 1M-row `SELECT` result. "neo-client (direct)" is the
baseline without the PostgreSQL protocol layer.

| Client | Time |
|---|---|
| neo-client (direct) | 0.31–0.46 s |
| pgx binary format | 0.49–0.56 s |
| pgx text format | 0.70 s |
| psycopg binary | 0.80 s |
| psycopg text | 1.03 s |
| pandas `read_sql` | 1.94 s |

Server memory stays flat while streaming results.

### Loading (write)

| Method | Data | Throughput |
|---|---|---|
| psycopg `executemany` (INSERT) | 1M rows | ~24k rows/s (42.2 s) |
| pandas `to_sql` default (`executemany`) | 100k rows, 4 columns | ~14k rows/s |
| pandas `to_sql` with COPY (`method=pg_copy` above) | 100k rows, 4 columns | ~180k rows/s (0.55 s) |

`COPY FROM STDIN` is served by Machbase `APPEND`, so it is the recommended path
for bulk loading over the PostgreSQL protocol. The neo-client append API itself
was not part of this comparison.

## Limitations

- No SCRAM authentication, protocol 3.2, or `SCROLL` cursors.
- `psql` meta-commands other than those in [Catalog support](#catalog-support)
  are not supported. GUI tools that read `pg_catalog` tables directly (DBeaver
  PostgreSQL connection, pgAdmin) show no tables.
- A simple query with several non-control statements is rejected.
- `to_sql` cannot create tables; create them with Machbase DDL first.
- Machbase `APPEND` is exposed only through `COPY FROM STDIN`.
- A client that stops reading results is only force-closed on server shutdown.
