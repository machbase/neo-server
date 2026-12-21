package pgwire

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/machbase/neo-client/v2/api"
	"github.com/stretchr/testify/require"
)

type fakeResult struct {
	cols     []Column
	rows     [][]any
	affected int64
	kind     string // select, insert, update, delete or other
	pos      int
}

func (r *fakeResult) Columns() []Column   { return r.cols }
func (r *fakeResult) RowsAffected() int64 { return r.affected }
func (r *fakeResult) IsSelect() bool      { return r.kind == "select" }
func (r *fakeResult) IsInsert() bool      { return r.kind == "insert" }
func (r *fakeResult) IsUpdate() bool      { return r.kind == "update" }
func (r *fakeResult) IsDelete() bool      { return r.kind == "delete" }
func (r *fakeResult) Close() error        { return nil }
func (r *fakeResult) Next(ctx context.Context) ([]any, error) {
	if r.pos >= len(r.rows) {
		return nil, nil
	}
	r.pos++
	return r.rows[r.pos-1], nil
}

type fakeDB struct {
	mu       sync.Mutex
	execs    []string
	prepares []string
	binds    [][]BindArg
	alive    bool
	closed   bool
	// noCancel makes the connection behave like an engine without native
	// cancellation; cancel, when set, runs on Cancel.
	noCancel bool
	cancel   func() error
	exec     func(sql string) (Result, error)
	// paramTypes overrides the parameter types reported by Prepare.
	paramTypes map[string][]Param
	// appends records the appenders opened by Append; appendHook may
	// configure them or fail the open.
	appends    []*fakeAppender
	appendHook func(a *fakeAppender) error
}

// fakeAppender records appended rows. reject fails a row, closeErr and
// fail are returned by Close.
type fakeAppender struct {
	table    string
	cols     []string
	rows     [][]any
	reject   func(values []any) error
	closeErr error
	fail     int64
	closed   bool
}

func (a *fakeAppender) Append(values []any) error {
	if a.reject != nil {
		if err := a.reject(values); err != nil {
			return err
		}
	}
	a.rows = append(a.rows, append([]any(nil), values...))
	return nil
}

func (a *fakeAppender) Close() (int64, int64, error) {
	a.closed = true
	return int64(len(a.rows)) - a.fail, a.fail, a.closeErr
}

func (d *fakeDB) Append(ctx context.Context, table string, cols []string) (Appender, error) {
	a := &fakeAppender{table: table, cols: cols}
	if d.appendHook != nil {
		if err := d.appendHook(a); err != nil {
			return nil, err
		}
	}
	d.mu.Lock()
	d.appends = append(d.appends, a)
	d.mu.Unlock()
	return a, nil
}

// fakePrepared executes its statement with fakeDB.exec and records the
// bound arguments.
type fakePrepared struct {
	db     *fakeDB
	sql    string
	cols   []Column
	params []Param
	sel    bool
}

func (p *fakePrepared) Columns() []Column { return p.cols }
func (p *fakePrepared) Params() []Param   { return p.params }
func (p *fakePrepared) IsSelect() bool    { return p.sel }
func (p *fakePrepared) Close() error      { return nil }
func (p *fakePrepared) Execute(ctx context.Context, args []BindArg) (Result, error) {
	p.db.mu.Lock()
	p.db.binds = append(p.db.binds, args)
	p.db.mu.Unlock()
	return p.db.exec(p.sql)
}

func (d *fakeDB) Prepare(ctx context.Context, sql string) (Prepared, error) {
	d.mu.Lock()
	d.prepares = append(d.prepares, sql)
	d.mu.Unlock()
	res, err := d.exec(sql)
	if err != nil {
		return nil, err
	}
	defer res.Close()
	params := d.paramTypes[sql]
	if params == nil {
		for range strings.Count(sql, "?") {
			params = append(params, Param{Type: api.SqlTypeString, Precision: 255})
		}
	}
	return &fakePrepared{db: d, sql: sql, cols: res.Columns(), params: params, sel: res.IsSelect()}, nil
}

func (d *fakeDB) SupportsCancel() bool { return !d.noCancel }
func (d *fakeDB) Cancel(context.Context) error {
	if d.cancel != nil {
		return d.cancel()
	}
	return nil
}

func (d *fakeDB) bindHistory() [][]BindArg {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([][]BindArg(nil), d.binds...)
}

func (d *fakeDB) Exec(ctx context.Context, sql string) (Result, error) {
	d.mu.Lock()
	d.execs = append(d.execs, sql)
	d.mu.Unlock()
	if d.exec != nil {
		return d.exec(sql)
	}
	return &fakeResult{kind: "other"}, nil
}

func (d *fakeDB) Alive() bool { return d.alive }
func (d *fakeDB) Close() error {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	return nil
}

func (d *fakeDB) isClosed() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.closed
}

func (d *fakeDB) history() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.execs...)
}

var testColumnsCols = []Column{{Name: "NAME", Type: api.SqlTypeString, Size: 40}, {Name: "TYPE", Type: api.SqlTypeInt32},
	{Name: "LENGTH", Type: api.SqlTypeInt64}, {Name: "PRECISION", Type: api.SqlTypeInt32}, {Name: "SCALE", Type: api.SqlTypeInt32},
	{Name: "FLAG", Type: api.SqlTypeInt64}, {Name: "ID", Type: api.SqlTypeInt64}}

