package pgwire

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"math/big"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/machbase/neo-client/v2/api"
	"github.com/stretchr/testify/require"
)

func TestExtendedValidationAndRecovery(t *testing.T) {
	ts := startTestServer(t, nil)
	for _, tc := range []struct {
		name string
		msgs []pgproto3.FrontendMessage
		code string
	}{
		{"multiple statements", []pgproto3.FrontendMessage{&pgproto3.Parse{Query: "select * from t; select * from t"}}, codeSyntaxError},
		{"invalid declaration", []pgproto3.FrontendMessage{&pgproto3.Parse{Query: "declare c scroll cursor for select * from t"}}, codeFeatureNotSupported},
		{"invalid control", []pgproto3.FrontendMessage{&pgproto3.Parse{Query: "set local timezone = 'UTC'"}}, codeFeatureNotSupported},
		{"missing portal description", []pgproto3.FrontendMessage{&pgproto3.Describe{ObjectType: 'P', Name: "absent"}}, codeInvalidCursorName},
		{"invalid description subtype", []pgproto3.FrontendMessage{&pgproto3.Describe{ObjectType: 'X'}}, codeProtocolViolation},
		{"invalid close subtype", []pgproto3.FrontendMessage{&pgproto3.Close{ObjectType: 'X'}}, codeProtocolViolation},
		{"missing argument", []pgproto3.FrontendMessage{
			&pgproto3.Parse{Query: "select * from t where name = $1"}, &pgproto3.Bind{},
		}, codeProtocolViolation},
		{"invalid argument format", []pgproto3.FrontendMessage{
			&pgproto3.Parse{Query: "select * from t where name = $1"},
			&pgproto3.Bind{Parameters: [][]byte{[]byte("a")}, ParameterFormatCodes: []int16{2}},
		}, codeProtocolViolation},
		{"wrong argument format count", []pgproto3.FrontendMessage{
			&pgproto3.Parse{Query: "select * from t where name = $1"},
			&pgproto3.Bind{Parameters: [][]byte{[]byte("a")}, ParameterFormatCodes: []int16{0, 1}},
		}, codeProtocolViolation},
		{"wrong result format count", []pgproto3.FrontendMessage{
			&pgproto3.Parse{Query: "select * from t"}, &pgproto3.Bind{ResultFormatCodes: []int16{0, 1}},
		}, codeProtocolViolation},
		{"invalid binary argument", []pgproto3.FrontendMessage{
			&pgproto3.Parse{Query: "select * from t where name = $1", ParameterOIDs: []uint32{oidInt4}},
			&pgproto3.Bind{Parameters: [][]byte{{1}}, ParameterFormatCodes: []int16{1}},
		}, codeInvalidBinaryRepresentation},
		{"duplicate portal", []pgproto3.FrontendMessage{
			&pgproto3.Parse{Query: "select * from t"},
			&pgproto3.Bind{DestinationPortal: "p"}, &pgproto3.Bind{DestinationPortal: "p"},
		}, codeDuplicateCursor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := ts.mustConnect(t)
			msgs := roundTrip(t, conn, tc.msgs...)
			require.Contains(t, msgTypes(msgs), "ErrorResponse:"+tc.code)
			require.Equal(t, "ReadyForQuery:I", msgTypes(msgs)[len(msgs)-1])
			res, err := execSimple(conn, "select * from t")
			require.NoError(t, err)
			require.Len(t, res[0].Rows, 2)
		})
	}
}

func TestExtendedCloseAndReuse(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	msgs := roundTrip(t, conn,
		&pgproto3.Parse{Name: "s", Query: "select * from t"},
		&pgproto3.Bind{PreparedStatement: "s", DestinationPortal: "p"},
		&pgproto3.Execute{Portal: "p", MaxRows: 1},
		&pgproto3.Close{ObjectType: 'P', Name: "p"},
		&pgproto3.Close{ObjectType: 'S', Name: "s"},
		&pgproto3.Close{ObjectType: 'P', Name: "absent"},
		&pgproto3.Close{ObjectType: 'S', Name: "absent"},
		&pgproto3.Parse{Name: "s", Query: "select * from t"},
		&pgproto3.Bind{PreparedStatement: "s", DestinationPortal: "p"},
		&pgproto3.Describe{ObjectType: 'P', Name: "p"},
		&pgproto3.Execute{Portal: "p"},
	)
	require.Equal(t, []string{"ParseComplete", "BindComplete", "DataRow", "PortalSuspended",
		"CloseComplete", "CloseComplete", "CloseComplete", "CloseComplete", "ParseComplete",
		"BindComplete", "RowDescription", "DataRow", "DataRow", "CommandComplete:SELECT 2", "ReadyForQuery:I"}, msgTypes(msgs))

	for _, tc := range []struct{ sql, tag string }{
		{"", "EmptyQueryResponse"},
		{"delete from t", "CommandComplete:DELETE 3"},
		{"show timezone", "CommandComplete:SHOW"},
		{"select * from t", "CommandComplete:SELECT 0"},
	} {
		t.Run(tc.sql, func(t *testing.T) {
			msgs := roundTrip(t, conn, &pgproto3.Parse{Query: tc.sql}, &pgproto3.Bind{},
				&pgproto3.Execute{}, &pgproto3.Execute{})
			require.Equal(t, tc.tag, msgTypes(msgs)[len(msgs)-2])
		})
	}
}

func TestExtendedStatementLimitAndDeallocate(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	msgs := make([]pgproto3.FrontendMessage, 0, maxNamedStatements)
	for i := range maxNamedStatements {
		msgs = append(msgs, &pgproto3.Parse{Name: fmt.Sprintf("s%d", i), Query: "select * from t"})
	}
	require.NotContains(t, msgTypes(roundTrip(t, conn, msgs...)), "ErrorResponse:"+codeConfigLimitExceeded)
	reply := roundTrip(t, conn, &pgproto3.Parse{Name: "extra", Query: "select * from t"})
	require.Equal(t, []string{"ErrorResponse:53400", "ReadyForQuery:I"}, msgTypes(reply))
	_, err := execSimple(conn, "deallocate s0")
	require.NoError(t, err)
	reply = roundTrip(t, conn, &pgproto3.Parse{Name: "extra", Query: "select * from t"})
	require.Equal(t, []string{"ParseComplete", "ReadyForQuery:I"}, msgTypes(reply))
	_, err = execSimple(conn, "deallocate all")
	require.NoError(t, err)
	reply = roundTrip(t, conn, &pgproto3.Describe{ObjectType: 'S', Name: "extra"})
	require.Equal(t, []string{"ErrorResponse:26000", "ReadyForQuery:I"}, msgTypes(reply))
}

func TestResultReadFailureRecovery(t *testing.T) {
	for _, sql := range []string{"select broken", "declare c cursor for select broken", "COPY (select broken) TO STDOUT"} {
		t.Run(sql, func(t *testing.T) {
			var result *failingResult
			ts := startExecServer(t, func(sql string) (Result, error) {
				if sql == "select broken" {
					result = &failingResult{Result: &fakeResult{kind: "select",
						cols: []Column{{Name: "V", Type: api.SqlTypeInt32}}},
						err: &DBError{Code: machbaseQueryCanceledCode, Message: "fetch canceled"}}
					return result, nil
				}
				return defaultExec(sql)
			})
			conn := ts.mustConnect(t)
			if strings.HasPrefix(sql, "declare") {
				_, err := execSimple(conn, sql)
				require.NoError(t, err)
				_, err = execSimple(conn, "move all from c")
				require.Equal(t, codeQueryCanceled, pgErrCode(err))
				require.True(t, result.closed)
			} else {
				res := conn.ExecParams(testCtx(t), sql, nil, nil, nil, nil).Read()
				require.Equal(t, codeQueryCanceled, pgErrCode(res.Err))
				require.True(t, result.closed)
			}
			_, err := execSimple(conn, "select * from t")
			require.NoError(t, err)
		})
	}
}

func testCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// roundTrip sends raw frontend messages followed by Sync and returns the
// backend messages up to and including ReadyForQuery.
func roundTrip(t *testing.T, conn *pgconn.PgConn, msgs ...pgproto3.FrontendMessage) []pgproto3.BackendMessage {
	t.Helper()
	fe := conn.Frontend()
	for _, m := range msgs {
		fe.Send(m)
	}
	fe.Send(&pgproto3.Sync{})
	require.NoError(t, fe.Flush())
	var ret []pgproto3.BackendMessage
	for {
		msg, err := fe.Receive()
		require.NoError(t, err)
		// The frontend reuses message buffers; keep a summary only.
		ret = append(ret, copyBackend(msg))
		if _, ok := msg.(*pgproto3.ReadyForQuery); ok {
			return ret
		}
	}
}

func copyBackend(msg pgproto3.BackendMessage) pgproto3.BackendMessage {
	switch m := msg.(type) {
	case *pgproto3.DataRow:
		vals := make([][]byte, len(m.Values))
		for i, v := range m.Values {
			if v != nil {
				vals[i] = append([]byte{}, v...)
			}
		}
		return &pgproto3.DataRow{Values: vals}
	case *pgproto3.CommandComplete:
		return &pgproto3.CommandComplete{CommandTag: append([]byte{}, m.CommandTag...)}
	case *pgproto3.ErrorResponse:
		c := *m
		return &c
	case *pgproto3.ReadyForQuery:
		c := *m
		return &c
	}
	return msg
}

