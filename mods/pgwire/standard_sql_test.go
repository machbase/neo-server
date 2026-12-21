package pgwire

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/require"
)

func TestMachnetStandardSQL(t *testing.T) {
	ts := startMachServer(t)
	pc := ts.pgxConnect(t, 0).PgConn()
	ctx := context.Background()
	sql := func(q string) [][]string {
		r, err := pc.Exec(ctx, q).ReadAll()
		require.NoError(t, err, q)
		return toMetaResult(t, r[0]).rows
	}
	q := "select true, date '2000-01-02', time '23:59:59.999999999', current_timestamp, current_date, localtime"
	for _, f := range []int16{0, 1} {
		r := pc.ExecParams(ctx, q, nil, nil, nil, []int16{f}).Read()
		require.NoError(t, r.Err)
		for i, oid := range []uint32{16, 1082, 1083, 1184, 1082, 1083} {
			require.Equal(t, oid, r.FieldDescriptions[i].DataTypeOID)
		}
		if f == 0 {
			require.Equal(t, []string{"t", "2000-01-02", "23:59:59.999999"}, toMetaResult(t, r).rows[0][:3])
		} else {
			require.Equal(t, []byte{1}, r.Rows[0][0])
			require.Equal(t, uint32(1), binary.BigEndian.Uint32(r.Rows[0][1]))
			require.Equal(t, uint64(86399999999), binary.BigEndian.Uint64(r.Rows[0][2]))
		}
	}
	for _, f := range []int16{0, 1} {
		args := [][]byte{[]byte("false"), []byte("2000-01-02"), []byte("01:02:03.123456")}
		if f == 1 {
			args = [][]byte{{0}, {0, 0, 0, 1}, binary.BigEndian.AppendUint64(nil, 3723123456)}
		}
		r := pc.ExecParams(ctx, "select cast($1 as boolean),cast($2 as date),cast($3 as time)", args, []uint32{16, 1082, 1083}, []int16{f}, nil).Read()
		require.Equal(t, []string{"f", "2000-01-02", "01:02:03.123456"}, toMetaResult(t, r).rows[0])
	}
	r := pc.ExecParams(ctx, "select cast($1 as boolean),cast($2 as date),cast($3 as time)", [][]byte{nil, nil, nil}, []uint32{16, 1082, 1083}, nil, []int16{1}).Read()
	require.NoError(t, r.Err)
	require.Equal(t, [][]byte{nil, nil, nil}, r.Rows[0])
	if dir := os.Getenv("MACHBASE_TEST_ZONEINFO"); dir != "" {
		home := "testsuite_tmp/machbase/share"
		require.NoError(t, os.MkdirAll(home, 0755))
		require.NoError(t, os.Symlink(dir, filepath.Join(home, "zoneinfo")))
		defer os.Remove(filepath.Join(home, "zoneinfo"))
		sql("SET TIME ZONE 'America/New_York'")
		zoneQuery := "select cast(to_date('2024-01-01T02:00:00Z') as date)"
		require.Equal(t, "2023-12-31", sql(zoneQuery)[0][0])
		_, err := pc.Exec(ctx, "SET TIME ZONE 'Unknown/Bogus'").ReadAll()
		require.Error(t, err)
		require.Equal(t, "2023-12-31", sql(zoneQuery)[0][0])
		sql("RESET TIME ZONE")
		require.Equal(t, "2024-01-01", sql(zoneQuery)[0][0])
	}
	sql("create volatile table pgpage45 (id integer primary key)")
	defer sql("drop table pgpage45")
	for i := 1; i <= 10; i++ {
		sql(fmt.Sprintf("insert into pgpage45 values (%d)", i))
	}
	page := "select id from pgpage45 order by id nulls last offset $1 rows fetch next $2 rows only"
	_, err := pc.Prepare(ctx, "page45", page, []uint32{23, 23})
	require.NoError(t, err)
	bad := pc.ExecPrepared(ctx, "page45", [][]byte{[]byte("-1"), []byte("2")}, nil, nil).Read()
	var pgErr *pgconn.PgError
	require.ErrorAs(t, bad.Err, &pgErr)
	require.Equal(t, "2201X", pgErr.Code)
	msgs := roundTrip(t, pc,
		&pgproto3.Bind{PreparedStatement: "page45", Parameters: [][]byte{[]byte("2"), []byte("5")}},
		&pgproto3.Describe{ObjectType: 'P'},
		&pgproto3.Execute{MaxRows: 2},
		&pgproto3.Execute{MaxRows: 2},
		&pgproto3.Execute{MaxRows: 2},
	)
	var got []string
	for _, msg := range msgs {
		switch m := msg.(type) {
		case *pgproto3.DataRow:
			got = append(got, string(m.Values[0]))
		case *pgproto3.PortalSuspended:
			got = append(got, "pause")
		case *pgproto3.ErrorResponse:
			t.Fatal(m.Message)
		}
	}
	require.Equal(t, []string{"3", "4", "pause", "5", "6", "pause", "7"}, got)
}