var testColumnsRows = [][]any{
	{"NAME", int32(5), int64(40), int32(40), int32(0), int64(0x08000000), int64(1)},
	{"TIME", int32(6), int64(8), int32(0), int32(0), int64(0x01000000), int64(2)},
	{"VALUE", int32(20), int64(8), int32(0), int32(0), int64(0x02000000), int64(3)},
	{"_RID", int32(12), int64(8), int32(0), int32(0), int64(0), int64(4)},
}

var testIndexCols = []Column{{Name: "ID", Type: api.SqlTypeInt64}, {Name: "NAME", Type: api.SqlTypeString, Size: 40},
	{Name: "TABLE_ID", Type: api.SqlTypeInt64}, {Name: "TYPE", Type: api.SqlTypeInt32}, {Name: "RDB_KIND", Type: api.SqlTypeString, Size: 16}}

var testIndexColumnCols = []Column{{Name: "INDEX_ID", Type: api.SqlTypeInt64}, {Name: "COL_ID", Type: api.SqlTypeInt64},
	{Name: "ORDINAL_POSITION", Type: api.SqlTypeInt32}}

func defaultExec(sql string) (Result, error) {
	switch strings.ToLower(sql) {
	case "begin", "commit", "rollback":
		return &fakeResult{kind: "other"}, nil
	case "select * from t", "select * from t where name = ?":
		ts := time.Date(2024, 1, 2, 3, 4, 5, 123456789, time.UTC)
		return &fakeResult{
			kind: "select",
			cols: []Column{
				{Name: "NAME", Type: api.SqlTypeString, Size: 40},
				{Name: "TIME", Type: api.SqlTypeDatetime},
				{Name: "VALUE", Type: api.SqlTypeDouble},
				{Name: "Mixed", Type: api.SqlTypeInt32},
			},
			rows: [][]any{
				{"a", ts, 1.5, int32(7)},
				{"b", ts, nil, nil},
			},
		}, nil
	case "insert into t values('a', 1)", "insert into t values(?, ?, ?)":
		return &fakeResult{kind: "insert", affected: 1}, nil
	case "select user_id, name from m$sys_users":
		return &fakeResult{kind: "select", cols: []Column{{Name: "USER_ID", Type: api.SqlTypeInt32}, {Name: "NAME", Type: api.SqlTypeString, Size: 40}},
			rows: [][]any{{int32(1), "SYS"}, {int32(2), "BOB"}}}, nil
	case "select name, id, type, user_id from m$sys_tables":
		return &fakeResult{kind: "select", cols: []Column{{Name: "NAME", Type: api.SqlTypeString, Size: 40}, {Name: "ID", Type: api.SqlTypeInt64},
			{Name: "TYPE", Type: api.SqlTypeInt32}, {Name: "USER_ID", Type: api.SqlTypeInt32}},
			rows: [][]any{{"T", int64(21), int32(6), int32(1)}, {"OTHER", int64(20), int32(0), int32(1)}, {"_T_META", int64(22), int32(1), int32(1)}}}, nil
	case "select name, type, length, precision, scale, flag, id from m$sys_columns where table_id = 21 order by id":
		return &fakeResult{kind: "select", cols: testColumnsCols, rows: testColumnsRows}, nil
	case "select table_id, name, type, length, precision, scale, flag, id from m$sys_columns order by table_id, id":
		cols := append([]Column{{Name: "TABLE_ID", Type: api.SqlTypeInt64}}, testColumnsCols...)
		var rows [][]any
		for _, r := range testColumnsRows {
			rows = append(rows, append([]any{int64(21)}, r...))
		}
		return &fakeResult{kind: "select", cols: cols, rows: rows}, nil
	case "select id, name, table_id, type, rdb_kind from m$sys_indexes":
		return &fakeResult{kind: "select", cols: testIndexCols}, nil
	case "select index_id, col_id, ordinal_position from m$sys_index_columns":
		return &fakeResult{kind: "select", cols: testIndexColumnCols}, nil
	case "delete from t":
		return &fakeResult{kind: "delete", affected: 3}, nil
	case "select * from nothing":
		return nil, &DBError{Code: machbaseTableNotExistCode, Message: "Table NOTHING does not exist."}
	case "create tag table t (name varchar(40) primary key, time datetime basetime, value double summarized)":
		return &fakeResult{kind: "other"}, nil
	}
	return nil, &DBError{Code: 99999, Message: "Syntax error: near token (" + sql + ")."}
}

type testServer struct {
	srv  *Server
	addr string
	mu   sync.Mutex
	dbs  []*fakeDB
}

