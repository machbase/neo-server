package pgwire

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/machbase/neo-client/v2/api"
	"github.com/stretchr/testify/require"
)

// reflectQuery is a catalog query captured from SQLAlchemy 2.0.59 with
// psycopg 3 while running pandas.read_sql_table("pa_lookup", engine).
type reflectQuery struct {
	SQL    string   `json:"sql"`
	Params []string `json:"params"`
}

func TestCatalogReflection(t *testing.T) {
	data, err := os.ReadFile("testdata/sqlalchemy_reflect.json")
	require.NoError(t, err)
	var queries []reflectQuery
	require.NoError(t, json.Unmarshal(data, &queries))
	require.Len(t, queries, 12)

	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	ctx := testCtx(t)
	run := func(q reflectQuery) [][]string {
		args := make([][]byte, len(q.Params))
		for i, p := range q.Params {
			if p == "pa_lookup" {
				p = "t"
			}
			args[i] = []byte(p)
		}
		res := conn.ExecParams(ctx, q.SQL, args, nil, nil, nil).Read()
		require.NoError(t, res.Err, q.SQL)
		ret := make([][]string, len(res.Rows))
		for i, row := range res.Rows {
			for _, v := range row {
				if v == nil {
					ret[i] = append(ret[i], "<null>")
				} else {
					ret[i] = append(ret[i], string(v))
				}
			}
		}
		return ret
	}

	// has_table, get_table_names, get_view_names
	require.Equal(t, [][]string{{"t"}}, run(queries[0]))
	require.Equal(t, [][]string{{"other"}, {"t"}}, run(queries[1]))
	require.Empty(t, run(queries[2]), "Machbase has no views")
	// columns: internal columns are hidden
	require.Equal(t, [][]string{
		{"name", "character varying(40)", "<null>", "t", "t", "<null>", "", "<null>", "<null>"},
		{"time", "timestamp with time zone", "<null>", "t", "t", "<null>", "", "<null>", "<null>"},
		{"value", "double precision", "<null>", "t", "t", "<null>", "", "<null>", "<null>"},
	}, run(queries[3]))
	// domains, enums
	require.Empty(t, run(queries[4]))
	require.Empty(t, run(queries[5]))
	// table oids
	require.Equal(t, [][]string{{"21", "t"}}, run(queries[6]))
	// pk constraint, then foreign keys (one NULL row per table)
	require.Empty(t, run(queries[7]))
	require.Equal(t, [][]string{{"t", "<null>", "<null>", "<null>", "<null>"}}, run(queries[8]))
	// indexes, comment, check constraints
	require.Empty(t, run(queries[9]))
	require.Equal(t, [][]string{{"t", "<null>"}}, run(queries[10]))
	require.Equal(t, [][]string{{"t", "<null>", "<null>", "<null>"}}, run(queries[11]))

	for _, q := range queries {
		require.NotNil(t, matchCatalog(tokenize(q.SQL)), q.SQL)
	}
	// An unknown relname placeholder shape is not intercepted.
	broken := strings.Replace(queries[3].SQL, "relname IN ($18::VARCHAR)", "relname IN ($x)", 1)
	require.NotEqual(t, queries[3].SQL, broken)
	require.Nil(t, matchCatalog(tokenize(broken)))
}

