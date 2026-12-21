package pgwire

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// metaResult is a query result as text: the field names and the rows, where
// NULL is "<null>".
type metaResult struct {
	fields []string
	rows   [][]string
}

func (r metaResult) col(name string) []string {
	for i, f := range r.fields {
		if f == name {
			ret := make([]string, len(r.rows))
			for j, row := range r.rows {
				ret[j] = row[i]
			}
			return ret
		}
	}
	return nil
}

func toMetaResult(t *testing.T, res *pgconn.Result) metaResult {
	t.Helper()
	require.NoError(t, res.Err)
	var r metaResult
	for _, f := range res.FieldDescriptions {
		r.fields = append(r.fields, f.Name)
	}
	for _, row := range res.Rows {
		vals := make([]string, len(row))
		for i, v := range row {
			if v == nil {
				vals[i] = "<null>"
			} else {
				vals[i] = string(v)
			}
		}
		r.rows = append(r.rows, vals)
	}
	return r
}

func metaSQL(t *testing.T, name string, repl ...string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/meta/" + name + ".sql")
	require.NoError(t, err)
	return strings.NewReplacer(repl...).Replace(strings.ReplaceAll(string(b), "\r\n", "\n"))
}

// TestMachnetMetadata replays the metadata queries captured from pgJDBC
// 42.7 (extended protocol) and psql 14 (simple protocol).
func TestMachnetMetadata(t *testing.T) {
	ts := startMachServer(t)
	ctx := context.Background()
	pc := ts.pgxConnect(t, 0).PgConn()
	for _, q := range []string{
		"DROP TABLE pgmeta_log",
		"DROP TABLE pgmeta_tag",
	} {
		pc.Exec(ctx, q).ReadAll()
	}
	_, err := pc.Exec(ctx, "CREATE TABLE pgmeta_log (id INTEGER, name VARCHAR(20), v DOUBLE, ts DATETIME)").ReadAll()
	require.NoError(t, err)
	_, err = pc.Exec(ctx, "CREATE TAG TABLE pgmeta_tag (name VARCHAR(40) PRIMARY KEY, time DATETIME BASETIME, value DOUBLE SUMMARIZED)").ReadAll()
	require.NoError(t, err)
	t.Cleanup(func() {
		pc.Exec(ctx, "DROP TABLE pgmeta_log").ReadAll()
		pc.Exec(ctx, "DROP TABLE pgmeta_tag").ReadAll()
	})

	jdbc := func(t *testing.T, name string, params ...string) metaResult {
		t.Helper()
		args := make([][]byte, len(params))
		for i, p := range params {
			args[i] = []byte(p)
		}
		return toMetaResult(t, pc.ExecParams(ctx, metaSQL(t, name), args, nil, nil, nil).Read())
	}
	psql := func(t *testing.T, name string, repl ...string) metaResult {
		t.Helper()
		res, err := pc.Exec(ctx, metaSQL(t, name, repl...)).ReadAll()
		require.NoError(t, err)
		require.Len(t, res, 1)
		return toMetaResult(t, res[0])
	}

	t.Run("jdbc catalogs and schemas", func(t *testing.T) {
		r := jdbc(t, "jdbc_catalogs")
		require.Equal(t, []string{"TABLE_CAT"}, r.fields)
		require.Equal(t, []string{"machbase"}, r.col("TABLE_CAT"))
		r = jdbc(t, "jdbc_schemas")
		require.Equal(t, []string{"information_schema", "pg_catalog", "sys"}, r.col("TABLE_SCHEM"))
	})

	t.Run("jdbc tables", func(t *testing.T) {
		r := jdbc(t, "jdbc_tables", "pgmeta%")
		require.Equal(t, []string{"pgmeta_log", "pgmeta_tag"}, r.col("TABLE_NAME"))
		require.Equal(t, []string{"TABLE", "TABLE"}, r.col("TABLE_TYPE"))
		require.Equal(t, "Machbase tag table", r.col("REMARKS")[1])
		r = jdbc(t, "jdbc_tables", "nothing%")
		require.Empty(t, r.rows)
	})

	t.Run("jdbc columns", func(t *testing.T) {
		r := jdbc(t, "jdbc_columns", "pgmeta_tag", "%")
		require.Equal(t, []string{"name", "time", "value"}, r.col("attname"))
		require.Equal(t, []string{"1043", "1184", "701"}, r.col("atttypid"))
		require.Equal(t, []string{"t", "t", "t"}, r.col("attnotnull"))
		require.Equal(t, []string{"1", "2", "3"}, r.col("attnum"))
		require.Equal(t, []string{"tag name", "basetime", "summarized"}, r.col("description"))
		r = jdbc(t, "jdbc_columns", "pgmeta_log", "n%")
		require.Equal(t, []string{"name"}, r.col("attname"))
		require.Equal(t, []string{"24"}, r.col("atttypmod"))
	})

	t.Run("jdbc primary keys", func(t *testing.T) {
		r := jdbc(t, "jdbc_primary_keys", "public", "pgmeta_tag")
		require.Empty(t, r.rows)
		r = jdbc(t, "jdbc_primary_keys", "public", "pgmeta_log")
		require.Empty(t, r.rows)
		r = jdbc(t, "jdbc_best_row", "public", "pgmeta_tag")
		require.Empty(t, r.rows)
	})

	t.Run("jdbc settings and types", func(t *testing.T) {
		r := jdbc(t, "jdbc_settings")
		require.Equal(t, []string{"32"}, r.col("setting"))
		r = jdbc(t, "jdbc_type_info")
		require.Contains(t, r.col("typname"), "timestamptz")
		require.Contains(t, r.col("oid"), "1184")
	})

	t.Run("psql relations", func(t *testing.T) {
		r := psql(t, "psql_dt")
		require.Equal(t, []string{"Schema", "Name", "Type", "Owner"}, r.fields)
		names := r.col("Name")
		require.Contains(t, names, "pgmeta_log")
		require.Contains(t, names, "pgmeta_tag")
		r = psql(t, "psql_dt_pattern", "meta_t", "pgmeta_t")
		require.Equal(t, [][]string{{"sys", "pgmeta_tag", "table", "sys"}}, r.rows)
	})

	t.Run("psql describe", func(t *testing.T) {
		r := psql(t, "psql_d_lookup", "meta_tag", "pgmeta_tag")
		require.Len(t, r.rows, 1)
		oid := r.rows[0][0]
		require.Equal(t, []string{"sys", "pgmeta_tag"}, r.rows[0][1:])

		r = psql(t, "psql_d_table", "%OID%", oid)
		require.Len(t, r.rows, 1)
		require.Equal(t, []string{"r"}, r.col("relkind"))
		require.Equal(t, []string{"t"}, r.col("relhasindex"))

		r = psql(t, "psql_d_columns", "%OID%", oid)
		require.Equal(t, []string{"name", "time", "value"}, r.col("attname"))
		require.Equal(t, []string{"character varying(40)", "timestamp with time zone", "double precision"}, r.col("format_type"))
		require.Equal(t, []string{"t", "t", "t"}, r.col("attnotnull"))

		r = psql(t, "psql_d_table", "%OID%", "999999")
		require.Empty(t, r.rows)
		r = psql(t, "psql_d_columns", "%OID%", "not-a-number")
		require.Empty(t, r.rows)
	})

	t.Run("psql schemas databases roles", func(t *testing.T) {
		r := psql(t, "psql_dn")
		require.Equal(t, [][]string{{"sys", "sys"}}, r.rows)
		r = psql(t, "psql_l")
		require.Equal(t, []string{"machbase"}, r.col("Name"))
		require.Equal(t, []string{"UTF8"}, r.col("Encoding"))
		r = psql(t, "psql_du")
		require.Contains(t, r.col("rolname"), "sys")
		require.Contains(t, r.col("rolsuper"), "t")
	})
}