func msgTypes(msgs []pgproto3.BackendMessage) []string {
	var ret []string
	for _, m := range msgs {
		name := strings.TrimPrefix(strings.TrimPrefix(typeName(m), "*pgproto3."), "pgproto3.")
		switch mm := m.(type) {
		case *pgproto3.CommandComplete:
			name += ":" + string(mm.CommandTag)
		case *pgproto3.ErrorResponse:
			name += ":" + mm.Code
		case *pgproto3.ReadyForQuery:
			name += ":" + string(mm.TxStatus)
		}
		ret = append(ret, name)
	}
	return ret
}

func typeName(v any) string {
	return strings.TrimPrefix(strings.TrimPrefix(fmtType(v), "*"), "pgproto3.")
}

func fmtType(v any) string {
	switch v.(type) {
	case *pgproto3.ParseComplete:
		return "ParseComplete"
	case *pgproto3.BindComplete:
		return "BindComplete"
	case *pgproto3.CloseComplete:
		return "CloseComplete"
	case *pgproto3.ParameterDescription:
		return "ParameterDescription"
	case *pgproto3.RowDescription:
		return "RowDescription"
	case *pgproto3.NoData:
		return "NoData"
	case *pgproto3.DataRow:
		return "DataRow"
	case *pgproto3.PortalSuspended:
		return "PortalSuspended"
	case *pgproto3.CommandComplete:
		return "CommandComplete"
	case *pgproto3.EmptyQueryResponse:
		return "EmptyQueryResponse"
	case *pgproto3.ErrorResponse:
		return "ErrorResponse"
	case *pgproto3.ReadyForQuery:
		return "ReadyForQuery"
	case *pgproto3.NoticeResponse:
		return "NoticeResponse"
	case *pgproto3.CopyInResponse:
		return "CopyInResponse"
	case *pgproto3.CopyOutResponse:
		return "CopyOutResponse"
	case *pgproto3.CopyData:
		return "CopyData"
	case *pgproto3.CopyDone:
		return "CopyDone"
	}
	return "other"
}

func TestExtendedSelectWithParams(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	res := conn.ExecParams(testCtx(t), "select * from t where name = $1", [][]byte{[]byte("a")}, nil, nil, nil).Read()
	require.NoError(t, res.Err)
	require.Equal(t, "SELECT 2", res.CommandTag.String())
	require.Len(t, res.FieldDescriptions, 4)
	require.Equal(t, "a", string(res.Rows[0][0]))
	require.Equal(t, "1.5", string(res.Rows[0][2]))

	db := ts.lastDB()
	require.Equal(t, []string{"select * from t where name = ?"}, db.prepares)
	require.Equal(t, [][]BindArg{{{Type: api.SqlTypeString, Value: "a"}}}, db.bindHistory())
	require.Empty(t, db.history())
}

func TestExtendedBinaryResults(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	res := conn.ExecParams(testCtx(t), "select * from t", nil, nil, nil, []int16{1}).Read()
	require.NoError(t, res.Err)
	row := res.Rows[0]
	require.Equal(t, "a", string(row[0]))
	// timestamptz: microseconds since 2000-01-01
	us := int64(binary.BigEndian.Uint64(row[1]))
	want := time.Date(2024, 1, 2, 3, 4, 5, 123456000, time.UTC)
	require.Equal(t, want.UnixMicro()-time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).UnixMicro(), us)
	require.Equal(t, 1.5, math.Float64frombits(binary.BigEndian.Uint64(row[2])))
	require.Equal(t, int32(7), int32(binary.BigEndian.Uint32(row[3])))
	require.Nil(t, res.Rows[1][2])
}

func TestExtendedPrepareDescribe(t *testing.T) {
	ts := startTestServer(t, func(c *Config) {
		orig := c.Connector
		c.Connector = func(ctx context.Context, user, password string) (DBConn, error) {
			db, err := orig(ctx, user, password)
			if err == nil {
				db.(*fakeDB).paramTypes = map[string][]Param{
					"insert into t values(?, ?, ?)": {
						{Type: api.SqlTypeString, Precision: 40},
						{Type: api.SqlTypeDatetime},
						{Type: api.SqlTypeDouble},
					},
				}
			}
			return db, err
		}
	})
	conn := ts.mustConnect(t)
	ctx := testCtx(t)
	sd, err := conn.Prepare(ctx, "ins", "insert into t values($1, $2::TIMESTAMP, $3)", nil)
	require.NoError(t, err)
	require.Equal(t, []uint32{oidUnspecified, oidTimestamp, oidFloat8}, sd.ParamOIDs)
	require.Empty(t, sd.Fields)

	f8 := binary.BigEndian.AppendUint64(nil, math.Float64bits(2.5))
	res := conn.ExecPrepared(ctx, "ins",
		[][]byte{[]byte("a"), []byte("2024-01-02 03:04:05.5"), f8}, []int16{0, 0, 1}, nil).Read()
	require.NoError(t, res.Err)
	require.Equal(t, "INSERT 0 1", res.CommandTag.String())
	binds := ts.lastDB().bindHistory()
	require.Len(t, binds, 1)
	require.Equal(t, BindArg{Type: api.SqlTypeString, Value: "a"}, binds[0][0])
	require.Equal(t, api.SqlTypeDatetime, binds[0][1].Type)
	require.True(t, time.Date(2024, 1, 2, 3, 4, 5, 500000000, time.UTC).Equal(binds[0][1].Value.(time.Time)))
	require.Equal(t, BindArg{Type: api.SqlTypeDouble, Value: 2.5}, binds[0][2])

	// a duplicate name is rejected and the session recovers at Sync
	_, err = conn.Prepare(ctx, "ins", "select * from t", nil)
	require.Equal(t, codeDuplicatePreparedStmt, pgErrCode(err))
	_, err = execSimple(conn, "DEALLOCATE ins")
	require.NoError(t, err)
	_, err = conn.Prepare(ctx, "ins", "select * from t", nil)
	require.NoError(t, err)
}

func TestExtendedPortalSuspend(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	msgs := roundTrip(t, conn,
		&pgproto3.Parse{Query: "select * from t"},
		&pgproto3.Bind{},
		&pgproto3.Describe{ObjectType: 'P'},
		&pgproto3.Execute{MaxRows: 1},
		&pgproto3.Execute{MaxRows: 1},
		&pgproto3.Execute{MaxRows: 1},
	)
	require.Equal(t, []string{"ParseComplete", "BindComplete", "RowDescription",
		"DataRow", "PortalSuspended", "DataRow", "PortalSuspended", "CommandComplete:SELECT 0",
		"ReadyForQuery:I"}, msgTypes(msgs))
}

func TestExtendedErrorSkipsUntilSync(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	msgs := roundTrip(t, conn,
		&pgproto3.Parse{Query: "selec 1"},
		&pgproto3.Bind{},
		&pgproto3.Execute{},
	)
	require.Equal(t, []string{"ErrorResponse:XX000", "ReadyForQuery:I"}, msgTypes(msgs))

	msgs = roundTrip(t, conn,
		&pgproto3.Parse{Query: ""},
		&pgproto3.Bind{},
		&pgproto3.Describe{ObjectType: 'S'},
		&pgproto3.Execute{},
		&pgproto3.Parse{Query: "select * from t where name = $1"},
		&pgproto3.Bind{}, // missing parameter
		&pgproto3.Execute{},
	)
	require.Equal(t, []string{"ParseComplete", "BindComplete", "ParameterDescription", "NoData",
		"EmptyQueryResponse", "ParseComplete", "ErrorResponse:08P01", "ReadyForQuery:I"}, msgTypes(msgs))

	msgs = roundTrip(t, conn,
		&pgproto3.Parse{Query: "select * from t where name = :name"},
	)
	require.Equal(t, []string{"ErrorResponse:0A000", "ReadyForQuery:I"}, msgTypes(msgs))
}

func TestExtendedInFailedTransaction(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	_, err := execSimple(conn, "BEGIN")
	require.NoError(t, err)
	msgs := roundTrip(t, conn,
		&pgproto3.Parse{Query: "select * from nothing"},
	)
	require.Equal(t, []string{"ErrorResponse:42P01", "ReadyForQuery:E"}, msgTypes(msgs))
	msgs = roundTrip(t, conn,
		&pgproto3.Parse{Query: "select * from t"},
	)
	require.Equal(t, []string{"ErrorResponse:25P02", "ReadyForQuery:E"}, msgTypes(msgs))
	msgs = roundTrip(t, conn,
		&pgproto3.Parse{Query: "ROLLBACK"},
		&pgproto3.Bind{},
		&pgproto3.Execute{},
	)
	require.Equal(t, []string{"ParseComplete", "BindComplete", "CommandComplete:ROLLBACK", "ReadyForQuery:I"}, msgTypes(msgs))
}

func TestExtendedControlStatements(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	res := conn.ExecParams(testCtx(t), "show transaction isolation level", nil, nil, nil, nil).Read()
	require.NoError(t, res.Err)
	require.Equal(t, "SHOW", res.CommandTag.String())
	require.Equal(t, "read committed", string(res.Rows[0][0]))
	res = conn.ExecParams(testCtx(t), "SELECT CURRENT_SCHEMA() AS schema", nil, nil, nil, nil).Read()
	require.NoError(t, res.Err)
	require.Equal(t, "SELECT 1", res.CommandTag.String())
	require.Equal(t, "schema", res.FieldDescriptions[0].Name)
	require.Equal(t, "sys", string(res.Rows[0][0]))
	res = conn.ExecParams(testCtx(t), "BEGIN", nil, nil, nil, nil).Read()
	require.NoError(t, res.Err)
	require.Equal(t, byte('T'), conn.TxStatus())
	res = conn.ExecParams(testCtx(t), "SAVEPOINT \"_pg3_1\"", nil, nil, nil, nil).Read()
	require.NoError(t, res.Err)
	res = conn.ExecParams(testCtx(t), "COMMIT", nil, nil, nil, nil).Read()
	require.NoError(t, res.Err)
	require.Equal(t, byte('I'), conn.TxStatus())
}

