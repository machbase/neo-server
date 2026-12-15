package pgwire

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"
)

// indexExec adds to vcatExec a transaction table TX (31) and a log table LG
// (35) of SYS, a volatile table VOL (33) of BOB, and their indexes.
func indexExec(sql string) (Result, error) {
	colRows := map[int64][][]any{
		31: {
			{"_ARRIVAL_TIME", int32(6), int64(8), int32(0), int32(0), int64(0), int64(100)},
			{"ID", int32(12), int64(8), int32(0), int32(0), int64(colFlagPrimaryKey | colFlagNotNull), int64(101)},
			{"A", int32(8), int64(4), int32(0), int32(0), int64(colFlagNotNull), int64(102)},
			{"B", int32(5), int64(20), int32(0), int32(0), int64(0), int64(103)},
		},
		33: {
			{"K", int32(5), int64(20), int32(0), int32(0), int64(colFlagPrimaryKey), int64(201)},
			{"V", int32(20), int64(8), int32(0), int32(0), int64(0), int64(202)},
		},
		35: {
			{"_ARRIVAL_TIME", int32(6), int64(8), int32(0), int32(0), int64(0), int64(300)},
			{"MSG", int32(5), int64(100), int32(0), int32(0), int64(0), int64(301)},
			{"LVL", int32(8), int64(4), int32(0), int32(0), int64(0), int64(302)},
		},
	}
	switch strings.ToLower(sql) {
	case "select name, id, type, user_id from m$sys_tables":
		res, _ := vcatExec(sql)
		fr := res.(*fakeResult)
		fr.rows = append(fr.rows,
			[]any{"TX", int64(31), int32(8), int32(1)},
			[]any{"VOL", int64(33), int32(3), int32(2)},
			[]any{"LG", int64(35), int32(0), int32(1)})
		return fr, nil
	case "select table_id, name, type, length, precision, scale, flag, id from m$sys_columns order by table_id, id":
		res, _ := vcatExec(sql)
		fr := res.(*fakeResult)
		for _, id := range []int64{31, 33, 35} {
			for _, r := range colRows[id] {
				fr.rows = append(fr.rows, append([]any{id}, r...))
			}
		}
		return fr, nil
	case "select id, name, table_id, type, rdb_kind from m$sys_indexes":
		return &fakeResult{kind: "select", cols: testIndexCols, rows: [][]any{
			{int64(32), "TX_PK", int64(31), int32(8), "PRIMARY"},
			{int64(34), "TX_U", int64(31), int32(8), "UNIQUE"},
			{int64(36), "__PK_IDX_VOL_1", int64(33), int32(8), ""},
			{int64(38), "LG_KW", int64(35), int32(9), nil},
			{int64(40), "LG_IDX", int64(35), int32(6), ""},
			{int64(42), "_T_META_IDX", int64(22), int32(8), ""},
			{int64(44), "NO_COLS", int64(35), int32(6), ""},
			{"bad"},
		}}, nil
	case "select index_id, col_id, ordinal_position from m$sys_index_columns":
		return &fakeResult{kind: "select", cols: testIndexColumnCols, rows: [][]any{
			{int64(32), int64(101), int32(1)},
			{int64(34), int64(102), int32(2)},
			{int64(34), int64(103), int32(1)},
			{int64(36), int64(201), int32(1)},
			{int64(38), int64(301), int32(1)},
			{int64(40), int64(302), int32(1)},
			{int64(42), int64(1), int32(1)},
			{int64(99), int64(1), int32(1)},
			{"bad"},
		}}, nil
	}
	for id, rows := range colRows {
		if strings.EqualFold(sql, "SELECT NAME, TYPE, LENGTH, PRECISION, SCALE, FLAG, ID FROM M$SYS_COLUMNS WHERE TABLE_ID = "+
			strconv.FormatInt(id, 10)+" ORDER BY ID") {
			return &fakeResult{kind: "select", cols: testColumnsCols, rows: rows}, nil
		}
	}
	return vcatExec(sql)
}

func indexSession() *session {
	s := vcatSession()
	s.db = &fakeDB{alive: true, exec: indexExec}
	return s
}

