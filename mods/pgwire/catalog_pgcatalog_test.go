package pgwire

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/machbase/neo-client/v2/api"
	"github.com/stretchr/testify/require"
)

// vcatExec adds BOBT, a table of BOB visible to SYS, to defaultExec.
func vcatExec(sql string) (Result, error) {
	if strings.EqualFold(sql, "SELECT NAME, ID, TYPE, USER_ID FROM M$SYS_TABLES") {
		res, _ := defaultExec(sql)
		fr := res.(*fakeResult)
		fr.rows = append(fr.rows, []any{"BOBT", int64(25), int32(0), int32(2)})
		return fr, nil
	}
	return defaultExec(sql)
}

func vcatSession() *session {
	s := newSession(nil, nil)
	s.dbUser = "SYS"
	s.database = "machbase"
	s.db = &fakeDB{alive: true, exec: vcatExec}
	return s
}

// vcatQuery runs sql on the virtual catalog and returns the column names and
// rows.
func vcatQuery(t *testing.T, s *session, sql string, params ...any) ([]string, [][]any) {
	t.Helper()
	cq := matchVirtualCatalog(trimSemicolon(tokenize(sql)))
	require.NotNil(t, cq, sql)
	res, perr := cq.run(s, params)
	require.Nil(t, perr)
	var names []string
	for _, c := range cq.cols {
		names = append(names, c.Name)
	}
	return names, drain(t, res)
}

func vcatColumn(t *testing.T, names []string, rows [][]any, name string) []any {
	t.Helper()
	for i, n := range names {
		if n == name {
			var ret []any
			for _, r := range rows {
				ret = append(ret, r[i])
			}
			return ret
		}
	}
	t.Fatalf("no column %q in %v", name, names)
	return nil
}

const dbeaverNamespaces = `SELECT n.oid,n.*,d.description FROM pg_catalog.pg_namespace n
	LEFT OUTER JOIN pg_catalog.pg_description d ON d.objoid=n.oid AND d.objsubid=0 AND d.classoid='pg_namespace'::regclass
	`