func TestPgxDefaultMode(t *testing.T) {
	ts := startTestServer(t, func(c *Config) {
		orig := c.Connector
		c.Connector = func(ctx context.Context, user, password string) (DBConn, error) {
			db, err := orig(ctx, user, password)
			if err == nil {
				db.(*fakeDB).paramTypes = map[string][]Param{
					"insert into t values(?, ?, ?)": {
						{Type: api.SqlTypeString, Precision: 40},
						{Type: api.SqlTypeDatetime},
						{Type: api.SqlTypeDouble},
					},
				}
			}
			return db, err
		}
	})
	ctx := testCtx(t)
	conn, err := pgx.Connect(ctx, "postgres://sys:manager@"+ts.addr+"/machbase?sslmode=disable")
	require.NoError(t, err)
	defer conn.Close(ctx)

	var name string
	var tm time.Time
	var value *float64
	var mixed *int32
	require.NoError(t, conn.QueryRow(ctx, "select * from t where name = $1", "a").Scan(&name, &tm, &value, &mixed))
	require.Equal(t, "a", name)
	require.True(t, time.Date(2024, 1, 2, 3, 4, 5, 123456000, time.UTC).Equal(tm))
	require.Equal(t, 1.5, *value)
	require.Equal(t, int32(7), *mixed)

	when := time.Date(2025, 5, 6, 7, 8, 9, 0, time.UTC)
	tag, err := conn.Exec(ctx, "insert into t values($1, $2, $3)", "b", when, 3.25)
	require.NoError(t, err)
	require.Equal(t, "INSERT 0 1", tag.String())
	binds := ts.lastDB().bindHistory()
	last := binds[len(binds)-1]
	require.Equal(t, BindArg{Type: api.SqlTypeString, Value: "b"}, last[0])
	require.True(t, when.Equal(last[1].Value.(time.Time)))
	require.Equal(t, BindArg{Type: api.SqlTypeDouble, Value: 3.25}, last[2])

	// single-value session queries are answered by the listener, also when
	// pgx prepares and describes them
	rows, err := conn.Query(ctx, "SELECT CURRENT_SCHEMA() AS schema")
	require.NoError(t, err)
	require.Equal(t, "schema", rows.FieldDescriptions()[0].Name)
	var schema string
	require.True(t, rows.Next())
	require.NoError(t, rows.Scan(&schema))
	rows.Close()
	require.NoError(t, rows.Err())
	require.Equal(t, "sys", schema)
	var pid int32
	require.NoError(t, conn.QueryRow(ctx, "SELECT pg_backend_pid() AS pid").Scan(&pid))
	require.Equal(t, conn.PgConn().PID(), uint32(pid))
	sent := append(ts.lastDB().history(), ts.lastDB().prepares...)
	require.NotContains(t, strings.ToLower(strings.Join(sent, "\n")), "current_schema")
	require.NotContains(t, strings.ToLower(strings.Join(sent, "\n")), "pg_backend_pid")

	// statements are cached and reused
	require.NoError(t, conn.QueryRow(ctx, "select * from t where name = $1", "a").Scan(&name, &tm, &value, &mixed))
	require.Equal(t, 1, strings.Count(strings.Join(ts.lastDB().prepares, "\n"), "select * from t where name = ?"))
}

func TestCursors(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	run := func(sql string) *pgconn.Result {
		t.Helper()
		rs, err := execSimple(conn, sql)
		require.NoError(t, err, sql)
		return rs[0]
	}
	run("BEGIN")
	require.Equal(t, "DECLARE CURSOR", run(`DECLARE "c1" NO SCROLL CURSOR WITHOUT HOLD FOR select * from t`).CommandTag.String())
	r := run(`FETCH FORWARD 1 FROM "c1"`)
	require.Equal(t, "FETCH 1", r.CommandTag.String())
	require.Len(t, r.FieldDescriptions, 4)
	require.Equal(t, "a", string(r.Rows[0][0]))
	r = run("fetch all c1")
	require.Equal(t, "FETCH 1", r.CommandTag.String())
	require.Equal(t, "b", string(r.Rows[0][0]))
	require.Equal(t, "FETCH 0", run("FETCH NEXT FROM c1").CommandTag.String())

	// psycopg checks for the cursor in pg_cursors
	require.Len(t, run("SELECT 1 FROM pg_catalog.pg_cursors WHERE name = 'c1'").Rows, 1)
	require.Equal(t, "CLOSE CURSOR", run(`CLOSE "c1"`).CommandTag.String())
	require.Len(t, run("SELECT 1 FROM pg_catalog.pg_cursors WHERE name = 'c1'").Rows, 0)

	// cursors without HOLD end with the transaction
	run("DECLARE c2 CURSOR FOR select * from t")
	require.Equal(t, "MOVE 1", run("MOVE 1 IN c2").CommandTag.String())
	run("COMMIT")
	_, err := execSimple(conn, "FETCH 1 FROM c2")
	require.Equal(t, codeInvalidCursorName, pgErrCode(err))

	_, err = execSimple(conn, "DECLARE c3 SCROLL CURSOR FOR select * from t")
	require.Equal(t, codeFeatureNotSupported, pgErrCode(err))
	_, err = execSimple(conn, "FETCH BACKWARD 1 FROM c3")
	require.Equal(t, codeFeatureNotSupported, pgErrCode(err))

	// psycopg server cursors: DECLARE with parameters over the extended
	// protocol, Describe of the cursor portal, then FETCH by simple query.
	run("BEGIN")
	ctx := testCtx(t)
	res := conn.ExecParams(ctx, `DECLARE "c4" CURSOR FOR select * from t where name = $1`,
		[][]byte{[]byte("a")}, nil, nil, nil).Read()
	require.NoError(t, res.Err)
	msgs := roundTrip(t, conn, &pgproto3.Describe{ObjectType: 'P', Name: "c4"})
	require.Equal(t, []string{"RowDescription", "ReadyForQuery:T"}, msgTypes(msgs))
	require.Equal(t, "FETCH 2", run("FETCH FORWARD ALL FROM c4").CommandTag.String())
	run("ROLLBACK")
}

func TestCatalogQueries(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	ctx := testCtx(t)
	typeInfo := "SELECT\n    typname AS name, oid, typarray AS array_oid,\n    oid::regtype::text AS regtype, typdelim AS delimiter\nFROM pg_type t\nWHERE t.oid = to_regtype($1)\nORDER BY t.oid\n"
	rr := conn.ExecParams(ctx, typeInfo, [][]byte{[]byte("hstore")}, nil, nil, nil)
	require.False(t, rr.NextRow())
	require.Len(t, rr.FieldDescriptions(), 5)
	_, err := rr.Close()
	require.NoError(t, err)

	hasTable := "SELECT pg_catalog.pg_class.relname \nFROM pg_catalog.pg_class JOIN pg_catalog.pg_namespace ON pg_catalog.pg_namespace.oid = pg_catalog.pg_class.relnamespace \nWHERE pg_catalog.pg_class.relname = $1::VARCHAR AND pg_catalog.pg_class.relkind = ANY (ARRAY[$2::VARCHAR, $3::VARCHAR, $4::VARCHAR, $5::VARCHAR, $6::VARCHAR]) AND pg_catalog.pg_table_is_visible(pg_catalog.pg_class.oid) AND pg_catalog.pg_namespace.nspname != $7::VARCHAR"
	args := [][]byte{[]byte("t"), []byte("r"), []byte("p"), []byte("f"), []byte("v"), []byte("m"), []byte("pg_catalog")}
	res := conn.ExecParams(ctx, hasTable, args, nil, nil, nil).Read()
	require.NoError(t, res.Err)
	require.Len(t, res.Rows, 1)
	require.Equal(t, "t", string(res.Rows[0][0]))
	args[0] = []byte("nothing")
	res = conn.ExecParams(ctx, hasTable, args, nil, nil, nil).Read()
	require.NoError(t, res.Err)
	require.Empty(t, res.Rows)

	tableNames := "SELECT pg_catalog.pg_class.relname \nFROM pg_catalog.pg_class JOIN pg_catalog.pg_namespace ON pg_catalog.pg_namespace.oid = pg_catalog.pg_class.relnamespace \nWHERE pg_catalog.pg_class.relkind = ANY (ARRAY[$1::VARCHAR, $2::VARCHAR]) AND pg_catalog.pg_class.relpersistence != $3::VARCHAR AND pg_catalog.pg_table_is_visible(pg_catalog.pg_class.oid) AND pg_catalog.pg_namespace.nspname != $4::VARCHAR"
	res = conn.ExecParams(ctx, tableNames, [][]byte{[]byte("r"), []byte("p"), []byte("t"), []byte("pg_catalog")}, nil, nil, nil).Read()
	require.NoError(t, res.Err)
	require.Len(t, res.Rows, 2)
	require.Equal(t, "other", string(res.Rows[0][0]))
	require.Equal(t, "t", string(res.Rows[1][0]))

	// SQLAlchemy with stream_results wraps reflection queries in DECLARE.
	args[0] = []byte("t")
	res = conn.ExecParams(ctx, `DECLARE "c_1" CURSOR WITHOUT HOLD FOR `+hasTable, args, nil, nil, nil).Read()
	require.NoError(t, res.Err)
	require.Equal(t, "DECLARE CURSOR", res.CommandTag.String())
	rs, err := execSimple(conn, `FETCH FORWARD 5 FROM "c_1"`)
	require.NoError(t, err)
	require.Len(t, rs[0].Rows, 1)
	require.Equal(t, "t", string(rs[0].Rows[0][0]))
	_, err = execSimple(conn, `CLOSE "c_1"`)
	require.NoError(t, err)

	// Other system catalog queries of GUI tools get an empty result.
	userTypes := `SELECT      n.nspname as schema, t.typname as typename, t.oid::integer as typeid
      FROM        pg_type t
        LEFT JOIN   pg_catalog.pg_namespace n ON n.oid = t.typnamespace
      WHERE       (t.typrelid = 0 OR (SELECT c.relkind = 'c' FROM pg_catalog.pg_class c WHERE c.oid = t.typrelid))
        AND     n.nspname NOT IN ('pg_catalog', 'information_schema')
     AND     NOT EXISTS(SELECT 1 FROM pg_catalog.pg_type el WHERE el.oid = t.typelem AND el.typarray = t.oid);`
	// pgconn's Read() keeps FieldDescriptions only when rows exist, so the
	// result readers are used directly.
	mrr := conn.Exec(ctx, userTypes)
	require.True(t, mrr.NextResult())
	var names []string
	for _, fd := range mrr.ResultReader().FieldDescriptions() {
		names = append(names, fd.Name)
	}
	require.Equal(t, []string{"schema", "typename", "typeid"}, names)
	require.False(t, mrr.ResultReader().NextRow())
	tag, err := mrr.ResultReader().Close()
	require.NoError(t, err)
	require.Equal(t, "SELECT 0", tag.String())
	require.NoError(t, mrr.Close())
	rr = conn.ExecParams(ctx, "select extname, extversion from pg_extension where extname = $1", [][]byte{[]byte("x")}, nil, nil, nil)
	require.Len(t, rr.FieldDescriptions(), 2)
	require.False(t, rr.NextRow())
	_, err = rr.Close()
	require.NoError(t, err)
	sent := strings.ToLower(strings.Join(append(ts.lastDB().history(), ts.lastDB().prepares...), "\n"))
	require.NotContains(t, sent, "pg_type")
	require.NotContains(t, sent, "pg_extension")
}

