package pgwire

import (
	"context"
	"math"
	"net"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/machbase/neo-client/v2/api"
	"github.com/machbase/neo-server/v8/spi/machsvr"
	"github.com/stretchr/testify/require"
)

var machTestServer *machsvr.TestServer

func TestMain(m *testing.M) {
	machTestServer = &machsvr.TestServer{}
	machTestServer.StartServer("./testsuite_tmp")
	code := m.Run()
	machTestServer.StopServer()
	os.Exit(code)
}

func machConnector() Connector {
	return MachnetConnector("127.0.0.1", machTestServer.MachPort())
}

// startMachServer starts a listener backed by the real Machbase engine.
func startMachServer(t testing.TB) *testServer {
	return startTestServer(t, func(c *Config) { c.Connector = machConnector() })
}

func (ts *testServer) pgxConnect(t testing.TB, mode pgx.QueryExecMode) *pgx.Conn {
	t.Helper()
	cfg, err := pgx.ParseConfig("postgres://sys:manager@" + ts.addr + "/machbase?sslmode=disable")
	require.NoError(t, err)
	cfg.DefaultQueryExecMode = mode
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close(context.Background()) })
	return conn
}

func drain(t *testing.T, res Result) [][]any {
	t.Helper()
	var rows [][]any
	for {
		row, err := res.Next(context.Background())
		require.NoError(t, err)
		if row == nil {
			break
		}
		rows = append(rows, row)
	}
	require.NoError(t, res.Close())
	return rows
}

func TestMachnetResourceLifecycle(t *testing.T) {
	ctx := testCtx(t)
	db, err := machConnector()(ctx, "SYS", "manager")
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	res, err := db.Exec(ctx, "CREATE TABLE mn_lifecycle (id INTEGER, v DOUBLE[4])")
	require.NoError(t, err)
	require.NoError(t, res.Close())
	t.Cleanup(func() {
		c, err := machConnector()(context.Background(), "SYS", "manager")
		require.NoError(t, err)
		defer c.Close()
		r, err := c.Exec(context.Background(), "DROP TABLE mn_lifecycle")
		require.NoError(t, err)
		require.NoError(t, r.Close())
	})
	res, err = db.Exec(ctx, "SELECT v FROM mn_lifecycle")
	require.NoError(t, err)
	require.Equal(t, api.SqlTypeDoubleArray, res.Columns()[0].Type)
	require.Equal(t, api.SqlTypeDouble, res.Columns()[0].ElemType)
	require.Empty(t, drain(t, res))
	require.NoError(t, res.Close())
	row, err := res.Next(ctx)
	require.NoError(t, err)
	require.Nil(t, row)

	_, err = db.Append(ctx, "MN_LIFECYCLE_MISSING", nil)
	require.Error(t, err)
	for _, sql := range []string{"UPDATE mn_lifecycle SET id = 1", "DELETE FROM mn_lifecycle"} {
		res, err := db.Exec(ctx, sql)
		require.NoError(t, err)
		require.Zero(t, res.RowsAffected())
		if strings.HasPrefix(sql, "UPDATE") {
			require.True(t, res.IsUpdate())
		} else {
			require.True(t, res.IsDelete())
		}
		require.NoError(t, res.Close())
	}
	app, err := db.Append(ctx, "MN_LIFECYCLE", []string{"ID"})
	require.NoError(t, err)
	success, fail, err := app.Close()
	require.NoError(t, err)
	require.Zero(t, success)
	require.Zero(t, fail)
	_, _, err = app.Close()
	require.NoError(t, err)

	p, err := db.Prepare(ctx, "SELECT id FROM mn_lifecycle")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	_, err = p.Execute(ctx, nil)
	require.Error(t, err)
	require.ErrorContains(t, p.Close(), "closed")
	_, err = db.Exec(ctx, "SELECT 1")
	require.Error(t, err)
	_, err = db.Prepare(ctx, "SELECT 1")
	require.Error(t, err)
	_, err = db.Append(ctx, "MN_LIFECYCLE", nil)
	require.Error(t, err)
}

