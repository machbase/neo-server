package pgwire

import (
	"context"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Beekeeper Studio 6.3.5 PostgresClient catalog queries.
const (
	beekeeperTablesSQL = `
      SELECT
        t.table_schema as schema,
        t.table_name as name,

          pc.relkind as tabletype,
          parent_pc.relkind as parenttype
        FROM information_schema.tables AS t
        JOIN pg_class AS pc
          ON t.table_name = pc.relname AND quote_ident(t.table_schema) = pc.relnamespace::regnamespace::text
        LEFT OUTER JOIN pg_inherits AS i
          ON pc.oid = i.inhrelid
        LEFT OUTER JOIN pg_class AS parent_pc
          ON parent_pc.oid = i.inhparent
        WHERE t.table_type NOT LIKE '%VIEW%'
      `
	beekeeperColumnsSQL = `
      SELECT
        table_schema,
        table_name,
        column_name,
        is_nullable,
        is_generated,
          ordinal_position,
        column_default,
        CASE
          WHEN character_maximum_length is not null  and udt_name != 'text'
            THEN udt_name || '(' || character_maximum_length::varchar(255) || ')'
          WHEN numeric_precision is not null and numeric_scale is not null
            THEN udt_name || '(' || numeric_precision::varchar(255) || ',' || numeric_scale::varchar(255) || ')'
          WHEN numeric_precision is not null and numeric_scale is null
            THEN udt_name || '(' || numeric_precision::varchar(255) || ')'
          WHEN datetime_precision is not null AND udt_name != 'date' THEN
            udt_name || '(' || datetime_precision::varchar(255) || ')'
          ELSE udt_name
      END as data_type,
        udt_schema,
        CASE
          WHEN data_type = 'ARRAY' THEN 'YES'
          ELSE 'NO'
      END as is_array,
        pg_catalog.col_description(format('%I.%I', table_schema, table_name)::regclass::oid, ordinal_position) as column_comment
      FROM information_schema.columns
      `
	beekeeperIndexesSQL = `
      SELECT (SELECT relname FROM pg_class c WHERE c.oid = i.indexrelid) as indexname,
             k.i AS index_order,
             i.indexrelid as id,
             i.indisunique,
             i.indisprimary,
             i.indnullsnotdistinct,
        coalesce(a.attname, pg_get_indexdef(i.indexrelid, k.i, false)) AS index_column,
        i.indoption[k.i - 1] = 0 AS ascending
      FROM pg_index i
        CROSS JOIN LATERAL (SELECT unnest(i.indkey), generate_subscripts(i.indkey, 1) + 1) AS k(attnum, i)
        LEFT JOIN pg_attribute AS a
      ON i.indrelid = a.attrelid AND k.attnum = a.attnum
        JOIN pg_class t on t.oid = i.indrelid
        JOIN pg_namespace c on c.oid = t.relnamespace
      WHERE
        c.nspname = $1 AND
        t.relname = $2
    `
	beekeeperPrimaryKeysSQL = `
      SELECT
        a.attname as column_name,
        format_type(a.atttypid, a.atttypmod) AS data_type,
        a.attnum as position
      FROM   pg_index i
        JOIN   pg_attribute a ON a.attrelid = i.indrelid
        AND a.attnum = ANY(i.indkey)
      WHERE  i.indrelid = 'REL'::regclass
        AND    i.indisprimary
      ORDER BY a.attnum
    `
	beekeeperCreateScriptSQL = `
  SELECT
  'CREATE TABLE ' || quote_ident(tabdef.schema_name) || '.' || quote_ident(tabdef.table_name) || E' (\n' ||
  array_to_string(
    array_agg(
      '  ' || quote_ident(tabdef.column_name) || ' ' || tabdef.type || ' ' || tabdef.not_null
      ORDER BY tabdef.column_idx ASC
    )
    , E',\n'
  ) || E'\n);\n' ||
  CASE WHEN tc.constraint_name IS NULL THEN ''
      ELSE E'\nALTER TABLE ' || quote_ident(tabdef.schema_name) || '.' || quote_ident(tabdef.table_name) ||
      ' ADD CONSTRAINT ' || quote_ident(tc.constraint_name)  ||
      ' PRIMARY KEY ' || '(' || substring(constr.column_name from 0 for char_length(constr.column_name)-1) || ')'
  END AS createtable
  FROM
  ( SELECT
    c.relname AS table_name,
    a.attname AS column_name,
    a.attnum AS column_idx,
    pg_catalog.format_type(a.atttypid, a.atttypmod) AS type,
    n.nspname as schema_name
  FROM pg_class c
  JOIN pg_namespace n ON (n.oid = c.relnamespace)
  JOIN pg_attribute a ON (a.attnum > 0 AND a.attrelid = c.oid)
  WHERE c.relname = $1
  AND n.nspname = $2
  ORDER BY a.attnum DESC
  ) AS tabdef
  LEFT JOIN information_schema.table_constraints tc
  ON  tc.table_name       = tabdef.table_name
  GROUP BY tabdef.schema_name, tabdef.table_name, tc.constraint_name, constr.column_name;
`
)

// catalogRun runs sql through matchCatalog and returns the column names and
// rows.
func catalogRun(t *testing.T, s *session, sql string, params ...any) ([]string, [][]any) {
	t.Helper()
	cq := matchCatalog(tokenize(sql))
	require.NotNil(t, cq, sql)
	res, perr := cq.run(s, params)
	require.Nil(t, perr, sql)
	var names []string
	for _, c := range cq.cols {
		names = append(names, c.Name)
	}
	return names, drain(t, res)
}

func TestBeekeeperTables(t *testing.T) {
	s := indexSession()
	names, rows := catalogRun(t, s, beekeeperTablesSQL+" ORDER BY t.table_schema, t.table_name")
	require.Equal(t, []string{"schema", "name", "tabletype", "parenttype"}, names)
	require.Equal(t, []any{"bob", "bob", "sys", "sys", "sys", "sys"}, vcatColumn(t, names, rows, "schema"))
	require.Equal(t, []any{"bobt", "vol", "lg", "other", "t", "tx"}, vcatColumn(t, names, rows, "name"))
	require.Equal(t, "r", rows[0][2])
	require.Nil(t, rows[0][3])

	// Schema filters of Beekeeper, including the "public" alias.
	_, rows = catalogRun(t, s, beekeeperTablesSQL+` AND "table_schema" = 'bob' ORDER BY t.table_schema, t.table_name`)
	require.Len(t, rows, 2)
	_, rows = catalogRun(t, s, beekeeperTablesSQL+` AND "table_schema" = 'public' ORDER BY t.table_schema, t.table_name`)
	require.Len(t, rows, 4)
	_, rows = catalogRun(t, s, beekeeperTablesSQL+` AND "table_schema" NOT IN ('bob') ORDER BY t.table_schema`)
	require.Len(t, rows, 4)

	// Unsupported predicates are not answered.
	require.Nil(t, matchBeekeeper(tokenize(beekeeperTablesSQL+" AND t.table_type = 'x'"),
		joinTokens(tokenize(beekeeperTablesSQL+" AND t.table_type = 'x'"))))
	q := strings.Replace(beekeeperTablesSQL, "WHERE", "", 1)
	require.Nil(t, matchBeekeeper(tokenize(q), joinTokens(tokenize(q))))
}

func TestBeekeeperColumns(t *testing.T) {
	s := indexSession()
	names, rows := catalogRun(t, s, beekeeperColumnsSQL+" WHERE table_schema = $1 AND table_name = $2 ORDER BY table_schema, table_name, ordinal_position", "sys", "tx")
	require.Equal(t, []string{"table_schema", "table_name", "column_name", "is_nullable", "is_generated",
		"ordinal_position", "column_default", "data_type", "udt_schema", "is_array", "column_comment"}, names)
	require.Equal(t, []any{"id", "a", "b"}, vcatColumn(t, names, rows, "column_name"))
	require.Equal(t, []any{"int8(64,0)", "int4(32,0)", "varchar(20)"}, vcatColumn(t, names, rows, "data_type"))
	require.Equal(t, []any{"NO", "NO", "YES"}, vcatColumn(t, names, rows, "is_nullable"))
	require.Equal(t, []any{"NO", "NO", "NO"}, vcatColumn(t, names, rows, "is_array"))
	require.Equal(t, []any{int32(1), int32(2), int32(3)}, vcatColumn(t, names, rows, "ordinal_position"))

	_, rows = catalogRun(t, s, beekeeperColumnsSQL+" WHERE table_schema = $1 AND table_name = $2 ORDER BY ordinal_position", "sys", "t")
	require.Equal(t, []any{"varchar(40)", "timestamptz(6)", "float8(53)"}, vcatColumn(t, names, rows, "data_type"))

	_, rows = catalogRun(t, s, beekeeperColumnsSQL+" WHERE table_schema = 'bob' AND table_name = 'vol'")
	require.Equal(t, []any{"varchar(20)", "float8(53)"}, vcatColumn(t, names, rows, "data_type"))
	require.Equal(t, []any{"NO", "YES"}, vcatColumn(t, names, rows, "is_nullable"))

	q := beekeeperColumnsSQL + " GROUP BY table_name"
	require.Nil(t, matchBeekeeper(tokenize(q), joinTokens(tokenize(q))))
	q = beekeeperColumnsSQL + " WHERE foo(table_name) = 1"
	require.Nil(t, matchBeekeeper(tokenize(q), joinTokens(tokenize(q))))
}

func TestBeekeeperRowCountAndProperties(t *testing.T) {
	s := indexSession()
	s.db = &fakeDB{alive: true, exec: func(sql string) (Result, error) {
		if sql == "SELECT COUNT(*) FROM sys.TX" {
			return &fakeResult{kind: "select", cols: []Column{{Name: "COUNT(*)"}}, rows: [][]any{{int64(7)}}}, nil
		}
		return indexExec(sql)
	}}
	countSQL := `
      SELECT
        reltuples as total
      FROM
        pg_class
      where
        oid = 'REL'::regclass
    `
	names, rows := catalogRun(t, s, strings.Replace(countSQL, "REL", `"sys"."tx"`, 1))
	require.Equal(t, []string{"total"}, names)
	require.Equal(t, [][]any{{float32(7)}}, rows)

	// A count failure leaves the total out.
	_, rows = catalogRun(t, s, strings.Replace(countSQL, "REL", "lg", 1))
	require.Empty(t, rows)

	cq := matchCatalog(tokenize(strings.Replace(countSQL, "REL", `"sys"."nothing"`, 1)))
	require.NotNil(t, cq)
	_, perr := cq.run(s, nil)
	require.Equal(t, codeUndefinedTable, perr.Code)

	names, rows = catalogRun(t, s, `SELECT pg_indexes_size('"sys"."tx"') as index_size,pg_relation_size('"sys"."tx"') as table_size,obj_description('"sys"."tx"'::regclass) as description`)
	require.Equal(t, []string{"index_size", "table_size", "description"}, names)
	require.Equal(t, [][]any{{int64(0), int64(0), nil}}, rows)
}

func TestBeekeeperIndexesAndKeys(t *testing.T) {
	s := indexSession()
	names, rows := catalogRun(t, s, beekeeperIndexesSQL, "sys", "tx")
	require.Equal(t, []string{"indexname", "index_order", "id", "indisunique", "indisprimary",
		"indnullsnotdistinct", "index_column", "ascending"}, names)
	require.Equal(t, []any{"tx_pk", "tx_u", "tx_u"}, vcatColumn(t, names, rows, "indexname"))
	require.Equal(t, []any{int32(1), int32(1), int32(2)}, vcatColumn(t, names, rows, "index_order"))
	require.Equal(t, []any{"id", "b", "a"}, vcatColumn(t, names, rows, "index_column"))
	require.Equal(t, []any{true, false, false}, vcatColumn(t, names, rows, "indisprimary"))
	require.Equal(t, []any{true, true, true}, vcatColumn(t, names, rows, "indisunique"))

	_, rows = catalogRun(t, s, beekeeperIndexesSQL, "sys", "nothing")
	require.Empty(t, rows)
	q := strings.Replace(beekeeperIndexesSQL, "c.nspname = $1", "c.nspname = c.x", 1)
	require.Nil(t, matchBeekeeper(tokenize(q), joinTokens(tokenize(q))))

	names, rows = catalogRun(t, s, strings.Replace(beekeeperPrimaryKeysSQL, "REL", `"sys"."tx"`, 1))
	require.Equal(t, []string{"column_name", "data_type", "position"}, names)
	require.Equal(t, [][]any{{"id", "bigint", int16(1)}}, rows)
	_, rows = catalogRun(t, s, strings.Replace(beekeeperPrimaryKeysSQL, "REL", `bob.vol`, 1))
	require.Equal(t, [][]any{{"k", "character varying(20)", int16(1)}}, rows)
	_, rows = catalogRun(t, s, strings.Replace(beekeeperPrimaryKeysSQL, "REL", `lg`, 1))
	require.Empty(t, rows)
	cq := matchCatalog(tokenize(strings.Replace(beekeeperPrimaryKeysSQL, "REL", `nothing`, 1)))
	_, perr := cq.run(s, nil)
	require.Equal(t, codeUndefinedTable, perr.Code)
	q = strings.Replace(beekeeperPrimaryKeysSQL, "'REL'::regclass", "$1", 1)
	require.Nil(t, matchBeekeeper(tokenize(q), joinTokens(tokenize(q))))
}

func TestBeekeeperCreateScript(t *testing.T) {
	s := indexSession()
	names, rows := catalogRun(t, s, beekeeperCreateScriptSQL, "tx", "sys")
	require.Equal(t, []string{"createtable"}, names)
	require.Equal(t, "CREATE TABLE sys.tx (\n  id LONG PRIMARY KEY,\n  a INTEGER NOT NULL,\n  b VARCHAR(20)\n);\n"+
		"CREATE UNIQUE INDEX tx_u ON sys.tx (b, a);\n", rows[0][0])

	_, rows = catalogRun(t, s, beekeeperCreateScriptSQL, "lg", "sys")
	require.Equal(t, "CREATE LOG TABLE sys.lg (\n  msg VARCHAR(100),\n  lvl INTEGER\n);\n"+
		"CREATE KEYWORD INDEX lg_kw ON sys.lg (msg);\nCREATE INDEX lg_idx ON sys.lg (lvl);\n", rows[0][0])
	_, rows = catalogRun(t, s, beekeeperCreateScriptSQL, "vol", "bob")
	require.Equal(t, "CREATE VOLATILE TABLE bob.vol (\n  k VARCHAR(20) PRIMARY KEY,\n  v DOUBLE\n);\n", rows[0][0])
	_, rows = catalogRun(t, s, beekeeperCreateScriptSQL, "t", "public")
	require.Equal(t, "CREATE TAG TABLE sys.t (\n  name VARCHAR(40) PRIMARY KEY,\n  time DATETIME BASETIME,\n  value DOUBLE SUMMARIZED\n);\n", rows[0][0])
	_, rows = catalogRun(t, s, beekeeperCreateScriptSQL, "nothing", "sys")
	require.Empty(t, rows)
	q := strings.Replace(beekeeperCreateScriptSQL, "c.relname = $1", "c.relname = c.x", 1)
	require.Nil(t, matchBeekeeper(tokenize(q), joinTokens(tokenize(q))))
}

func TestMachTypeName(t *testing.T) {
	require.Equal(t, "CHAR(3)", machTypeName(columnInfo{typ: 45, length: 3}))
	require.Equal(t, "BINARY(8)", machTypeName(columnInfo{typ: 97, length: 8}))
	require.Equal(t, "IPV4", machTypeName(columnInfo{typ: 32}))
	require.Equal(t, `"a b"`, quoteMachIdent("a b"))
	require.Equal(t, "Ab_1", quoteMachIdent("Ab_1"))
}

func TestParseRelationName(t *testing.T) {
	for _, tc := range []struct {
		in, schema, name string
		ok               bool
	}{
		{`"sys"."example"`, "sys", "example", true},
		{`Sys.Example`, "sys", "example", true},
		{`"My ""T"""`, "", `My "T"`, true},
		{`example`, "", "example", true},
		{`a.b.c`, "", "", false},
		{`"open`, "", "", false},
		{`a.`, "", "", false},
		{`.a`, "", "", false},
		{`"a"b`, "", "", false},
		{``, "", "", false},
	} {
		schema, name, ok := parseRelationName(tc.in)
		require.Equal(t, tc.ok, ok, tc.in)
		require.Equal(t, tc.schema, schema, tc.in)
		require.Equal(t, tc.name, name, tc.in)
	}
}

func TestBeekeeperGenericCatalog(t *testing.T) {
	s := indexSession()
	// pg_database with a boolean parameter sent as text.
	names, rows := vcatQuery(t, s, "SELECT datname FROM pg_database WHERE datistemplate = $1 ORDER BY datname", "false")
	require.Equal(t, [][]any{{"machbase"}}, rows)
	_, rows = vcatQuery(t, s, "SELECT datname FROM pg_database WHERE $1 = datistemplate", "true")
	require.Empty(t, rows)
	require.Equal(t, []string{"datname"}, names)

	names, rows = catalogRun(t, s, "SELECT schema_name FROM information_schema.schemata ORDER BY schema_name")
	require.Equal(t, []any{"bob", "information_schema", "pg_catalog", "sys"}, vcatColumn(t, names, rows, "schema_name"))
	names, rows = catalogRun(t, s, "SELECT schema_name, schema_owner FROM information_schema.schemata WHERE schema_name = 'bob'")
	require.Equal(t, [][]any{{"bob", "bob"}}, rows)
	require.Equal(t, []string{"schema_name", "schema_owner"}, names)

	names, rows = vcatQuery(t, s, "select tableowner from pg_catalog.pg_tables where tablename = $1 and schemaname = $2", "vol", "bob")
	require.Equal(t, [][]any{{"bob"}}, rows)
	_, rows = vcatQuery(t, s, "select tablename, hasindexes from pg_tables where schemaname = 'sys' order by tablename")
	require.Equal(t, [][]any{{"lg", true}, {"other", false}, {"t", false}, {"tx", true}}, rows)
	require.Equal(t, []string{"tableowner"}, names)

	// regclass literals of user tables resolve to the table oid.
	_, rows = vcatQuery(t, s, `SELECT relname FROM pg_class WHERE oid = '"bob"."vol"'::regclass`)
	require.Equal(t, [][]any{{"vol"}}, rows)
	_, rows = vcatQuery(t, s, `SELECT relname FROM pg_class WHERE oid = 'tx'::regclass`)
	require.Equal(t, [][]any{{"tx"}}, rows)
	_, rows = vcatQuery(t, s, `SELECT relname FROM pg_class WHERE oid = 'nothing'::regclass`)
	require.Empty(t, rows)
}

func TestPgCancelBackend(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var canceled atomic.Value
	ts := startTestServer(t, func(c *Config) {
		orig := c.Connector
		c.Connector = func(ctx context.Context, user, password string) (DBConn, error) {
			db, err := orig(ctx, user, password)
			if err != nil {
				return nil, err
			}
			f := db.(*fakeDB)
			f.sid = 42
			f.exec = func(sql string) (Result, error) {
				switch {
				case sql == "select slow":
					close(entered)
					<-release
					return nil, &DBError{Code: machbaseQueryCanceledCode, Message: "Query is canceled."}
				case strings.HasPrefix(sql, "ALTER SYSTEM CANCEL SESSION"):
					canceled.Store(sql)
					close(release)
					return &fakeResult{kind: "other"}, nil
				}
				return defaultExec(sql)
			}
			return f, nil
		}
	})
	conn := ts.mustConnect(t)
	other := ts.mustConnect(t)
	one := func(sql string) (string, string) {
		t.Helper()
		rs, err := execSimple(other, sql)
		require.NoError(t, err, sql)
		require.Len(t, rs[0].Rows, 1, sql)
		return rs[0].FieldDescriptions[0].Name, string(rs[0].Rows[0][0])
	}
	name, v := one("SELECT pg_cancel_backend(12345);")
	require.Equal(t, "pg_cancel_backend", name)
	require.Equal(t, "f", v)
	// Only the same user or SYS may cancel.
	require.False(t, ts.srv.cancelBackend(conn.PID(), &session{dbUser: "BOB"}))

	errc := make(chan error, 1)
	go func() {
		_, err := execSimple(conn, "select slow")
		errc <- err
	}()
	<-entered
	_, v = one("select pg_catalog.pg_cancel_backend(" + strconv.FormatUint(uint64(conn.PID()), 10) + ") as c")
	require.Equal(t, "t", v)
	select {
	case err := <-errc:
		require.Equal(t, codeQueryCanceled, pgErrCode(err))
	case <-time.After(5 * time.Second):
		t.Fatal("query was not canceled")
	}
	require.Equal(t, "ALTER SYSTEM CANCEL SESSION 42", canceled.Load())

	// The statement is described without running the cancel.
	rs := other.ExecParams(testCtx(t), "SELECT pg_cancel_backend(1)", nil, nil, nil, nil).Read()
	require.NoError(t, rs.Err)
	require.Equal(t, "f", string(rs.Rows[0][0]))
	_, err := execSimple(other, "select pg_cancel_backend(99999999999)")
	require.Error(t, err)
}