func TestSystemCatalogQuery(t *testing.T) {
	tests := []struct {
		sql   string
		names []string // nil: not a system catalog query
	}{
		{"select * from pg_catalog.pg_roles", []string{"?column?"}},
		{"SELECT DISTINCT a.attname, count(*) c, x::int, y::text AS z, 'k' k, CASE WHEN 1 THEN 2 END, pg_catalog.format_type(a, b)::text, 1 FROM pg_attribute a",
			[]string{"attname", "c", "x", "z", "k", "case", "format_type", "?column?"}},
		{"with r as (select * from x) select r.oid, extract(year from now()) from information_schema.tables, r",
			[]string{"oid", "extract"}},
		{"select table_name from information_schema.columns where x = 1 order by 1", []string{"table_name"}},
		{"select 1 from t where t.a in (select oid from pg_class)", []string{"?column?"}},
		{"select * from mytable", nil},
		{"select * from pg_data", nil},
		{"select pg_catalog.format_type(a, b) from mytable", nil},
		{"select pg_class from mytable", nil},
		{"insert into t select * from pg_class", nil},
	}
	for _, tc := range tests {
		cat := matchCatalog(tokenize(tc.sql))
		if tc.names == nil {
			require.Nil(t, cat, tc.sql)
			continue
		}
		require.NotNil(t, cat, tc.sql)
		var names []string
		for _, c := range cat.cols {
			names = append(names, c.Name)
		}
		require.Equal(t, tc.names, names, tc.sql)
	}
}

func TestSystemCatalogAggregate(t *testing.T) {
	tests := []struct {
		sql  string
		cols []string
		row  []any // nil: no single aggregate row
	}{
		{"SELECT COUNT(*) FROM pg_catalog.pg_extension WHERE extname IN ('edb_job_scheduler', 'dbms_scheduler')",
			[]string{"count"}, []any{int64(0)}},
		{"select pg_catalog.count(e.oid)::int as n, max(extname) m, sum(x) from pg_extension e",
			[]string{"n", "m", "sum"}, []any{int64(0), nil, nil}},
		{"select count(*) from pg_extension group by extname", []string{"count"}, nil},
		{"select count(*), extname from pg_extension", []string{"count", "extname"}, nil},
		{"select count(*) + 1 from pg_extension", []string{"count"}, nil},
		{"select count(a)(b) from pg_extension", []string{"count"}, nil},
	}
	for _, tc := range tests {
		cat := matchCatalog(tokenize(tc.sql))
		require.NotNil(t, cat, tc.sql)
		var names []string
		for _, c := range cat.cols {
			names = append(names, c.Name)
		}
		require.Equal(t, tc.cols, names, tc.sql)
		res, perr := cat.run(nil, nil)
		require.Nil(t, perr)
		var rows [][]any
		for {
			row, err := res.Next(context.Background())
			require.NoError(t, err)
			if row == nil {
				break
			}
			rows = append(rows, row)
		}
		if tc.row == nil {
			require.Empty(t, rows, tc.sql)
		} else {
			require.Equal(t, [][]any{tc.row}, rows, tc.sql)
		}
	}
}

func TestCancelRequest(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var canceled atomic.Int32
	ts := startTestServer(t, func(c *Config) {
		orig := c.Connector
		c.Connector = func(ctx context.Context, user, password string) (DBConn, error) {
			db, err := orig(ctx, user, password)
			if err != nil {
				return nil, err
			}
			f := db.(*fakeDB)
			f.cancel = func() error {
				canceled.Add(1)
				close(release)
				return nil
			}
			f.exec = func(sql string) (Result, error) {
				if sql == "select slow" {
					close(entered)
					<-release
					return nil, &DBError{Code: machbaseQueryCanceledCode, Message: "Query is canceled."}
				}
				return defaultExec(sql)
			}
			return f, nil
		}
	})
	conn := ts.mustConnect(t)
	errc := make(chan error, 1)
	go func() {
		_, err := execSimple(conn, "select slow")
		errc <- err
	}()
	<-entered
	require.NoError(t, conn.CancelRequest(testCtx(t)))
	select {
	case err := <-errc:
		require.Equal(t, codeQueryCanceled, pgErrCode(err))
	case <-time.After(5 * time.Second):
		t.Fatal("query was not canceled")
	}
	require.EqualValues(t, 1, canceled.Load())
	_, err := execSimple(conn, "select * from t")
	require.NoError(t, err)
}

func TestStatementTimeout(t *testing.T) {
	var canceled atomic.Int32
	release := make(chan struct{}, 1)
	ts := startTestServer(t, func(c *Config) {
		orig := c.Connector
		c.Connector = func(ctx context.Context, user, password string) (DBConn, error) {
			db, err := orig(ctx, user, password)
			if err != nil {
				return nil, err
			}
			f := db.(*fakeDB)
			f.cancel = func() error {
				canceled.Add(1)
				release <- struct{}{}
				return nil
			}
			f.exec = func(sql string) (Result, error) {
				if sql == "select slow" {
					select {
					case <-release:
						return nil, &DBError{Code: machbaseQueryCanceledCode, Message: "Query is canceled."}
					case <-time.After(5 * time.Second):
						return &fakeResult{kind: "other"}, nil
					}
				}
				return defaultExec(sql)
			}
			return f, nil
		}
	})
	conn := ts.mustConnect(t)
	_, err := execSimple(conn, "SET statement_timeout = 100")
	require.NoError(t, err)
	start := time.Now()
	_, err = execSimple(conn, "select slow")
	require.Equal(t, codeQueryCanceled, pgErrCode(err))
	require.Contains(t, err.Error(), "statement timeout")
	require.Less(t, time.Since(start), 3*time.Second)
	require.Equal(t, int32(1), canceled.Load())
	// A fast statement is not canceled by a stale timer.
	_, err = execSimple(conn, "select * from t")
	require.NoError(t, err)
	time.Sleep(200 * time.Millisecond)
	require.Equal(t, int32(1), canceled.Load())
}