func TestVirtualCatalogNamespaces(t *testing.T) {
	s := vcatSession()
	names, rows := vcatQuery(t, s, dbeaverNamespaces+" ORDER BY nspname")
	require.Equal(t, []string{"oid", "oid", "nspname", "nspowner", "nspacl", "description"}, names)
	require.Equal(t, []any{"bob", "information_schema", "pg_catalog", "sys"}, vcatColumn(t, names, rows, "nspname"))
	require.Equal(t, []any{userSchemaOid(2), oidInfoSchemaNamespace, oidPgCatalogNamespace, userSchemaOid(1)}, vcatColumn(t, names, rows, "oid"))
	require.Equal(t, []any{roleOid(2), roleOid(1), roleOid(1), roleOid(1)}, vcatColumn(t, names, rows, "nspowner"))
	require.Equal(t, []any{nil, nil, nil, nil}, vcatColumn(t, names, rows, "description"))

	// DBeaver schema filters.
	for _, tc := range []struct {
		where  string
		params []any
		want   []any
	}{
		{"WHERE nspname=$1", []any{"sys"}, []any{"sys"}},
		{"WHERE (nspname=$1 OR nspname LIKE $2 ESCAPE '\\')", []any{"bob", "pg\\_%"}, []any{"bob", "pg_catalog"}},
		{"WHERE NOT (nspname LIKE $1)", []any{"%s%"}, []any{"bob", "pg_catalog"}},
		{"WHERE nspname LIKE 'P!_%' ESCAPE '!'", nil, nil},
		{"WHERE nspname LIKE 'p!_%' ESCAPE '!'", nil, nil},
		{"WHERE nspname LIKE 'pg!_%' ESCAPE '!'", nil, []any{"pg_catalog"}},
		{"WHERE nspname NOT LIKE $1", []any{"%_%"}, nil},
		{"WHERE nspname <> 'sys' AND nspname != 'bob'", nil, []any{"information_schema", "pg_catalog"}},
		{"WHERE nspname IN ('sys', 'nothing')", nil, []any{"sys"}},
		{"WHERE nspname NOT IN ('sys', 'bob')", nil, []any{"information_schema", "pg_catalog"}},
		{"WHERE nspname NOT IN ('sys', NULL)", nil, nil},
		{"WHERE nspname IN ('sys', NULL)", nil, []any{"sys"}},
		{"WHERE nspname = $9", nil, nil},
		{"WHERE oid >= 13283 AND oid <= 13283", nil, []any{"information_schema"}},
		{"WHERE oid < 12 OR oid > 1073741825", nil, []any{"bob", "pg_catalog"}},
		{"WHERE nspacl IS NULL AND nspname IS NOT NULL AND nspname = 'sys'", nil, []any{"sys"}},
		{"WHERE NOT nspacl IS NULL", nil, nil},
		{"WHERE nspname = 'sys' AND nspacl = 'x' OR nspname = 'bob'", nil, []any{"bob"}},
		{"WHERE (nspacl = 'x' OR true) AND nspname LIKE NULL", nil, nil},
		{"WHERE nspname = 'sys' AND 't'::bool AND 'off'::boolean = false", nil, []any{"sys"}},
		{"WHERE 'yes'::bool AND nspname = 'bob'", nil, []any{"bob"}},
		{"WHERE 'maybe'::bool", nil, nil},
		{"WHERE NOT 'maybe'::bool", nil, nil},
		{"WHERE nspname LIKE 'sys' ESCAPE NULL", nil, nil},
		{"WHERE nspname LIKE 's\\ys' ESCAPE ''", nil, nil},
		{"WHERE n.nspowner = 'pg_namespace'::regclass OR nspname = 'pg_catalog'::text", nil, []any{"pg_catalog"}},
		{"WHERE oid = -1 OR oid = 11.0", nil, []any{"pg_catalog"}},
		{"WHERE oid = $1", []any{[]byte("11")}, []any{"pg_catalog"}},
		{"WHERE 1<>1", nil, nil},
	} {
		names, rows := vcatQuery(t, s, dbeaverNamespaces+tc.where+" ORDER BY nspname", tc.params...)
		require.Equal(t, tc.want, vcatColumn(t, names, rows, "nspname"), tc.where)
	}

	names, rows = vcatQuery(t, s, "select nspname as name, oid from pg_namespace order by oid desc, nspname limit 2")
	require.Equal(t, []string{"name", "oid"}, names)
	require.Equal(t, [][]any{{"bob", userSchemaOid(2)}, {"sys", userSchemaOid(1)}}, rows)
	names, rows = vcatQuery(t, s, `select n.nspname "Schema" from pg_catalog.pg_namespace as n order by nspname asc limit 0`)
	require.Equal(t, []string{"Schema"}, names)
	require.Empty(t, rows)
}

func TestVirtualCatalogTables(t *testing.T) {
	s := vcatSession()
	const tables = `SELECT c.oid,c.*,d.description,pg_catalog.pg_get_expr(c.relpartbound, c.oid) as partition_expr,  pg_catalog.pg_get_partkeydef(c.oid) as partition_key 
FROM pg_catalog.pg_class c
LEFT OUTER JOIN pg_catalog.pg_description d ON d.objoid=c.oid AND d.objsubid=0 AND d.classoid='pg_class'::regclass
WHERE c.relnamespace=$1 AND c.relkind not in ('i','I','c')`
	names, rows := vcatQuery(t, s, tables, int64(userSchemaOid(1)))
	require.Equal(t, []any{"other", "t"}, vcatColumn(t, names, rows, "relname"))
	require.Equal(t, []any{uint32(20), uint32(21)}, vcatColumn(t, names, rows, "oid"))
	require.Equal(t, []any{"r", "r"}, vcatColumn(t, names, rows, "relkind"))
	require.Equal(t, []any{nil, nil}, vcatColumn(t, names, rows, "partition_expr"))
	require.Equal(t, []any{nil, nil}, vcatColumn(t, names, rows, "partition_key"))
	require.Equal(t, []any{float32(-1), float32(-1)}, vcatColumn(t, names, rows, "reltuples"))
	require.Equal(t, "partition_key", names[len(names)-1])

	_, rows = vcatQuery(t, s, tables+" AND relname=$2", int64(userSchemaOid(2)), "bobt")
	require.Len(t, rows, 1)
	_, rows = vcatQuery(t, s, tables, int64(oidPgCatalogNamespace))
	require.Empty(t, rows)
	_, rows = vcatQuery(t, s, "SELECT reltype FROM pg_catalog.pg_class WHERE 1<>1 LIMIT 1")
	require.Empty(t, rows)
	names, rows = vcatQuery(t, s, "select relname, n.nspname from pg_class c join pg_namespace n on n.oid = c.relnamespace where c.oid = 25")
	require.Equal(t, []string{"relname", "nspname"}, names)
	require.Equal(t, [][]any{{"bobt", "bob"}}, rows)
}