func TestMachnetConn(t *testing.T) {
	ctx := testCtx(t)
	_, err := machConnector()(ctx, "SYS", "wrong")
	require.True(t, isLoginFailure(err), "%v", err)

	db, err := machConnector()(ctx, "SYS", "manager")
	require.NoError(t, err)
	require.True(t, db.Alive())
	require.NotZero(t, db.SessionID())

	res, err := db.Exec(ctx, "CREATE TABLE mn_log (id INTEGER, name VARCHAR(20))")
	require.NoError(t, err)
	require.False(t, res.IsSelect())
	require.NoError(t, res.Close())
	t.Cleanup(func() {
		if db2, err := machConnector()(context.Background(), "SYS", "manager"); err == nil {
			if r, err := db2.Exec(context.Background(), "DROP TABLE mn_log"); err == nil {
				r.Close()
			}
			db2.Close()
		}
	})

	_, err = db.Exec(ctx, "SELEC 1")
	var de *DBError
	require.ErrorAs(t, err, &de)
	_, err = db.Prepare(ctx, "SELECT * FROM no_such_table")
	require.ErrorAs(t, err, &de)

	ins, err := db.Prepare(ctx, "INSERT INTO mn_log VALUES (?, ?)")
	require.NoError(t, err)
	require.False(t, ins.IsSelect())
	require.Len(t, ins.Params(), 2)
	require.Empty(t, ins.Columns())
	for i := range 5 {
		res, err := ins.Execute(ctx, []BindArg{{Type: api.SqlTypeInt32, Value: int32(i)}, {Type: api.SqlTypeString, Value: "n"}})
		require.NoError(t, err)
		require.True(t, res.IsInsert())
		require.False(t, res.IsUpdate())
		require.False(t, res.IsDelete())
		require.EqualValues(t, 1, res.RowsAffected())
		require.NoError(t, res.Close())
	}
	_, err = ins.Execute(ctx, []BindArg{{Type: api.SqlTypeInt32, Value: "x"}, {Type: api.SqlTypeString, Value: "n"}})
	require.Error(t, err)
	require.NoError(t, ins.Close())
	require.NoError(t, ins.Close())
	_, err = ins.Execute(ctx, nil)
	require.Error(t, err)

	res, err = db.Exec(ctx, "SELECT id, name FROM mn_log ORDER BY id")
	require.NoError(t, err)
	require.True(t, res.IsSelect())
	require.Len(t, res.Columns(), 2)
	require.Len(t, drain(t, res), 5)

	// A second Execute while the first result is open uses another handle.
	sel, err := db.Prepare(ctx, "SELECT id FROM mn_log WHERE id >= ? ORDER BY id")
	require.NoError(t, err)
	require.True(t, sel.IsSelect())
	r1, err := sel.Execute(ctx, []BindArg{{Type: api.SqlTypeInt32, Value: int32(0)}})
	require.NoError(t, err)
	row, err := r1.Next(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 0, row[0])
	r2, err := sel.Execute(ctx, []BindArg{{Type: api.SqlTypeInt32, Value: int32(3)}})
	require.NoError(t, err)
	require.Len(t, drain(t, r2), 2)
	require.NoError(t, r1.Close()) // fetch in progress: the primary handle is freed
	r3, err := sel.Execute(ctx, []BindArg{{Type: api.SqlTypeInt32, Value: int32(4)}})
	require.NoError(t, err)
	require.Len(t, drain(t, r3), 1)
	r4, err := sel.Execute(ctx, []BindArg{{Type: api.SqlTypeInt32, Value: int32(4)}})
	require.NoError(t, err)
	require.NoError(t, sel.Close()) // busy: freed when the result closes
	require.Len(t, drain(t, r4), 1)

	require.NoError(t, db.Close())
	require.False(t, db.Alive())
}