func TestMachnetCatalogAttributes(t *testing.T) {
	ts := startMachServer(t)
	ctx := context.Background()
	pc := ts.pgxConnect(t, 0).PgConn()
	query := func(sql string) metaResult {
		t.Helper()
		result, err := pc.Exec(ctx, sql).ReadAll()
		require.NoError(t, err, sql)
		require.Len(t, result, 1, sql)
		return toMetaResult(t, result[0])
	}
	for _, name := range []string{"catlookup", "cattag", "catpk"} {
		name := name
		pc.Exec(ctx, "DROP TABLE "+name).ReadAll()
		t.Cleanup(func() { pc.Exec(ctx, "DROP TABLE "+name).ReadAll() })
	}
	query("CREATE LOOKUP TABLE catlookup (id LONG PRIMARY KEY AUTO_INCREMENT, label VARCHAR(20) NOT NULL, note INTEGER)")
	query("CREATE TAG TABLE cattag (name VARCHAR(20) PRIMARY KEY, tm DATETIME BASETIME, value DOUBLE SUMMARIZED) METADATA(site VARCHAR(20))")
	query("CREATE TRANSACTION TABLE catpk(a INTEGER,b INTEGER,PRIMARY KEY(b,a))")
	pk := toMetaResult(t, pc.ExecParams(ctx, metaSQL(t, "jdbc_primary_keys"), [][]byte{[]byte("sys"), []byte("catpk")}, nil, nil, nil).Read())
	require.Equal(t, []string{"b", "a"}, pk.col("COLUMN_NAME"))
	require.Equal(t, []string{"1", "2"}, pk.col("KEY_SEQ"))
	a := query("select attname,attnotnull,attidentity from pg_attribute a join pg_class c on a.attrelid=c.oid where c.relname='catlookup' order by attnum")
	require.Equal(t, []string{"id", "label", "note"}, a.col("attname"))
	require.Equal(t, []string{"t", "t", "f"}, a.col("attnotnull"))
	require.Equal(t, []string{"d", "", ""}, a.col("attidentity"))
	info := query("select column_name,is_identity,identity_generation from information_schema.columns where table_name='catlookup' order by ordinal_position")
	require.Equal(t, []string{"YES", "NO", "NO"}, info.col("is_identity"))
	require.Equal(t, "BY DEFAULT", info.col("identity_generation")[0])
	tag := query("select oid from pg_class where relname='cattag'")
	require.Len(t, tag.rows, 1)
	oid := tag.rows[0][0]
	require.Empty(t, query("select contype from pg_constraint where conrelid="+oid).rows)
	ix := query(dbeaverIndexes + " i.indrelid=" + oid + " ORDER BY c.relname")
	require.ElementsMatch(t, []string{"1", "4"}, ix.col("keys"))
	require.Equal(t, []string{"f", "f"}, ix.col("indisunique"))
	require.Equal(t, []string{"f", "f"}, ix.col("indisprimary"))
}