func TestVirtualCatalogColumns(t *testing.T) {
	s := vcatSession()
	const columns = `SELECT c.relname,a.*,pg_catalog.pg_get_expr(ad.adbin, ad.adrelid, true) as def_value,dsc.description,dep.objid
FROM pg_catalog.pg_attribute a
INNER JOIN pg_catalog.pg_class c ON (a.attrelid=c.oid)
LEFT OUTER JOIN pg_catalog.pg_attrdef ad ON (a.attrelid=ad.adrelid AND a.attnum = ad.adnum)
LEFT OUTER JOIN pg_catalog.pg_description dsc ON (c.oid=dsc.objoid AND a.attnum = dsc.objsubid)
LEFT OUTER JOIN pg_depend dep on dep.refobjid = a.attrelid AND dep.deptype = 'i' and dep.refobjsubid = a.attnum and dep.classid = dep.refclassid
WHERE NOT a.attisdropped AND c.relkind not in ('i','I','c') AND `
	for _, where := range []string{"c.oid=$1", "c.relnamespace=$1"} {
		param := int64(21)
		if where != "c.oid=$1" {
			param = int64(userSchemaOid(1))
		}
		names, rows := vcatQuery(t, s, columns+where+" ORDER BY a.attnum", param)
		require.Equal(t, []any{"t", "t", "t"}, vcatColumn(t, names, rows, "relname"), where)
		require.Equal(t, []any{"name", "time", "value"}, vcatColumn(t, names, rows, "attname"))
		require.Equal(t, []any{oidVarchar, oidTimestamptz, oidFloat8}, vcatColumn(t, names, rows, "atttypid"))
		require.Equal(t, []any{int32(44), int32(-1), int32(-1)}, vcatColumn(t, names, rows, "atttypmod"))
		require.Equal(t, []any{int16(-1), int16(8), int16(8)}, vcatColumn(t, names, rows, "attlen"))
		require.Equal(t, []any{int16(1), int16(2), int16(3)}, vcatColumn(t, names, rows, "attnum"))
		require.Equal(t, []any{true, false, false}, vcatColumn(t, names, rows, "attnotnull"))
		require.Equal(t, []any{uint32(100), uint32(0), uint32(0)}, vcatColumn(t, names, rows, "attcollation"))
		require.Equal(t, []any{"i", "d", "d"}, vcatColumn(t, names, rows, "attalign"))
		require.Equal(t, []any{nil, nil, nil}, vcatColumn(t, names, rows, "def_value"))
		require.Equal(t, []any{nil, nil, nil}, vcatColumn(t, names, rows, "objid"))
	}
	_, rows := vcatQuery(t, s, "select attname from pg_attribute where attrelid = 999")
	require.Empty(t, rows)
	_, rows = vcatQuery(t, s, "select attname, attndims from pg_attribute")
	require.Len(t, rows, 3)
}

func TestVirtualCatalogArrayColumns(t *testing.T) {
	s := vcatSession()
	s.db = &fakeDB{alive: true, exec: func(sql string) (Result, error) {
		if strings.HasPrefix(sql, "SELECT NAME, TYPE, LENGTH") {
			return newStaticResult(nil, []any{"VALS", int64(api.ColumnTypeDoubleArray), 0, 0, 0, 0}), nil
		}
		return defaultExec(sql)
	}}
	names, rows := vcatQuery(t, s, "select attname, atttypid, attndims, attstorage from pg_attribute where attrelid = 21")
	require.Equal(t, []string{"attname", "atttypid", "attndims", "attstorage"}, names)
	require.Equal(t, [][]any{{"vals", oidFloat8Array, int16(1), "x"}}, rows)
}