func TestFormatType(t *testing.T) {
	tests := []struct {
		typ                      api.ColumnType
		length, precision, scale int64
		want                     string
	}{
		{api.ColumnTypeShort, 2, 0, 0, "smallint"},
		{api.ColumnTypeUShort, 2, 0, 0, "integer"},
		{api.ColumnTypeInteger, 4, 0, 0, "integer"},
		{api.ColumnTypeUInteger, 4, 0, 0, "bigint"},
		{api.ColumnTypeLong, 8, 0, 0, "bigint"},
		{api.ColumnTypeULong, 8, 0, 0, "numeric"},
		{api.ColumnTypeFloat, 4, 0, 0, "real"},
		{api.ColumnTypeDouble, 8, 0, 0, "double precision"},
		{api.ColumnTypeVarchar, 40, 40, 0, "character varying(40)"},
		{api.ColumnTypeText, 67108864, 0, 0, "text"},
		{api.ColumnTypeDatetime, 8, 0, 0, "timestamp with time zone"},
		{api.ColumnTypeIPv4, 5, 0, 0, "inet"},
		{api.ColumnTypeIPv6, 17, 0, 0, "inet"},
		{api.ColumnTypeJSON, 32767, 0, 0, "json"},
		{api.ColumnTypeBinary, 67108864, 0, 0, "bytea"},
		{api.ColumnTypeDecimal, 16, 10, 2, "numeric(10,2)"},
		{api.ColumnTypeDoubleArray, 0, 0, 0, "double precision[]"},
	}
	for _, tt := range tests {
		require.Equal(t, tt.want, formatType(tt.typ, tt.length, tt.precision, tt.scale), tt.typ.String())
	}
}

func TestMetadataFilters(t *testing.T) {
	for _, c := range []struct {
		pattern, s string
		want       bool
	}{
		{"%", "", true},
		{"pg%", "pgmeta", true},
		{"pg_meta", "pgxmeta", true},
		{"pg\\_meta", "pgxmeta", false},
		{"pg\\_meta", "pg_meta", true},
		{"a.b", "axb", false},
		{"tag", "TAG", false},
	} {
		require.Equal(t, c.want, likeMatch(c.pattern, c.s), "%q LIKE %q", c.s, c.pattern)
	}

	toks := tokenize("SELECT 1 FROM t WHERE n.nspname LIKE $2 AND c.relname = 'abc' AND x IN ('r', 'v', 'p') AND y = 3")
	f, ok := filterAfter(toks, "n . nspname like", matchLike)
	require.True(t, ok)
	require.Equal(t, nameFilter{set: true, param: 1, mode: matchLike}, f)
	require.True(t, f.match(&session{}, []any{nil, "pub%"}, "public"))
	require.False(t, f.match(&session{}, []any{nil, nil}, "public"))
	require.False(t, f.match(&session{}, []any{"x"}, "public"))

	f, ok = filterAfter(toks, "c . relname =", matchEqual)
	require.True(t, ok)
	require.True(t, f.match(&session{}, nil, "abc"))
	require.False(t, f.match(&session{}, nil, "abcd"))

	f, ok = filterAfter(toks, "missing", matchEqual)
	require.True(t, ok)
	require.False(t, f.set)
	require.True(t, f.match(&session{}, nil, "anything"))

	_, ok = filterAfter(toks, "y =", matchEqual)
	require.False(t, ok)

	f = nameFilter{set: true, param: -1, lit: "^(a.*)$", mode: matchRegex}
	require.True(t, f.match(&session{}, nil, "abc"))
	require.False(t, f.match(&session{}, nil, "bc"))
	f.lit = "("
	require.False(t, f.match(&session{}, nil, "("))

	kinds, ok := stringList(toks, "x in (")
	require.True(t, ok)
	require.Equal(t, map[string]bool{"r": true, "v": true, "p": true}, kinds)
	_, ok = stringList(toks, "missing (")
	require.False(t, ok)
	_, ok = stringList(tokenize("x IN ('r', y)"), "x in (")
	require.False(t, ok)
}

func TestMetadataFallback(t *testing.T) {
	// Recognized shapes with an unsupported filter fall back to the generic
	// catalog answer.
	for _, q := range []string{
		"SELECT setting FROM pg_catalog.pg_settings WHERE name = upper('x')",
		"SELECT a.attname FROM pg_catalog.pg_attribute a WHERE a.attrelid = c.oid AND a.attnum > 0 ",
	} {
		toks := tokenize(q)
		require.Nil(t, matchMetadata(toks, joinTokens(toks)), q)
	}
}

