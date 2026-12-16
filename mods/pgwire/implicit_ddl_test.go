package pgwire

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestMachnetImplicitDDL(t *testing.T) {
	ts := startMachServer(t)
	ctx := context.Background()
	cfg := ts.connConfig(t)
	var notices []string
	cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) { notices = append(notices, n.Message) }
	a, err := pgconn.ConnectConfig(ctx, cfg)
	require.NoError(t, err)
	defer a.Close(ctx)
	b := ts.pgxConnect(t, 0).PgConn()
	run := func(c *pgconn.PgConn, q string) [][]string {
		r, e := execSimple(c, q)
		require.NoError(t, e, q)
		return toMetaResult(t, r[0]).rows
	}
	rows := func() [][]string { return run(b, "select id from pgddl49 order by id") }
	run(b, "create table pgddl49(id integer)")
	defer execSimple(b, "drop table pgddl49")
	defer execSimple(b, "drop table pgnew49")
	run(a, "begin")
	t0 := run(a, "select to_timestamp(now())")
	run(a, "insert into pgddl49 values(1)")
	_, err = a.Prepare(ctx, "ddl", "create table pgnew49(id integer)", nil)
	require.NoError(t, err)
	require.Empty(t, rows())
	r := a.ExecPrepared(ctx, "ddl", nil, nil, nil).Read()
	require.NoError(t, r.Err)
	require.Equal(t, "CREATE TABLE", r.CommandTag.String())
	require.Equal(t, byte('T'), a.TxStatus())
	require.Len(t, notices, 1)
	require.Contains(t, notices[0], "commits")
	require.Equal(t, [][]string{{"1"}}, rows())
	require.Equal(t, t0, run(a, "select to_timestamp(now())"))
	run(a, "insert into pgddl49 values(2)")
	run(a, "rollback")
	require.Equal(t, byte('I'), a.TxStatus())
	require.Equal(t, [][]string{{"1"}}, rows())
	run(a, "begin")
	run(a, "insert into pgddl49 values(3)")
	_, err = execSimple(a, "create table pgnew49(id integer)")
	require.Equal(t, "42P07", pgErrCode(err))
	require.Equal(t, byte('E'), a.TxStatus())
	_, err = execSimple(a, "select 1")
	require.Equal(t, "25P02", pgErrCode(err))
	run(a, "rollback")
	require.Equal(t, [][]string{{"1"}, {"3"}}, rows())
	run(a, "begin")
	run(a, "insert into pgddl49 values(4)")
	run(a, "savepoint s")
	_, err = execSimple(a, "truncate table pgddl49")
	require.Equal(t, "25001", pgErrCode(err))
	run(a, "rollback to savepoint s")
	run(a, "release savepoint s")
	run(a, "declare cr cursor for select id from pgddl49")
	_, err = execSimple(a, "drop table pgnew49")
	require.Equal(t, "25001", pgErrCode(err))
	run(a, "rollback")
	require.Equal(t, [][]string{{"1"}, {"3"}}, rows())
	run(a, "begin")
	run(a, "truncate table pgddl49")
	run(a, "rollback")
	require.Empty(t, rows())
	require.Len(t, notices, 2)
}