// DBeaver 26.3.0 PostgreSchema.IndexCache and ConstraintCache queries.
const (
	dbeaverIndexes = `SELECT i.*,i.indkey as keys,c.relname,c.relnamespace,c.relam,c.reltablespace,tc.relname as tabrelname,dsc.description,pg_catalog.pg_get_expr(i.indpred, i.indrelid) as pred_expr,pg_catalog.pg_get_expr(i.indexprs, i.indrelid, true) as expr,pg_catalog.pg_relation_size(i.indexrelid) as index_rel_size,pg_catalog.pg_stat_get_numscans(i.indexrelid) as index_num_scans FROM pg_catalog.pg_index i
INNER JOIN pg_catalog.pg_class c ON c.oid=i.indexrelid
INNER JOIN pg_catalog.pg_class tc ON tc.oid=i.indrelid
LEFT OUTER JOIN pg_catalog.pg_description dsc ON i.indexrelid=dsc.objoid
WHERE `
	dbeaverConstraints = `SELECT c.oid,c.*,t.relname as tabrelname,rt.relnamespace as refnamespace,d.description, case when c.contype='c' then "substring"(pg_get_constraintdef(c.oid), 7) else null end consrc_copy
FROM pg_catalog.pg_constraint c
INNER JOIN pg_catalog.pg_class t ON t.oid=c.conrelid
LEFT OUTER JOIN pg_catalog.pg_class rt ON rt.oid=c.confrelid
LEFT OUTER JOIN pg_catalog.pg_description d ON d.objoid=c.oid AND d.objsubid=0 AND d.classoid='pg_constraint'::regclass
WHERE `
)

func TestVirtualCatalogIndexes(t *testing.T) {
	s := indexSession()
	names, rows := vcatQuery(t, s, dbeaverIndexes+" i.indrelid=$1 ORDER BY tabrelname, c.relname", int64(31))
	require.Equal(t, []any{"tx_pk", "tx_u"}, vcatColumn(t, names, rows, "relname"))
	require.Equal(t, []any{"1", "3 2"}, vcatColumn(t, names, rows, "keys"))
	require.Equal(t, []any{"0", "0 0"}, vcatColumn(t, names, rows, "indclass"))
	require.Equal(t, []any{true, true}, vcatColumn(t, names, rows, "indisunique"))
	require.Equal(t, []any{true, false}, vcatColumn(t, names, rows, "indisprimary"))
	require.Equal(t, []any{int16(1), int16(2)}, vcatColumn(t, names, rows, "indnatts"))
	require.Equal(t, []any{amBtreeOid, amBtreeOid}, vcatColumn(t, names, rows, "relam"))
	require.Equal(t, []any{"tx", "tx"}, vcatColumn(t, names, rows, "tabrelname"))
	for _, col := range []string{"pred_expr", "expr", "index_rel_size", "index_num_scans", "description", "indexprs"} {
		require.Equal(t, []any{nil, nil}, vcatColumn(t, names, rows, col), col)
	}

	names, rows = vcatQuery(t, s, dbeaverIndexes+" c.relnamespace=$1 ORDER BY tabrelname, c.relname", int64(userSchemaOid(1)))
	require.Equal(t, []any{"lg_idx", "lg_kw", "tx_pk", "tx_u"}, vcatColumn(t, names, rows, "relname"))
	require.Equal(t, []any{false, false, true, true}, vcatColumn(t, names, rows, "indisunique"))
	require.Equal(t, []any{"2", "1", "1", "3 2"}, vcatColumn(t, names, rows, "keys"))

	names, rows = vcatQuery(t, s, dbeaverIndexes+" c.relnamespace=$1 ORDER BY tabrelname, c.relname", int64(userSchemaOid(2)))
	require.Equal(t, []any{"__pk_idx_vol_1"}, vcatColumn(t, names, rows, "relname"))
	require.Equal(t, []any{true}, vcatColumn(t, names, rows, "indisprimary"))

	// Index relations in pg_class, and relhasindex of the tables.
	names, rows = vcatQuery(t, s, "select relname, relkind, relam, relnatts, relnamespace from pg_class where oid = 34")
	require.Equal(t, []string{"relname", "relkind", "relam", "relnatts", "relnamespace"}, names)
	require.Equal(t, [][]any{{"tx_u", "i", amBtreeOid, int16(2), userSchemaOid(1)}}, rows)
	_, rows = vcatQuery(t, s, "select relname, relhasindex from pg_class where relnamespace = $1 and relkind not in ('i','I','c') order by relname",
		int64(userSchemaOid(1)))
	require.Equal(t, [][]any{{"lg", true}, {"other", false}, {"t", false}, {"tx", true}}, rows)
	_, rows = vcatQuery(t, s, "select relname from pg_class where relkind = 'i' and relnamespace = $1", int64(userSchemaOid(2)))
	require.Equal(t, [][]any{{"__pk_idx_vol_1"}}, rows)
	_, rows = vcatQuery(t, s, "select relname from pg_class where relkind = 'r' and oid = 33")
	require.Equal(t, [][]any{{"vol"}}, rows)

	// The NOT NULL and PRIMARY KEY columns.
	_, rows = vcatQuery(t, s, "select attname, attnotnull from pg_attribute where attrelid = 31 order by attnum")
	require.Equal(t, [][]any{{"id", true}, {"a", true}, {"b", false}}, rows)

	names, rows = vcatQuery(t, s, "SELECT am.oid,am.* FROM pg_catalog.pg_am am \nORDER BY am.oid")
	require.Equal(t, []string{"oid", "oid", "amname", "amhandler", "amtype"}, names)
	require.Equal(t, []any{"heap", "btree"}, vcatColumn(t, names, rows, "amname"))
}