func TestAsyncpgIntrospection(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	ctx := context.Background()

	// The jit query must not fail: asyncpg may run it in a transaction block.
	_, err := execSimple(conn, "begin")
	require.NoError(t, err)
	jit, err := execSimple(conn, "SELECT current_setting('jit') AS cur, set_config('jit', 'off', false) AS new")
	require.NoError(t, err)
	require.Equal(t, [][]byte{[]byte("off"), []byte("off")}, jit[0].Rows[0])
	_, err = execSimple(conn, "commit")
	require.NoError(t, err)

	// The query captured from asyncpg 0.32 asks for the unspecified type.
	b, err := os.ReadFile("testdata/meta/asyncpg_types.sql")
	require.NoError(t, err)
	sd, err := conn.Prepare(ctx, "intro", string(b), nil)
	require.NoError(t, err)
	require.Equal(t, []uint32{oidOIDArray}, sd.ParamOIDs)
	require.Equal(t, oidChar, sd.Fields[3].DataTypeOID)

	m := pgtype.NewMap()
	for _, tc := range []struct {
		oids []uint32
		rows int
	}{{[]uint32{0, 25}, 1}, {[]uint32{1009}, 0}} {
		arg, err := m.Encode(oidOIDArray, pgtype.BinaryFormatCode, tc.oids, nil)
		require.NoError(t, err)
		res := conn.ExecPrepared(ctx, "intro", [][]byte{arg}, []int16{pgtype.BinaryFormatCode},
			[]int16{pgtype.BinaryFormatCode}).Read()
		require.NoError(t, res.Err)
		require.Len(t, res.Rows, tc.rows)
		if tc.rows == 1 {
			row := res.Rows[0]
			require.Equal(t, []byte{0, 0, 0, 0}, row[0])
			require.Equal(t, "d", string(row[3]))
			require.Equal(t, []byte{0, 0, 0, 25}, row[4])
			require.Nil(t, row[5])
			require.Equal(t, "text", string(row[11]))
		}
	}

	// copy_from_query() inlines its arguments as literals.
	sd, err = conn.Prepare(ctx, "mogrify", `SELECT quote_literal($1::"pg_catalog"."int4"::text), `+
		`quote_literal($2::"pg_catalog"."unspecified"::text), quote_literal($3::"pg_catalog"."text"::text)`, nil)
	require.NoError(t, err)
	require.Equal(t, []uint32{oidInt4, oidText, oidText}, sd.ParamOIDs)
	res := conn.ExecPrepared(ctx, "mogrify", [][]byte{[]byte("7"), []byte("it's"), nil}, nil, nil).Read()
	require.NoError(t, res.Err)
	require.Equal(t, [][]byte{[]byte("'7'"), []byte("'it''s'"), nil}, res.Rows[0])
	for _, q := range []string{
		`SELECT quote_literal($2::"pg_catalog"."int4"::text)`,
		`SELECT quote_literal($1::"pg_catalog"."int4"::text) x`,
		`SELECT quote_literal($1::"pg_catalog"."int4"::text) quote_literal($2::"pg_catalog"."int4"::text)`,
		`SELECT quote_literal($1::pg_catalog."int4"::text)`,
	} {
		toks := tokenize(q)
		require.Nil(t, matchAsyncpgMogrify(toks), q)
	}
}

