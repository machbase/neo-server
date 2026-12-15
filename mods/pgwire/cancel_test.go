package pgwire

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/machbase/neo-client/v2/api"
	"github.com/machbase/neo-client/v2/machnet"
	"github.com/stretchr/testify/require"
)

type cancelDB struct {
	DBConn
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
	fail    bool
}

func (d *cancelDB) SupportsCancel() bool { return true }
func (d *cancelDB) Cancel(ctx context.Context) error {
	if d.calls.Add(1) == 1 {
		close(d.release)
	}
	if d.fail {
		return errors.New("cancel failed")
	}
	return nil
}
func (d *cancelDB) Exec(ctx context.Context, sql string) (Result, error) {
	if sql != "select slow" {
		return d.DBConn.Exec(ctx, sql)
	}
	close(d.entered)
	select {
	case <-d.release:
		return nil, &DBError{Code: machbaseQueryCanceledCode, Message: "canceled"}
	case <-time.After(4 * time.Second):
		return nil, errors.New("cancel was not received")
	}
}

func TestNativeCancelPolicy(t *testing.T) {
	for _, mode := range []string{"native", "compat", "timeout", "failed", "disconnect"} {
		t.Run(mode, func(t *testing.T) {
			d := &cancelDB{entered: make(chan struct{}), release: make(chan struct{}), fail: mode == "failed"}
			var connects atomic.Int32
			ts := startTestServer(t, func(c *Config) {
				c.AllowLegacyCancel = mode == "compat" || d.fail
				orig := c.Connector
				c.Connector = func(ctx context.Context, u, p string) (DBConn, error) {
					if connects.Add(1) != 1 {
						return nil, errors.New("unexpected login")
					}
					base, err := orig(ctx, u, p)
					d.DBConn = base
					return d, err
				}
			})
			conn := ts.mustConnect(t)
			ts.srv.mu.Lock()
			retained := false
			for sess := range ts.srv.sessions {
				retained = retained || sess.legacyPassword != ""
			}
			ts.srv.mu.Unlock()
			require.False(t, retained)
			if mode == "timeout" {
				_, err := execSimple(conn, "SET statement_timeout = 100")
				require.NoError(t, err)
			}
			result := make(chan error, 1)
			go func() { _, err := execSimple(conn, "select slow"); result <- err }()
			select {
			case <-d.entered:
			case <-time.After(time.Second):
				t.Fatal("not executing")
			}
			switch mode {
			case "disconnect":
				require.NoError(t, conn.Conn().Close())
			case "timeout":
			default:
				require.NoError(t, conn.CancelRequest(testCtx(t)))
			}
			select {
			case <-d.release:
			case <-time.After(2 * time.Second):
				t.Fatal("cancel not observed")
			}
			err := <-result
			if mode != "disconnect" {
				require.Equal(t, codeQueryCanceled, pgErrCode(err))
				_, err = execSimple(conn, "select * from t")
				require.NoError(t, err)
			}
			require.EqualValues(t, 1, connects.Load())
			require.EqualValues(t, 1, d.calls.Load())
		})
	}
}

func TestUnsupportedCancelPolicy(t *testing.T) {
	ts := startTestServer(t, func(c *Config) { c.AllowLegacyCancel = false })
	conn := ts.mustConnect(t)
	_, err := execSimple(conn, "SET statement_timeout=100")
	require.Equal(t, codeFeatureNotSupported, pgErrCode(err))
	_, err = execSimple(conn, "select * from t")
	require.NoError(t, err)
	require.NoError(t, conn.CancelRequest(testCtx(t)))
	ts.srv.mu.Lock()
	defer ts.srv.mu.Unlock()
	for s := range ts.srv.sessions {
		require.Empty(t, s.legacyPassword)
	}
}

func TestNativeCancelMachnet(t *testing.T) {
	ts := startTestServer(t, func(c *Config) { c.Connector = machConnector(); c.AllowLegacyCancel = false })
	conn := ts.mustConnect(t)
	_, err := execSimple(conn, "SET statement_timeout=150")
	if pgErrCode(err) == codeFeatureNotSupported {
		t.Skip("legacy engine")
	}
	require.NoError(t, err)
	_, err = execSimple(conn, "select count(*) from v$columns a,v$columns b,v$columns c where a.type=b.type and b.type=c.type")
	require.Equal(t, codeQueryCanceled, pgErrCode(err))
	_, err = execSimple(conn, "select 1")
	require.NoError(t, err)
}