func TestVirtualCatalogConstraints(t *testing.T) {
	s := indexSession()
	names, rows := vcatQuery(t, s, dbeaverConstraints+"t.relnamespace=$1\nORDER BY c.oid", int64(userSchemaOid(1)))
	require.Equal(t, []any{"tx_pk", "tx_u"}, vcatColumn(t, names, rows, "conname"))
	require.Equal(t, []any{constraintOidBase + 32, constraintOidBase + 34}, vcatColumn(t, names, rows, "oid"))
	require.Equal(t, []any{"p", "u"}, vcatColumn(t, names, rows, "contype"))
	require.Equal(t, []any{[]int16{1}, []int16{3, 2}}, vcatColumn(t, names, rows, "conkey"))
	require.Equal(t, []any{uint32(32), uint32(34)}, vcatColumn(t, names, rows, "conindid"))
	require.Equal(t, []any{"tx", "tx"}, vcatColumn(t, names, rows, "tabrelname"))
	require.Equal(t, []any{nil, nil}, vcatColumn(t, names, rows, "refnamespace"))
	require.Equal(t, []any{nil, nil}, vcatColumn(t, names, rows, "consrc_copy"))
	require.Equal(t, "consrc_copy", names[len(names)-1])

	names, rows = vcatQuery(t, s, dbeaverConstraints+"c.conrelid=$1\nORDER BY c.oid", int64(33))
	require.Equal(t, []any{"__pk_idx_vol_1"}, vcatColumn(t, names, rows, "conname"))
	require.Equal(t, []any{userSchemaOid(2)}, vcatColumn(t, names, rows, "connamespace"))
	_, rows = vcatQuery(t, s, "select conname from pg_constraint where oid = $1", int64(constraintOidBase+34))
	require.Equal(t, [][]any{{"tx_u"}}, rows)
	_, rows = vcatQuery(t, s, dbeaverConstraints+"c.conrelid=$1\nORDER BY c.oid", int64(21))
	require.Empty(t, rows, "a tag table has no constraint")
}

func TestIndexDefinitions(t *testing.T) {
	s := indexSession()
	def := func(sql string, params ...any) (string, any) {
		t.Helper()
		cq := matchCatalog(tokenize(sql))
		require.NotNil(t, cq, sql)
		res, perr := cq.run(s, params)
		require.Nil(t, perr)
		rows := drain(t, res)
		require.Len(t, rows, 1)
		return cq.cols[0].Name, rows[0][0]
	}
	for _, tc := range []struct {
		sql    string
		params []any
		want   any
	}{
		{"SELECT pg_catalog.pg_get_indexdef($1)", []any{int64(32)}, "CREATE UNIQUE INDEX tx_pk ON sys.tx (id)"},
		{"SELECT pg_catalog.pg_get_indexdef($1)", []any{[]byte("34")}, "CREATE UNIQUE INDEX tx_u ON sys.tx (b, a)"},
		{"select pg_get_indexdef(38)", nil, "CREATE KEYWORD INDEX lg_kw ON sys.lg (msg)"},
		{"select pg_get_indexdef(40);", nil, "CREATE INDEX lg_idx ON sys.lg (lvl)"},
		{"select pg_get_indexdef(36)", nil, "CREATE UNIQUE INDEX __pk_idx_vol_1 ON bob.vol (k)"},
		{"select pg_catalog.pg_get_indexdef($1, $2, true)", []any{int64(34), int64(2)}, "a"},
		{"select pg_catalog.pg_get_indexdef($1, $2, true)", []any{int64(34), int64(3)}, ""},
		{"SELECT pg_catalog.pg_get_constraintdef($1)", []any{int64(constraintOidBase + 32)}, "PRIMARY KEY (id)"},
		{"SELECT pg_catalog.pg_get_constraintdef($1, true)", []any{int64(constraintOidBase + 34)}, "UNIQUE (b, a)"},
		{"SELECT pg_catalog.pg_get_constraintdef($1)", []any{int64(32)}, nil},
		{"SELECT pg_catalog.pg_get_constraintdef($1)", []any{int64(constraintOidBase + 40)}, nil},
		{"SELECT pg_catalog.pg_get_indexdef($1)", []any{int64(999)}, nil},
		{"SELECT pg_catalog.pg_get_indexdef($1)", []any{nil}, nil},
	} {
		label, got := def(tc.sql, tc.params...)
		require.Equal(t, tc.want, got, tc.sql)
		require.True(t, strings.HasPrefix(label, "pg_get_"), label)
	}
	label, _ := def("select pg_get_indexdef(40) as ddl")
	require.Equal(t, "ddl", label)

	for _, sql := range []string{
		"select pg_get_indexdef(i.indexrelid) from pg_index i",
		"select pg_get_indexdef(indexrelid)",
		"select pg_get_indexdef(1, 2)",
		"select pg_get_constraintdef(1, true, 3)",
		"select pg_get_viewdef(1)",
		"select pg_get_indexdef 1",
	} {
		require.Nil(t, matchDefinitionFunc(trimSemicolon(tokenize(sql))), sql)
	}
}

