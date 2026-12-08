package pgwire

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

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
		{"time", "timestamp with time zone", "<null>", "f", "t", "<null>", "", "<null>", "<null>"},
		{"value", "double precision", "<null>", "f", "t", "<null>", "", "<null>", "<null>"},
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

	_, err := execSimple(conn, "SELECT current_setting('jit') AS cur, set_config('jit', 'off', false) AS new")
	require.Equal(t, codeUndefinedObject, pgErrCode(err))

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
