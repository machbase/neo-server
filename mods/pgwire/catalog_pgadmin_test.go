package pgwire

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// pgAdminSQL reads a query captured from pgAdmin 4 9.19 and replaces the
// placeholders {tid}, {idx}, {schema}, {rel} and {nsp}.
func pgAdminSQL(t *testing.T, name string, repl ...string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/pgadmin/" + name + ".sql")
	require.NoError(t, err)
	// Git may check out fixtures with CRLF (Windows); tests replace "...\n" fragments.
	sql := strings.ReplaceAll(string(b), "\r\n", "\n")
	// The first matching pair wins, so repl overrides the defaults.
	r := strings.NewReplacer(append(repl, "{tid}", "31", "{idx}", "32", "{schema}", "1073741825",
		"{rel}", "tx", "{nsp}", "sys")...)
	return strings.TrimSpace(r.Replace(sql))
}

func TestPgAdminConnectionQueries(t *testing.T) {
	s := indexSession()
	s.user = "sys"
	for _, name := range []string{"current_database", "current_database_oid"} {
		names, rows := catalogRun(t, s, pgAdminSQL(t, name))
		require.Equal(t, []string{"did", "datname", "datallowconn", "serverencoding", "cancreate", "datistemplate"}, names)
		require.Equal(t, [][]any{{databaseOid, "machbase", true, encodingUTF8, false, false}}, rows, name)
	}
	names, rows := catalogRun(t, s, pgAdminSQL(t, "privileges"))
	require.Equal(t, []string{"id", "name", "is_superuser", "can_create_role", "can_create_db", "can_signal_backend"}, names)
	require.Equal(t, "sys", rows[0][1])
	require.Equal(t, true, rows[0][2])
	_, rows = catalogRun(t, s, pgAdminSQL(t, "recovery"))
	require.Equal(t, [][]any{{false, false}}, rows)
	_, rows = catalogRun(t, s, pgAdminSQL(t, "replication"))
	require.Equal(t, [][]any{{nil}}, rows)

	names, rows = catalogRun(t, s, pgAdminSQL(t, "databases"))
	require.Equal(t, []any{"machbase"}, vcatColumn(t, names, rows, "name"))
	names, rows = catalogRun(t, s, pgAdminSQL(t, "database_props"))
	require.Equal(t, []any{"machbase"}, vcatColumn(t, names, rows, "name"))
	require.Equal(t, []any{"sys"}, vcatColumn(t, names, rows, "datowner"))
	_, rows = catalogRun(t, s, strings.Replace(pgAdminSQL(t, "database_props"), "1073741823", "1", 1))
	require.Empty(t, rows)

	names, rows = catalogRun(t, s, pgAdminSQL(t, "roles"))
	require.Equal(t, []any{"bob", "sys"}, vcatColumn(t, names, rows, "rolname"))
	require.Equal(t, []any{false, true}, vcatColumn(t, names, rows, "rolsuper"))
}

func TestPgAdminSchemasAndTables(t *testing.T) {
	s := indexSession()
	names, rows := catalogRun(t, s, pgAdminSQL(t, "schemas"))
	require.Equal(t, []any{"bob", "sys"}, vcatColumn(t, names, rows, "name"))
	require.Equal(t, []any{false, true}, vcatColumn(t, names, rows, "can_create"))
	names, rows = catalogRun(t, s, pgAdminSQL(t, "schema_props"))
	require.Equal(t, []any{"sys"}, vcatColumn(t, names, rows, "name"))
	require.Equal(t, []any{int32(3)}, vcatColumn(t, names, rows, "nsptyp"))
	names, rows = catalogRun(t, s, pgAdminSQL(t, "is_catalog"))
	require.Equal(t, []any{false}, vcatColumn(t, names, rows, "is_catalog"))

	names, rows = catalogRun(t, s, pgAdminSQL(t, "tables"))
	require.Equal(t, []any{"lg", "other", "t", "tx"}, vcatColumn(t, names, rows, "name"))
	_, rows = catalogRun(t, s, pgAdminSQL(t, "tables", "{schema}", "1073741826"))
	require.Len(t, rows, 2)
	names, rows = catalogRun(t, s, pgAdminSQL(t, "table_props"))
	require.Equal(t, []any{"tx"}, vcatColumn(t, names, rows, "name"))
	require.Equal(t, []any{"sys"}, vcatColumn(t, names, rows, "schema"))
	require.Equal(t, []any{"Machbase transaction table"}, vcatColumn(t, names, rows, "description"))
	_, rows = catalogRun(t, s, pgAdminSQL(t, "table_props", "{tid}", "99"))
	require.Empty(t, rows)
}

