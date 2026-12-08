# PostgreSQL Wire Protocol Listener

machbase-neo can accept connections from PostgreSQL client drivers (Go pgx / lib/pq,
JDBC, Python psycopg 3, SQLAlchemy + pandas, ...). The listener is implemented in
`mods/pgwire` and maps every PostgreSQL session 1:1 to a Machbase (machnet)
connection.

> **Principle: the SQL dialect is Machbase SQL.**
> The goal is to reuse existing PostgreSQL drivers, not to emulate PostgreSQL SQL.
> Statements are forwarded to Machbase as written. PostgreSQL-only syntax
> (`RETURNING`, `ON CONFLICT`, `::type` casts in user queries, `SERIAL`, ...) is
> not translated. Only the small set of driver bootstrap / reflection queries
> that drivers issue on their own is answered by the listener.

Machbase `APPEND` remains available only through neo-client / native APIs.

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

## Observability

- Metrics (`pgwire:*` gauges in server statz): active sessions, sessions,
  auth failures, rejected connections, queries, rows, errors, canceled
  statements, timeouts.
- Logs: session start/end and errors at `DEBUG`, query text at `TRACE`.
- `CancelRequest` is supported (pgx context cancel, JDBC `Statement.cancel`,
  psycopg `cancel()`).
- On shutdown, idle sessions receive `57P01`; running statements are canceled
  after a 5 second grace period.

## Performance (reference, 1M rows, local)

| Client | Time |
|---|---|
| neo-client (direct) | 0.31–0.46 s |
| pgx binary format | 0.49–0.56 s |
| pgx text format | 0.70 s |
| psycopg binary | 0.80 s |
| psycopg text | 1.03 s |
| pandas `read_sql` | 1.94 s |

Server memory stays flat while streaming.

## Limitations

- No `COPY`, SCRAM authentication, protocol 3.2, or `SCROLL` cursors.
- `psql` meta-commands (`\d`, ...) and JDBC `DatabaseMetaData` are not supported.
- `to_sql` cannot create tables; create them with Machbase DDL first.
- Machbase `APPEND` is not exposed.
- A client that stops reading results is only force-closed on server shutdown.