func startTestServer(t testing.TB, mod func(*Config)) *testServer {
	t.Helper()
	ts := &testServer{}
	cfg := Config{
		ProductVersion: "v8.0.0-test",
		Connector: func(ctx context.Context, user, password string) (DBConn, error) {
			if user != "SYS" || password != "manager" {
				return nil, &DBError{Code: machbaseLoginBadPasswordCode, Message: "invalid password"}
			}
			db := &fakeDB{alive: true, exec: defaultExec}
			ts.mu.Lock()
			ts.dbs = append(ts.dbs, db)
			ts.mu.Unlock()
			return db, nil
		},
	}
	if mod != nil {
		mod(&cfg)
	}
	srv, err := New(cfg)
	require.NoError(t, err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, srv.Start(ln))
	t.Cleanup(srv.Stop)
	ts.srv = srv
	ts.addr = ln.Addr().String()
	return ts
}

func (ts *testServer) lastDB() *fakeDB {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.dbs[len(ts.dbs)-1]
}

func (ts *testServer) connect(t testing.TB, params string) (*pgconn.PgConn, error) {
	t.Helper()
	host, port, _ := net.SplitHostPort(ts.addr)
	dsn := "postgres://sys:manager@" + net.JoinHostPort(host, port) + "/machbase?sslmode=disable"
	if params != "" {
		dsn = params
		dsn = strings.ReplaceAll(dsn, "ADDR", ts.addr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return pgconn.Connect(ctx, dsn)
}

func (ts *testServer) mustConnect(t testing.TB) *pgconn.PgConn {
	t.Helper()
	conn, err := ts.connect(t, "")
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close(context.Background()) })
	return conn
}

func pgErrCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

func execSimple(conn *pgconn.PgConn, sql string) ([]*pgconn.Result, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return conn.Exec(ctx, sql).ReadAll()
}

func TestStartupAndParameters(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	require.Equal(t, "17.12", conn.ParameterStatus("server_version"))
	require.Equal(t, "UTF8", conn.ParameterStatus("server_encoding"))
	require.Equal(t, "UTF8", conn.ParameterStatus("client_encoding"))
	require.Equal(t, "on", conn.ParameterStatus("standard_conforming_strings"))
	require.Equal(t, "on", conn.ParameterStatus("integer_datetimes"))
	require.Equal(t, "on", conn.ParameterStatus("is_superuser"))
	require.Equal(t, "UTC", conn.ParameterStatus("TimeZone"))
	require.NotZero(t, conn.PID())
	require.Equal(t, byte('I'), conn.TxStatus())
}

func TestTLSStartup(t *testing.T) {
	certServer := httptest.NewTLSServer(nil)
	cert := certServer.TLS.Certificates[0]
	roots := x509.NewCertPool()
	roots.AddCert(certServer.Certificate())
	certServer.Close()
	ts := startTestServer(t, func(c *Config) {
		c.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	})
	cfg := ts.connConfig(t)
	cfg.TLSConfig = &tls.Config{RootCAs: roots, ServerName: "example.com", MinVersion: tls.VersionTLS12}
	cfg.Fallbacks = nil
	conn, err := pgconn.ConnectConfig(testCtx(t), cfg)
	require.NoError(t, err)
	defer conn.Close(context.Background())
	rs, err := execSimple(conn, "select * from t")
	require.NoError(t, err)
	require.Len(t, rs[0].Rows, 2)

	cfg.TLSConfig = &tls.Config{ServerName: "untrusted.invalid", MinVersion: tls.VersionTLS12}
	_, err = pgconn.ConnectConfig(testCtx(t), cfg)
	require.ErrorContains(t, err, "tls")
}

func TestSessionParameterValidationAndReset(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	for _, tc := range []struct{ sql, code string }{
		{"set datestyle = 'SQL, DMY'", codeFeatureNotSupported},
		{"set intervalstyle = 'iso_8601'", codeFeatureNotSupported},
		{"set extra_float_digits = 4", codeInvalidParameterValue},
		{"set extra_float_digits = 'bad'", codeInvalidParameterValue},
		{"set standard_conforming_strings = off", codeFeatureNotSupported},
		{"set timezone = ''", codeInvalidParameterValue},
		{"set timezone = 'local'", codeInvalidParameterValue},
		{"reset unsupported", codeFeatureNotSupported},
		{"savepoint absent", codeNoActiveSQLTransaction},
		{"release absent", codeNoActiveSQLTransaction},
		{"rollback to absent", codeNoActiveSQLTransaction},
		{"deallocate absent", codeInvalidSQLStatementName},
		{"close absent", codeInvalidCursorName},
		{"show all", codeFeatureNotSupported},
	} {
		_, err := execSimple(conn, tc.sql)
		require.Equal(t, tc.code, pgErrCode(err), tc.sql)
	}
	for _, tc := range []struct{ name, value, reset string }{
		{"datestyle", "'ISO, MDY'", "ISO, MDY"},
		{"intervalstyle", "'postgres'", "postgres"},
		{"standard_conforming_strings", "yes", "on"},
		{"application_name", "'ide'", ""},
		{"timezone", "'GMT'", "UTC"},
		{"extra_float_digits", "-10", "1"},
		{"statement_timeout", "'2min'", "0"},
		{"lock_timeout", "'0ms'", "0"},
		{"idle_in_transaction_session_timeout", "'0s'", "0"},
	} {
		_, err := execSimple(conn, "set "+tc.name+" = "+tc.value)
		require.NoError(t, err)
		_, err = execSimple(conn, "reset "+tc.name)
		require.NoError(t, err)
		rs, err := execSimple(conn, "show "+tc.name)
		require.NoError(t, err)
		require.Equal(t, tc.reset, string(rs[0].Rows[0][0]), tc.name)
	}
	for _, sql := range []string{"show default_transaction_isolation", "show transaction_read_only",
		"show in_hot_standby", "show session_authorization"} {
		rs, err := execSimple(conn, sql)
		require.NoError(t, err)
		require.Len(t, rs[0].Rows, 1)
	}
}