func TestPgAdminColumns(t *testing.T) {
	s := indexSession()
	names, rows := catalogRun(t, s, pgAdminSQL(t, "columns"))
	require.Equal(t, []any{"id", "a", "b"}, vcatColumn(t, names, rows, "name"))
	require.Equal(t, []any{"bigint", "integer", "character varying(20)"}, vcatColumn(t, names, rows, "cltype"))
	require.Equal(t, []any{true, true, false}, vcatColumn(t, names, rows, "attnotnull"))
	for _, name := range []string{"column_nodes", "column_nodes_by_name"} {
		names, rows = catalogRun(t, s, pgAdminSQL(t, name))
		require.Equal(t, []any{"id", "a", "b"}, vcatColumn(t, names, rows, "name"), name)
		require.Equal(t, []any{true, true, false}, vcatColumn(t, names, rows, "not_null"), name)
	}
	// Columns of a missing table, by oid or by name.
	_, rows = catalogRun(t, s, pgAdminSQL(t, "column_nodes", "{tid}", "99"))
	require.Empty(t, rows)
	_, rows = catalogRun(t, s, pgAdminSQL(t, "column_nodes_by_name", "{rel}", "nothing"))
	require.Empty(t, rows)

	// The primary key of the table edited by View/Edit Data.
	names, rows = catalogRun(t, s, pgAdminSQL(t, "view_data_pk"))
	require.Equal(t, []string{"attname", "attnum", "typname"}, names)
	require.Equal(t, [][]any{{"id", int16(1), "int8"}}, rows)
	_, rows = catalogRun(t, s, pgAdminSQL(t, "view_data_pk", "{rel}", "vol", "{nsp}", "bob"))
	require.Equal(t, [][]any{{"k", int16(1), "varchar"}}, rows)
	_, rows = catalogRun(t, s, pgAdminSQL(t, "view_data_pk", "{rel}", "lg"))
	require.Empty(t, rows)
}

func TestPgAdminIndexes(t *testing.T) {
	s := indexSession()
	names, rows := catalogRun(t, s, pgAdminSQL(t, "pk_nodes"))
	require.Equal(t, [][]any{{uint32(32), "tx_pk", nil}}, rows, names)
	_, rows = catalogRun(t, s, pgAdminSQL(t, "unique_nodes"))
	require.Equal(t, "tx_u", rows[0][1])
	names, rows = catalogRun(t, s, pgAdminSQL(t, "pk_props"))
	require.Equal(t, []any{"tx_pk"}, vcatColumn(t, names, rows, "name"))
	require.Equal(t, []any{int32(1)}, vcatColumn(t, names, rows, "col_count"))
	names, rows = catalogRun(t, s, pgAdminSQL(t, "unique_props"))
	require.Equal(t, []any{int32(2)}, vcatColumn(t, names, rows, "col_count"))
	_, rows = catalogRun(t, s, pgAdminSQL(t, "exclusion_props"))
	require.Empty(t, rows)

	// Plain indexes of the log table LG: the constraints are not listed.
	_, rows = catalogRun(t, s, pgAdminSQL(t, "index_nodes"))
	require.Empty(t, rows)
	names, rows = catalogRun(t, s, pgAdminSQL(t, "index_nodes", "{tid}", "35"))
	require.Equal(t, []any{"lg_idx", "lg_kw"}, vcatColumn(t, names, rows, "name"))
	names, rows = catalogRun(t, s, pgAdminSQL(t, "index_props", "{tid}", "35", "{idx}", "40"))
	require.Equal(t, []any{"lg_idx"}, vcatColumn(t, names, rows, "name"))
	require.Equal(t, []any{false}, vcatColumn(t, names, rows, "indisunique"))

	// Key columns, in the order of the dummy column.
	_, rows = catalogRun(t, s, pgAdminSQL(t, "index_columns"))
	require.Equal(t, [][]any{{"id", int32(0)}}, rows)
	q := "SELECT * FROM (SELECT pg_catalog.pg_get_indexdef(34 , 2 , true) AS column, 1 AS dummy UNION " +
		"SELECT pg_catalog.pg_get_indexdef(34 , 1 , true) AS column, 0 AS dummy) tmp ORDER BY dummy"
	_, rows = catalogRun(t, s, q)
	require.Equal(t, [][]any{{"b", int32(0)}, {"a", int32(1)}}, rows)
	require.Nil(t, pgAdminIndexColumns("select * from ( select 1 ) tmp order by dummy"))

	names, rows = catalogRun(t, s, pgAdminSQL(t, "index_keys", "{idx}", "34"))
	require.Equal(t, []any{"b", "a"}, vcatColumn(t, names, rows, "attdef"))
	require.Equal(t, []any{int16(1), int16(2)}, vcatColumn(t, names, rows, "attnum"))
	toks := tokenize(strings.Replace(pgAdminSQL(t, "index_keys"), "i.indexrelid = 32::OID", "true", 1))
	require.Nil(t, matchPgAdmin(toks, joinTokens(toks)))
}

