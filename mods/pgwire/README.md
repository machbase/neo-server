# PostgreSQL Wire Protocol Listener

machbase-neo can accept connections from PostgreSQL client drivers (Go pgx / lib/pq,
JDBC, Python psycopg 3, SQLAlchemy + pandas, ...). The listener is implemented in
this package (`mods/pgwire`) and maps every PostgreSQL session 1:1 to a Machbase (machnet)
connection.

> **Principle: the SQL dialect is Machbase SQL.**
> The goal is to reuse existing PostgreSQL drivers, not to emulate PostgreSQL SQL.
> Queries use Machbase SQL. The listener handles client startup and
> metadata, selected CREATE TABLE type names, typed parameters and the
> single-row RETURNING form described below. General PostgreSQL syntax
> such as ON CONFLICT, SERIAL and arbitrary ::type casts is unsupported.

Machbase `APPEND` is available through `COPY ... FROM STDIN` (see [COPY](#copy-bulk-load-and-export))
and through neo-client / native APIs.

## Configuration

| Flag | Default | Description |
|---|---|---|
| `--pg-wire-port` | `5655` | TCP port; `-1` disables the listener |
| `--pg-wire-listen-host` | `--host` (`127.0.0.1`) | Listen address |
| `--pg-wire-listen-port` | `--pg-wire-port` | Listen port (overrides `--pg-wire-port`) |
| `--pg-wire-max-conns` | `100` | Max concurrent sessions (`53300` when exceeded) |
| `--pg-wire-idle-timeout` | `0` | Ends sessions idle outside a transaction (`57P05`); `0` disables |
| `--pg-wire-idle-in-tx-timeout` | `0` | Ends sessions idle inside a transaction (`25P03`); `0` disables |
| `--pg-wire-write-timeout` | `5m` | Ends a session whose client stops reading results for this long; `0` disables |

HCL (`PgWire` block) lists the addresses in `Listeners`, like the `Shell`,
`Http`, and `Mqtt` blocks. The flags above build the default entry:

```hcl
PgWire = {
    Listeners = [
        "tcp://${VARS_PG_WIRE_LISTEN_HOST}:${VARS_PG_WIRE_LISTEN_PORT}",
        "unix:///tmp/.s.PGSQL.5655",   // optional; psql -h /tmp -p 5655
    ]
}
```

`tcp://host:port` and `unix:///path` are accepted. A `tcp` entry with port
`-1` is skipped, and an empty list disables the listener. Unix socket clients
are treated as local (cleartext passwords allowed without TLS). PostgreSQL
clients look for the socket file `.s.PGSQL.<port>` in the given directory.

The `PgWire` block additionally accepts:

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
  the engine: `version()`, `current_schema()` (the current schema, see
  below),
  `current_database()` / `current_catalog`, `current_user` / `session_user` /
  `user`, `current_setting('name')`, and `pg_backend_pid()` (an `integer`, the
  process id sent in BackendKeyData). A trailing column alias
  (`SELECT CURRENT_SCHEMA() AS schema`, or `version() v`) is honored as the
  result column name. Several of these items may be combined in one select
  list (`SELECT current_schema(), session_user`). Only these exact PostgreSQL
  forms are intercepted; Machbase native functions such as `CURRENT_USER()`
  (returns `SYS`) and `DATABASE()` are passed to the engine unchanged, also
  inside larger queries.
- `search_path` is supported (startup parameter, `SET`, `RESET`, `SHOW`).
  The default is `"$user"`. Machbase resolves unqualified names in the login
  user's schema only, so the first schema other than `pg_catalog` must be
  `"$user"`, the login user name (case-insensitive, quoted or not), or
  `public` (an alias of the login user's schema); additional entries after it
  are accepted and ignored. Other values fail with `0A000`.
- On native 4.0.5 the listener enables standard conforming strings and
  detailed engine diagnostics before accepting queries. Use `E'...'` for
  escaped literals. The listener requires standard conforming strings to stay
  on. `SET TIME ZONE` and `ALTER SESSION SET TIMEZONE='Asia/Seoul'` update
  the engine and the reported session zone together. Resetting the zone
  restores UTC. Errors carry the engine SQLSTATE and character position when
  available. DETAIL preserves the numeric code, column and parameter numbers.
- When the engine supports native cancellation, `statement_timeout` is supported (startup parameter, `SET`, `RESET`,
  `SHOW`). A bare number is milliseconds; units `us`, `ms`, `s`, `min`, `h`,
  `d` are accepted. A statement (including COPY) running longer is canceled
  with `57014` "canceling statement due to statement timeout"; the session
  stays usable.
- `lock_timeout` and `idle_in_transaction_session_timeout` accept only zero
  (`0`, `0ms`, `0s`, ...); nonzero values fail with `0A000`. Use
  `--pg-wire-idle-in-tx-timeout` for the server-wide idle-in-transaction limit.
- `client_min_messages` (`debug5` ... `error`) filters the NOTICE / WARNING
  messages that the listener sends, like PostgreSQL. `bytea_output` accepts
  `hex` only. `SELECT set_config('name', 'value', false)` (optionally
  `FROM pg_show_all_settings() WHERE name = 'name'`, as sent by pgAdmin)
  sets a supported parameter like `SET`; `is_local = true` fails with
  `0A000`.
- A simple query with several statements is rejected with `0A000`, unless
  every statement is answered by the listener itself: a session control
  statement (`SET`, `RESET`, `SHOW`, `set_config()`, `BEGIN`/`COMMIT`,
  `CLOSE ALL`, `UNLISTEN`, `SELECT pg_advisory_unlock_all()`, ...) or a
  recognized catalog query without parameters. Such scripts, like the asyncpg
  pool connection reset or the pgAdmin connection script, run statement by
  statement. A batch that contains Machbase SQL, `DECLARE`, or an
  unrecognized system catalog query is still rejected as a whole, because
  Machbase SQL cannot be split safely by the listener (string literal and
  comment syntax, partial execution of a failed batch, error position).

## Placeholders

| Form | Support |
|---|---|
| `$1`, `$2`, ... | Supported (native PG form, used by pgx, JDBC, psycopg server-side binding) |
| `?` | Supported (Machbase form); `$n` and `?` cannot be mixed in one statement |
| `:name` | Rejected; named binding is done client-side by drivers |

`?` inside string literals, quoted identifiers, and comments is left untouched.

For native 4.0.5, bind concrete types for parameters with no SQL context.
For example, two JDBC setInt calls on `SELECT ? + ?` return an int8 result.
Use setNull with a specific type for a typed NULL. Unresolved NULL inputs
can produce `42P18`. Prefer the default extended query mode for typed binds.

For a BOOLEAN column, integer parameters (int2, int4 and int8) can supply
0 for false or 1 for true on engines supporting integer BOOLEAN input.
Other integers, floating point and numeric parameters are rejected. BOOLEAN
results retain OID 16. Use a boolean parameter when connecting to an older
engine.

Empty VARCHAR and binary binds remain distinct from NULL. A storage type
that cannot represent an empty value can return error 2233. In simple mode
a direct empty string in INSERT VALUES or an UPDATE assignment is sent as
an empty bind. Use SQL NULL explicitly to store a null value. COPY follows
the separate APPEND rules below.

## INSERT ... RETURNING

Use a single VALUES row on a TRANSACTION table and supply every
primary key column as a literal or bound parameter. The listener checks
the key before writing and reads the stored row with that key in the same
transaction. It returns the engine column types and values after conversion.
In autocommit mode it commits only after successfully reading the row.
The user needs permission to read the requested columns.

```sql
CREATE TABLE event_sample (id INTEGER PRIMARY KEY, t TIME(3));
INSERT INTO event_sample (id,t) VALUES (1,'12:34:56.123789') RETURNING t;
-- 12:34:56.124
```

When there is no safe row key, the listener rejects the request before
inserting. Multi-row statements, RETURNING *, arbitrary output expressions
and default-generated columns are outside this form.

## Transactions

`BEGIN` / `COMMIT` / `ROLLBACK` are forwarded to the Machbase engine, so the
result follows Machbase transaction semantics: transactions are effective for
TRANSACTION tables (`CREATE TABLE`); writes to LOG tables inside a transaction
block fail with "LOG writes require auto-commit" (2387), and writes to TAG /
LOOKUP / VOLATILE tables fail with 2388. The listener tracks the
PostgreSQL transaction status (idle / in transaction / failed): after an error
further statements fail with `25P02`, and `COMMIT` of a failed transaction
rolls back. Native 4.0.5 runs SAVEPOINT, RELEASE and ROLLBACK TO on
the engine, including after writes. On older servers the listener tracks
savepoints locally and rejects ROLLBACK TO after a possible write with
`0A000`. Cursors without `HOLD` are closed at transaction
end.

In autocommit mode every `INSERT` into a TRANSACTION table commits on its own,
which limits row-by-row loading to about 1.6k rows/s; wrap batches in
`BEGIN ... COMMIT` (about 24k rows/s) or use `COPY`. For LOG tables use
autocommit mode (`isolation_level="AUTOCOMMIT"` in SQLAlchemy,
`autocommit=True` in psycopg, `setAutoCommit(true)` in JDBC).

With a 4.0.5 engine, executing schema DDL, including `TRUNCATE`, `GRANT`
and `REVOKE`, implicitly commits prior writes. The engine performs this
commit before checking object existence and privileges. Even if a duplicate
table or a permission error follows, the prior writes remain committed.
A syntax error or a rejected request with an active savepoint, cursor or
Append handle does not commit. Parse, Describe and Bind do not commit.

After successful DDL the connection stays in a transaction block. The next
`ROLLBACK` undoes only later DML. `now()` still denotes the original
`BEGIN` time. A warning (01000) accompanies successful DDL in a block.
After a DDL error, roll back the failed block and check the schema and
committed data before retrying. On 4.0.4 and older engines the listener
retains its compatibility path for schema statements before any write.
Run migrations separately when atomic rollback of a batch is required.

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
df.to_sql("example", engine, if_exists="append", index=False)
```

`to_sql` can also create the table (`if_exists="fail"` / `"replace"`). The
`CREATE TABLE` it emits creates a Machbase TRANSACTION table; the listener
rewrites the PostgreSQL column types: `BIGINT` → `LONG`, `SMALLINT` → `SHORT`,
`REAL` → `FLOAT`, `DOUBLE PRECISION` / `FLOAT(p>24)` → `DOUBLE`,
`TIMESTAMP [WITH|WITHOUT TIME ZONE]` → `DATETIME`; `TEXT`, `VARCHAR(n)`,
`INTEGER` are native. The 4.0.5 engine accepts BOOLEAN, DATE and TIME directly.
Unsupported column types such as BYTEA can cause CREATE to fail. With
`if_exists="replace"`, a previous DROP remains effective even if CREATE
or INSERT fails. Check the target column types before replacing a table.
Pass `index=False`: the default index
column is named `index`, a Machbase reserved word. Create LOG or TAG tables
with Machbase DDL first and use `if_exists="append"`.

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
- `COPY FROM` uses the session connection and drains the APPEND response
  before the next query.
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
`M$SYS_COLUMNS`, `M$SYS_USERS`, `M$SYS_INDEXES`, `M$SYS_INDEX_COLUMNS`).

Schemas: each Machbase user (table owner) is a schema named after the user in
lower case (`sys`, `bob`, ...), next to `pg_catalog` and
`information_schema`. A user sees its own tables and the tables of other
owners it may read (the listing is produced with the login user's own
connection, so engine privileges apply). There is no separate `public`
schema; `public` is accepted as an alias of the login user's schema in
metadata filters and `search_path`.

Virtual `pg_catalog`: single `SELECT` statements over `pg_namespace`,
`pg_class`, `pg_attribute`, `pg_type`, `pg_database`, `pg_settings`,
`pg_description`, `pg_attrdef`, `pg_depend`, `pg_index`, `pg_constraint`, and
`pg_am` are evaluated by a small
in-listener engine: `alias.*` and column select items, `JOIN` / `LEFT [OUTER]
JOIN ... ON`, `WHERE` with `AND` / `OR` / `NOT`, comparisons, `IS [NOT] NULL`,
`LIKE`, `IN (...)`, `::regclass` / `::regproc` casts, `$n` parameters,
`ORDER BY`, and `LIMIT`. Tables are `pg_class` rows with `relkind = 'r'`
whose OID is the Machbase table id; columns come from `M$SYS_COLUMNS` (one
query for all tables when several are needed). `pg_type` holds the base types
the listener uses and their array types. `pg_description`, `pg_attrdef`, and
`pg_depend` are empty: comments, defaults, and dependencies are not reported.
Internal catalog types (`aclitem[]`, `xid`, `regproc`, `pg_node_tree`,
`anyarray`) are returned as `text`.

Indexes and keys are read from the current database. On Native 4.0.5,
`M$SYS_INDEXES.RDB_KIND` distinguishes primary, unique and ordinary indexes.
The listener joins index columns by table and index ID, in key order.
It retains unique nonzero index OIDs where possible and assigns distinct
OIDs to Cluster indexes that share ID zero. Primary and unique keys appear
in `pg_constraint` as well as `pg_index`. Older engines use legacy metadata.

TAG indexes appear on the user table only when every indexed column maps
through `M$SYS_TAG_COLUMNS`. The internal META key is hidden. A tag name can
repeat across measurements, so it does not identify a unique row in pgwire.
Native JDBC and ODBC continue to report the logical TAG key.

`pg_attribute.attnotnull` includes implicit constraints on tag names,
base times and summarized values. AUTO_INCREMENT is reported as identity
`BY DEFAULT` (`attidentity = 'd'`, `information_schema.columns.is_identity = 'YES'`).
Generated PostgreSQL DDL describes the visible schema and does not encode
Machbase-specific TAG storage options.

COUNT(*) over a supported virtual catalog uses the same filters and
visibility rules as its rows. The listener retains empty answers for known
introspection probes such as pg_extension and pg_enum. Unrecognized
catalog queries and unsupported combinations of application data and system
catalogs can return `0A000`. A metadata read failure propagates to the
client instead of indicating that the table has no indexes.

`information_schema.tables` and `information_schema.columns` are answered
from Machbase metadata for single-table queries (`SELECT` list of columns or
`*`, optional alias, `quote_ident(col)`, `WHERE` with `AND`-combined `=`,
`<>`, `LIKE`, `IN (...)` on literals or parameters, `LIMIT`). This is what
the Grafana query builder and many ORMs use to list tables and columns.
Unsupported joins and predicates can return `0A000`.

Metadata queries of the following clients are recognized and answered from
Machbase metadata (verified with pgJDBC 42.7.8, 42.7.14 and psql 14):

- JDBC `DatabaseMetaData`: `getCatalogs`, `getSchemas`, `getTables`,
  `getColumns`, `getPrimaryKeys` (row keys in declared order),
  `getImportedKeys` / `getExportedKeys` (always empty), `getBestRowIdentifier`,
  and `getTypeInfo`.
- psql: `\dt [pattern]`, `\d name`, `\d+ name`, `\dn`, `\l`, and `\du`. The
  table type is shown as `Machbase log table`, `Machbase tag table`, ...

SQLAlchemy reflection lists the login user's tables only; `schema=` other
than the login user's schema is not supported.

asyncpg: the type lookup that asyncpg issues for the unspecified parameter
type of Machbase `VARCHAR` / `JSON` parameters is answered (the type is a
domain over `text`, so pass `str` values), and so is the argument inlining of
`copy_from_query()`.

## SQL IDE compatibility

Validation status as of 2026-12-10. **GUI** means observed in the application;
**replay** means the application's SQL and parameters were executed against
a real Machbase engine, not that the corresponding UI was verified.
An empty catalog response is a failure when a visible object should be returned.

| Capability | DBeaver 26.3.0 | Beekeeper Studio 6.3.5 | pgAdmin 4 9.19 |
|---|---|---|---|
| Connection initialization | GUI (recorded) + pgJDBC 42.7.14 replay | GUI (recorded) + node-postgres 8.23 replay | GUI (recorded) + REST flow |
| Database / schema / table / column browsing | GUI (recorded) + replay | GUI (recorded: entities, View Structure) + replay | GUI (recorded) + REST flow |
| Indexes / primary keys / constraints | GUI + replay | Index / primary key replay | GUI (web mode) + REST flow (nodes, properties, SQL) |
| Table data / SQL editor | GUI (recorded: Data tab, SQL editor); SELECT replay repeated | GUI (recorded: data tab, query tab) + replay | GUI (recorded: Query Tool, View/Edit Data) + REST flow |
| Row editing | GUI (recorded: Data tab cell edit + Save, checked in the database) | GUI (recorded: cell edit + Apply, checked in the database) + insert / delete / commit replay | GUI (recorded: cell edit + Save, checked in the database) + insert / delete through the REST API |
| DDL display | Table DDL tab (GUI, recorded), index / constraint functions | "SQL: Create" replay returns Machbase DDL | SQL tab of tables, indexes and constraints (GUI for a table) |
| GUI evidence | Navigator, Data, SQL Editor, Indexes, Constraints, recorded walkthrough | Recorded walkthrough (see below) | Object Explorer tree (all collections expanded without error), table SQL tab, recorded walkthrough |

Summary per tool:

- **DBeaver**: supported for browsing, table DDL, data viewing, the SQL
  editor and grid edits of TRANSACTION tables with a primary key.
- **Beekeeper Studio**: supported for browsing, data, SQL and grid edits of
  TRANSACTION tables with a primary key (verified in the GUI and by replay of
  its SQL).
- **pgAdmin 4**: supported for connection, the Object Explorer (databases,
  schemas, tables, columns, constraints, indexes, roles), properties and SQL
  tabs, the Query Tool, and View/Edit Data including insert / update / delete
  on TRANSACTION tables with a primary key. Functions, views, sequences,
  triggers, foreign keys and the other PostgreSQL object collections are
  empty. Dashboards and statistics show no data.

The latest recheck (after the pgAdmin work) passed DBeaver's navigator/data
replay, Beekeeper's replay checks with no unexpected failures (SYS, and a
restricted user that sees only the granted `sys.logt`), and the pgAdmin
REST flow for SYS and a restricted user with no failures. The LOOKUP
transaction-write rejection was checked separately as an expected
limitation. pgwire and server `TestPgWire*` race tests passed; pgwire
statement coverage remained **95.5%**.

GUI walkthroughs of pgAdmin 4 (desktop web UI) and Beekeeper Studio were
recorded with Playwright, and DBeaver (SWT, which Playwright cannot drive)
was recorded by running its Linux build in a container on a virtual X display
driven by `xdotool`, all against a demo server (a TAG table `sensors` and a
TRANSACTION table `devices` with a primary key). Each one connects with a new
PostgreSQL connection, browses the tables, runs
`SELECT name, COUNT(*), MIN(value), MAX(value) FROM sensors GROUP BY name`
(3 rows), edits one `devices` cell in the data grid and saves it; the
recording fails unless every step shows its expected result and the edited
value is read back from Machbase. Both runs had only application-internal
page errors (pgAdmin: React error #185 when the Query Tool opens; Beekeeper:
Tabulator `verticalFillMode` while a hidden grid redraws) and no visible
failure. Column comments are shown by pgAdmin but appear as `(NULL)` in
Beekeeper's View Structure. The DBeaver run also opened the table DDL tab,
which shows a PostgreSQL-style `CREATE TABLE sys.sensors (...)`.

For the supported paths, choose a **PostgreSQL** connection, the configured
pgwire port (default `5655`), database `machbase`, and a Machbase user.
Use `sslmode=disable` only for local checks or configure TLS for remote access.
Write **Machbase SQL**, normally with the owner schema (`sys.t`), not arbitrary
PostgreSQL SQL. Send general SQL statements individually. PostgreSQL-specific
DDL designers, EXPLAIN/maintenance tools and server dashboards are not covered
by the browsing checks.

### DBeaver

DBeaver (26.3.0, PostgreSQL connection type with pgJDBC 42.7): the connect
flow (settings, database, namespaces, type cache, SQL editor `search_path`)
and the navigator queries for schemas, tables, and columns are answered by the
virtual `pg_catalog`; data view (`SELECT * FROM sys.t`) and SQL editor
statements run on the engine. Indexes, primary key / unique constraints, and
`NOT NULL` are shown from Machbase metadata; comments, column defaults, and
foreign keys are shown empty. Verified in the DBeaver GUI: the navigator tree
(database, schema, tables, columns with their types, table and schema level
Indexes, Constraints), the table DDL and Data tabs, SQL editor queries, and
a Data tab cell edit saved with Save (an `UPDATE` on a TRANSACTION table with
a primary key, read back from Machbase). With the default "show system objects" setting off, only
the user schemas are listed. A "Generic" JDBC connection with the pgJDBC driver
(`jdbc:postgresql://host:5655/machbase`) also works through
`DatabaseMetaData`.

### Beekeeper Studio

Beekeeper Studio (6.3.5, PostgreSQL connection with node-postgres): the
catalog queries of its PostgreSQL client (table and column lists,
`information_schema.schemata`, `pg_tables` owner, indexes with
`CROSS JOIN LATERAL`, primary keys and row count on `'schema.table'::regclass`,
the generated "SQL: Create" script) are recognized by fingerprints and
answered from Machbase metadata. The create script is Machbase DDL
(`CREATE TAG TABLE ...` with `BASETIME` / `SUMMARIZED`, plus the secondary
`CREATE INDEX` statements). Table and index sizes are reported as 0, and
`pg_cancel_backend(pid)` cancels the running statement of a session of the
same user (`SYS` may cancel any session). Beekeeper applies grid edits in a
`BEGIN ... COMMIT` block and needs a primary key, so editing works on
TRANSACTION tables with a `PRIMARY KEY` only; LOOKUP / VOLATILE tables fail
with "not supported in a transaction" (use the query editor), and LOG / TAG
tables are read-only in the grid (the tag name is not a row key).

### pgAdmin

pgAdmin 4 (9.19, bundled psycopg 3.3.6) was verified in web mode: in
the browser UI (connect, Object Explorer, SQL and Properties tabs, Query Tool,
View/Edit Data cell edit and save) and through the same REST
endpoints that the UI calls (every node and property of the database, schemas,
tables, columns, constraints, indexes and roles, the SQL tabs, the Query Tool,
and View/Edit Data with insert / update / delete), as SYS and as a restricted
user. Its PostgreSQL 17 SQL templates use recursive and correlated queries
that the virtual `pg_catalog` cannot evaluate, so they are recognized by
fingerprints (`catalog_pgadmin.go`, fixtures in `testdata/pgadmin/`) and
answered from Machbase metadata.

- Connection: the connection script (`SET DateStyle`, `SET
  client_min_messages`, `set_config('bytea_output', ...)`, `SET
  client_encoding`) is a listener-answered batch, see
  [Authentication and session parameters](#authentication-and-session-parameters).
  The database `machbase` has OID 1073741823, above pgAdmin's system object
  limit, so it is listed.
- View/Edit Data needs a primary key and saves new rows with `INSERT ...
  RETURNING`, see [INSERT ... RETURNING](#insert--returning). Edits are sent
  in a transaction, so as with Beekeeper only TRANSACTION tables with a
  `PRIMARY KEY` can be edited.
- Query Tool: one statement per execution. A script with several Machbase
  statements is rejected with `0A000`; run the statements one by one.
- Tables of another owner must be qualified (`sys.t`) in the Query Tool.
- Machbase table ids are small, so pgAdmin shows primary key constraints of
  tables with an OID below 16384 as system objects (only a display detail).
- The "rows affected" message of pgAdmin may show an unexpected count.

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
| DBeaver 26.3 | Verified (GUI: navigator, DDL / Data tabs, SQL editor, indexes, constraints, grid edit) |
| Beekeeper Studio 6.3.5 | Verified (GUI: connection, entities, data, View Structure, query, grid edit; catalog/data/edit SQL replay) |
| pgAdmin 4 9.19 | Verified (Object Explorer, properties / SQL tabs, Query Tool, View/Edit Data with GUI edit); see SQL IDE compatibility |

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
builder lists tables and columns through `information_schema`.

The Npgsql and Grafana checks run as Docker tests (`TestDockerNpgsql`,
`TestDockerGrafana`) where Docker is available.

## Observability

- Metrics (`pgwire:*` gauges in server statz): active sessions, sessions,
  auth failures, rejected connections, queries, rows, errors, canceled
  statements, timeouts.
- Logs: session start/end and errors at `DEBUG`, query text at `TRACE`.
- `CancelRequest` is supported (pgx context cancel, JDBC `Statement.cancel`,
  psycopg `cancel()`) with the engine's native cancellation: the session's
  cancel key and request id are sent on a separate socket, without another
  login or retained password. With an engine that does not negotiate native
  cancellation the listener sends a `0A000` notice at login, ignores
  CancelRequest, returns false for `pg_cancel_backend()`, and rejects positive
  `statement_timeout` values with `0A000`.
- When the client connection is lost (EOF or socket error), the running
  statement is canceled and the engine connection is closed; messages not yet
  processed are discarded. A `Terminate` message is processed in order, after
  the messages sent before it, as in PostgreSQL.
- On shutdown, idle sessions receive `57P01`; running statements are canceled
  after a 5 second grace period.

## Performance (reference, local)

Measured on one local machine (macOS, Apple silicon) against a real engine,
server and clients on the same host. Treat the numbers as relative, not as
guarantees; repeated runs vary by about ±10% (LOG table COPY varies more).
Table: `(name varchar(40), time datetime, value double)`.

### Query (read)

Fetching all rows of a 1M-row `SELECT` (best of 3). "neo-client (direct)" is
the baseline without the PostgreSQL protocol layer.

| Client | Time | Rows/s |
|---|---|---|
| neo-client (direct, machnet) | 0.62 s | 1.62M |
| pgx binary format | 0.78 s | 1.28M |
| pgx text format (simple protocol) | 0.94 s | 1.06M |
| psycopg 3 binary | 1.00 s | 1.0M |
| node-postgres (text) | 1.01 s | 990k |
| pgJDBC `fetchSize=10000` | 1.14 s | 880k |
| asyncpg `fetch` | 1.16 s | 860k |
| pgJDBC (all rows) | 1.20 s | 830k |
| psycopg 3 text | 1.23 s | 810k |
| psycopg 3 server-side cursor (itersize 10k) | 1.30 s | 770k |
| pandas `read_sql` (SQLAlchemy + psycopg) | 2.0 s | 490k |

Server memory stays flat while streaming results.

### Loading (write)

100k rows per run. TRANSACTION = `CREATE TABLE`, LOG = `CREATE LOG TABLE`.
`COPY FROM STDIN` is served by Machbase `APPEND`.

| Method | TRANSACTION table | LOG table |
|---|---|---|
| pgx `CopyFrom` (binary COPY) | 273k rows/s | 1.42M rows/s |
| pgJDBC `CopyManager` (text COPY) | 242k rows/s | 710k rows/s |
| psycopg 3 `cursor.copy()` | 273k rows/s | 120k–268k rows/s |
| asyncpg `copy_records_to_table` | 269k rows/s | 229k rows/s |
| pg-copy-streams (1000 rows per chunk) | 260k rows/s | 136k rows/s |
| pandas `to_sql(method=pg_copy)` | 249k rows/s | 172k rows/s |
| pgx `Batch` (INSERT) in `BEGIN` / autocommit | 24k rows/s | 27k rows/s |
| psycopg 3 `executemany` in `BEGIN` / autocommit | 24k rows/s | 23k rows/s |
| pgJDBC `executeBatch` in `BEGIN` / autocommit | 23k rows/s | 26k rows/s |
| asyncpg `executemany` | 25k rows/s | 26k rows/s |
| pandas `to_sql` default (`executemany`) | 22k rows/s | 25k rows/s (autocommit) |
| node-postgres INSERT (one round trip per row) | 6.6k rows/s | 6.8k rows/s |
| pgx `Batch` autocommit, TRANSACTION table | 1.6k rows/s (commit per row) | — |

- `COPY` is 10–50x faster than `INSERT` over the PostgreSQL protocol and is the
  recommended bulk path. Binary COPY on LOG tables comes closest to the native
  append API.
- `INSERT` throughput is bound by one engine execution per row (about 40 µs),
  regardless of the driver; node-postgres waits for each result before it
  sends the next query.
- LOG tables need autocommit for `INSERT`; TRANSACTION tables need
  `BEGIN ... COMMIT` around batches to avoid a commit per row.

## Limitations

- No SCRAM authentication, protocol 3.2, or `SCROLL` cursors.
- `psql` meta-commands other than those in [Catalog support](#catalog-support)
  are not supported. Only the `pg_catalog` relations and query forms listed in
  [Catalog support](#catalog-support) are emulated. See
  [SQL IDE compatibility](#sql-ide-compatibility) for the verified scope
  (DBeaver, Beekeeper Studio, pgAdmin 4); DataGrip is outside the
  validation scope.
- `search_path` cannot select another owner's schema; qualify such tables
  (`bob.t`).
- A simple query with several statements is rejected unless the listener
  answers every statement (session control and recognized catalog queries).
- `INSERT ... RETURNING` is emulated only for single-row `VALUES` whose
  primary key values are supplied for a TRANSACTION table.
- `to_sql` creates TRANSACTION tables only, and only with the column types
  listed in [Client examples](#client-examples).
- Machbase `APPEND` is exposed only through `COPY FROM STDIN`.
- Grafana `$__timeFilter()` / `$__timeFrom()` produce RFC 3339 strings that the
  engine does not parse; use the `$__unixEpochNano*` macros.