func TestTransactionFailureRecovery(t *testing.T) {
	for _, fail := range []string{"BEGIN", "COMMIT", "ROLLBACK"} {
		t.Run(fail, func(t *testing.T) {
			ts := startExecServer(t, func(sql string) (Result, error) {
				if sql == fail {
					return nil, &DBError{Code: 9999, Message: "transaction failure"}
				}
				return defaultExec(sql)
			})
			conn := ts.mustConnect(t)
			if fail != "BEGIN" {
				_, err := execSimple(conn, "begin")
				require.NoError(t, err)
			}
			_, err := execSimple(conn, strings.ToLower(fail))
			require.Equal(t, codeInternalError, pgErrCode(err))
			require.Equal(t, byte('I'), conn.TxStatus())
			if fail == "COMMIT" {
				require.Equal(t, []string{"BEGIN", "COMMIT", "ROLLBACK"}, ts.lastDB().history())
			}
			_, err = execSimple(conn, "select * from t")
			require.NoError(t, err)
		})
	}
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	for _, sql := range []string{"release absent", "rollback to absent", "discard all"} {
		_, err := execSimple(conn, "begin")
		require.NoError(t, err)
		_, err = execSimple(conn, sql)
		code := codeInvalidSavepointSpec
		if sql == "discard all" {
			code = codeActiveSQLTransaction
		}
		require.Equal(t, code, pgErrCode(err))
		require.Equal(t, byte('E'), conn.TxStatus())
		_, err = execSimple(conn, "rollback")
		require.NoError(t, err)
	}
}

func TestStartupFailures(t *testing.T) {
	ts := startTestServer(t, nil)
	tests := []struct {
		name string
		dsn  string
		code string
	}{
		{"bad password", "postgres://sys:wrong@ADDR/machbase?sslmode=disable", codeInvalidPassword},
		{"unknown database", "postgres://sys:manager@ADDR/other?sslmode=disable", codeInvalidCatalogName},
		{"non utf8 encoding", "postgres://sys:manager@ADDR/machbase?sslmode=disable&client_encoding=LATIN1", codeFeatureNotSupported},
		{"unknown parameter", "postgres://sys:manager@ADDR/machbase?sslmode=disable&enable_seqscan=off", codeUndefinedObject},
		{"other search_path", "postgres://sys:manager@ADDR/machbase?sslmode=disable&search_path=bob", codeFeatureNotSupported},
		{"invalid time zone", "postgres://sys:manager@ADDR/machbase?sslmode=disable&timezone=Nowhere/City", codeInvalidParameterValue},
		{"bad options", "postgres://sys:manager@ADDR/machbase?sslmode=disable&options=-c%20geqo%3Doff", codeUndefinedObject},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := ts.connect(t, tc.dsn)
			if conn != nil {
				conn.Close(context.Background())
			}
			require.Error(t, err)
			require.Equal(t, tc.code, pgErrCode(err), err.Error())
		})
	}
}

func TestStartupOptionsAndTimeZone(t *testing.T) {
	ts := startTestServer(t, nil)
	conn, err := ts.connect(t, "postgres://sys:manager@ADDR/SYS?sslmode=disable&timezone=Asia/Seoul&application_name=app1&statement_timeout=0&options=-c%20extra_float_digits%3D3")
	require.NoError(t, err)
	defer conn.Close(context.Background())
	require.Equal(t, "Asia/Seoul", conn.ParameterStatus("TimeZone"))
	require.Equal(t, "app1", conn.ParameterStatus("application_name"))

	rs, err := execSimple(conn, "select * from t")
	require.NoError(t, err)
	require.Equal(t, "2024-01-02 12:04:05.123456+09", string(rs[0].Rows[0][1]))
}

func TestSimpleSelect(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	rs, err := execSimple(conn, "select * from t;")
	require.NoError(t, err)
	require.Len(t, rs, 1)
	r := rs[0]
	require.Equal(t, "SELECT 2", r.CommandTag.String())
	require.Len(t, r.FieldDescriptions, 4)
	require.Equal(t, "name", r.FieldDescriptions[0].Name)
	require.Equal(t, oidVarchar, r.FieldDescriptions[0].DataTypeOID)
	require.Equal(t, oidTimestamptz, r.FieldDescriptions[1].DataTypeOID)
	require.Equal(t, oidFloat8, r.FieldDescriptions[2].DataTypeOID)
	require.Equal(t, "Mixed", r.FieldDescriptions[3].Name)
	require.Equal(t, oidInt4, r.FieldDescriptions[3].DataTypeOID)
	require.Equal(t, "a", string(r.Rows[0][0]))
	require.Equal(t, "2024-01-02 03:04:05.123456+00", string(r.Rows[0][1]))
	require.Equal(t, "1.5", string(r.Rows[0][2]))
	require.Equal(t, "7", string(r.Rows[0][3]))
	require.Nil(t, r.Rows[1][2])
	require.Nil(t, r.Rows[1][3])
	// trailing semicolon is removed before the statement is forwarded
	require.Equal(t, []string{"select * from t"}, ts.lastDB().history())
}