func TestInformationSchema(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	query := func(sql string, args ...[]byte) [][]string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res := conn.ExecParams(ctx, sql, args, nil, nil, nil).Read()
		require.NoError(t, res.Err, sql)
		var out [][]string
		for _, r := range res.Rows {
			var row []string
			for _, v := range r {
				row = append(row, string(v))
			}
			out = append(out, row)
		}
		return out
	}
	// Grafana query builder: table list with a search_path subquery.
	grafanaTables := `select quote_ident(table_name) as "table" from information_schema.tables
	where quote_ident(table_schema) not in ('information_schema', 'pg_catalog', '_timescaledb_cache')
	and table_type = 'BASE TABLE' and quote_ident(table_schema) IN (SELECT CASE WHEN trim(s[i]) = '"$user"' THEN user ELSE trim(s[i]) END
	FROM generate_series(array_lower(string_to_array(current_setting('search_path'),','),1),array_upper(string_to_array(current_setting('search_path'),','),1)) as i,
	string_to_array(current_setting('search_path'),',') s)`
	require.Equal(t, [][]string{{"other"}, {"t"}}, query(grafanaTables))
	require.Equal(t, [][]string{{"machbase", "sys", "t", "BASE TABLE"}},
		query("SELECT table_catalog, table_schema, table_name, table_type FROM information_schema.tables WHERE table_schema = 'public' AND table_name LIKE 't%' ORDER BY table_name"))
	require.Empty(t, query("select table_name from information_schema.tables where table_schema = 'pg_catalog'"))
	// Grafana query builder: column list.
	require.Equal(t, [][]string{{"name", "character varying"}, {"time", "timestamp with time zone"}, {"value", "double precision"}},
		query(`select quote_ident(column_name) as "column", data_type as "type" from information_schema.columns where quote_ident(table_name) = $1`, []byte("t")))
	require.Equal(t, [][]string{{"name", "1", "NO", "40", "varchar"}, {"value", "3", "NO", "", "float8"}},
		query("select c.column_name, c.ordinal_position, c.is_nullable, c.character_maximum_length, c.udt_name from information_schema.columns c where c.table_name = 't' and c.column_name in ('name', 'value') limit 5"))
	// Only the columns of the matching table are read.
	require.NotContains(t, strings.Join(ts.lastDB().history(), "\n"), "TABLE_ID = 20")
	// Do not hide unsupported requests behind a successful empty answer.
	for _, sql := range []string{
		"select table_name from information_schema.columns where x = 1 order by 1",
		"select t.table_name from information_schema.tables t join information_schema.columns c on c.table_name = t.table_name",
	} {
		r := conn.ExecParams(testCtx(t), sql, nil, nil, nil, nil).Read()
		require.Equal(t, codeFeatureNotSupported, pgErrCode(r.Err), sql)
	}
	require.Equal(t, [][]string{{"2"}}, query("select count(*) from information_schema.tables"))
}

func TestInformationSchemaPredicates(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	for _, tc := range []struct {
		where string
		args  [][]byte
		names []string
	}{
		{"table_name != 'other'", nil, []string{"t"}},
		{"table_name not like 'o%'", nil, []string{"t"}},
		{"table_name not in ('other', 'absent')", nil, []string{"t"}},
		{"table_name in ('other', 'absent')", nil, []string{"other"}},
		{"table_name <> $1", [][]byte{nil}, nil},
		{"table_name not like $1", [][]byte{nil}, nil},
		{"table_name not in ('absent', $1)", [][]byte{nil}, nil},
		{"table_name in ('t', $1)", [][]byte{nil}, []string{"t"}},
		{"column_default = ''", nil, nil},
		{"column_default <> 'x'", nil, nil},
	} {
		t.Run(tc.where, func(t *testing.T) {
			view := "tables"
			if strings.Contains(tc.where, "column_default") {
				view = "columns"
			}
			where := tc.where
			if view == "columns" {
				where += " and table_name = 't'"
			}
			r := conn.ExecParams(testCtx(t), "select table_name from information_schema."+view+" where "+where,
				tc.args, nil, nil, nil).Read()
			require.NoError(t, r.Err)
			var names []string
			for _, row := range r.Rows {
				names = append(names, string(row[0]))
			}
			require.Equal(t, tc.names, names)
		})
	}
	r := conn.ExecParams(testCtx(t), "select x.* from information_schema.tables as x limit 1", nil, nil, nil, nil).Read()
	require.NoError(t, r.Err)
	require.Len(t, r.Rows, 1)
	require.Len(t, r.FieldDescriptions, len(infoSchemaColumns["tables"]))
	r = conn.ExecParams(testCtx(t), "select table_name n from information_schema.tables limit 0", nil, nil, nil, nil).Read()
	require.NoError(t, r.Err)
	require.Empty(t, r.Rows)
	desc, err := conn.Prepare(testCtx(t), "limited", "select table_name n from information_schema.tables limit 0", nil)
	require.NoError(t, err)
	require.Len(t, desc.Fields, 1)
	require.Equal(t, "n", desc.Fields[0].Name)
}

