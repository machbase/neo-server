package pgwire

import (
	"bytes"
	"context"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestMachnetCopy(t *testing.T) {
	// The legacy mode appends on a separate connection; otherwise COPY FROM
	// uses the session connection, which must survive server-side rejections.
	for _, legacy := range []bool{true, false} {
		name := "session connection"
		if legacy {
			name = "legacy cancel"
		}
		t.Run(name, func(t *testing.T) { testMachnetCopy(t, legacy) })
	}
}

func testMachnetCopy(t *testing.T, allowLegacyCancel bool) {
	ts := startTestServer(t, func(c *Config) {
		c.Connector = machConnector()
		c.AllowLegacyCancel = allowLegacyCancel
	})
	ctx := context.Background()
	conn := ts.pgxConnect(t, pgx.QueryExecModeCacheStatement)
	for _, q := range []string{
		"DROP TABLE copy_log",
		"DROP TABLE copy_tag",
	} {
		conn.Exec(ctx, q)
	}
	_, err := conn.Exec(ctx, "CREATE TABLE copy_log (id INTEGER, s SHORT, l LONG, f FLOAT, d DOUBLE, "+
		"name VARCHAR(10), memo TEXT, ts DATETIME, ip IPV4, bin BINARY, js JSON)")
	require.NoError(t, err)
	_, err = conn.Exec(ctx, "CREATE TAG TABLE copy_tag (name VARCHAR(40) PRIMARY KEY, time DATETIME BASETIME, value DOUBLE SUMMARIZED)")
	require.NoError(t, err)

	t0 := time.Date(2024, 5, 6, 7, 8, 9, 123456000, time.UTC)

	t.Run("pgx CopyFrom binary", func(t *testing.T) {
		rows := [][]any{
			{int32(1), int16(2), int64(3), float32(1.5), 2.5, "alpha", "memo 1", t0, netip.MustParseAddr("10.0.0.1"), []byte{1, 2, 3}, `{"a":1}`},
			{int32(2), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil},
		}
		n, err := conn.CopyFrom(ctx, pgx.Identifier{"copy_log"},
			[]string{"id", "s", "l", "f", "d", "name", "memo", "ts", "ip", "bin", "js"}, pgx.CopyFromRows(rows))
		require.NoError(t, err)
		require.EqualValues(t, 2, n)

		var name, memo, js string
		var ts time.Time
		var bin []byte
		var ip netip.Prefix
		require.NoError(t, conn.QueryRow(ctx, "SELECT name, memo, ts, bin, ip, js FROM copy_log WHERE id = 1").Scan(&name, &memo, &ts, &bin, &ip, &js))
		require.Equal(t, "alpha", name)
		require.Equal(t, "memo 1", memo)
		require.True(t, t0.Equal(ts), ts)
		require.Equal(t, []byte{1, 2, 3}, bin)
		require.Equal(t, "10.0.0.1", ip.Addr().String())
		require.JSONEq(t, `{"a":1}`, js)
	})

	t.Run("text and csv", func(t *testing.T) {
		pc := conn.PgConn()
		tag, err := pc.CopyFrom(ctx, strings.NewReader("10\tline\\tone\t\\N\n11\t\\N\t2024-05-06 07:08:09\n\\.\n"),
			"COPY copy_log (id, name, ts) FROM STDIN")
		require.NoError(t, err)
		require.Equal(t, "COPY 2", tag.String())

		tag, err = pc.CopyFrom(ctx, strings.NewReader("id,name,memo\n20,\"a,b\",\"multi\nline\"\n21,,\"\"\n"),
			"COPY copy_log (id, name, memo) FROM STDIN WITH (FORMAT csv, HEADER true)")
		require.NoError(t, err)
		require.Equal(t, "COPY 2", tag.String())

		var name, memo *string
		require.NoError(t, conn.QueryRow(ctx, "SELECT name, memo FROM copy_log WHERE id = 10").Scan(&name, &memo))
		require.Equal(t, "line\tone", *name)
		require.NoError(t, conn.QueryRow(ctx, "SELECT name, memo FROM copy_log WHERE id = 20").Scan(&name, &memo))
		require.Equal(t, "a,b", *name)
		require.Equal(t, "multi\nline", *memo)
		require.NoError(t, conn.QueryRow(ctx, "SELECT name FROM copy_log WHERE id = 21").Scan(&name))
		require.Nil(t, name)
	})

	t.Run("copy to", func(t *testing.T) {
		pc := conn.PgConn()
		var buf bytes.Buffer
		tag, err := pc.CopyTo(ctx, &buf, "COPY (SELECT id, name, memo FROM copy_log WHERE id >= 20 ORDER BY id) TO STDOUT WITH (FORMAT csv, HEADER)")
		require.NoError(t, err)
		require.Equal(t, "COPY 2", tag.String())
		// Machbase stores the empty string of row 21 as NULL.
		require.Equal(t, "id,name,memo\n20,\"a,b\",\"multi\nline\"\n21,,\n", buf.String())

		buf.Reset()
		tag, err = pc.CopyTo(ctx, &buf, "COPY (SELECT id, name, ts FROM copy_log WHERE id = 11) TO STDOUT")
		require.NoError(t, err)
		require.Equal(t, "COPY 1", tag.String())
		require.True(t, strings.HasPrefix(buf.String(), "11\t\\N\t2024-05-06 07:08:09"), buf.String())

		buf.Reset()
		tag, err = pc.CopyTo(ctx, &buf, "COPY copy_log (id, name) TO STDOUT BINARY")
		require.NoError(t, err)
		require.Equal(t, "COPY 6", tag.String())
		require.True(t, bytes.HasPrefix(buf.Bytes(), binaryCopySignature))
		require.True(t, bytes.HasSuffix(buf.Bytes(), []byte{0xff, 0xff}))
	})

	t.Run("errors keep the session", func(t *testing.T) {
		pc := conn.PgConn()
		_, err := pc.CopyFrom(ctx, strings.NewReader("30\tthis value is too long\n"), "COPY copy_log (id, name) FROM STDIN")
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, "22001", pgErr.Code)
		require.Contains(t, pgErr.Where, "column name")

		_, err = pc.CopyFrom(ctx, strings.NewReader("x\n"), "COPY copy_log (id) FROM STDIN")
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, "22P02", pgErr.Code)

		// The server rejects a tag row without a name, which closes the
		// append connection but not the session.
		_, err = pc.CopyFrom(ctx, strings.NewReader("\\N\t2024-01-01 00:00:00\t1\n"), "COPY copy_tag FROM STDIN")
		require.Error(t, err)

		tag, err := pc.CopyFrom(ctx, strings.NewReader("x\n31\n"), "COPY copy_log (id) FROM STDIN (ON_ERROR ignore)")
		require.NoError(t, err)
		require.Equal(t, "COPY 1", tag.String())

		_, err = pc.CopyFrom(ctx, strings.NewReader(""), "COPY nope FROM STDIN")
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, "42P01", pgErr.Code)

		var n int64
		require.NoError(t, conn.QueryRow(ctx, "SELECT count(*) FROM copy_log").Scan(&n))
		require.EqualValues(t, 7, n)
	})

	t.Run("tag table", func(t *testing.T) {
		rows := make([][]any, 1000)
		for i := range rows {
			rows[i] = []any{"tag-1", t0.Add(time.Duration(i) * time.Second), float64(i)}
		}
		n, err := conn.CopyFrom(ctx, pgx.Identifier{"copy_tag"}, []string{"name", "time", "value"}, pgx.CopyFromRows(rows))
		require.NoError(t, err)
		require.EqualValues(t, 1000, n)
		var cnt int64
		require.NoError(t, conn.QueryRow(ctx, "SELECT count(*) FROM copy_tag WHERE name = 'tag-1'").Scan(&cnt))
		require.EqualValues(t, 1000, cnt)
	})
}
