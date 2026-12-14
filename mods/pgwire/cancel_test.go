package pgwire

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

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