func TestCancelMachnetCompatibility(t *testing.T) {
	for _, allow := range []bool{false, true} {
		var connections atomic.Int32
		var native atomic.Bool
		ts := startTestServer(t, func(cfg *Config) {
			cfg.AllowLegacyCancel = allow
			cfg.Connector = func(ctx context.Context, u, p string) (DBConn, error) {
				db, err := machConnector()(ctx, u, p)
				if err == nil && connections.Add(1) == 1 {
					native.Store(supportsNativeCancel(db))
				}
				return db, err
			}
		})
		conn := ts.mustConnect(t)
		_, err := execSimple(conn, "SET statement_timeout=150")
		if !allow && !native.Load() {
			require.Equal(t, codeFeatureNotSupported, pgErrCode(err))
		} else {
			require.NoError(t, err)
			_, err = execSimple(conn, "select count(*) from v$columns a,v$columns b,v$columns c where a.type=b.type and b.type=c.type")
			require.Equal(t, codeQueryCanceled, pgErrCode(err))
		}
		_, err = execSimple(conn, "select 1")
		require.NoError(t, err)
		expected := 1
		if allow && !native.Load() {
			expected = 2
		}
		require.EqualValues(t, expected, connections.Load())
	}
}

func TestIdleTimeoutDoesNotInterruptExecution(t *testing.T) {
	ts := startTestServer(t, func(c *Config) {
		c.IdleSessionTimeout = 100 * time.Millisecond
		orig := c.Connector
		c.Connector = func(ctx context.Context, u, p string) (DBConn, error) {
			base, err := orig(ctx, u, p)
			if err != nil {
				return nil, err
			}
			base.(*fakeDB).exec = func(sql string) (Result, error) {
				if sql == "select slow" {
					time.Sleep(250 * time.Millisecond)
				}
				return defaultExec("select * from t")
			}
			return base, nil
		}
	})
	conn := ts.mustConnect(t)
	_, err := execSimple(conn, "select slow")
	require.NoError(t, err)
	_, err = execSimple(conn, "select * from t")
	require.NoError(t, err)
}

func TestChallengeAndPGCancel(t *testing.T) {
	env, err := machnet.Initialize()
	require.NoError(t, err)
	defer env.Finalize()
	db, err := env.Connect(machnet.ConnConfig{Host: "127.0.0.1", Port: machTestServer.MachPort(), User: "SYS", AuthMode: "CHALLENGE", PrivateKey: machTestServer.MachKey()})
	require.NoError(t, err)
	defer db.Disconnect()
	if !db.SupportsCancel() {
		t.Skip("requires native cancellation")
	}
	stmt, err := db.AllocStmt()
	require.NoError(t, err)
	defer stmt.Free()
	require.NoError(t, stmt.ExecDirect(testCtx(t), "SELECT 1"))

	ts := startTestServer(t, func(c *Config) { c.Connector = machConnector(); c.AllowLegacyCancel = false })
	conn := ts.mustConnect(t)
	_, err = execSimple(conn, "BEGIN")
	require.NoError(t, err)
	result := make(chan error, 1)
	go func() {
		_, e := execSimple(conn, "select count(*) from v$columns a,v$columns b,v$columns c where a.type=b.type and b.type=c.type")
		result <- e
	}()
	time.Sleep(150 * time.Millisecond)
	require.NoError(t, conn.CancelRequest(testCtx(t)))
	require.Equal(t, codeQueryCanceled, pgErrCode(<-result))
	require.Equal(t, byte('E'), conn.TxStatus())
	_, err = execSimple(conn, "ROLLBACK")
	require.NoError(t, err)
	_, err = execSimple(conn, "select 1")
	require.NoError(t, err)
}

// nativeDB is a fake engine connection that negotiated native cancellation.
type nativeDB struct {
	*fakeDB
	cancels  atomic.Int32
	canceled chan struct{}
	aborted  atomic.Bool
}