func TestInformationSchemaColumnTypes(t *testing.T) {
	for _, tc := range []struct {
		typ       api.ColumnType
		data, udt string
		precision string
	}{
		{api.ColumnTypeShort, "smallint", "int2", "16"},
		{api.ColumnTypeUShort, "integer", "int4", "32"},
		{api.ColumnTypeInteger, "integer", "int4", "32"},
		{api.ColumnTypeUInteger, "bigint", "int8", "64"},
		{api.ColumnTypeLong, "bigint", "int8", "64"},
		{api.ColumnTypeULong, "numeric", "numeric", ""},
		{api.ColumnTypeFloat, "real", "float4", "24"},
		{api.ColumnTypeDouble, "double precision", "float8", "53"},
		{api.ColumnTypeDecimal, "numeric", "numeric", "10"},
		{api.ColumnTypeVarchar, "character varying", "varchar", ""},
		{api.ColumnTypeText, "text", "text", ""},
		{api.ColumnTypeDatetime, "timestamp with time zone", "timestamptz", ""},
		{api.ColumnTypeIPv4, "inet", "inet", ""},
		{api.ColumnTypeIPv6, "inet", "inet", ""},
		{api.ColumnTypeBinary, "bytea", "bytea", ""},
		{api.ColumnTypeJSON, "json", "json", ""},
		{api.ColumnTypeInt16Array, "ARRAY", "_int2", ""},
		{api.ColumnTypeInt32Array, "ARRAY", "_int4", ""},
		{api.ColumnTypeInt64Array, "ARRAY", "_int8", ""},
		{api.ColumnTypeFloatArray, "ARRAY", "_float4", ""},
		{api.ColumnTypeDoubleArray, "ARRAY", "_float8", ""},
		{api.ColumnTypeUInt64Array, "ARRAY", "_numeric", ""},
	} {
		t.Run(tc.typ.String(), func(t *testing.T) {
			db := &fakeDB{alive: true, exec: func(sql string) (Result, error) {
				if strings.Contains(sql, "M$SYS_COLUMNS") {
					return newStaticResult(nil, []any{`Mixed"Name`, int32(tc.typ), int64(40), int32(10), int32(2), int64(0)},
						[]any{nil}, []any{nil, nil, nil, nil, nil, nil}), nil
				}
				return defaultExec(sql)
			}}
			s := newSession(nil, nil)
			s.db, s.dbUser, s.database = db, "SYS", "machbase"
			cq := matchCatalog(tokenize(`select column_name, data_type, udt_name, numeric_precision,
							quote_ident(column_name), quote_ident(ordinal_position)
							from information_schema.columns where table_name = 't'`))
			require.NotNil(t, cq)
			res, perr := cq.run(s, nil)
			require.Nil(t, perr)
			rows := drain(t, res)
			require.Len(t, rows, 1)
			require.Len(t, rows[0], 6)
			require.Equal(t, []any{`Mixed"Name`, tc.data, tc.udt}, rows[0][:3])
			require.Equal(t, []any{`"Mixed""Name"`, `"1"`}, rows[0][4:])
			if tc.precision == "" {
				require.Nil(t, rows[0][3])
			} else {
				require.Equal(t, tc.precision, valueString(rows[0][3], nil))
			}
			require.Equal(t, oidText, cq.cols[5].OID)
		})
	}
}