func TestVirtualCatalogTypes(t *testing.T) {
	s := vcatSession()
	const types = `SELECT t.oid,t.*,c.relkind,format_type(nullif(t.typbasetype, 0), t.typtypmod) as base_type_name, d.description
	FROM pg_catalog.pg_type t
	LEFT OUTER JOIN pg_catalog.pg_type et ON et.oid=t.typelem 
	LEFT OUTER JOIN pg_catalog.pg_class c ON c.oid=t.typrelid
	LEFT OUTER JOIN pg_catalog.pg_description d ON t.oid=d.objoid
	WHERE t.typname IS NOT NULL
	AND (c.relkind IS NULL OR c.relkind = 'c') AND (et.typcategory IS NULL OR et.typcategory <> 'C')`
	names, rows := vcatQuery(t, s, types)
	require.Len(t, rows, len(pgTypes))
	typname := vcatColumn(t, names, rows, "typname")
	require.Contains(t, typname, "timestamptz")
	require.Contains(t, typname, "_varchar")
	_, rows = vcatQuery(t, s, types+" AND t.typnamespace=$1", int64(userSchemaOid(1)))
	require.Empty(t, rows)

	names, rows = vcatQuery(t, s, "select typname, typelem, typinput, typreceive, typmodin, typanalyze, typsubscript, typalign, typcollation from pg_type where oid in (19, 1015, 1043, 3802, 1182)")
	require.Equal(t, [][]any{
		{"name", oidChar, "namein", "namerecv", "-", "-", "raw_array_subscript_handler", "c", uint32(950)},
		{"_varchar", oidVarchar, "array_in", "array_recv", "varchartypmodin", "array_typanalyze", "array_subscript_handler", "i", uint32(100)},
		{"varchar", uint32(0), "varcharin", "varcharrecv", "varchartypmodin", "-", "-", "i", uint32(100)},
		{"_date", oidDate, "array_in", "array_recv", "-", "array_typanalyze", "array_subscript_handler", "i", uint32(0)},
		{"jsonb", uint32(0), "jsonb_in", "jsonb_recv", "-", "-", "jsonb_subscript_handler", "i", uint32(0)},
	}, rows)
	_, rows = vcatQuery(t, s, "select typname from pg_type where typname = '_timestamptz' and typalign = 'd'")
	require.Len(t, rows, 1)

	// pgJDBC TypeInfoCache lookups.
	names, rows = vcatQuery(t, s, "SELECT n.nspname = ANY(current_schemas(true)), n.nspname, t.typname FROM pg_catalog.pg_type t JOIN pg_catalog.pg_namespace n ON t.typnamespace = n.oid WHERE t.oid = $1", "1184")
	require.Equal(t, []string{"?column?", "nspname", "typname"}, names)
	require.Equal(t, [][]any{{true, "pg_catalog", "timestamptz"}}, rows)
	_, rows = vcatQuery(t, s, "SELECT n.nspname = ANY(current_schemas(true)), n.nspname, t.typname FROM pg_catalog.pg_type t JOIN pg_catalog.pg_namespace n ON t.typnamespace = n.oid WHERE t.oid = $1", "1034")
	require.Empty(t, rows)
	const arrayLookup = `SELECT typinput='pg_catalog.array_in'::regproc as is_array, typtype, typname, pg_type.oid   FROM pg_catalog.pg_type   LEFT JOIN (select ns.oid as nspoid, ns.nspname, r.r           from pg_namespace as ns           join ( select s.r, (current_schemas(false))[s.r] as nspname                    from generate_series(1, array_upper(current_schemas(false), 1)) as s(r) ) as r          using ( nspname )        ) as sp     ON sp.nspoid = typnamespace  WHERE pg_type.oid = $1  ORDER BY sp.r, pg_type.oid DESC`
	names, rows = vcatQuery(t, s, arrayLookup, "1015")
	require.Equal(t, []string{"is_array", "typtype", "typname", "oid"}, names)
	require.Equal(t, [][]any{{true, "b", "_varchar", uint32(1015)}}, rows)
	_, rows = vcatQuery(t, s, arrayLookup, "1043")
	require.Equal(t, [][]any{{false, "b", "varchar", uint32(1043)}}, rows)
	_, rows = vcatQuery(t, s, strings.Replace(arrayLookup, "WHERE pg_type.oid = $1", "WHERE typname = $1", 1)+" LIMIT 1", "int4")
	require.Equal(t, [][]any{{false, "b", "int4", uint32(23)}}, rows)
}