func TestMachnetTypes(t *testing.T) {
	ts := startMachServer(t)
	ctx := testCtx(t)
	conn := ts.pgxConnect(t, pgx.QueryExecModeCacheStatement)
	_, err := conn.Exec(ctx, `CREATE TABLE mn_types (
		s SHORT, us USHORT, i INTEGER, ui UINTEGER, l LONG, ul ULONG,
		f FLOAT, d DOUBLE, v VARCHAR(20), tx TEXT, dt DATETIME,
		ip IPV4, ip6 IPV6, j JSON, b BINARY)`)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Exec(context.Background(), "DROP TABLE mn_types") })

	ts1 := time.Date(2026, 12, 8, 1, 2, 3, 456789000, time.UTC)
	insert := "INSERT INTO mn_types VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)"
	_, err = conn.Exec(ctx, insert, int16(1), 2, 3, 4, int64(5), 6, float32(1.5), 2.25, "v1", "text1", ts1,
		netip.MustParseAddr("10.0.0.1"), net.ParseIP("::1"), `{"a":1}`, []byte{1, 2, 3})
	require.NoError(t, err)
	_, err = conn.Exec(ctx, insert, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	require.NoError(t, err)

	// Text parameters and the Machbase "?" placeholder.
	ce := ts.pgxConnect(t, pgx.QueryExecModeExec)
	_, err = ce.Exec(ctx, "INSERT INTO mn_types VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		"7", "8", "9", "10", "11", "9223372036854775808", "3.5", "-Infinity", "v2", "text2",
		"2026-12-08 10:02:03.5+09", "192.168.1.1", "fe80::1", `{"b":2}`, `\x726177`)
	require.NoError(t, err)

	check := func(row []any, tag string) {
		require.EqualValues(t, 1, row[0], tag)
		require.EqualValues(t, 2, row[1], tag)
		require.EqualValues(t, 3, row[2], tag)
		require.EqualValues(t, 4, row[3], tag)
		require.EqualValues(t, 5, row[4], tag)
		require.Equal(t, "6", numericString(row[5].(pgtype.Numeric)), tag)
		require.EqualValues(t, 1.5, row[6], tag)
		require.EqualValues(t, 2.25, row[7], tag)
		require.Equal(t, "v1", row[8], tag)
		require.Equal(t, "text1", row[9], tag)
		require.True(t, ts1.Equal(row[10].(time.Time)), "%s: %v", tag, row[10])
		require.Equal(t, "10.0.0.1", row[11].(netip.Prefix).Addr().Unmap().String(), tag)
		require.Equal(t, "::1", row[12].(netip.Prefix).Addr().String(), tag)
		require.Equal(t, map[string]any{"a": float64(1)}, row[13], tag)
		require.Equal(t, []byte{1, 2, 3}, row[14], tag)
	}
	for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeCacheStatement, pgx.QueryExecModeSimpleProtocol} {
		c := ts.pgxConnect(t, mode)
		rows, err := c.Query(ctx, "SELECT * FROM mn_types WHERE s IS NOT NULL ORDER BY s")
		require.NoError(t, err)
		var all [][]any
		for rows.Next() {
			v, err := rows.Values()
			require.NoError(t, err)
			all = append(all, v)
		}
		require.NoError(t, rows.Err(), "mode %v", mode)
		require.Len(t, all, 2)
		check(all[0], mode.String())
		row := all[1]
		require.Equal(t, "9223372036854775808", numericString(row[5].(pgtype.Numeric)))
		require.True(t, math.IsInf(row[7].(float64), -1))
		require.True(t, time.Date(2026, 12, 8, 1, 2, 3, 500000000, time.UTC).Equal(row[10].(time.Time)))
		require.Equal(t, []byte("raw"), row[14])

		var n int64
		require.NoError(t, c.QueryRow(ctx, "SELECT count(*) FROM mn_types").Scan(&n))
		require.EqualValues(t, 3, n)
	}
}