func TestCatalogFailurePropagation(t *testing.T) {
	for _, stage := range []string{"M$SYS_USERS", "M$SYS_TABLES", "M$SYS_COLUMNS"} {
		for _, fetch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fetch=%t", stage, fetch), func(t *testing.T) {
				failure := &DBError{Code: machbaseQueryCanceledCode, Message: "catalog canceled"}
				var result *failingResult
				ts := startExecServer(t, func(sql string) (Result, error) {
					if strings.Contains(sql, stage) {
						if !fetch {
							return nil, failure
						}
						result = &failingResult{Result: newStaticResult(nil), err: failure}
						return result, nil
					}
					return defaultExec(sql)
				})
				conn := ts.mustConnect(t)
				type query struct {
					sql  string
					args [][]byte
				}
				queries := []query{
					{"select column_name from information_schema.columns where table_name = 't'", nil},
					{metaSQL(t, "jdbc_columns"), [][]byte{[]byte("t"), []byte("%")}},
					{metaSQL(t, "jdbc_primary_keys"), [][]byte{[]byte("public"), []byte("t")}},
					{metaSQL(t, "psql_d_columns", "%OID%", "21"), nil},
				}
				if stage != "M$SYS_COLUMNS" {
					queries = append(queries,
						query{metaSQL(t, "jdbc_tables"), [][]byte{[]byte("%")}},
						query{metaSQL(t, "psql_dt"), nil})
				}
				for _, q := range queries {
					r := conn.ExecParams(testCtx(t), q.sql, q.args, nil, nil, nil).Read()
					require.Equal(t, codeQueryCanceled, pgErrCode(r.Err), q.sql)
					if fetch {
						require.True(t, result.closed)
					}
				}
				_, err := execSimple(conn, "select * from t")
				require.NoError(t, err)
			})
		}
	}
}

func TestCatalogMalformedMetadata(t *testing.T) {
	s := newSession(nil, nil)
	s.dbUser = "SYS"
	s.db = &fakeDB{alive: true, exec: func(sql string) (Result, error) {
		if strings.Contains(sql, "M$SYS_USERS") {
			return newStaticResult(nil, []any{}, []any{nil, "X"}, []any{"bad", "Y"}, []any{int64(3), nil},
				[]any{"1", "SYS"}), nil
		}
		return newStaticResult(nil, []any{}, []any{nil, int64(1), 0, 1}, []any{"BAD", "bad", 0, 1},
			[]any{"_HIDDEN", int64(2), 0, 1}, []any{"VISIBLE", "42", 0, 1}, []any{"NOUID", 44, 0, "x"},
			[]any{"ORPHAN", int64(43), int32(6), int64(9)}), nil
	}}
	tables, perr := s.listTables()
	require.Nil(t, perr)
	require.Equal(t, []tableInfo{{name: "VISIBLE", id: 42, uid: 1, schema: "sys"}}, tables)
	tables, perr = s.allTables()
	require.Nil(t, perr)
	require.Equal(t, []tableInfo{{name: "VISIBLE", id: 42, uid: 1, schema: "sys"},
		{name: "ORPHAN", id: 43, typ: 6, uid: 9, schema: "user9"}}, tables)
}

func TestCatalogReflectionFailures(t *testing.T) {
	data, err := os.ReadFile("testdata/sqlalchemy_reflect.json")
	require.NoError(t, err)
	var queries []reflectQuery
	require.NoError(t, json.Unmarshal(data, &queries))
	for _, i := range []int{0, 1, 3, 6, 8, 10, 11} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			q := queries[i]
			args := make([]any, len(q.Params))
			for j, p := range q.Params {
				if p == "pa_lookup" {
					p = "t"
				}
				args[j] = p
			}
			cq := matchCatalog(tokenize(q.SQL))
			require.NotNil(t, cq)
			for _, stage := range []string{"M$SYS_USERS", "M$SYS_COLUMNS"} {
				if stage == "M$SYS_COLUMNS" && i != 3 {
					continue
				}
				s := newSession(nil, nil)
				s.dbUser = "SYS"
				s.db = &fakeDB{alive: true, exec: func(sql string) (Result, error) {
					if strings.Contains(sql, stage) {
						return nil, &DBError{Code: machbaseQueryCanceledCode, Message: "catalog interrupted"}
					}
					return defaultExec(sql)
				}}
				res, perr := cq.run(s, args)
				require.Nil(t, res)
				require.NotNil(t, perr)
				require.Equal(t, codeQueryCanceled, perr.Code)
			}
		})
	}
}