func TestRewritePlaceholders(t *testing.T) {
	tests := []struct {
		in        string
		out       string
		n         int
		positions []int
		hints     map[int]uint32
		code      string
	}{
		{in: "select * from t where a = $1 and b = $2", out: "select * from t where a = ? and b = ?", n: 2, positions: []int{0, 1}},
		{in: "select $2, $1, $2", out: "select ?, ?, ?", n: 2, positions: []int{1, 0, 1}},
		{in: "select * from t where a = ?", out: "select * from t where a = ?"},
		{in: "select '$1', \"$2\" -- $3\n from M$SYS_TABLES where a = $1", out: "select '$1', \"$2\" -- $3\n from M$SYS_TABLES where a = ?", n: 1, positions: []int{0}},
		{in: "x = $1::VARCHAR(40) and y = $2::timestamp with time zone and z = $3::int8[]", out: "x = ? and y = ? and z = ?", n: 3, positions: []int{0, 1, 2},
			hints: map[int]uint32{0: oidVarchar, 1: oidTimestamptz, 2: 0}},
		{in: "x = $1::regtype", out: "x = ?::regtype", n: 1, positions: []int{0}},
		{in: "x = $1::double precision", out: "x = ?", n: 1, positions: []int{0}, hints: map[int]uint32{0: oidFloat8}},
		{in: "a = $1 and b = ?", code: codeSyntaxError},
		{in: "a = $2", code: codeSyntaxError},
		{in: "a = :name", code: codeFeatureNotSupported},
	}
	for _, tc := range tests {
		ph, perr := rewritePlaceholders(tc.in)
		if tc.code != "" {
			require.NotNil(t, perr, tc.in)
			require.Equal(t, tc.code, perr.Code, tc.in)
			continue
		}
		require.Nil(t, perr, tc.in)
		require.Equal(t, tc.out, ph.sql, tc.in)
		require.Equal(t, tc.n, ph.numParams, tc.in)
		require.Equal(t, tc.positions, ph.positions, tc.in)
		if tc.hints != nil {
			require.Equal(t, tc.hints, ph.hints, tc.in)
		}
	}
}

func TestBindArg(t *testing.T) {
	s := &session{params: defaultSessionParams(), typeMap: pgtype.NewMap()}
	seoul, _ := time.LoadLocation("Asia/Seoul")
	s.params.loc = seoul
	num, _ := numericFromString("12345678901234567890")
	tests := []struct {
		v      any
		src    uint32
		target api.SqlType
		want   BindArg
		code   string
	}{
		{v: int32(7), target: api.SqlTypeInt64, want: BindArg{api.SqlTypeInt64, int32(7)}},
		{v: "42", target: api.SqlTypeInt32, want: BindArg{api.SqlTypeInt32, "42"}},
		{v: "4x", target: api.SqlTypeInt32, code: codeInvalidTextRepresentation},
		{v: 2.0, target: api.SqlTypeInt16, want: BindArg{api.SqlTypeInt16, int64(2)}},
		{v: 2.5, target: api.SqlTypeInt16, code: codeInvalidTextRepresentation},
		{v: num, target: api.SqlTypeUInt64, want: BindArg{api.SqlTypeUInt64, "12345678901234567890"}},
		{v: "NaN", target: api.SqlTypeDouble, want: BindArg{api.SqlTypeDouble, math.NaN()}},
		{v: true, target: api.SqlTypeDouble, want: BindArg{api.SqlTypeDouble, float64(1)}},
		{v: "2024-01-02 03:04:05", target: api.SqlTypeDatetime,
			want: BindArg{api.SqlTypeDatetime, time.Date(2024, 1, 2, 3, 4, 5, 0, seoul)}},
		{v: "1700000000000000000", target: api.SqlTypeDatetime,
			want: BindArg{api.SqlTypeDatetime, time.Unix(0, 1700000000000000000)}},
		{v: "192.168.0.1", target: api.SqlTypeIPv4, want: BindArg{api.SqlTypeIPv4, net.ParseIP("192.168.0.1")}},
		{v: "{1,2}", target: api.SqlTypeInt32Array, want: BindArg{api.SqlTypeInt32Array, "[1,2]"}},
		{v: []any{int64(1), nil}, target: api.SqlTypeInt64Array, want: BindArg{api.SqlTypeInt64Array, "[1,NULL]"}},
		{v: "2024-01-02 03:04:05+09", src: oidUnspecified, target: api.SqlTypeString,
			want: BindArg{api.SqlTypeDatetime, time.Date(2024, 1, 1, 18, 4, 5, 0, time.UTC)}},
		{v: "2024-01-02 03:04:05+09", src: oidText, target: api.SqlTypeString,
			want: BindArg{api.SqlTypeString, "2024-01-02 03:04:05+09"}},
		{v: int64(5), target: api.SqlTypeString, want: BindArg{api.SqlTypeString, "5"}},
		{v: time.Unix(0, 0), target: api.SqlTypeIPv4, code: codeDatatypeMismatch},
		{v: nil, target: api.SqlTypeDouble, want: BindArg{Type: api.SqlTypeDouble}},
		{v: true, target: api.SqlTypeInt32, want: BindArg{api.SqlTypeInt32, int64(1)}},
		{v: false, target: api.SqlTypeInt32, want: BindArg{api.SqlTypeInt32, int64(0)}},
		{v: math.NaN(), target: api.SqlTypeInt64, code: codeInvalidTextRepresentation},
		{v: "-1", target: api.SqlTypeUInt64, code: codeInvalidTextRepresentation},
		{v: []byte{1}, target: api.SqlTypeInt32, code: codeDatatypeMismatch},
		{v: int32(3), target: api.SqlTypeDouble, want: BindArg{api.SqlTypeDouble, float64(3)}},
		{v: mustNumeric("1.5"), target: api.SqlTypeFloat, want: BindArg{api.SqlTypeFloat, 1.5}},
		{v: pgtype.Numeric{}, target: api.SqlTypeFloat, code: codeDatatypeMismatch},
		{v: " -inf ", target: api.SqlTypeDouble, want: BindArg{api.SqlTypeDouble, math.Inf(-1)}},
		{v: "abc", target: api.SqlTypeDouble, code: codeInvalidTextRepresentation},
		{v: false, target: api.SqlTypeDouble, want: BindArg{api.SqlTypeDouble, float64(0)}},
		{v: []byte{1}, target: api.SqlTypeDouble, code: codeDatatypeMismatch},
		{v: time.Unix(5, 0), target: api.SqlTypeDatetime, want: BindArg{api.SqlTypeDatetime, time.Unix(5, 0)}},
		{v: int64(5), target: api.SqlTypeDatetime, want: BindArg{api.SqlTypeDatetime, int64(5)}},
		{v: int32(5), target: api.SqlTypeDatetime, want: BindArg{api.SqlTypeDatetime, int64(5)}},
		{v: "yesterday", target: api.SqlTypeDatetime, code: codeInvalidTextRepresentation},
		{v: true, target: api.SqlTypeDatetime, code: codeDatatypeMismatch},
		{v: netip.MustParsePrefix("10.0.0.1/32"), target: api.SqlTypeIPv4, want: BindArg{api.SqlTypeIPv4, net.IP{10, 0, 0, 1}}},
		{v: "10.0.0", target: api.SqlTypeIPv4, code: codeInvalidTextRepresentation},
		{v: []byte{1}, target: api.SqlTypeBinary, want: BindArg{api.SqlTypeBinary, []byte{1}}},
		{v: "ab", target: api.SqlTypeBinary, want: BindArg{api.SqlTypeBinary, []byte("ab")}},
		{v: int64(1), target: api.SqlTypeBinary, code: codeDatatypeMismatch},
		{v: " 1.50 ", target: api.SqlTypeDecimal, want: BindArg{api.SqlTypeDecimal, "1.50"}},
		{v: int64(3), target: api.SqlTypeDecimal, want: BindArg{api.SqlTypeDecimal, "3"}},
		{v: []byte{1}, target: api.SqlTypeDecimal, code: codeDatatypeMismatch},
		{v: "[1, 2.5]", target: api.SqlTypeVector, want: BindArg{api.SqlTypeVector, []float64{1, 2.5}}},
		{v: "{}", target: api.SqlTypeVector, want: BindArg{api.SqlTypeVector, []float64{}}},
		{v: []any{float32(1), mustNumeric("2.5")}, target: api.SqlTypeVector, want: BindArg{api.SqlTypeVector, []float64{1, 2.5}}},
		{v: []any{nil}, target: api.SqlTypeVector, code: codeInvalidTextRepresentation},
		{v: "[1,x]", target: api.SqlTypeVector, code: codeInvalidTextRepresentation},
		{v: int64(1), target: api.SqlTypeVector, code: codeInvalidTextRepresentation},
		{v: int64(1), target: api.SqlTypeInt32Array, code: codeDatatypeMismatch},
		{v: time.Unix(5, 0), target: api.SqlTypeString, want: BindArg{api.SqlTypeDatetime, time.Unix(5, 0)}},
		{v: []byte("ab"), target: api.SqlTypeString, want: BindArg{api.SqlTypeString, "ab"}},
	}
	for i, tc := range tests {
		got, perr := s.bindArg(0, tc.v, tc.src, Param{Type: tc.target})
		if tc.code != "" {
			require.NotNil(t, perr, "case %d", i)
			require.Equal(t, tc.code, perr.Code, "case %d", i)
			continue
		}
		require.Nil(t, perr, "case %d", i)
		require.Equal(t, tc.want.Type, got.Type, "case %d", i)
		switch w := tc.want.Value.(type) {
		case time.Time:
			require.True(t, w.Equal(got.Value.(time.Time)), "case %d: %v", i, got.Value)
		case float64:
			if math.IsNaN(w) {
				require.True(t, math.IsNaN(got.Value.(float64)), "case %d", i)
				continue
			}
			require.Equal(t, w, got.Value, "case %d", i)
		default:
			require.Equal(t, tc.want.Value, got.Value, "case %d", i)
		}
	}
}

func TestDecodeParam(t *testing.T) {
	s := &session{params: defaultSessionParams(), typeMap: pgtype.NewMap()}
	v, perr := s.decodeParam(0, oidNumeric, 0, []byte("1.50"))
	require.Nil(t, perr)
	require.Equal(t, "1.50", numericString(v.(pgtype.Numeric)))
	v, perr = s.decodeParam(0, oidJSONB, 1, []byte("\x01{\"a\":1}"))
	require.Nil(t, perr)
	require.Equal(t, `{"a":1}`, v)
	_, perr = s.decodeParam(0, oidInt8, 1, []byte{1, 2})
	require.Equal(t, codeInvalidBinaryRepresentation, perr.Code)
	_, perr = s.decodeParam(0, 99999, 1, []byte{1})
	require.Equal(t, codeFeatureNotSupported, perr.Code)
}