func TestCommandTags(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	tests := map[string]string{
		"insert into t values('a', 1)": "INSERT 0 1",
		"delete from t":                "DELETE 3",
		"create tag table t (name varchar(40) primary key, time datetime basetime, value double summarized)": "CREATE TABLE",
	}
	for sql, tag := range tests {
		rs, err := execSimple(conn, sql)
		require.NoError(t, err, sql)
		require.Equal(t, tag, rs[0].CommandTag.String())
	}
}

func TestEmptyAndMultiStatement(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	rs, err := execSimple(conn, " -- nothing\n ; ")
	require.NoError(t, err)
	require.Len(t, rs, 1)
	require.Empty(t, rs[0].FieldDescriptions)

	_, err = execSimple(conn, "select * from t; delete from t")
	require.Equal(t, codeFeatureNotSupported, pgErrCode(err))
	require.Empty(t, ts.lastDB().history())

	_, err = execSimple(conn, "SELECT version();\nSELECT ns.nspname, t.oid FROM pg_type AS t")
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Contains(t, pgErr.Hint, "NoTypeLoading")

	// scripts of control statements run one by one (asyncpg pool reset)
	rs, err = execSimple(conn, "SELECT pg_advisory_unlock_all();\nCLOSE ALL;\nUNLISTEN *;\nRESET ALL;")
	require.NoError(t, err)
	require.Len(t, rs, 4)
	require.Equal(t, "pg_advisory_unlock_all", string(rs[0].FieldDescriptions[0].Name))
	require.Equal(t, "UNLISTEN", rs[2].CommandTag.String())
	require.Equal(t, "RESET", rs[3].CommandTag.String())
	_, err = execSimple(conn, "unlisten chan; show foo; reset all")
	require.Equal(t, codeUndefinedObject, pgErrCode(err))
	_, err = execSimple(conn, "unlisten chan x")
	require.Equal(t, codeInternalError, pgErrCode(err))

	// semicolons in literals and comments do not split statements
	_, err = execSimple(conn, "select ';' /* ; */ from t")
	require.Equal(t, codeInternalError, pgErrCode(err))
	require.Equal(t, []string{"unlisten chan x", "select ';' /* ; */ from t"}, ts.lastDB().history())
}

func TestEngineError(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	_, err := execSimple(conn, "selec 1")
	var pe *pgconn.PgError
	require.ErrorAs(t, err, &pe)
	require.Equal(t, codeInternalError, pe.Code)
	require.Contains(t, pe.Message, "Syntax error")
	require.Equal(t, "Machbase error code 99999", pe.Detail)
	_, err = execSimple(conn, "select * from nothing")
	require.Equal(t, codeUndefinedTable, pgErrCode(err))
	// session is still usable
	_, err = execSimple(conn, "select * from t")
	require.NoError(t, err)
}

func TestTransactionStates(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)

	_, err := execSimple(conn, "COMMIT")
	require.NoError(t, err)
	require.Equal(t, byte('I'), conn.TxStatus())

	_, err = execSimple(conn, "begin isolation level read committed, read write")
	require.NoError(t, err)
	require.Equal(t, byte('T'), conn.TxStatus())

	// nested BEGIN only warns
	rs, err := execSimple(conn, "BEGIN")
	require.NoError(t, err)
	require.Equal(t, "BEGIN", rs[0].CommandTag.String())

	_, err = execSimple(conn, "SAVEPOINT sp1")
	require.NoError(t, err)
	_, err = execSimple(conn, "select * from nothing")
	require.Error(t, err)
	require.Equal(t, byte('E'), conn.TxStatus())

	_, err = execSimple(conn, "select * from t")
	require.Equal(t, codeInFailedSQLTransaction, pgErrCode(err))

	// no writes after the savepoint: recover to T
	_, err = execSimple(conn, "rollback to savepoint sp1")
	require.NoError(t, err)
	require.Equal(t, byte('T'), conn.TxStatus())

	_, err = execSimple(conn, "insert into t values('a', 1)")
	require.NoError(t, err)
	_, err = execSimple(conn, "rollback to sp1")
	require.Equal(t, codeFeatureNotSupported, pgErrCode(err))
	require.Equal(t, byte('E'), conn.TxStatus())

	// COMMIT in a failed transaction rolls back
	rs, err = execSimple(conn, "commit")
	require.NoError(t, err)
	require.Equal(t, "ROLLBACK", rs[0].CommandTag.String())
	require.Equal(t, byte('I'), conn.TxStatus())

	_, err = execSimple(conn, "begin isolation level serializable")
	require.Equal(t, codeFeatureNotSupported, pgErrCode(err))
	require.Equal(t, byte('I'), conn.TxStatus())

	require.Equal(t, []string{"BEGIN", "select * from nothing", "insert into t values('a', 1)", "ROLLBACK"}, ts.lastDB().history())
}

