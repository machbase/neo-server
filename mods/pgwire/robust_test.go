package pgwire

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/machbase/neo-client/v2/api"
	"github.com/stretchr/testify/require"
)

// rawClient is a frontend that speaks the protocol message by message.
type rawClient struct {
	conn net.Conn
	fe   *pgproto3.Frontend
}

type failingResult struct {
	Result
	err    error
	closed bool
}

type retryListener struct {
	net.Listener
	failures atomic.Int32
}

func (l *retryListener) Accept() (net.Conn, error) {
	if l.failures.Add(-1) >= 0 {
		return nil, errors.New("temporary accept failure")
	}
	return l.Listener.Accept()
}

func TestListenerRecoversFromAcceptFailures(t *testing.T) {
	ts := startTestServer(t, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	retry := &retryListener{Listener: ln}
	retry.failures.Store(3)
	require.NoError(t, ts.srv.Start(retry))
	for range 2 {
		conn, err := pgconn.Connect(testCtx(t), "postgres://sys:manager@"+ln.Addr().String()+"/machbase?sslmode=disable")
		require.NoError(t, err)
		_, err = execSimple(conn, "select * from t")
		require.NoError(t, err)
		require.NoError(t, conn.Close(context.Background()))
	}
	require.Negative(t, retry.failures.Load())
}

func (r *failingResult) Next(context.Context) ([]any, error) { return nil, r.err }
func (r *failingResult) Close() error {
	r.closed = true
	return r.Result.Close()
}

func startExecServer(t *testing.T, exec func(string) (Result, error)) *testServer {
	t.Helper()
	return startTestServer(t, func(c *Config) {
		orig := c.Connector
		c.Connector = func(ctx context.Context, user, password string) (DBConn, error) {
			db, err := orig(ctx, user, password)
			if err == nil {
				db.(*fakeDB).exec = exec
			}
			return db, err
		}
	})
}

func (ts *testServer) rawConnect(t *testing.T) *rawClient {
	t.Helper()
	conn, err := net.DialTimeout("tcp", ts.addr, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	c := &rawClient{conn: conn, fe: pgproto3.NewFrontend(conn, conn)}
	c.send(t, &pgproto3.StartupMessage{
		ProtocolVersion: pgproto3.ProtocolVersionNumber,
		Parameters:      map[string]string{"user": "sys", "database": "machbase"},
	})
	for {
		msg := c.receive(t)
		switch m := msg.(type) {
		case *pgproto3.AuthenticationCleartextPassword:
			c.send(t, &pgproto3.PasswordMessage{Password: "manager"})
		case *pgproto3.ErrorResponse:
			t.Fatalf("startup failed: %s %s", m.Code, m.Message)
		case *pgproto3.ReadyForQuery:
			return c
		}
	}
}

func (c *rawClient) send(t *testing.T, msgs ...pgproto3.FrontendMessage) {
	t.Helper()
	for _, m := range msgs {
		c.fe.Send(m)
	}
	require.NoError(t, c.fe.Flush())
}

func (c *rawClient) receive(t *testing.T) pgproto3.BackendMessage {
	t.Helper()
	c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	msg, err := c.fe.Receive()
	require.NoError(t, err)
	return msg
}

// untilReady collects messages up to and including ReadyForQuery.
func (c *rawClient) untilReady(t *testing.T) []pgproto3.BackendMessage {
	t.Helper()
	var msgs []pgproto3.BackendMessage
	for {
		msg := copyBackend(c.receive(t))
		msgs = append(msgs, msg)
		if _, ok := msg.(*pgproto3.ReadyForQuery); ok {
			return msgs
		}
	}
}

// expectFatal reads the FATAL error that ends the session and the EOF that
// follows it.
func (c *rawClient) expectFatal(t *testing.T, code string) {
	t.Helper()
	msg := c.receive(t)
	er, ok := msg.(*pgproto3.ErrorResponse)
	require.True(t, ok, "got %T", msg)
	require.Equal(t, "FATAL", er.Severity)
	require.Equal(t, code, er.Code, er.Message)
	c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err := c.fe.Receive()
	require.Error(t, err)
}

func (ts *testServer) sessionCount() int {
	ts.srv.mu.Lock()
	defer ts.srv.mu.Unlock()
	return len(ts.srv.sessions)
}

func (ts *testServer) allDBs() []*fakeDB {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return append([]*fakeDB(nil), ts.dbs...)
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestIdleSessionTimeout(t *testing.T) {
	ts := startTestServer(t, func(c *Config) { c.IdleSessionTimeout = 200 * time.Millisecond })
	c := ts.rawConnect(t)
	// Activity keeps the session alive.
	for range 3 {
		time.Sleep(100 * time.Millisecond)
		c.send(t, &pgproto3.Query{String: "select * from t"})
		require.Equal(t, "ReadyForQuery:I", msgTypes(c.untilReady(t))[4])
	}
	c.expectFatal(t, codeIdleSessionTimeout)
	waitFor(t, func() bool { return ts.sessionCount() == 0 })
}

func TestMalformedStartupAndAuthentication(t *testing.T) {
	ts := startTestServer(t, nil)
	for _, tc := range []struct {
		name string
		code uint32
		body string
		want string
	}{
		{"unsupported version", 2 << 16, "\x00", codeFeatureNotSupported},
		{"missing terminator", protocolVersion30, "user", codeProtocolViolation},
		{"missing value terminator", protocolVersion30, "user\x00sys", codeProtocolViolation},
		{"trailing data", protocolVersion30, "\x00extra", codeProtocolViolation},
		{"missing user", protocolVersion30, "\x00", codeInvalidAuthorization},
		{"replication", protocolVersion30, "user\x00sys\x00replication\x00true\x00\x00", codeFeatureNotSupported},
		{"malformed options", protocolVersion30, "user\x00sys\x00options\x00-x\x00\x00", codeProtocolViolation},
		{"invalid encoding option", protocolVersion30, "user\x00sys\x00options\x00-c client_encoding=LATIN1\x00\x00", codeFeatureNotSupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := net.DialTimeout("tcp", ts.addr, time.Second)
			require.NoError(t, err)
			defer conn.Close()
			c := &rawClient{conn: conn, fe: pgproto3.NewFrontend(conn, conn)}
			packet := binary.BigEndian.AppendUint32(nil, uint32(len(tc.body)+8))
			packet = binary.BigEndian.AppendUint32(packet, tc.code)
			_, err = conn.Write(append(packet, tc.body...))
			require.NoError(t, err)
			c.expectFatal(t, tc.want)
		})
	}
	conn, err := net.DialTimeout("tcp", ts.addr, time.Second)
	require.NoError(t, err)
	defer conn.Close()
	c := &rawClient{conn: conn, fe: pgproto3.NewFrontend(conn, conn)}
	c.send(t, &pgproto3.GSSEncRequest{})
	var reply [1]byte
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = io.ReadFull(conn, reply[:])
	require.NoError(t, err)
	require.Equal(t, byte('N'), reply[0])
	c.send(t, &pgproto3.StartupMessage{ProtocolVersion: protocolVersion30, Parameters: map[string]string{"user": "sys"}})
	_, ok := c.receive(t).(*pgproto3.AuthenticationCleartextPassword)
	require.True(t, ok)
	c.send(t, &pgproto3.Query{String: "select * from t"})
	c.expectFatal(t, codeProtocolViolation)
}

func TestStartupConnectorFailure(t *testing.T) {
	ts := startTestServer(t, func(c *Config) {
		c.Connector = func(context.Context, string, string) (DBConn, error) {
			return nil, errors.New("backend unavailable")
		}
	})
	_, err := ts.connect(t, "")
	require.Equal(t, codeConnectionFailure, pgErrCode(err))
	require.ErrorContains(t, err, "backend unavailable")
	waitFor(t, func() bool { return ts.sessionCount() == 0 })
}

func TestServerConfigurationAndClosedLifecycle(t *testing.T) {
	connector := func(context.Context, string, string) (DBConn, error) { return &fakeDB{alive: true}, nil }
	for _, cfg := range []Config{
		{},
		{Connector: connector, IdleSessionTimeout: -time.Second},
		{Connector: connector, IdleInTxTimeout: -time.Second},
	} {
		_, err := New(cfg)
		require.Error(t, err)
	}
	srv, err := New(Config{Connector: connector})
	require.NoError(t, err)
	require.Nil(t, srv.Addr())
	srv.Stop()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	require.ErrorContains(t, srv.Start(ln), "closed")
}

func TestFunctionCallAndCopyMessagesOutsideCopy(t *testing.T) {
	ts := startTestServer(t, nil)
	c := ts.rawConnect(t)
	c.send(t, &pgproto3.FunctionCall{Function: 1})
	require.Equal(t, []string{"ErrorResponse:0A000", "ReadyForQuery:I"}, msgTypes(c.untilReady(t)))
	c.send(t, &pgproto3.CopyData{Data: []byte("ignored")}, &pgproto3.CopyDone{},
		&pgproto3.CopyFail{Message: "ignored"}, &pgproto3.Query{String: "select * from t"})
	require.Contains(t, msgTypes(c.untilReady(t)), "CommandComplete:SELECT 2")
}

func TestIdleInTransactionTimeout(t *testing.T) {
	ts := startTestServer(t, func(c *Config) { c.IdleInTxTimeout = 200 * time.Millisecond })
	idle := ts.rawConnect(t)
	c := ts.rawConnect(t)
	c.send(t, &pgproto3.Query{String: "begin"})
	require.Equal(t, []string{"CommandComplete:BEGIN", "ReadyForQuery:T"}, msgTypes(c.untilReady(t)))
	c.expectFatal(t, codeIdleInTxTimeout)
	// Closing the Machbase connection discards the transaction.
	waitFor(t, ts.allDBs()[1].isClosed)
	require.False(t, ts.allDBs()[0].isClosed())

	// A session idle outside a transaction is not affected.
	idle.send(t, &pgproto3.Query{String: "select * from t"})
	require.Contains(t, msgTypes(idle.untilReady(t)), "CommandComplete:SELECT 2")
}

func TestStopSendsAdminShutdown(t *testing.T) {
	ts := startTestServer(t, nil)
	c := ts.rawConnect(t)
	start := time.Now()
	ts.srv.Stop()
	require.Less(t, time.Since(start), 2*time.Second)
	c.expectFatal(t, codeAdminShutdown)
}

func TestStopCancelsLongStatement(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	ts := startTestServer(t, func(c *Config) {
		c.ShutdownGrace = 200 * time.Millisecond
		orig := c.Connector
		c.Connector = func(ctx context.Context, user, password string) (DBConn, error) {
			db, err := orig(ctx, user, password)
			if err != nil {
				return nil, err
			}
			f := db.(*fakeDB)
			f.sid = 7
			f.exec = func(sql string) (Result, error) {
				switch {
				case sql == "select slow":
					close(entered)
					<-release
					return nil, &DBError{Code: machbaseQueryCanceledCode, Message: "Query is canceled."}
				case sql == "ALTER SYSTEM CANCEL SESSION 7":
					close(release)
					return &fakeResult{kind: "other"}, nil
				}
				return defaultExec(sql)
			}
			return f, nil
		}
	})
	c := ts.rawConnect(t)
	c.send(t, &pgproto3.Query{String: "select slow"})
	<-entered
	done := make(chan struct{})
	go func() {
		ts.srv.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not cancel the running statement")
	}
}

// Stop returns even when a statement cannot be canceled.
func TestStopWithStuckStatement(t *testing.T) {
	defer func(d time.Duration) { stopCancelWait = d }(stopCancelWait)
	stopCancelWait = 200 * time.Millisecond
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	ts := startTestServer(t, func(c *Config) {
		c.ShutdownGrace = 100 * time.Millisecond
		orig := c.Connector
		c.Connector = func(ctx context.Context, user, password string) (DBConn, error) {
			db, err := orig(ctx, user, password)
			if err != nil {
				return nil, err
			}
			f := db.(*fakeDB)
			f.sid = 7
			f.exec = func(sql string) (Result, error) {
				switch {
				case sql == "select stuck":
					close(entered)
					<-release
					return &fakeResult{kind: "other"}, nil
				case strings.HasPrefix(sql, "ALTER SYSTEM CANCEL SESSION"):
					return nil, &DBError{Code: 1, Message: "cancel failed"}
				}
				return defaultExec(sql)
			}
			return f, nil
		}
	})
	c := ts.rawConnect(t)
	c.send(t, &pgproto3.Query{String: "select stuck"})
	<-entered
	done := make(chan struct{})
	go func() {
		ts.srv.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return")
	}
}

func TestOversizedMessage(t *testing.T) {
	ts := startTestServer(t, func(c *Config) { c.MaxMessageSize = 1024 })
	c := ts.rawConnect(t)
	c.send(t, &pgproto3.Query{String: "select '" + strings.Repeat("x", 2000) + "'"})
	c.expectFatal(t, codeProtocolViolation)

	// A huge declared length is rejected before the body is read.
	c = ts.rawConnect(t)
	_, err := c.conn.Write([]byte{'Q', 0x7f, 0xff, 0xff, 0xff})
	require.NoError(t, err)
	c.expectFatal(t, codeProtocolViolation)
}

// A password message larger than a startup packet is rejected before it is
// read, even when it is within MaxMessageSize.
func TestOversizedPasswordMessage(t *testing.T) {
	ts := startTestServer(t, nil)
	conn, err := net.Dial("tcp", ts.addr)
	require.NoError(t, err)
	defer conn.Close()
	fe := pgproto3.NewFrontend(conn, conn)
	fe.Send(&pgproto3.StartupMessage{
		ProtocolVersion: pgproto3.ProtocolVersionNumber,
		Parameters:      map[string]string{"user": "sys"},
	})
	require.NoError(t, fe.Flush())
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	msg, err := fe.Receive()
	require.NoError(t, err)
	require.IsType(t, &pgproto3.AuthenticationCleartextPassword{}, msg)

	_, err = conn.Write([]byte{'p', 0x00, 0x10, 0x00, 0x00})
	require.NoError(t, err)
	_, err = io.ReadAll(conn)
	if err != nil {
		var ne net.Error
		require.False(t, errors.As(err, &ne) && ne.Timeout(), err)
	}
	waitFor(t, func() bool { return ts.sessionCount() == 0 })
}

func TestOversizedStartupPacket(t *testing.T) {
	ts := startTestServer(t, nil)
	conn, err := net.Dial("tcp", ts.addr)
	require.NoError(t, err)
	defer conn.Close()
	var hdr [8]byte
	binary.BigEndian.PutUint32(hdr[0:], 0x7fffffff)
	binary.BigEndian.PutUint32(hdr[4:], pgproto3.ProtocolVersionNumber)
	_, err = conn.Write(hdr[:])
	require.NoError(t, err)
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	// closed by the server, either with EOF or a reset
	_, err = io.ReadAll(conn)
	if err != nil {
		var ne net.Error
		require.False(t, errors.As(err, &ne) && ne.Timeout(), err)
	}
	waitFor(t, func() bool { return ts.sessionCount() == 0 })
}

func TestMessageOrderErrors(t *testing.T) {
	ts := startTestServer(t, nil)
	c := ts.rawConnect(t)

	// Bind and Execute without Parse fail; the rest is skipped until Sync.
	c.send(t,
		&pgproto3.Bind{PreparedStatement: "nope"},
		&pgproto3.Execute{},
		&pgproto3.Parse{Query: "select * from t"},
		&pgproto3.Sync{},
	)
	msgs := c.untilReady(t)
	require.Equal(t, []string{"ErrorResponse:26000", "ReadyForQuery:I"}, msgTypes(msgs))

	// Execute of a missing portal, Describe of a missing statement.
	c.send(t, &pgproto3.Execute{Portal: "p1"}, &pgproto3.Sync{})
	require.Equal(t, []string{"ErrorResponse:34000", "ReadyForQuery:I"}, msgTypes(c.untilReady(t)))
	c.send(t, &pgproto3.Describe{ObjectType: 'S', Name: "s1"}, &pgproto3.Sync{})
	require.Equal(t, []string{"ErrorResponse:26000", "ReadyForQuery:I"}, msgTypes(c.untilReady(t)))

	// The session still works.
	c.send(t, &pgproto3.Query{String: "select * from t"})
	require.Contains(t, msgTypes(c.untilReady(t)), "CommandComplete:SELECT 2")

	// A startup-only message after startup is a protocol violation.
	c.send(t, &pgproto3.PasswordMessage{Password: "manager"})
	c.expectFatal(t, codeProtocolViolation)
}

func TestAbruptDisconnect(t *testing.T) {
	ts := startTestServer(t, nil)
	for i := range 5 {
		c := ts.rawConnect(t)
		switch i % 3 {
		case 0:
			// in the middle of a pipeline
			c.send(t, &pgproto3.Parse{Name: "s", Query: "select * from t"},
				&pgproto3.Bind{PreparedStatement: "s", DestinationPortal: "p"})
		case 1:
			// with an open cursor in a transaction
			c.send(t, &pgproto3.Query{String: "begin; declare c cursor for select * from t"})
			c.untilReady(t)
		case 2:
			// with a partial message
			_, err := c.conn.Write([]byte{'Q', 0, 0, 0, 100, 's'})
			require.NoError(t, err)
		}
		c.conn.Close()
	}
	waitFor(t, func() bool { return ts.sessionCount() == 0 })
	for _, db := range ts.allDBs() {
		require.True(t, db.isClosed())
	}
	// The connection slots are released.
	ts.mustConnect(t)
}

func TestPortalLimit(t *testing.T) {
	ts := startTestServer(t, nil)
	c := ts.rawConnect(t)
	for i := range maxNamedPortals {
		c.send(t, &pgproto3.Query{String: fmt.Sprintf("declare c%d cursor with hold for select * from t", i)})
		require.Equal(t, []string{"CommandComplete:DECLARE CURSOR", "ReadyForQuery:I"}, msgTypes(c.untilReady(t)), i)
	}
	c.send(t, &pgproto3.Query{String: "declare extra cursor with hold for select * from t"})
	require.Equal(t, []string{"ErrorResponse:53400", "ReadyForQuery:I"}, msgTypes(c.untilReady(t)))

	c.send(t, &pgproto3.Parse{Name: "s", Query: "select * from t"},
		&pgproto3.Bind{PreparedStatement: "s", DestinationPortal: "p"}, &pgproto3.Sync{})
	require.Equal(t, []string{"ParseComplete", "ErrorResponse:53400", "ReadyForQuery:I"}, msgTypes(c.untilReady(t)))
	// The unnamed portal is not limited.
	c.send(t, &pgproto3.Bind{PreparedStatement: "s"}, &pgproto3.Execute{}, &pgproto3.Sync{})
	require.Contains(t, msgTypes(c.untilReady(t)), "CommandComplete:SELECT 2")

	c.send(t, &pgproto3.Query{String: "close all"})
	c.untilReady(t)
	c.send(t, &pgproto3.Query{String: "declare extra cursor with hold for select * from t"})
	require.Equal(t, []string{"CommandComplete:DECLARE CURSOR", "ReadyForQuery:I"}, msgTypes(c.untilReady(t)))
}

func FuzzTokenize(f *testing.F) {
	for _, s := range []string{
		"select * from t where a = $1 and b = '$2' -- $3\n",
		"select e'\\x' || \"q\"\"q\" /* /* nested */ */ from t;",
		"insert into t values (?, :name, $1::VARCHAR(40))",
		"begin; savepoint s1; release s1; commit",
		"declare c binary cursor with hold for select 1",
		"$$ dollar $$ ' unterminated",
	} {
		f.Add(s)
	}
	s := &session{srv: &Server{}, user: "sys", dbUser: "SYS", params: defaultSessionParams()}
	f.Fuzz(func(t *testing.T, sql string) {
		toks := tokenize(sql)
		_ = matchCatalog(toks)
		_ = s.parseControl(toks)
		_ = splitStatements(sql)
		_ = isBlankSQL(sql)
		if ph, perr := rewritePlaceholders(sql); perr == nil {
			for _, p := range ph.positions {
				require.GreaterOrEqual(t, p, 0)
			}
		}
		_, _ = parseOptions(sql)
	})
}

func TestStats(t *testing.T) {
	ts := startTestServer(t, func(c *Config) { c.MaxConns = 2 })
	c := ts.rawConnect(t)
	c.send(t, &pgproto3.Query{String: "select * from t"})
	c.untilReady(t)
	// multiple statements are an error
	c.send(t, &pgproto3.Query{String: "begin; select * from t"})
	c.untilReady(t)
	c.send(t, &pgproto3.Parse{Query: "select * from t"}, &pgproto3.Bind{},
		&pgproto3.Execute{}, &pgproto3.Sync{})
	c.untilReady(t)

	_, err := ts.connect(t, "postgres://sys:wrong@ADDR/machbase?sslmode=disable")
	require.Equal(t, codeInvalidPassword, pgErrCode(err))
	ts.mustConnect(t)
	_, err = ts.connect(t, "")
	require.Equal(t, codeTooManyConnections, pgErrCode(err))

	require.Equal(t, Stats{
		ActiveSessions:   2,
		Sessions:         2,
		AuthFailures:     1,
		RejectedSessions: 1,
		Queries:          3,
		Rows:             4,
		Errors:           3,
	}, ts.srv.Stats())

	c.send(t, &pgproto3.Terminate{})
	waitFor(t, func() bool { return ts.srv.Stats().ActiveSessions == 1 })
}

func TestWriteTimeout(t *testing.T) {
	ts := startTestServer(t, func(c *Config) {
		c.WriteTimeout = 200 * time.Millisecond
		orig := c.Connector
		c.Connector = func(ctx context.Context, user, password string) (DBConn, error) {
			db, err := orig(ctx, user, password)
			if err != nil {
				return nil, err
			}
			f := db.(*fakeDB)
			f.exec = func(sql string) (Result, error) {
				if sql == "select big" {
					row := []any{strings.Repeat("x", 4096)}
					rows := make([][]any, 20000)
					for i := range rows {
						rows[i] = row
					}
					return &fakeResult{kind: "select", cols: []Column{{Name: "V", Type: api.SqlTypeString, Size: 4096}}, rows: rows}, nil
				}
				return defaultExec(sql)
			}
			return f, nil
		}
	})
	c := ts.rawConnect(t)
	// The client sends a query whose result does not fit the socket buffers
	// and never reads it.
	c.send(t, &pgproto3.Query{String: "select big"})
	waitFor(t, func() bool { return ts.sessionCount() == 0 })
	waitFor(t, ts.allDBs()[0].isClosed)
}