func TestBinaryEncoderRoundTrip(t *testing.T) {
	m := pgtype.NewMap()
	be := &binaryEncoder{m: m}
	dec := func(oid uint32, b []byte) any {
		typ, ok := m.TypeForOID(oid)
		require.True(t, ok)
		v, err := typ.Codec.DecodeValue(m, oid, pgtype.BinaryFormatCode, b)
		require.NoError(t, err)
		return v
	}
	b, err := be.encode(uint64(math.MaxUint64), oidNumeric)
	require.NoError(t, err)
	require.Equal(t, "18446744073709551615", numericString(dec(oidNumeric, b).(pgtype.Numeric)))
	b, err = be.encode(net.ParseIP("10.0.0.1"), oidInet)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.1/32", dec(oidInet, b).(interface{ String() string }).String())
	b, err = be.encode(uint32(4000000000), oidInt8)
	require.NoError(t, err)
	require.Equal(t, int64(4000000000), dec(oidInt8, b))
	b, err = be.encode(int64(26), oidOID)
	require.NoError(t, err)
	require.Equal(t, []byte{0, 0, 0, 26}, b)
	b, err = be.encode(float32(1.25), oidFloat4)
	require.NoError(t, err)
	require.Equal(t, float32(1.25), dec(oidFloat4, b))

	ts := time.Date(2024, 1, 2, 3, 4, 5, 123456789, time.UTC)
	for _, tc := range []struct {
		v    any
		oid  uint32
		want any
	}{
		{int16(-1), oidInt2, int16(-1)},
		{int32(-2), oidInt4, int32(-2)},
		{float32(0.5), oidFloat8, 0.5},
		{true, oidBool, true},
		{false, oidBool, false},
		{"s", oidText, "s"},
		{[]byte("b"), oidVarchar, "b"},
		{int64(5), oidText, "5"},
		{[]byte{1}, oidBytea, []byte{1}},
		{"x", oidBytea, []byte("x")},
		{ts, oidTimestamptz, ts.Truncate(time.Microsecond)},
		{&ts, oidTimestamptz, ts.Truncate(time.Microsecond)},
		{big.NewInt(42), oidNumeric, "42"},
		{mustDecimal("1.25"), oidNumeric, "1.25"},
		{uint16(7), oidInt4, int32(7)},
	} {
		b, err := be.encode(tc.v, tc.oid)
		require.NoError(t, err, "%T", tc.v)
		got := dec(tc.oid, b)
		if n, ok := got.(pgtype.Numeric); ok {
			got = numericString(n)
		}
		if tm, ok := got.(time.Time); ok {
			require.True(t, tc.want.(time.Time).Equal(tm), "%v", tm)
			continue
		}
		require.Equal(t, tc.want, got, "%T", tc.v)
	}
	for _, v := range []any{nil, (*time.Time)(nil), (*big.Int)(nil), (*api.Decimal)(nil), (*api.Array)(nil), api.Vector(nil), net.IP(nil)} {
		b, err := be.encode(v, oidNumeric)
		require.NoError(t, err)
		require.Nil(t, b, "%T", v)
	}
	_, err = be.encode(net.IP{1, 2, 3}, oidInet)
	require.Error(t, err)
	arr, err := api.NewArray(api.SqlTypeInt32, int32(1), nil, int32(3))
	require.NoError(t, err)
	b, err = be.encode(arr, oidInt4Array)
	require.NoError(t, err)
	require.Equal(t, []any{int32(1), nil, int32(3)}, dec(oidInt4Array, b))
	b, err = be.encode(api.Vector{1, 2}, oidFloat4Array)
	require.NoError(t, err)
	require.Equal(t, []any{float32(1), float32(2)}, dec(oidFloat4Array, b))
}

func mustNumeric(s string) pgtype.Numeric {
	n, err := numericFromString(s)
	if err != nil {
		panic(err)
	}
	return n
}

func mustDecimal(s string) api.Decimal {
	d, err := api.ParseDecimal(s, 10, 2)
	if err != nil {
		panic(err)
	}
	return d
}

type stringer struct{}

func (stringer) String() string { return "str" }

func TestTextEncoder(t *testing.T) {
	te := &textEncoder{}
	ts := time.Date(2024, 1, 2, 3, 4, 5, 120000999, time.UTC)
	dec := mustDecimal("1.25")
	arr, err := api.NewArray(api.SqlTypeInt64, int64(1), nil, int64(-3))
	require.NoError(t, err)
	for _, tc := range []struct {
		v    any
		want string
	}{
		{"s", "s"}, {true, "t"}, {false, "f"}, {[]byte{1, 0xab}, `\x01ab`},
		{int16(-1), "-1"}, {int32(2), "2"}, {int64(3), "3"}, {4, "4"},
		{uint16(5), "5"}, {uint32(6), "6"}, {uint64(math.MaxUint64), "18446744073709551615"},
		{float32(1.5), "1.5"}, {0.1, "0.1"}, {math.NaN(), "NaN"}, {math.Inf(1), "Infinity"}, {math.Inf(-1), "-Infinity"},
		{ts, "2024-01-02 03:04:05.12+00"}, {&ts, "2024-01-02 03:04:05.12+00"},
		{net.ParseIP("10.0.0.1"), "10.0.0.1"}, {dec, "1.25"}, {&dec, "1.25"}, {big.NewInt(-9), "-9"},
		{arr, "{1,NULL,-3}"}, {api.Vector{1, 2.5}, "{1,2.5}"}, {stringer{}, "str"},
	} {
		b, err := te.encode(tc.v)
		require.NoError(t, err, "%T", tc.v)
		require.Equal(t, tc.want, string(b), "%T", tc.v)
	}
	for _, v := range []any{nil, (*time.Time)(nil), net.IP(nil), (*api.Decimal)(nil), (*big.Int)(nil), (*api.Array)(nil), api.Vector(nil)} {
		b, err := te.encode(v)
		require.NoError(t, err)
		require.Nil(t, b, "%T", v)
	}
	_, err = te.encode(struct{}{})
	require.Error(t, err)
	_, err = te.appendArray(nil, []any{struct{}{}})
	require.Error(t, err)
	b, err := te.appendArray(nil, []any{(*big.Int)(nil), "a"})
	require.NoError(t, err)
	require.Equal(t, "{NULL,a}", string(b))

	te.loc = time.FixedZone("odd", -(5*3600 + 30*60 + 15))
	b, err = te.encode(time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC))
	require.NoError(t, err)
	require.Equal(t, "2024-01-01 21:33:50-05:30:15", string(b))
	require.Equal(t, time.Unix(-1, 999999000), truncateMicros(time.Unix(-1, 999999999)))
}

func TestPgTypeOf(t *testing.T) {
	for _, tc := range []struct {
		col  Column
		want pgType
	}{
		{Column{OID: oidBool}, pgType{oidBool, 1, -1}},
		{Column{OID: oidInt2}, pgType{oidInt2, 2, -1}},
		{Column{OID: oidOID}, pgType{oidOID, 4, -1}},
		{Column{OID: oidInt8}, pgType{oidInt8, 8, -1}},
		{Column{OID: oidName}, pgType{oidName, 64, -1}},
		{Column{OID: oidText}, pgType{oidText, -1, -1}},
		{Column{Type: api.SqlTypeInt16}, pgType{oidInt2, 2, -1}},
		{Column{Type: api.SqlTypeUInt16}, pgType{oidInt4, 4, -1}},
		{Column{Type: api.SqlTypeUInt32}, pgType{oidInt8, 8, -1}},
		{Column{Type: api.SqlTypeUInt64}, pgType{oidNumeric, -1, -1}},
		{Column{Type: api.SqlTypeFloat}, pgType{oidFloat4, 4, -1}},
		{Column{Type: api.SqlTypeString, Size: 20}, pgType{oidVarchar, -1, 24}},
		{Column{Type: api.SqlTypeString}, pgType{oidVarchar, -1, -1}},
		{Column{Type: api.SqlTypeJSON}, pgType{oidJSON, -1, -1}},
		{Column{Type: api.SqlTypeDecimal, Size: 10, Scale: 2}, pgType{oidNumeric, -1, (10 << 16) | 2 + 4}},
		{Column{Type: api.SqlTypeDecimal}, pgType{oidNumeric, -1, -1}},
		{Column{Type: api.SqlTypeInt16Array}, pgType{oidInt2Array, -1, -1}},
		{Column{Type: api.SqlTypeInt32Array}, pgType{oidInt4Array, -1, -1}},
		{Column{Type: api.SqlTypeInt64Array}, pgType{oidInt8Array, -1, -1}},
		{Column{Type: api.SqlTypeDecimalArray}, pgType{oidNumericArr, -1, -1}},
		{Column{Type: api.SqlTypeVector}, pgType{oidFloat4Array, -1, -1}},
		{Column{Type: api.SqlTypeDoubleArray}, pgType{oidFloat8Array, -1, -1}},
		{Column{Type: api.SqlType(-12345)}, pgType{oidText, -1, -1}},
	} {
		require.Equal(t, tc.want, pgTypeOf(tc.col), "%+v", tc.col)
	}
}