func TestInformationSchemaUnsupportedShapes(t *testing.T) {
	for _, sql := range []string{
		"select table_name from information_schema.schemata",
		"select table_name from information_schema.tables limit 999999999999999999999999999",
		"select table_name from information_schema.tables limit 1 offset 1",
		"select quote_ident() from information_schema.tables",
		"select table_name as x y from information_schema.tables",
		"select table_name from information_schema.tables where 1 = 'x'",
		"select table_name from information_schema.tables where table_name > 'x'",
		"select table_name from information_schema.tables where table_name in 't'",
		"select table_name from information_schema.tables where table_name = $0",
		"select table_name from information_schema.tables where table_name = $999999999999999999999999999",
		"select table_name from information_schema.tables where table_name in (upper('t'))",
		"select pg_catalog.pg_class.relname from pg_catalog.pg_class where pg_catalog.pg_class.relname = $0",
		"select pg_catalog.pg_class.relname from pg_catalog.pg_class where relname = 't'",
		"select pg_catalog.pg_class.relname from pg_catalog.pg_class where pg_catalog.pg_class.relkind = any (array[$0])",
	} {
		t.Run(sql, func(t *testing.T) {
			toks := tokenize(sql)
			require.Nil(t, matchInfoSchema(toks))
			if cq := matchCatalog(toks); cq != nil {
				res, perr := cq.run(newSession(nil, nil), nil)
				require.Nil(t, res)
				require.NotNil(t, perr)
				require.Equal(t, codeFeatureNotSupported, perr.Code)
			}
		})
	}
}

func TestJDBCTableKinds(t *testing.T) {
	ts := startExecServer(t, func(sql string) (Result, error) {
		if strings.Contains(sql, "M$SYS_TABLES") {
			return newStaticResult(nil, []any{"A_LOG", int64(1), int32(0), 1},
				[]any{"B_FIXED", int64(2), int32(1), 1}, []any{"C_VOLATILE", int64(3), int32(3), 1},
				[]any{"D_LOOKUP", int64(4), int32(4), 1}, []any{"E_TAG", int64(5), int32(6), 1},
				[]any{"F_TX", int64(6), int32(8), 1}, []any{"G_UNKNOWN", int64(7), int32(99), 1}), nil
		}
		return defaultExec(sql)
	})
	conn := ts.mustConnect(t)
	r := toMetaResult(t, conn.ExecParams(testCtx(t), metaSQL(t, "jdbc_tables"),
		[][]byte{[]byte("%")}, nil, nil, nil).Read())
	require.Equal(t, []string{"a_log", "b_fixed", "c_volatile", "d_lookup", "e_tag", "f_tx", "g_unknown"}, r.col("TABLE_NAME"))
	require.Equal(t, []string{"Machbase log table", "Machbase fixed table", "Machbase volatile table",
		"Machbase lookup table", "Machbase tag table", "Machbase transaction table", "<null>"}, r.col("REMARKS"))
}

func TestPsqlRoleFilteringAndFailure(t *testing.T) {
	sql := strings.Replace(metaSQL(t, "psql_du"), "ORDER BY 1", "AND r.rolname OPERATOR(pg_catalog.~) '^(sys)$' ORDER BY 1", 1)
	cq := matchCatalog(tokenize(sql))
	require.NotNil(t, cq)
	s := newSession(nil, nil)
	s.db = &fakeDB{alive: true, exec: func(string) (Result, error) {
		return newStaticResult(nil, []any{}, []any{nil}, []any{"SYS"}, []any{"OTHER"}), nil
	}}
	res, perr := cq.run(s, nil)
	require.Nil(t, perr)
	rows := drain(t, res)
	require.Len(t, rows, 1)
	require.Equal(t, "sys", rows[0][0])
	require.Equal(t, true, rows[0][1])
	s.db = &fakeDB{alive: true, exec: func(string) (Result, error) {
		return nil, &DBError{Code: machbaseQueryCanceledCode, Message: "role lookup canceled"}
	}}
	res, perr = cq.run(s, nil)
	require.Nil(t, res)
	require.Equal(t, codeQueryCanceled, perr.Code)
}