func TestControlStatements(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	one := func(sql string) string {
		t.Helper()
		rs, err := execSimple(conn, sql)
		require.NoError(t, err, sql)
		require.Len(t, rs[0].Rows, 1, sql)
		return string(rs[0].Rows[0][0])
	}
	require.Equal(t, "PostgreSQL 17.12 (Machbase Neo v8.0.0-test)", one("select version()"))
	require.Equal(t, "PostgreSQL 17.12 (Machbase Neo v8.0.0-test)", one("SELECT pg_catalog.version()"))
	require.Equal(t, "sys", one("select current_schema()"))
	require.Equal(t, "machbase", one("select current_database()"))
	require.Equal(t, "sys", one("select current_user"))

	alias := func(sql, value, name string) {
		t.Helper()
		rs, err := execSimple(conn, sql)
		require.NoError(t, err, sql)
		require.Len(t, rs[0].Rows, 1, sql)
		require.Equal(t, value, string(rs[0].Rows[0][0]), sql)
		require.Equal(t, name, rs[0].FieldDescriptions[0].Name, sql)
	}
	alias("SELECT CURRENT_SCHEMA() AS schema", "sys", "schema")
	alias(`select current_database() as "Db"`, "machbase", "Db")
	alias("select version() v", "PostgreSQL 17.12 (Machbase Neo v8.0.0-test)", "v")
	alias("select current_user AS u", "sys", "u")
	alias("SELECT pg_backend_pid() AS pid", strconv.FormatUint(uint64(conn.PID()), 10), "pid")
	alias("select pg_catalog.pg_backend_pid()", strconv.FormatUint(uint64(conn.PID()), 10), "pg_backend_pid")
	require.Equal(t, "read committed", one("show transaction isolation level"))
	require.Equal(t, "on", one("SHOW standard_conforming_strings"))
	require.Equal(t, "170012", one("select current_setting('server_version_num')"))

	_, err := execSimple(conn, "SET application_name = 'my app'")
	require.NoError(t, err)
	require.Equal(t, "my app", conn.ParameterStatus("application_name"))
	_, err = execSimple(conn, "SET TIME ZONE 'Asia/Seoul'")
	require.NoError(t, err)
	require.Equal(t, "Asia/Seoul", conn.ParameterStatus("TimeZone"))
	require.Equal(t, "Asia/Seoul", one("show timezone"))
	_, err = execSimple(conn, "set client_encoding to 'LATIN1'")
	require.Equal(t, codeFeatureNotSupported, pgErrCode(err))
	require.Equal(t, `"$user"`, one("show search_path"))
	_, err = execSimple(conn, "set search_path to public")
	require.NoError(t, err)
	require.Equal(t, "public", one("show search_path"))
	_, err = execSimple(conn, `SET search_path = "SYS","$user"`)
	require.NoError(t, err)
	require.Equal(t, `"SYS", "$user"`, one("show search_path"))
	_, err = execSimple(conn, "set search_path = pg_catalog, sys")
	require.NoError(t, err)
	require.Equal(t, "pg_catalog, sys", one("show search_path"))
	for _, v := range []string{"bob", "pg_catalog", "pg_catalog, bob, sys"} {
		_, err = execSimple(conn, "set search_path to "+v)
		require.Equal(t, codeFeatureNotSupported, pgErrCode(err), v)
	}
	require.Equal(t, "pg_catalog, sys", one("show search_path"))
	_, err = execSimple(conn, "reset search_path")
	require.NoError(t, err)
	require.Equal(t, `"$user"`, one("show search_path"))
	require.Equal(t, "sys", one("select current_schema()"))
	_, err = execSimple(conn, "show no_such_param")
	require.Equal(t, codeUndefinedObject, pgErrCode(err))
	for _, sql := range []string{"SET statement_timeout = 0", "set lock_timeout to '0ms'", "SET idle_in_transaction_session_timeout = '0s'", "RESET statement_timeout"} {
		_, err = execSimple(conn, sql)
		require.NoError(t, err, sql)
	}
	require.Equal(t, "0", one("show statement_timeout"))
	for in, want := range map[string]string{"'5s'": "5s", "1500": "1500ms", "'2min'": "2min", "'1h'": "1h"} {
		_, err = execSimple(conn, "SET statement_timeout = "+in)
		require.NoError(t, err, in)
		require.Equal(t, want, one("show statement_timeout"))
	}
	_, err = execSimple(conn, "SET statement_timeout = 'abc'")
	require.Equal(t, codeInvalidParameterValue, pgErrCode(err))
	_, err = execSimple(conn, "RESET statement_timeout")
	require.NoError(t, err)
	require.Equal(t, "0", one("show statement_timeout"))
	_, err = execSimple(conn, "SET lock_timeout = 'abc'")
	require.Equal(t, codeFeatureNotSupported, pgErrCode(err))
	_, err = execSimple(conn, "RESET ALL")
	require.NoError(t, err)
	require.Equal(t, "UTC", conn.ParameterStatus("TimeZone"))
	_, err = execSimple(conn, "DISCARD ALL")
	require.NoError(t, err)
	_, err = execSimple(conn, "DEALLOCATE ALL")
	require.NoError(t, err)
	_, err = execSimple(conn, "deallocate s1")
	require.Equal(t, codeInvalidSQLStatementName, pgErrCode(err))

	// none of the control statements reached the engine
	require.Empty(t, ts.lastDB().history())
}