func TestVirtualCatalogDatabaseSettings(t *testing.T) {
	s := vcatSession()
	names, rows := vcatQuery(t, s, "SELECT db.oid,db.* FROM pg_catalog.pg_database db WHERE datname=$1", "machbase")
	require.Equal(t, "oid", names[0])
	require.Len(t, rows, 1)
	require.Equal(t, []any{databaseOid}, vcatColumn(t, names, rows, "oid"))
	require.Equal(t, []any{"machbase"}, vcatColumn(t, names, rows, "datname"))
	_, rows = vcatQuery(t, s, "SELECT db.oid,db.* FROM pg_catalog.pg_database db WHERE datname=$1", "other")
	require.Empty(t, rows)

	names, rows = vcatQuery(t, s, "select * from pg_catalog.pg_settings where name=$1", "standard_conforming_strings")
	require.Len(t, names, 17)
	require.Equal(t, []any{"on"}, vcatColumn(t, names, rows, "setting"))
	require.Nil(t, s.setSearchPath("public"))
	_, rows = vcatQuery(t, s, "SELECT setting, reset_val FROM pg_settings WHERE name = 'search_path'")
	require.Equal(t, [][]any{{"public", `"$user"`}}, rows)
}

func TestVirtualCatalogUnsupported(t *testing.T) {
	for _, sql := range []string{
		"select",
		"update pg_class set relname = 'x'",
		"select 1 from pg_class c, pg_namespace n",
		"select relname from pg_proc",
		"select relname from pg_class c join pg_class c on true",
		"select relname from pg_class c join pg_namespace",
		"select relname from pg_class c cross join pg_namespace n",
		"select relname from pg_class c join pg_namespace n on (",
		"select relname from pg_class c join pg_namespace n on x.oid = c.relnamespace",
		"select relname from information_schema . pg_class",
		"select relname from pg_class c join",
		"select x.* from pg_class",
		"select nothing from pg_class",
		"select c.nothing from pg_class c",
		"select upper(relname) from pg_class",
		"select relname from pg_class where",
		"select relname from pg_class where nothing = 1",
		"select relname from pg_class where relname = upper('x')",
		"select relname from pg_class where relname like",
		"select relname from pg_class where relname not between 1 and 2",
		"select relname from pg_class where relname in 'x'",
		"select relname from pg_class where relname in ('x' 'y')",
		"select relname from pg_class where relname in (",
		"select relname from pg_class where relname is 1",
		"select relname from pg_class where relname ! 1",
		"select relname from pg_class where relname = ",
		"select relname from pg_class where relname like 'x' escape",
		"select relname from pg_class where relname = $x",
		"select relname from pg_class where relname = $0",
		"select relname from pg_class where relname::",
		"select relname from pg_class where relname = c.",
		"select relname from pg_class where not",
		"select relname from pg_class where relname = 'x' and",
		"select relname from pg_class where relname = 'x' or",
		"select relname from pg_class order relname",
		"select relname from pg_class order by upper(relname)",
		"select relname from pg_class order by nothing",
		"select relname from pg_class limit x",
		"select relname from pg_class limit 1 1",
		"select relname from pg_class limit 99999999999999999999",
	} {
		require.Nil(t, matchVirtualCatalog(tokenize(sql)), sql)
	}
	// Not a pgJDBC search_path join: the subquery is kept and the query is
	// not supported.
	for _, sql := range []string{
		"select typname from pg_catalog.pg_type left join (select 1) as sp on sp.nspoid = typnamespace",
		"select typname from pg_catalog.pg_type left join (select current_schemas(false)) as x on x.nspoid = typnamespace",
		"select typname from pg_catalog.pg_type left join (select current_schemas(false)",
	} {
		require.Nil(t, matchVirtualCatalog(tokenize(sql)), sql)
	}
}