func TestIndexMetadataFallback(t *testing.T) {
	// Without RDB_KIND only the __PK_IDX_ primary keys are known.
	s := indexSession()
	s.db = &fakeDB{alive: true, exec: func(sql string) (Result, error) {
		switch sql {
		case "SELECT ID, NAME, TABLE_ID, TYPE, RDB_KIND FROM M$SYS_INDEXES":
			return nil, &DBError{Code: machbaseColumnNotFoundCode, Message: "Column RDB_KIND does not exist."}
		case "SELECT ID, NAME, TABLE_ID, TYPE FROM M$SYS_INDEXES":
			res, _ := indexExec("SELECT ID, NAME, TABLE_ID, TYPE, RDB_KIND FROM M$SYS_INDEXES")
			fr := res.(*fakeResult)
			for i, r := range fr.rows {
				if len(r) > 4 {
					fr.rows[i] = r[:4]
				}
			}
			return fr, nil
		}
		return indexExec(sql)
	}}
	_, rows := vcatQuery(t, s, "select conname, contype from pg_constraint order by conname")
	require.Equal(t, [][]any{{"__pk_idx_vol_1", "p"}}, rows)
	_, rows = vcatQuery(t, s, "select indexrelid, indisunique from pg_index where indrelid = 31 order by indexrelid")
	require.Equal(t, [][]any{{uint32(32), false}, {uint32(34), false}}, rows)

	// Metadata permission errors must not look like an empty set of indexes.
	for _, stage := range []string{"M$SYS_INDEXES", "M$SYS_INDEX_COLUMNS"} {
		s.db = &fakeDB{alive: true, exec: func(sql string) (Result, error) {
			if strings.Contains(sql, stage) {
				return nil, &DBError{Code: 2830, Message: "no privilege"}
			}
			return indexExec(sql)
		}}
		for _, q := range []string{"select indexrelid from pg_index", "select relname from pg_class where relhasindex"} {
			_, e := matchCatalog(tokenize(q)).run(s, nil)
			require.NotNil(t, e, stage)
			require.Equal(t, "42501", e.Code, stage)
		}
	}

	// Snapshot and column failures are errors.
	for _, stage := range []string{"M$SYS_TABLES", "M$SYS_COLUMNS"} {
		s.db = &fakeDB{alive: true, exec: func(sql string) (Result, error) {
			if strings.Contains(sql, stage) {
				return nil, &DBError{Code: machbaseQueryCanceledCode, Message: "catalog canceled"}
			}
			return indexExec(sql)
		}}
		for _, sql := range []string{"select indexrelid from pg_index", "select conname from pg_constraint", "select pg_get_indexdef(32)"} {
			cq := matchCatalog(tokenize(sql))
			require.NotNil(t, cq, sql)
			_, perr := cq.run(s, nil)
			require.NotNil(t, perr, stage+": "+sql)
		}
		if stage == "M$SYS_TABLES" {
			for _, sql := range []string{"select relname from pg_class", "select pg_get_constraintdef(1)"} {
				_, perr := matchCatalog(tokenize(sql)).run(s, nil)
				require.NotNil(t, perr, sql)
			}
		}
	}
}