func TestValueHelpers(t *testing.T) {
	var uuid [16]byte
	uuid[15] = 1
	for _, tc := range []struct {
		v    any
		want string
		name string
	}{
		{nil, "", "<nil>"},
		{"s", "s", "text"},
		{[]byte("b"), "b", "bytea"},
		{true, "true", "boolean"},
		{false, "false", ""},
		{int16(1), "1", "smallint"},
		{int32(2), "2", "integer"},
		{int64(3), "3", "bigint"},
		{float32(1.5), "1.5", "real"},
		{2.5, "2.5", "double precision"},
		{mustNumeric("1.50"), "1.50", "numeric"},
		{time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC), "2024-01-02 03:04:05+00", "timestamp"},
		{netip.MustParsePrefix("10.0.0.1/32"), "10.0.0.1", "inet"},
		{netip.MustParsePrefix("10.0.0.0/8"), "10.0.0.0/8", ""},
		{uuid, "00000000-0000-0000-0000-000000000001", "uuid"},
		{[]any{int64(1), nil, "a"}, "[1,NULL,a]", "array"},
		{map[string]int{"a": 1}, `{"a":1}`, "map[string]int"},
	} {
		require.Equal(t, tc.want, valueString(tc.v, nil), "%T", tc.v)
		if tc.name != "" {
			require.Equal(t, tc.name, pgValueTypeName(tc.v))
		}
	}
	require.NotEmpty(t, valueString(make(chan int), nil))

	require.Equal(t, "", numericString(pgtype.Numeric{}))
	require.Equal(t, "NaN", numericString(pgtype.Numeric{Valid: true, NaN: true}))
	require.Equal(t, "Infinity", numericString(pgtype.Numeric{Valid: true, InfinityModifier: pgtype.Infinity}))
	require.Equal(t, "-Infinity", numericString(pgtype.Numeric{Valid: true, InfinityModifier: pgtype.NegativeInfinity}))
	_, err := numericFromString("x")
	require.Error(t, err)

	require.Equal(t, float64(1), toFloat64(int16(1)))
	require.Equal(t, float64(2), toFloat64(int32(2)))
	require.True(t, math.IsNaN(toFloat64("x")))
	for in, want := range map[string]float64{"inf": math.Inf(1), "-Infinity": math.Inf(-1), "1e3": 1000} {
		f, err := parsePgFloat(in)
		require.NoError(t, err)
		require.Equal(t, want, f)
	}
	for _, v := range []any{1, uint16(1), uint32(1)} {
		n, ok := toInt64(v)
		require.True(t, ok)
		require.EqualValues(t, 1, n)
	}
	_, ok := toInt64("1")
	require.False(t, ok)

	for _, v := range []any{(*big.Int)(nil), (*api.Decimal)(nil), net.IP(nil), (*api.Array)(nil), api.Vector(nil), (*time.Time)(nil)} {
		pv, err := pgValue(v)
		require.NoError(t, err)
		require.Nil(t, pv, "%T", v)
	}
	pv, err := pgValue(uint32(5))
	require.NoError(t, err)
	require.Equal(t, int64(5), pv)
	pv, err = pgValue(time.Unix(0, 1999))
	require.NoError(t, err)
	require.Equal(t, time.Unix(0, 1000), pv)
	bad, err := api.NewArray(api.SqlTypeUInt64, uint64(1))
	require.NoError(t, err)
	pv, err = pgValue(bad)
	require.NoError(t, err)
	require.Equal(t, "1", numericString(pv.([]any)[0].(pgtype.Numeric)))

	seoul, _ := time.LoadLocation("Asia/Seoul")
	require.Equal(t, time.Date(2024, 1, 2, 3, 0, 0, 0, time.UTC), wallClockIn(time.Date(2024, 1, 2, 3, 0, 0, 0, seoul), nil))
	_, ok = parsePgTimestamp("2024-01-02", nil)
	require.True(t, ok)
	_, ok = parsePgTimestampWithZone("x")
	require.False(t, ok)
	_, ok = parsePgTimestampWithZone("2024-01-02 bad")
	require.False(t, ok)
}

func TestDecodeParamTypes(t *testing.T) {
	s := &session{params: defaultSessionParams(), typeMap: pgtype.NewMap()}
	seoul, _ := time.LoadLocation("Asia/Seoul")
	s.params.loc = seoul
	v, perr := s.decodeParam(0, oidInt4, 0, nil)
	require.Nil(t, perr)
	require.Nil(t, v)
	v, perr = s.decodeParam(0, oidName, 1, []byte("n"))
	require.Nil(t, perr)
	require.Equal(t, "n", v)
	v, perr = s.decodeParam(0, oidJSONB, 0, []byte(`{}`))
	require.Nil(t, perr)
	require.Equal(t, "{}", v)
	_, perr = s.decodeParam(0, oidJSONB, 1, []byte(`{}`))
	require.Equal(t, codeInvalidBinaryRepresentation, perr.Code)
	v, perr = s.decodeParam(0, 99999, 0, []byte("x"))
	require.Nil(t, perr)
	require.Equal(t, "x", v)
	_, perr = s.decodeParam(0, oidInt4, 0, []byte("x"))
	require.Equal(t, codeInvalidTextRepresentation, perr.Code)
	v, perr = s.decodeParam(0, oidTimestamp, 0, []byte("2024-01-02 03:04:05"))
	require.Nil(t, perr)
	require.Equal(t, "2024-01-02 03:04:05", v.(time.Time).Format(time.DateTime))
	arg, perr := s.bindArg(0, v, oidTimestamp, Param{Type: api.SqlTypeDatetime})
	require.Nil(t, perr)
	require.True(t, time.Date(2024, 1, 2, 3, 4, 5, 0, seoul).Equal(arg.Value.(time.Time)))
	v, perr = s.decodeParam(0, oidDate, 0, []byte("2024-01-02"))
	require.Nil(t, perr)
	require.True(t, time.Date(2024, 1, 2, 0, 0, 0, 0, seoul).Equal(v.(time.Time)))
}

func TestParseCursorStatements(t *testing.T) {
	s := &session{srv: &Server{}, user: "sys", dbUser: "SYS", params: defaultSessionParams()}
	sql := `DECLARE "c" BINARY NO SCROLL CURSOR WITH HOLD FOR select * from t`
	ctl := s.parseControl(tokenize(sql))
	require.Equal(t, ctlDeclare, ctl.kind)
	require.Nil(t, ctl.err)
	require.True(t, ctl.binary)
	require.True(t, ctl.hold)
	require.Equal(t, "select * from t", sql[ctl.pos:])

	for sql, want := range map[string]int64{
		"FETCH c": 1, "FETCH NEXT FROM c": 1, "FETCH 10 IN c": 10, "FETCH ALL FROM c": -1,
		"FETCH FORWARD FROM c": 1, "FETCH FORWARD 5 FROM c": 5, "FETCH FORWARD ALL FROM \"c\"": -1,
	} {
		ctl := s.parseControl(tokenize(sql))
		require.Equal(t, ctlFetch, ctl.kind, sql)
		require.Nil(t, ctl.err, sql)
		require.Equal(t, want, ctl.count, sql)
		require.Equal(t, "c", ctl.name, sql)
	}
	require.Equal(t, ctlClose, s.parseControl(tokenize("CLOSE ALL")).kind)
	require.Equal(t, ctlNone, s.parseControl(tokenize("DECLARE c CURSOR")).kind)
}

func TestDDLInTransaction(t *testing.T) {
	ts := startTestServer(t, func(c *Config) {
		orig := c.Connector
		c.Connector = func(ctx context.Context, user, password string) (DBConn, error) {
			db, err := orig(ctx, user, password)
			if err != nil {
				return nil, err
			}
			f := db.(*fakeDB)
			inTx := false
			f.exec = func(sql string) (Result, error) {
				switch {
				case sql == "BEGIN":
					inTx = true
				case sql == "COMMIT" || sql == "ROLLBACK":
					inTx = false
				case strings.HasPrefix(sql, "create ") || strings.HasPrefix(sql, "drop "):
					if inTx {
						return nil, &DBError{Code: machbaseNotSupportedInTxCode, Message: "This statement is not supported."}
					}
					if strings.Contains(sql, "boolean") {
						return nil, &DBError{Code: 2041, Message: "Invalid column type: (BOOLEAN)."}
					}
					return &fakeResult{kind: "other"}, nil
				}
				return defaultExec(sql)
			}
			return f, nil
		}
	})
	ctx := context.Background()
	var notices []string
	cfg := ts.connConfig(t)
	cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) { notices = append(notices, n.Message) }
	conn, err := pgconn.ConnectConfig(ctx, cfg)
	require.NoError(t, err)
	defer conn.Close(ctx)
	db := ts.lastDB()

	// Simple query: DDL before any write runs outside the engine tx.
	_, err = execSimple(conn, "BEGIN")
	require.NoError(t, err)
	n := len(db.history())
	_, err = execSimple(conn, "drop table x")
	require.NoError(t, err)
	res, err := execSimple(conn, "create table x (id bigint, v double precision, ts timestamp without time zone)")
	require.NoError(t, err)
	require.Equal(t, "CREATE TABLE", res[0].CommandTag.String())
	require.Equal(t, []string{"ROLLBACK", "drop table x", "BEGIN",
		"ROLLBACK", "create table x (id LONG, v DOUBLE, ts timestamp without time zone)", "BEGIN"}, db.history()[n:])
	require.Len(t, notices, 2)
	require.Contains(t, notices[0], "not transactional")

	// After a write, DDL is rejected because the write would be lost.
	_, err = execSimple(conn, "insert into t values('a', 1)")
	require.NoError(t, err)
	_, err = execSimple(conn, "create table y (id int)")
	require.Equal(t, codeActiveSQLTransaction, pgErrCode(err))
	_, err = execSimple(conn, "ROLLBACK")
	require.NoError(t, err)

	// Extended protocol: DDL is executed at Execute time, not prepared.
	_, err = execSimple(conn, "BEGIN")
	require.NoError(t, err)
	r := conn.ExecParams(ctx, "create table z (a real, b float(53), c smallint)", nil, nil, nil, nil).Read()
	require.NoError(t, r.Err)
	require.Equal(t, "CREATE TABLE", r.CommandTag.String())
	require.Contains(t, db.history(), "create table z (a FLOAT, b DOUBLE, c SHORT)")
	// Unsupported types reach Machbase unchanged and fail.
	r = conn.ExecParams(ctx, "create table b (flag boolean)", nil, nil, nil, nil).Read()
	require.ErrorContains(t, r.Err, "BOOLEAN")
	_, err = execSimple(conn, "ROLLBACK")
	require.NoError(t, err)

	// Outside a transaction, DDL runs directly.
	n = len(db.history())
	_, err = execSimple(conn, "create table w (id int)")
	require.NoError(t, err)
	require.Equal(t, []string{"create table w (id int)"}, db.history()[n:])
}