func TestPgAdminTypeNames(t *testing.T) {
	s := indexSession()
	sql := pgAdminSQL(t, "type_names")
	for _, param := range []any{[]any{int64(23), int64(1043), int64(7)}, []int32{23, 1043, 7}, "{23,1043,7}"} {
		names, rows := catalogRun(t, s, sql, param)
		require.Equal(t, []string{"oid", "typname"}, names)
		// Unknown types are left out.
		require.Equal(t, [][]any{{uint32(23), "integer"}, {uint32(1043), "character varying"}}, rows)
	}
	_, rows := catalogRun(t, s, sql, nil)
	require.Empty(t, rows)
}

func TestPgAdminConnectionScript(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	rs, err := execSimple(conn, "SET DateStyle=ISO; SET client_min_messages=notice;"+
		" SELECT set_config('bytea_output','hex',false) FROM pg_show_all_settings() WHERE name = 'bytea_output';"+
		" SET client_encoding='utf-8';")
	require.NoError(t, err)
	require.Len(t, rs, 4)
	require.Equal(t, "hex", string(rs[2].Rows[0][0]))
	require.Empty(t, ts.lastDB().history())

	rs, err = execSimple(conn, "select pg_catalog.set_config('application_name', 'pgAdmin', false) as app")
	require.NoError(t, err)
	require.Equal(t, "app", string(rs[0].FieldDescriptions[0].Name))
	rs, err = execSimple(conn, "show application_name")
	require.NoError(t, err)
	require.Equal(t, "pgAdmin", string(rs[0].Rows[0][0]))

	for _, tc := range []struct{ sql, code string }{
		{"select set_config('application_name', 'x', true)", codeFeatureNotSupported},
		{"select set_config('bytea_output', 'escape', false)", codeFeatureNotSupported},
		{"set client_min_messages = verbose", codeInvalidParameterValue},
		// A batch mixing an engine statement is rejected without running.
		{"set datestyle = iso; select * from t", codeFeatureNotSupported},
		{"select current_database(); select * from t", codeFeatureNotSupported},
	} {
		_, err := execSimple(conn, tc.sql)
		require.Equal(t, tc.code, pgErrCode(err), tc.sql)
	}
	require.Empty(t, ts.lastDB().history())
	// Not a set_config call answered by the listener.
	_, err = execSimple(conn, "select set_config('a', 'b', false) from pg_show_all_settings() where name = 'c'")
	require.Error(t, err)

	// client_min_messages filters notices.
	var notices []string
	cfg := ts.connConfig(t)
	cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) { notices = append(notices, n.Message) }
	nc, err := pgconn.ConnectConfig(testCtx(t), cfg)
	require.NoError(t, err)
	defer nc.Close(context.Background())
	_, err = execSimple(nc, "commit")
	require.NoError(t, err)
	require.Len(t, notices, 1)
	_, err = execSimple(nc, "set client_min_messages to error; commit; reset client_min_messages")
	require.NoError(t, err)
	require.Len(t, notices, 1)
	rs, err = execSimple(nc, "show client_min_messages")
	require.NoError(t, err)
	require.Equal(t, "notice", string(rs[0].Rows[0][0]))
}

