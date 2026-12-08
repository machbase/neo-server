package pgwire

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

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
		{"name", "character varying(40)", "<null>", "f", "t", "<null>", "", "<null>", "<null>"},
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