func (d *nativeDB) SupportsCancel() bool { return true }
func (d *nativeDB) Cancel(context.Context) error {
	if d.cancels.Add(1) == 1 {
		close(d.canceled)
	}
	return nil
}
func (d *nativeDB) abort() { d.aborted.Store(true) }

func startNativeServer(t *testing.T, exec func(d *nativeDB, sql string) (Result, error)) (*testServer, chan *nativeDB) {
	t.Helper()
	dbs := make(chan *nativeDB, 4)
	ts := startTestServer(t, func(c *Config) {
		c.AllowLegacyCancel = false
		orig := c.Connector
		c.Connector = func(ctx context.Context, u, p string) (DBConn, error) {
			base, err := orig(ctx, u, p)
			if err != nil {
				return nil, err
			}
			d := &nativeDB{fakeDB: base.(*fakeDB), canceled: make(chan struct{})}
			d.exec = func(sql string) (Result, error) { return exec(d, sql) }
			dbs <- d
			return d, nil
		}
	})
	return ts, dbs
}

// blockingResult returns one row, then blocks the next fetch until the
// statement is canceled, as a client-side fetch buffer does.
type blockingResult struct {
	fakeResult
	db *nativeDB
}

func (r *blockingResult) Next(ctx context.Context) ([]any, error) {
	if r.pos > 0 {
		select {
		case <-r.db.canceled:
		case <-time.After(4 * time.Second):
			return nil, errors.New("cancel was not received")
		}
	}
	r.pos++
	return []any{int32(r.pos)}, nil
}

func TestNativeCancelStopsRowStream(t *testing.T) {
	streaming := make(chan struct{})
	ts, _ := startNativeServer(t, func(d *nativeDB, sql string) (Result, error) {
		if sql == "select stream" {
			close(streaming)
			return &blockingResult{db: d, fakeResult: fakeResult{kind: "select",
				cols: []Column{{Name: "N", Type: api.SqlTypeInt32}}}}, nil
		}
		return defaultExec(sql)
	})
	conn := ts.mustConnect(t)
	result := make(chan error, 1)
	go func() { _, err := execSimple(conn, "select stream"); result <- err }()
	<-streaming
	require.NoError(t, conn.CancelRequest(testCtx(t)))
	require.Equal(t, codeQueryCanceled, pgErrCode(<-result))
	_, err := execSimple(conn, "select * from t")
	require.NoError(t, err)
}

func TestNativeStaleCancelIgnored(t *testing.T) {
	entered := make(chan struct{})
	ts, dbs := startNativeServer(t, func(d *nativeDB, sql string) (Result, error) {
		if sql == "select slow" {
			close(entered)
			select {
			case <-d.canceled:
				return nil, &DBError{Code: machbaseQueryCanceledCode, Message: "canceled"}
			case <-time.After(4 * time.Second):
				return nil, errors.New("cancel was not received")
			}
		}
		return defaultExec(sql)
	})
	conn := ts.mustConnect(t)
	d := <-dbs
	var sess *session
	ts.srv.mu.Lock()
	for s := range ts.srv.sessions {
		sess = s
	}
	ts.srv.mu.Unlock()

	// A cancel observed for a finished statement must not hit the next one.
	_, err := execSimple(conn, "select * from t")
	require.NoError(t, err)
	sess.execMu.Lock()
	stale := sess.stmtSeq
	sess.execMu.Unlock()
	result := make(chan error, 1)
	go func() { _, err := execSimple(conn, "select slow"); result <- err }()
	<-entered
	sess.cancelGeneration(stale)
	sess.cancelGeneration(0)
	require.Zero(t, d.cancels.Load())

	require.NoError(t, conn.CancelRequest(testCtx(t)))
	require.Equal(t, codeQueryCanceled, pgErrCode(<-result))
	require.EqualValues(t, 1, d.cancels.Load())
}