func TestParseInsertReturning(t *testing.T) {
	parse := func(sql string) *insertReturning {
		return parseInsertReturning(sql, tokenize(sql))
	}
	ir := parse("INSERT INTO sys.txt (id,label,score) VALUES ($1::integer,$2::character varying,$3::double precision) returning id;")
	require.NotNil(t, ir)
	require.Equal(t, "INSERT INTO sys.txt (id,label,score) VALUES ($1::integer,$2::character varying,$3::double precision)", ir.sql)
	require.Equal(t, []Column{{Name: "id", OID: oidInt4}}, ir.cols)
	require.False(t, ir.literal())

	ir = parse(`insert into t ("Id", n, f, b, s, z) values (-3, 2.5, 'x', true, 'y'::varchar, null) returning "Id", f, n, b, s, z`)
	require.NotNil(t, ir)
	require.True(t, ir.literal())
	require.Equal(t, []uint32{oidInt8, oidText, oidFloat8, oidBool, oidVarchar, oidText}, []uint32{
		ir.cols[0].OID, ir.cols[1].OID, ir.cols[2].OID, ir.cols[3].OID, ir.cols[4].OID, ir.cols[5].OID})
	require.Equal(t, [][]any{{int64(-3), "x", 2.5, true, "y", nil}}, drain(t, ir.result(nil, 1)))
	require.Empty(t, drain(t, ir.result(nil, 0)))

	ir = parse("insert into t (a, b) values ($2, $1) returning b")
	ir.resolve([]uint32{oidInt8})
	require.Equal(t, oidInt8, ir.cols[0].OID)
	require.Equal(t, [][]any{{int64(9)}}, drain(t, ir.result([]any{int64(9), "s"}, 1)))
	ir = parse("insert into t (a, b) values ($2, $1) returning a")
	ir.resolve([]uint32{oidInt8})
	require.Equal(t, oidText, ir.cols[0].OID)

	for _, sql := range []string{
		"insert into t (a) values (1)",
		"insert into t values (1) returning a",
		"insert into t (a) values (1), (2) returning a",
		"insert into t (a) values (now()) returning a",
		"insert into t (a) values (1 + 2) returning a",
		"insert into t (a, b) values (1) returning a",
		"insert into t (a) values (1) returning b",
		"insert into t (a) values (1) returning *",
		"insert into t (a) values (1) returning a,",
		"insert into t (a) select 1 returning a",
		"insert into t (a) values ($x) returning a",
		"insert into t (a) values ((1)) returning a",
		"insert into 't' (a) values (1) returning a",
		"insert into t (a, 1) values (1, 2) returning a",
		"update t set a = 1 returning a",
	} {
		require.Nil(t, parse(sql), sql)
	}
}

func TestInsertReturning(t *testing.T) {
	ts := startExecServer(t, func(sql string) (Result, error) {
		if strings.HasPrefix(sql, "INSERT INTO t ") {
			return &fakeResult{kind: "insert", affected: 1}, nil
		}
		return defaultExec(sql)
	})
	conn := ts.mustConnect(t)

	// Extended protocol, as pgAdmin saves a new row.
	rr := conn.ExecParams(testCtx(t), "INSERT INTO t (id, label) VALUES ($1::integer, $2::character varying) returning id;",
		[][]byte{[]byte("5"), []byte("five")}, nil, nil, nil).Read()
	require.NoError(t, rr.Err)
	require.Equal(t, "INSERT 0 1", rr.CommandTag.String())
	require.Equal(t, "id", string(rr.FieldDescriptions[0].Name))
	require.Equal(t, oidInt4, rr.FieldDescriptions[0].DataTypeOID)
	require.Equal(t, [][][]byte{{[]byte("5")}}, rr.Rows)
	require.Contains(t, ts.lastDB().prepares, "INSERT INTO t (id, label) VALUES (?, ?)")

	// Simple protocol with literals.
	rs, err := execSimple(conn, "INSERT INTO t (id, label) VALUES (6, 'six') RETURNING label, id")
	require.NoError(t, err)
	require.Equal(t, "INSERT 0 1", rs[0].CommandTag.String())
	require.Equal(t, [][][]byte{{[]byte("six"), []byte("6")}}, rs[0].Rows)
	require.Equal(t, "INSERT INTO t (id, label) VALUES (6, 'six')", ts.lastDB().history()[len(ts.lastDB().history())-1])

	// Unsupported RETURNING forms are passed to Machbase.
	rs, err = execSimple(conn, "INSERT INTO t (id) VALUES (7) RETURNING id + 1")
	require.NoError(t, err)
	require.Empty(t, rs[0].FieldDescriptions)
	require.Equal(t, "INSERT INTO t (id) VALUES (7) RETURNING id + 1", ts.lastDB().history()[len(ts.lastDB().history())-1])

	// A failing INSERT inside a transaction block.
	_, err = execSimple(conn, "begin")
	require.NoError(t, err)
	_, err = execSimple(conn, "INSERT INTO x (id) VALUES (8) RETURNING id")
	require.Error(t, err)
	_, err = execSimple(conn, "rollback")
	require.NoError(t, err)
}