func TestVirtualCatalogFailures(t *testing.T) {
	for _, stage := range []string{"M$SYS_USERS", "M$SYS_TABLES", "M$SYS_COLUMNS"} {
		s := vcatSession()
		s.db = &fakeDB{alive: true, exec: func(sql string) (Result, error) {
			if strings.Contains(sql, stage) {
				return nil, &DBError{Code: machbaseQueryCanceledCode, Message: "catalog canceled"}
			}
			return vcatExec(sql)
		}}
		for _, sql := range []string{
			"select nspname from pg_namespace",
			"select relname from pg_class",
			"select attname from pg_attribute where attrelid = 21",
			"select attname from pg_attribute",
		} {
			cq := matchVirtualCatalog(tokenize(sql))
			require.NotNil(t, cq)
			_, perr := cq.run(s, nil)
			if stage == "M$SYS_COLUMNS" && !strings.Contains(sql, "attname") {
				require.Nil(t, perr, sql)
				continue
			}
			require.NotNil(t, perr, stage+": "+sql)
			require.Equal(t, codeQueryCanceled, perr.Code)
		}
	}
}

// TestDBeaverConnect replays the queries that DBeaver 26.3.0 sends when it
// connects with the PostgreSQL driver and opens the SQL editor.
func TestDBeaverConnect(t *testing.T) {
	ts := startExecServer(t, vcatExec)
	conn := ts.mustConnect(t)
	ctx := context.Background()
	one := func(sql string, args ...string) *pgconn.Result {
		t.Helper()
		params := make([][]byte, len(args))
		for i, a := range args {
			params[i] = []byte(a)
		}
		r := conn.ExecParams(ctx, sql, params, nil, nil, nil).Read()
		require.NoError(t, r.Err, sql)
		return r
	}
	one("SET application_name = 'DBeaver 26.3.0 - Main <machbase>'")
	r := one("SELECT reset_val FROM pg_settings WHERE name = 'search_path'")
	require.Equal(t, [][][]byte{{[]byte(`"$user"`)}}, r.Rows)
	r = one("SELECT current_schema(),session_user")
	require.Equal(t, [][][]byte{{[]byte("sys"), []byte("sys")}}, r.Rows)
	r = one(dbeaverNamespaces + " ORDER BY nspname")
	require.Len(t, r.Rows, 4)
	require.Equal(t, "nspname", r.FieldDescriptions[2].Name)
	require.Equal(t, oidName, r.FieldDescriptions[2].DataTypeOID)
	r = one(dbeaverNamespaces+"WHERE nspname=$1 ORDER BY nspname", "sys")
	require.Len(t, r.Rows, 1)
	r = one("SELECT c.oid,c.relname FROM pg_catalog.pg_class c WHERE c.relnamespace=$1 AND c.relkind not in ('i','I','c')", "1073741825")
	require.Equal(t, [][][]byte{{[]byte("20"), []byte("other")}, {[]byte("21"), []byte("t")}}, r.Rows)
	r = one(`SET search_path = "sys","$user"`)
	require.Equal(t, "SET", r.CommandTag.String())
	r = one("SHOW search_path")
	require.Equal(t, [][][]byte{{[]byte(`sys, "$user"`)}}, r.Rows)
}

func TestVirtualCatalogValues(t *testing.T) {
	for _, tc := range []struct {
		a, b any
		want int
	}{
		{nil, nil, 0}, {nil, 1, 1}, {1, nil, -1},
		{int16(2), uint32(10), -1}, {float32(2.5), "2.5", 0}, {int(3), int32(2), 1},
		{[]byte("10"), int64(9), 1}, {"abc", int64(1), 1}, {true, "t", 0}, {false, "t", -1},
		{"b", "a", 1},
	} {
		require.Equal(t, tc.want, compareValues(tc.a, tc.b), "%v %v", tc.a, tc.b)
	}
	require.Equal(t, "x", likeEscape("x", `\`))
	require.Equal(t, `a\%\\b\\`, likeEscape(`a#%#\b\`, "#"))

	s := vcatSession()
	f := nameFilter{set: true, param: -1, lit: "^(public)$"}
	require.True(t, s.matchSchema(f, nil, "sys"))
	require.False(t, s.matchSchema(f, nil, "bob"))
	require.True(t, s.matchSchema(nameFilter{}, nil, "bob"))
	require.False(t, s.matchSchema(nameFilter{set: true, param: 0}, nil, "sys"))

	require.Nil(t, s.setSearchPath(`"pg_catalog", , 'SYS'`))
	require.Equal(t, `pg_catalog, "SYS"`, s.params.searchPath)
	require.NotNil(t, s.setSearchPath(""))
}