// TestDBeaverIndexesWire checks the wire encoding of the index and
// constraint rows: int2vector as text and conkey as int2[].
func TestDBeaverIndexesWire(t *testing.T) {
	ts := startExecServer(t, indexExec)
	conn := ts.mustConnect(t)
	ctx := context.Background()
	for _, format := range []int16{0, 1} {
		r := conn.ExecParams(ctx, dbeaverConstraints+"c.conrelid=$1 ORDER BY c.oid", [][]byte{[]byte("31")}, nil, nil, []int16{format}).Read()
		require.NoError(t, r.Err)
		require.Len(t, r.Rows, 2)
		var conkey int
		for i, fd := range r.FieldDescriptions {
			if fd.Name == "conkey" {
				conkey = i
				require.Equal(t, oidInt2Array, fd.DataTypeOID)
			}
		}
		if format == 0 {
			require.Equal(t, "{3,2}", string(r.Rows[1][conkey]))
		} else {
			var got []int16
			require.NoError(t, pgtype.NewMap().Scan(oidInt2Array, 1, r.Rows[1][conkey], &got))
			require.Equal(t, []int16{3, 2}, got)
		}
	}
	r := conn.ExecParams(ctx, "SELECT pg_catalog.pg_get_indexdef($1)", [][]byte{[]byte("34")}, nil, nil, nil).Read()
	require.NoError(t, r.Err)
	require.Equal(t, [][][]byte{{[]byte("CREATE UNIQUE INDEX tx_u ON sys.tx (b, a)")}}, r.Rows)
}

// catalogDB models a 4.0.5 connection without coupling third-party DBConn
// implementations to the native version API.
type catalogDB struct{ *fakeDB }

func (*catalogDB) catalogCapabilities() (bool, bool) { return true, true }

func TestScopedIndexMetadata(t *testing.T) {
	s := vcatSession()
	s.db = &catalogDB{&fakeDB{alive: true, exec: func(query string) (Result, error) {
		var rows [][]any
		switch query {
		case "SELECT TABLE_ID, META_TABLE_ID, COLUMN_ID, META_COLUMN_ID, COLUMN_ROLE FROM M$SYS_TAG_COLUMNS WHERE DATABASE_ID = 7":
			rows = [][]any{{21, 22, 0, 1, "TAG_NAME"}, {21, 22, 3, 2, "METADATA"}}
		case "SELECT ID, NAME, TABLE_ID, TYPE, RDB_KIND FROM M$SYS_INDEXES WHERE DATABASE_ID = 7":
			rows = [][]any{{0, "LKEY", 31, 8, "PRIMARY"}, {0, "VKEY", 33, 8, "PRIMARY"},
				{41, "__PK_IDX_DECOY", 31, 8, nil}, {42, "SITE", 22, 8, "UNIQUE"},
				{43, "HIDDEN", 22, 8, "PRIMARY"}, {44, "PARTIAL", 22, 8, nil}}
		case "SELECT INDEX_ID, COL_ID, ORDINAL_POSITION, TABLE_ID FROM M$SYS_INDEX_COLUMNS WHERE DATABASE_ID = 7":
			rows = [][]any{{0, 11, 1, 31}, {0, 12, 1, 33}, {41, 19, 1, 31},
				{42, 1, 2, 22}, {42, 2, 1, 22}, {43, 0, 1, 22}, {44, 1, 1, 22}, {44, 0, 2, 22}}
		default:
			t.Fatalf("unscoped query %q", query)
		}
		return &fakeResult{kind: "select", rows: rows}, nil
	}}}
	tables := []tableInfo{{id: 21, databaseID: 7, typ: 6}, {id: 31, databaseID: 7, typ: 4}, {id: 33, databaseID: 7, typ: 3}}
	indexes, e := s.loadIndexes(tables)
	require.Nil(t, e)
	require.Len(t, indexes, 4)
	again, e := s.loadIndexes(tables)
	require.Nil(t, e)
	require.Equal(t, indexes, again)
	require.NotZero(t, indexes[0].oid())
	require.NotEqual(t, indexes[0].oid(), indexes[1].oid())
	require.NotEqual(t, indexes[0].constraintOid(), indexes[1].constraintOid())
	require.Equal(t, "p", indexes[0].kind)
	require.Equal(t, "p", indexes[1].kind)
	require.Equal(t, []int64{11}, indexes[0].colIDs)
	require.Equal(t, []int64{12}, indexes[1].colIDs)
	require.Empty(t, indexes[2].kind)
	require.Equal(t, int64(21), indexes[3].tableID)
	require.Empty(t, indexes[3].kind)
	require.Equal(t, []int64{3, 0}, indexes[3].colIDs)
}