func TestPgAdminFilters(t *testing.T) {
	s := indexSession()
	s.user = "sys"
	dbs := pgAdminSQL(t, "databases")
	for filter, n := range map[string]int{
		"db.datname IN ('machbase')": 1, "db.datname IN ('other')": 0,
		"db.oid = 1073741823": 1, "db.oid = 5": 0,
	} {
		_, rows := catalogRun(t, s, strings.Replace(dbs, "db.oid > 16383::OID OR db.datname IN ('postgres', 'edb')", filter, 1))
		require.Len(t, rows, n, filter)
	}
	_, rows := catalogRun(t, s, strings.Replace(pgAdminSQL(t, "database_props"), "db.oid = 1073741823::OID", "db.datname = 'nothing'", 1))
	require.Empty(t, rows)

	names, rows := catalogRun(t, s, strings.Replace(pgAdminSQL(t, "schemas"), "WHERE\n", "WHERE nsp.nspname IN ('bob') AND\n", 1))
	require.Equal(t, []any{"bob"}, vcatColumn(t, names, rows, "name"))
	_, rows = catalogRun(t, s, pgAdminSQL(t, "schema_props", "{schema}", "5"))
	require.Empty(t, rows)

	names, rows = catalogRun(t, s, strings.Replace(pgAdminSQL(t, "roles"), "ORDER BY", "WHERE r.oid = 16386 ORDER BY", 1))
	require.Equal(t, []any{"bob"}, vcatColumn(t, names, rows, "rolname"))

	names, rows = catalogRun(t, s, strings.Replace(pgAdminSQL(t, "column_nodes"), "att.attrelid = 31::oid", "att.attrelid = 31::oid AND att.attnum = 2", 1))
	require.Equal(t, []any{"a"}, vcatColumn(t, names, rows, "name"))
	_, rows = catalogRun(t, s, pgAdminSQL(t, "index_props", "{tid}", "99"))
	require.Empty(t, rows)
	_, rows = catalogRun(t, s, pgAdminSQL(t, "view_data_pk", "{rel}", "nothing"))
	require.Empty(t, rows)

	// The whole statement in parentheses, as pgAdmin sends some queries.
	_, rows = catalogRun(t, s, "("+pgAdminSQL(t, "current_database")+")")
	require.Len(t, rows, 1)
	for sql, ok := range map[string]bool{"( select 1 )": true, "( select 1 ) union ( select 2 )": false,
		"select 1": false, "( select ( 1 )": false, "(": false} {
		_, got := unwrapParens(tokenize(sql))
		require.Equal(t, ok, got, sql)
	}

	// Templates without the expected filter are not answered.
	for _, name := range []string{"pk_nodes", "column_nodes", "view_data_pk", "tables"} {
		sql := pgAdminSQL(t, name)
		toks := tokenize(sql[:strings.LastIndex(sql, "WHERE")])
		require.Nil(t, matchPgAdmin(toks, joinTokens(toks)), name)
	}
	require.Equal(t, "text", pgTypeName(7))
	require.Equal(t, "", whereClause("select 1"))
}

// TestPgAdminEngineFailure runs every pgAdmin query while Machbase fails.
func TestPgAdminEngineFailure(t *testing.T) {
	s := vcatSession()
	s.db = &fakeDB{alive: true, exec: func(sql string) (Result, error) {
		return nil, &DBError{Code: 9999, Message: "metadata failure"}
	}}
	entries, err := os.ReadDir("testdata/pgadmin")
	require.NoError(t, err)
	failed := 0
	for _, e := range entries {
		name := strings.TrimSuffix(e.Name(), ".sql")
		cq := matchCatalog(tokenize(pgAdminSQL(t, name)))
		require.NotNil(t, cq, name)
		var params []any
		if name == "type_names" {
			params = []any{"{23}"}
		}
		res, perr := cq.run(s, params)
		if perr != nil {
			failed++
			continue
		}
		drain(t, res)
	}
	require.Greater(t, failed, 10)
}

func TestInsertReturningEdges(t *testing.T) {
	for _, sql := range []string{
		"insert into t a values (1) returning a",
		"insert into t (a) values (, 1) returning a",
		"insert into t (a) values ($0) returning a",
		"insert into t (a) values ('x'::text || 'y') returning a",
	} {
		require.Nil(t, parseInsertReturning(sql, tokenize(sql)), sql)
	}
	sql := "insert into t (a) values ($1::int[]) returning a"
	require.NotNil(t, parseInsertReturning(sql, tokenize(sql)))
	exprs, end := splitValues(tokenize("( 1"), 1, 2)
	require.Nil(t, exprs)
	require.Equal(t, -1, end)
}