func TestDDLTransactionRestartFailures(t *testing.T) {
	for _, fail := range []string{"ROLLBACK", "BEGIN"} {
		t.Run(fail, func(t *testing.T) {
			begins := 0
			ts := startExecServer(t, func(sql string) (Result, error) {
				if sql == "BEGIN" {
					begins++
				}
				if sql == fail && (fail != "BEGIN" || begins > 1) {
					return nil, &DBError{Code: 9999, Message: "cannot change engine transaction"}
				}
				if sql == "create table x (id int)" {
					return &fakeResult{kind: "other"}, nil
				}
				return defaultExec(sql)
			})
			c := ts.rawConnect(t)
			c.send(t, &pgproto3.Query{String: "begin"})
			c.untilReady(t)
			c.send(t, &pgproto3.Query{String: "create table x (id int)"})
			if fail == "BEGIN" {
				_, ok := c.receive(t).(*pgproto3.NoticeResponse)
				require.True(t, ok)
				_, ok = c.receive(t).(*pgproto3.CommandComplete)
				require.True(t, ok)
				c.expectFatal(t, codeConnectionFailure)
			} else {
				require.Equal(t, []string{"ErrorResponse:XX000", "ReadyForQuery:E"}, msgTypes(c.untilReady(t)))
				require.NotContains(t, ts.lastDB().history(), "create table x (id int)")
			}
		})
	}
}

func TestCursorDefinitionAndPreparedFetch(t *testing.T) {
	ts := startTestServer(t, nil)
	conn := ts.mustConnect(t)
	_, err := execSimple(conn, "declare c binary cursor with hold for select * from t")
	require.NoError(t, err)
	_, err = execSimple(conn, "declare c cursor for select * from t")
	require.Equal(t, codeDuplicateCursor, pgErrCode(err))
	_, err = execSimple(conn, "declare d cursor for delete from t")
	require.Equal(t, codeInvalidCursorDefinition, pgErrCode(err))
	_, err = execSimple(conn, "declare d cursor for select * from nothing")
	require.Equal(t, codeUndefinedTable, pgErrCode(err))
	desc, err := conn.Prepare(testCtx(t), "fetch", "fetch 1 from c", nil)
	require.NoError(t, err)
	require.Len(t, desc.Fields, 4)
	r := conn.ExecPrepared(testCtx(t), "fetch", nil, nil, nil).Read()
	require.NoError(t, r.Err)
	require.Equal(t, "FETCH 1", r.CommandTag.String())
	require.Len(t, r.Rows, 1)
	_, err = execSimple(conn, "close c")
	require.NoError(t, err)
	r = conn.ExecPrepared(testCtx(t), "fetch", nil, nil, nil).Read()
	require.Equal(t, codeInvalidCursorName, pgErrCode(r.Err))
	_, err = conn.Prepare(testCtx(t), "missing", "fetch 1 from c", nil)
	require.Equal(t, codeInvalidCursorName, pgErrCode(err))
}

func TestExtendedEngineFailurePaths(t *testing.T) {
	ts := startTestServer(t, func(c *Config) {
		orig := c.Connector
		c.Connector = func(ctx context.Context, user, password string) (DBConn, error) {
			db, err := orig(ctx, user, password)
			if err == nil {
				db.(*fakeDB).paramTypes = map[string][]Param{
					"select * from t where name = ?": {{Type: api.SqlTypeString}, {Type: api.SqlTypeString}},
					"insert into t values(?, ?, ?)":  {{Type: api.SqlTypeInt16}, {Type: api.SqlTypeString}, {Type: api.SqlTypeString}},
				}
			}
			return db, err
		}
	})
	conn := ts.mustConnect(t)
	msgs := roundTrip(t, conn, &pgproto3.Parse{Query: "select * from t where name = $1"})
	require.Equal(t, []string{"ErrorResponse:42601", "ReadyForQuery:I"}, msgTypes(msgs))
	msgs = roundTrip(t, conn, &pgproto3.Parse{Query: "insert into t values($1, $2, $3)"},
		&pgproto3.Bind{Parameters: [][]byte{[]byte("bad"), nil, nil}})
	require.Equal(t, []string{"ParseComplete", "ErrorResponse:22P02", "ReadyForQuery:I"}, msgTypes(msgs))
	msgs = roundTrip(t, conn, &pgproto3.Parse{Name: "s", Query: "select * from t"},
		&pgproto3.Bind{PreparedStatement: "s"}, &pgproto3.Close{ObjectType: 'S', Name: "s"}, &pgproto3.Execute{})
	require.Equal(t, []string{"ParseComplete", "BindComplete", "CloseComplete", "ErrorResponse:26000", "ReadyForQuery:I"}, msgTypes(msgs))

	_, err := execSimple(conn, "begin")
	require.NoError(t, err)
	msgs = roundTrip(t, conn, &pgproto3.Parse{Name: "active", Query: "select * from t"},
		&pgproto3.Bind{PreparedStatement: "active", DestinationPortal: "p"})
	require.Equal(t, []string{"ParseComplete", "BindComplete", "ReadyForQuery:T"}, msgTypes(msgs))
	_, err = execSimple(conn, "select * from nothing")
	require.Equal(t, codeUndefinedTable, pgErrCode(err))
	for _, msg := range []pgproto3.FrontendMessage{
		&pgproto3.Bind{PreparedStatement: "active", DestinationPortal: "other"},
		&pgproto3.Execute{Portal: "p"},
	} {
		require.Equal(t, []string{"ErrorResponse:25P02", "ReadyForQuery:E"}, msgTypes(roundTrip(t, conn, msg)))
	}
	_, err = execSimple(conn, "rollback")
	require.NoError(t, err)
}

func TestResultEncodingFailure(t *testing.T) {
	ts := startExecServer(t, func(sql string) (Result, error) {
		if sql == "select unencodable" {
			return &fakeResult{kind: "select", cols: []Column{{Name: "V", Type: api.SqlTypeString}},
				rows: [][]any{{struct{}{}}}}, nil
		}
		return defaultExec(sql)
	})
	conn := ts.mustConnect(t)
	for _, sql := range []string{"select unencodable", "COPY (select unencodable) TO STDOUT"} {
		r := conn.ExecParams(testCtx(t), sql, nil, nil, nil, nil).Read()
		require.Equal(t, codeInternalError, pgErrCode(r.Err))
		require.ErrorContains(t, r.Err, "cannot encode")
		_, err := execSimple(conn, "select * from t")
		require.NoError(t, err)
	}
}

func TestLocalTimestampWire(t *testing.T) {
	s := &session{params: defaultSessionParams(), typeMap: pgtype.NewMap()}
	loc, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	s.params.loc = loc
	typ := pgTypeOf(Column{Type: api.SqlTypeLocalTimestamp, Scale: 9})
	require.Equal(t, oidTimestamp, typ.OID)
	require.Equal(t, int32(6), typ.TypeMod)
	require.Equal(t, oidTimestamp, paramOIDOf(Param{Type: api.SqlTypeLocalTimestamp}))
	require.Equal(t, oidTimestamptz, pgTypeOf(Column{Type: api.SqlTypeDatetime}).OID)
	te := textEncoder{loc: loc}
	be := binaryEncoder{m: s.typeMap}
	for _, value := range []string{"0001-01-01 00:00:00.000000001", "1999-12-31 23:59:59.999999999", "2024-03-10 02:30:00.123456789", "9999-12-31 23:59:59.999999999"} {
		text, err := te.encodeColumn(value, oidTimestamp)
		require.NoError(t, err)
		require.Equal(t, value[:26], string(text))
		bin, err := be.encode(value, oidTimestamp)
		require.NoError(t, err)
		for format, data := range [][]byte{text, bin} {
			decoded, perr := s.decodeParam(0, oidTimestamp, int16(format), data)
			require.Nil(t, perr)
			arg, perr := s.bindArg(0, decoded, oidTimestamp, Param{Type: api.SqlTypeLocalTimestamp})
			require.Nil(t, perr)
			require.Equal(t, value[:26], arg.Value)
		}
	}
}