func TestNativeTerminateRunsQueuedQuery(t *testing.T) {
	done := make(chan bool, 1)
	ts, dbs := startNativeServer(t, func(d *nativeDB, sql string) (Result, error) {
		if sql == "insert queued" {
			time.Sleep(50 * time.Millisecond)
			done <- !d.aborted.Load()
			return &fakeResult{kind: "insert", affected: 1}, nil
		}
		return defaultExec(sql)
	})
	c := ts.rawConnect(t)
	d := <-dbs
	// Messages sent before Terminate run in order, as in PostgreSQL.
	c.send(t, &pgproto3.Query{String: "insert queued"}, &pgproto3.Terminate{})
	select {
	case ok := <-done:
		require.True(t, ok, "the engine connection was aborted before the queued query finished")
	case <-time.After(2 * time.Second):
		t.Fatal("queued query was not executed")
	}
	require.Eventually(t, d.isClosed, 2*time.Second, 10*time.Millisecond)
}

func TestNativeDisconnectAbortsRunningQuery(t *testing.T) {
	entered := make(chan struct{})
	ts, dbs := startNativeServer(t, func(d *nativeDB, sql string) (Result, error) {
		if sql == "select slow" {
			close(entered)
			<-d.canceled
			return nil, &DBError{Code: machbaseQueryCanceledCode, Message: "canceled"}
		}
		return defaultExec(sql)
	})
	c := ts.rawConnect(t)
	d := <-dbs
	c.send(t, &pgproto3.Query{String: "select slow"})
	<-entered
	require.NoError(t, c.conn.Close())
	require.Eventually(t, func() bool { return d.cancels.Load() == 1 && d.aborted.Load() },
		2*time.Second, 10*time.Millisecond)
}

func TestUnsupportedCancelStartup(t *testing.T) {
	ts := startTestServer(t, func(c *Config) { c.AllowLegacyCancel = false })
	host := "postgres://sys:manager@" + ts.addr + "/machbase?sslmode=disable"

	_, err := ts.connect(t, host+"&statement_timeout=100")
	require.Equal(t, codeFeatureNotSupported, pgErrCode(err))

	cfg, err := pgconn.ParseConfig(host + "&statement_timeout=0")
	require.NoError(t, err)
	var notices []string
	cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) { notices = append(notices, n.Code) }
	conn, err := pgconn.ConnectConfig(testCtx(t), cfg)
	require.NoError(t, err)
	defer conn.Close(context.Background())
	require.Equal(t, []string{codeFeatureNotSupported}, notices)
	for _, q := range []string{"SET statement_timeout = 0", "RESET statement_timeout", "SHOW statement_timeout"} {
		_, err = execSimple(conn, q)
		require.NoError(t, err, q)
	}
	var pid uint32
	ts.srv.mu.Lock()
	for s := range ts.srv.sessions {
		pid = s.pid
	}
	ts.srv.mu.Unlock()
	res, err := execSimple(conn, fmt.Sprintf("SELECT pg_cancel_backend(%d)", pid))
	require.NoError(t, err)
	require.Equal(t, "f", string(res[0].Rows[0][0]))
}

func TestLegacyCancelLostControlConnection(t *testing.T) {
	entered := make(chan struct{})
	var logins atomic.Int32
	var session *fakeDB
	ts := startTestServer(t, func(c *Config) {
		orig := c.Connector
		c.Connector = func(ctx context.Context, u, p string) (DBConn, error) {
			base, err := orig(ctx, u, p)
			if err != nil {
				return nil, err
			}
			db := base.(*fakeDB)
			if logins.Add(1) == 1 {
				session = db
				db.exec = func(sql string) (Result, error) {
					if sql == "select slow" {
						close(entered)
						time.Sleep(2 * time.Second)
					}
					return defaultExec(sql)
				}
				return db, nil
			}
			// The control connection breaks while delivering the cancel.
			db.alive = false
			db.exec = func(string) (Result, error) { return nil, errors.New("connection reset") }
			return db, nil
		}
	})
	conn := ts.mustConnect(t)
	result := make(chan error, 1)
	go func() { _, err := execSimple(conn, "select slow"); result <- err }()
	<-entered
	require.NoError(t, conn.CancelRequest(testCtx(t)))
	// The cancel may still reach a later statement: the session must end.
	select {
	case err := <-result:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Fatal("session was not terminated")
	}
	require.Eventually(t, session.isClosed, 3*time.Second, 10*time.Millisecond)
}