func TestMaxConnections(t *testing.T) {
	ts := startTestServer(t, func(c *Config) { c.MaxConns = 1 })
	ts.mustConnect(t)
	_, err := ts.connect(t, "")
	require.Equal(t, codeTooManyConnections, pgErrCode(err))
}

func TestLostConnection(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	db := ts.lastDB()
	db.exec = func(sql string) (Result, error) {
		db.alive = false
		return nil, errors.New("broken pipe")
	}
	_, err := execSimple(conn, "select * from t")
	require.Equal(t, codeConnectionFailure, pgErrCode(err))
}

func TestStopClosesSessions(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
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
	_, err := execSimple(conn, "select * from t")
	require.Error(t, err)
}

func TestRemoteRequiresTLS(t *testing.T) {
	require.True(t, isLocalAddr(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}))
	require.True(t, isLocalAddr(&net.TCPAddr{IP: net.IPv6loopback}))
	require.False(t, isLocalAddr(&net.TCPAddr{IP: net.IPv4(10, 0, 0, 1)}))
}

func TestSSLRequestWithoutTLS(t *testing.T) {
	ts := startTestServer(t, nil)
	// sslmode=prefer falls back to plain text when the server answers 'N'
	conn, err := ts.connect(t, "postgres://sys:manager@ADDR/machbase?sslmode=prefer")
	require.NoError(t, err)
	conn.Close(context.Background())
}

func TestParseControl(t *testing.T) {
	s := &session{srv: &Server{}, user: "sys", dbUser: "SYS", params: defaultSessionParams()}
	tests := []struct {
		sql  string
		kind controlKind
		tag  string
		err  bool
	}{
		{"BEGIN", ctlBegin, "BEGIN", false},
		{"begin transaction;", ctlBegin, "BEGIN", false},
		{"START TRANSACTION READ WRITE", ctlBegin, "START TRANSACTION", false},
		{"BEGIN READ ONLY", ctlBegin, "", true},
		{"BEGIN ISOLATION LEVEL REPEATABLE READ", ctlBegin, "", true},
		{"begin foo", ctlNone, "", false},
		{"commit work", ctlCommit, "COMMIT", false},
		{"END", ctlCommit, "COMMIT", false},
		{"COMMIT AND CHAIN", ctlCommit, "", true},
		{"abort", ctlRollback, "ROLLBACK", false},
		{`ROLLBACK TO SAVEPOINT "_pg3_1"`, ctlRollbackTo, "ROLLBACK", false},
		{`SAVEPOINT "_pg3_1"`, ctlSavepoint, "SAVEPOINT", false},
		{"RELEASE SAVEPOINT sp", ctlRelease, "RELEASE", false},
		{"SET extra_float_digits = 3", ctlSet, "SET", false},
		{"SET SESSION TimeZone TO 'UTC'", ctlSet, "SET", false},
		{"SET LOCAL timezone = 'UTC'", ctlSet, "", true},
		{"SET timezone = DEFAULT", ctlReset, "SET", false},
		{"SET NAMES 'UTF8'", ctlSet, "SET", false},
		{"show transaction isolation level", ctlShow, "SHOW", false},
		{"select version()", ctlSelectValue, "SELECT 1", false},
		{"select current_setting('nope')", ctlSelectValue, "", true},
		{"select version() from t", ctlNone, "", false},
		{"select version() as v from t", ctlNone, "", false},
		{"select current_user u", ctlNone, "", false},
		{"select as v", ctlNone, "", false},
		{"select 1", ctlNone, "", false},
		{"select * from begin_table", ctlNone, "", false},
		{"/* c */ DISCARD ALL", ctlDiscardAll, "DISCARD ALL", false},
		{"DISCARD PLANS", ctlNone, "", false},
		{"", ctlNone, "", false},
		{"START", ctlNone, "", false},
		{"BEGIN ISOLATION", ctlNone, "", false},
		{"BEGIN ISOLATION LEVEL invalid", ctlNone, "", false},
		{"BEGIN ISOLATION LEVEL READ", ctlNone, "", false},
		{"BEGIN ISOLATION LEVEL REPEATABLE", ctlNone, "", false},
		{"BEGIN READ", ctlNone, "", false},
		{"BEGIN NOT", ctlNone, "", false},
		{"BEGIN invalid", ctlNone, "", false},
		{"BEGIN READ ONLY", ctlBegin, "", true},
		{"BEGIN DEFERRABLE", ctlBegin, "", true},
		{"BEGIN READ WRITE, NOT DEFERRABLE", ctlBegin, "BEGIN", false},
		{"COMMIT invalid", ctlNone, "", false},
		{"ROLLBACK AND CHAIN", ctlRollback, "", true},
		{"ROLLBACK invalid", ctlNone, "", false},
		{"ROLLBACK TO", ctlNone, "", false},
		{"SAVEPOINT", ctlNone, "", false},
		{"RELEASE", ctlNone, "", false},
		{"SET TIME", ctlNone, "", false},
		{"SET x", ctlNone, "", false},
		{"SET 1 = 2", ctlNone, "", false},
		{"SET x = -", ctlNone, "", false},
		{"SET extra_float_digits = +2", ctlSet, "SET", false},
		{"RESET", ctlNone, "", false},
		{"SHOW", ctlNone, "", false},
		{"SHOW 1", ctlNone, "", false},
		{"DEALLOCATE", ctlNone, "", false},
		{"UNLISTEN", ctlNone, "", false},
		{"DECLARE", ctlNone, "", false},
		{"DECLARE c", ctlNone, "", false},
		{"DECLARE c NO CURSOR FOR select 1", ctlNone, "", false},
		{"DECLARE c CURSOR WITH FOR select 1", ctlNone, "", false},
		{"DECLARE c CURSOR FOR", ctlNone, "", false},
		{"FETCH 999999999999999999999999999999 FROM c", ctlNone, "", false},
		{"FETCH", ctlNone, "", false},
		{"CLOSE", ctlNone, "", false},
	}
	for _, tc := range tests {
		ctl := s.parseControl(tokenize(tc.sql))
		require.Equal(t, tc.kind, ctl.kind, tc.sql)
		if tc.err {
			require.NotNil(t, ctl.err, tc.sql)
		} else {
			require.Nil(t, ctl.err, tc.sql)
			require.Equal(t, tc.tag, ctl.tag, tc.sql)
		}
	}
}

func TestParseOptions(t *testing.T) {
	opts, err := parseOptions(`-c TimeZone=UTC --application-name=a\ b -cDateStyle=ISO`)
	require.NoError(t, err)
	require.Equal(t, [][2]string{{"TimeZone", "UTC"}, {"application_name", "a b"}, {"DateStyle", "ISO"}}, opts)
	_, err = parseOptions("-x")
	require.Error(t, err)
}

func TestCommandTag(t *testing.T) {
	require.Equal(t, "CREATE TABLE", commandTag(tokenize("create tag table t (a int)")))
	require.Equal(t, "CREATE INDEX", commandTag(tokenize("CREATE KEYWORD INDEX i ON t(a)")))
	require.Equal(t, "DROP TABLE", commandTag(tokenize("drop table t")))
	require.Equal(t, "EXEC", commandTag(tokenize("exec table_flush(t)")))
}

// The raw protocol is used to check that an unknown minor version and _pq_
// options are reported with NegotiateProtocolVersion.
func TestNegotiateProtocolVersion(t *testing.T) {
	ts := startTestServer(t, nil)
	c, err := net.Dial("tcp", ts.addr)
	require.NoError(t, err)
	defer c.Close()
	fe := pgproto3.NewFrontend(c, c)
	fe.Send(&pgproto3.StartupMessage{
		ProtocolVersion: 3<<16 | 2,
		Parameters:      map[string]string{"user": "sys", "_pq_.foo": "bar"},
	})
	require.NoError(t, fe.Flush())
	msg, err := fe.Receive()
	require.NoError(t, err)
	npv, ok := msg.(*pgproto3.NegotiateProtocolVersion)
	require.True(t, ok, "%T", msg)
	require.Equal(t, uint32(0), npv.NewestMinorProtocol)
	require.Equal(t, []string{"_pq_.foo"}, npv.UnrecognizedOptions)
	msg, err = fe.Receive()
	require.NoError(t, err)
	_, ok = msg.(*pgproto3.AuthenticationCleartextPassword)
	require.True(t, ok, "%T", msg)
}

func TestUTF8Names(t *testing.T) {
	for _, n := range []string{"UTF8", "utf-8", "'utf-8'", "Unicode", " UTF_8 "} {
		require.True(t, isUTF8Name(n), n)
	}
	for _, n := range []string{"LATIN1", "utf16", "", "SQL_ASCII"} {
		require.False(t, isUTF8Name(n), n)
	}
}

func TestMultipleListeners(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix domain socket path semantics differ on windows")
	}
	ts := startTestServer(t, nil)
	// Keep the path short: unix socket paths are limited to about 104 bytes.
	dir, err := os.MkdirTemp("", "pgw")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	uln, err := net.Listen("unix", filepath.Join(dir, ".s.PGSQL.5655"))
	require.NoError(t, err)
	require.NoError(t, ts.srv.Start(uln))
	require.Equal(t, ts.addr, ts.srv.Addr().String())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, dsn := range []string{
		"postgres://sys:manager@" + ts.addr + "/machbase?sslmode=disable",
		"host=" + dir + " port=5655 user=sys password=manager dbname=machbase",
	} {
		conn, err := pgconn.Connect(ctx, dsn)
		require.NoError(t, err, dsn)
		rs, err := execSimple(conn, "select version()")
		require.NoError(t, err)
		require.Contains(t, string(rs[0].Rows[0][0]), "PostgreSQL 17.12")
		conn.Close(context.Background())
	}

	ts.srv.Stop()
	_, err = net.DialTimeout("tcp", ts.addr, time.Second)
	require.Error(t, err)
	_, err = net.DialTimeout("unix", filepath.Join(dir, ".s.PGSQL.5655"), time.Second)
	require.Error(t, err)
}
