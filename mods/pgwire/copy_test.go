package pgwire

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/machbase/neo-client/v2/api"
	"github.com/stretchr/testify/require"
)

func TestParseCopy(t *testing.T) {
	cs, perr := parseCopy("COPY t FROM STDIN", tokenize("COPY t FROM STDIN"))
	require.Nil(t, perr)
	require.True(t, cs.from)
	require.Equal(t, "t", cs.table)
	require.Equal(t, "T", cs.appendTable)
	require.Equal(t, copyText, cs.format)
	require.Equal(t, byte('\t'), cs.delim)
	require.Equal(t, `\N`, cs.null)
	require.Equal(t, "SELECT * FROM t", cs.copySelect())

	sql := `copy sys."tbl" (a, "B") from stdin with (format csv, header match, delimiter ';', null 'NULL', ` +
		`quote '''', escape '\', encoding 'utf-8', freeze, log_verbosity default, on_error ignore);`
	cs, perr = parseCopy(sql, tokenize(sql))
	require.Nil(t, perr)
	require.Equal(t, `sys."tbl"`, cs.table)
	require.Equal(t, "SYS.TBL", cs.appendTable)
	require.Equal(t, []string{"a", `"B"`}, cs.columns)
	require.Equal(t, []string{"A", "B"}, cs.appendCols)
	require.Equal(t, copyCSV, cs.format)
	require.True(t, cs.header && cs.headerMatch && cs.onErrorIgnore)
	require.Equal(t, byte(';'), cs.delim)
	require.Equal(t, "NULL", cs.null)
	require.Equal(t, byte('\''), cs.quote)
	require.Equal(t, byte('\\'), cs.escape)
	require.Equal(t, `SELECT a, "B" FROM sys."tbl"`, cs.copySelect())

	sql = `COPY (SELECT a, (b) FROM t WHERE c IN (1, 2)) TO STDOUT CSV HEADER DELIMITER AS '|' NULL AS 'x' QUOTE AS '''' ESCAPE '\'`
	cs, perr = parseCopy(sql, tokenize(sql))
	require.Nil(t, perr)
	require.False(t, cs.from)
	require.Equal(t, "SELECT a, (b) FROM t WHERE c IN (1, 2)", cs.copySelect())
	require.Equal(t, copyCSV, cs.format)
	require.True(t, cs.header)
	require.Equal(t, byte('|'), cs.delim)
	require.Equal(t, "x", cs.null)

	cs, perr = parseCopy("copy t to stdout binary", tokenize("copy t to stdout binary"))
	require.Nil(t, perr)
	require.Equal(t, copyBinary, cs.format)
	cs, perr = parseCopy(`copy "t" ( "a", "b" ) from stdin binary;`, tokenize(`copy "t" ( "a", "b" ) from stdin binary;`))
	require.Nil(t, perr)
	require.Equal(t, []string{"A", "B"}, cs.appendCols)
	cs, perr = parseCopy("copy t from stdin (format csv)", tokenize("copy t from stdin (format csv)"))
	require.Nil(t, perr)
	require.Equal(t, byte(','), cs.delim)
	require.Equal(t, "", cs.null)
	require.Equal(t, byte('"'), cs.escape)

	for _, tc := range []struct{ sql, code string }{
		{"copy", codeSyntaxError},
		{"copy t", codeSyntaxError},
		{"copy t from", codeSyntaxError},
		{"copy 1 from stdin", codeSyntaxError},
		{"copy t (a from stdin", codeSyntaxError},
		{"copy t (a,) from stdin", codeSyntaxError},
		{"copy ( select 1 to stdout", codeSyntaxError},
		{"copy () to stdout", codeSyntaxError},
		{"copy t (a, A) from stdin", codeDuplicateColumn},
		{"copy t from '/tmp/x'", codeFeatureNotSupported},
		{"copy t to program 'gzip'", codeFeatureNotSupported},
		{"copy t from stdout", codeSyntaxError},
		{"copy (select 1) from stdin", codeSyntaxError},
		{"copy t from stdin where a > 1", codeFeatureNotSupported},
		{"copy t from stdin junk", codeSyntaxError},
		{"copy t from stdin 1", codeSyntaxError},
		{"copy t from stdin (format xml)", codeInvalidParameterValue},
		{"copy t from stdin (format csv, format text)", codeSyntaxError},
		{"copy t from stdin (format binary, header)", codeSyntaxError},
		{"copy t from stdin (format binary, on_error ignore)", codeFeatureNotSupported},
		{"copy t from stdin (quote '\"')", codeFeatureNotSupported},
		{"copy t from stdin (encoding 'latin1')", codeFeatureNotSupported},
		{"copy t from stdin (delimiter 'ab')", codeSyntaxError},
		{"copy t from stdin (format csv, delimiter '\"')", codeFeatureNotSupported},
		{"copy t from stdin (delimiter '\\')", codeInvalidParameterValue},
		{"copy t from stdin (delimiter E'\\n')", codeSyntaxError},
		{"copy t from stdin (null)", codeSyntaxError},
		{"copy t to stdout (header match)", codeFeatureNotSupported},
		{"copy t from stdin (header maybe)", codeInvalidParameterValue},
		{"copy t from stdin (on_error maybe)", codeInvalidParameterValue},
		{"copy t from stdin (bogus)", codeSyntaxError},
		{"copy t from stdin (force_quote *)", codeFeatureNotSupported},
		{"copy t from stdin (force_not_null (a))", codeFeatureNotSupported},
		{"copy t from stdin (default 'x')", codeFeatureNotSupported},
		{"copy t from stdin (format csv, null 'a\nb')", codeInvalidParameterValue},
		{"copy t from stdin (format csv x)", codeSyntaxError},
		{"copy t from stdin (1)", codeSyntaxError},
		{"copy t from stdin oids", codeFeatureNotSupported},
		{"copy t from stdin delimiter 1", codeSyntaxError},
	} {
		_, perr := parseCopy(tc.sql, tokenize(tc.sql))
		require.NotNil(t, perr, tc.sql)
		require.Equal(t, tc.code, perr.Code, "%s: %s", tc.sql, perr.Message)
	}
}

var copyTestCols = []Column{
	{Name: "ID", Type: api.SqlTypeInt32},
	{Name: "NAME", Type: api.SqlTypeString, Size: 10},
	{Name: "TS", Type: api.SqlTypeDatetime},
	{Name: "BIN", Type: api.SqlTypeBinary},
	{Name: "ARR", Type: api.SqlTypeInt32Array, ElemType: api.SqlTypeInt32},
}

// newTestCopyIn returns a copyIn for sql that appends to a fakeAppender.
func newTestCopyIn(t *testing.T, sql string, cols []Column) (*copyIn, *fakeAppender) {
	t.Helper()
	cs, perr := parseCopy(sql, tokenize(sql))
	require.Nil(t, perr)
	s := newSession(nil, nil)
	app := &fakeAppender{}
	return newCopyIn(s, cs, cols, app, &fakeDB{alive: true}), app
}

// feedAll feeds data in chunks of size n, then signals the end.
func feedAll(in *copyIn, data []byte, n int) *pgError {
	for len(data) > 0 {
		k := min(n, len(data))
		if perr := in.feed(data[:k], false); perr != nil {
			return perr
		}
		data = data[k:]
	}
	return in.feed(nil, true)
}

func TestCopyInText(t *testing.T) {
	data := "1\ta\\tb\\x41\\101\\\\\\.\t2024-01-02 03:04:05\t\\\\x0102\t{1,2}\r\n" +
		"2\t\\N\t\\N\t\\N\t\\N\r" +
		"3\tx\\y\\b\\f\\n\\r\\v\\q\t\\N\t\\N\t\\N\n" +
		"4\t\\x\t\\N\t\\N\t\\N\n" +
		"\\.\n" +
		"ignored after the end marker\n"
	for _, chunk := range []int{1, 3, len(data)} {
		in, app := newTestCopyIn(t, "COPY t FROM STDIN", copyTestCols)
		require.Nil(t, feedAll(in, []byte(data), chunk))
		require.Len(t, app.rows, 4, "chunk %d", chunk)
		require.Equal(t, "1", app.rows[0][0])
		require.Equal(t, "a\tbAA\\.", app.rows[0][1])
		ts := app.rows[0][2].(time.Time)
		require.Equal(t, time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC), ts.UTC())
		require.Equal(t, []byte{1, 2}, app.rows[0][3])
		arr, ok := app.rows[0][4].(*api.Array)
		require.True(t, ok)
		require.Equal(t, 2, arr.Cardinality())
		require.Equal(t, []any{"2", nil, nil, nil, nil}, app.rows[1])
		require.Equal(t, "xy\b\f\n\r\vq", app.rows[2][1])
		require.Equal(t, "x", app.rows[3][1])
		tag, perr := in.finish()
		require.Nil(t, perr)
		require.Equal(t, "COPY 4", tag)
	}

	// The last line may end without a line end.
	in, app := newTestCopyIn(t, "COPY t (id) FROM STDIN (DELIMITER ',', NULL '', HEADER)", copyTestCols[:1])
	require.Nil(t, feedAll(in, []byte("id\n5\n\n6"), 2))
	require.Equal(t, [][]any{{"5"}, {nil}, {"6"}}, app.rows)
}

func TestCopyInCSV(t *testing.T) {
	cols := copyTestCols[:2]
	data := "id,name\r\n" +
		"1,\"a,\"\"b\"\"\"\n" +
		"2,\"mu\r\nli\"\r\n" +
		"3,\n" +
		"4,\"\"\n" +
		"\\.\n"
	for _, chunk := range []int{1, 2, len(data)} {
		in, app := newTestCopyIn(t, "COPY t FROM STDIN (FORMAT csv, HEADER match)", cols)
		require.Nil(t, feedAll(in, []byte(data), chunk))
		require.Equal(t, [][]any{{"1", `a,"b"`}, {"2", "mu\r\nli"}, {"3", nil}, {"4", ""}}, app.rows, "chunk %d", chunk)
	}

	// A separate escape character, a custom null and a final line without
	// a line end.
	in, app := newTestCopyIn(t, `COPY t FROM STDIN (FORMAT csv, ESCAPE '\', NULL 'NULL')`, cols)
	require.Nil(t, feedAll(in, []byte(`1,"a\"b\\c\d"`+"\n2,NULL\n3,\"NULL\"\n4,\"x\"\"\""), 1))
	require.Equal(t, [][]any{{"1", `a"b\c\d`}, {"2", nil}, {"3", "NULL"}, {"4", `x`}}, app.rows)

	in, _ = newTestCopyIn(t, "COPY t FROM STDIN (FORMAT csv)", cols)
	perr := feedAll(in, []byte("1,\"open\n"), 4)
	require.NotNil(t, perr)
	require.Equal(t, codeBadCopyFileFormat, perr.Code)

	in, _ = newTestCopyIn(t, "COPY t FROM STDIN (FORMAT csv, HEADER match)", cols)
	perr = feedAll(in, []byte("id,other\n"), 100)
	require.NotNil(t, perr)
	require.Contains(t, perr.Message, "column name mismatch")
	in, _ = newTestCopyIn(t, "COPY t FROM STDIN (FORMAT csv, HEADER match)", cols)
	perr = feedAll(in, []byte("id\n"), 100)
	require.NotNil(t, perr)
	require.Contains(t, perr.Message, "wrong number of fields")
}

func binaryCopyData(t *testing.T, rows [][]any, oids []uint32) []byte {
	t.Helper()
	m := pgtype.NewMap()
	buf := append([]byte(nil), binaryCopySignature...)
	buf = binary.BigEndian.AppendUint32(buf, 0)
	buf = binary.BigEndian.AppendUint32(buf, 4)
	buf = append(buf, 0, 0, 0, 0) // header extension
	for _, row := range rows {
		buf = binary.BigEndian.AppendUint16(buf, uint16(len(row)))
		for i, v := range row {
			if v == nil {
				buf = binary.BigEndian.AppendUint32(buf, 0xffffffff)
				continue
			}
			b, err := m.Encode(oids[i], pgtype.BinaryFormatCode, v, nil)
			require.NoError(t, err)
			buf = binary.BigEndian.AppendUint32(buf, uint32(len(b)))
			buf = append(buf, b...)
		}
	}
	return binary.BigEndian.AppendUint16(buf, 0xffff)
}

func TestCopyInBinary(t *testing.T) {
	cols := copyTestCols[:4]
	ts := time.Date(2024, 1, 2, 3, 4, 5, 6000, time.UTC)
	oids := []uint32{oidInt4, oidVarchar, oidTimestamptz, oidBytea}
	data := binaryCopyData(t, [][]any{{int32(7), "seven", ts, []byte{9}}, {int32(8), nil, nil, nil}}, oids)
	for _, chunk := range []int{1, 5, len(data)} {
		in, app := newTestCopyIn(t, "COPY t FROM STDIN BINARY", cols)
		require.Nil(t, feedAll(in, data, chunk))
		require.Len(t, app.rows, 2)
		require.Equal(t, int32(7), app.rows[0][0])
		require.Equal(t, "seven", app.rows[0][1])
		require.True(t, ts.Equal(app.rows[0][2].(time.Time)))
		require.Equal(t, []byte{9}, app.rows[0][3])
		require.Equal(t, []any{int32(8), nil, nil, nil}, app.rows[1])
	}

	// A missing trailer is accepted at the end of the data.
	in, app := newTestCopyIn(t, "COPY t FROM STDIN BINARY", cols)
	require.Nil(t, feedAll(in, data[:len(data)-2], 7))
	require.Len(t, app.rows, 2)

	bad := func(data []byte, msg string) {
		t.Helper()
		in, _ := newTestCopyIn(t, "COPY t FROM STDIN BINARY", cols)
		perr := feedAll(in, data, len(data))
		require.NotNil(t, perr)
		require.Contains(t, perr.Message, msg)
	}
	bad([]byte("PGCOPY\nXXXXXXXXXXXXXXXXXXX"), "signature")
	bad(data[:5], "unexpected EOF")
	bad(data[:len(data)-5], "unexpected EOF")
	withOIDs := append([]byte(nil), data...)
	withOIDs[12] = 1
	bad(withOIDs, "OIDs")
	short := binaryCopyData(t, [][]any{{int32(1)}}, oids)
	bad(short, "row field count is 1, expected 4")
	negative := append(append([]byte(nil), data[:23+2]...), 0xff, 0xff, 0xff, 0xfe)
	bad(negative, "invalid field size")
	badInt := binaryCopyData(t, [][]any{{"x", nil, nil, nil}}, []uint32{oidText, oidText, oidText, oidText})
	bad(badInt, "invalid value")
}

func TestCopyInRowErrors(t *testing.T) {
	cases := []struct {
		data, code, where string
	}{
		{"1\n", codeBadCopyFileFormat, "COPY t, line 1"},
		{"1\ta\t\\N\t\\N\t\\N\textra\n", codeBadCopyFileFormat, "COPY t, line 1"},
		{"x\ta\t\\N\t\\N\t\\N\n", codeInvalidTextRepresentation, "COPY t, line 1, column id"},
		{"1\tthis is too long\t\\N\t\\N\t\\N\n", codeStringDataRightTrunc, "column name"},
		{"1\ta\tyesterday\t\\N\t\\N\n", codeInvalidTextRepresentation, "column ts"},
		{"1\ta\t\\N\t\\\\xZZ\t\\N\n", codeInvalidTextRepresentation, "column bin"},
		{"1\ta\t\\N\t\\N\t{1,x\n", codeInvalidTextRepresentation, "column arr"},
	}
	for _, tc := range cases {
		in, app := newTestCopyIn(t, "COPY t FROM STDIN", copyTestCols)
		perr := feedAll(in, []byte("0\tok\t\\N\t\\N\t\\N\n"+tc.data), 1000)
		require.NotNil(t, perr, tc.data)
		require.Equal(t, tc.code, perr.Code, "%q: %s", tc.data, perr.Message)
		require.Contains(t, perr.Where, strings.Replace(tc.where, "line 1", "line 2", 1), tc.data)
		require.NotContains(t, perr.Message, "parameter $")
		require.Len(t, app.rows, 1)
	}

	// ON_ERROR ignore skips rows with conversion errors.
	in, app := newTestCopyIn(t, "COPY t (id) FROM STDIN (ON_ERROR ignore)", copyTestCols[:1])
	require.Nil(t, feedAll(in, []byte("1\nx\n2\n"), 1000))
	require.Equal(t, [][]any{{"1"}, {"2"}}, app.rows)
	require.EqualValues(t, 1, in.skipped)

	// A row rejected by the appender.
	in, app = newTestCopyIn(t, "COPY t (id) FROM STDIN", copyTestCols[:1])
	app.reject = func(v []any) error {
		if v[0] == "13" {
			return errors.New("unlucky")
		}
		return nil
	}
	perr := feedAll(in, []byte("1\n13\n"), 1000)
	require.NotNil(t, perr)
	require.Equal(t, codeDataException, perr.Code)

	// A row that exceeds the size limit.
	in, _ = newTestCopyIn(t, "COPY t (id) FROM STDIN", copyTestCols[:1])
	in.buf = make([]byte, 0, maxCopyRowSize+2)
	perr = in.feed(bytes.Repeat([]byte("1"), maxCopyRowSize+1), false)
	require.NotNil(t, perr)
	require.Equal(t, codeProgramLimitExceeded, perr.Code)
}

func TestCopyOutFormat(t *testing.T) {
	out := func(sql string) *copyOut {
		cs, perr := parseCopy(sql, tokenize(sql))
		require.Nil(t, perr)
		return &copyOut{cs: cs, text: textEncoder{loc: time.UTC}}
	}
	row := []any{"a\tb\\c\nd\re\bf\fg\vh", nil, int32(3)}
	line, err := out("COPY t TO STDOUT").encodeTextRow(nil, row)
	require.NoError(t, err)
	require.Equal(t, "a\\tb\\\\c\\nd\\re\\bf\\fg\\vh\t\\N\t3\n", string(line))

	line, err = out("COPY t TO STDOUT (DELIMITER '|')").encodeTextRow(nil, []any{"a|b", "c\td"})
	require.NoError(t, err)
	require.Equal(t, "a\\|b|c\\td\n", string(line))

	line, err = out("COPY t TO STDOUT (FORMAT csv)").encodeTextRow(nil, []any{`a"b`, "c,d", "", nil, "e\nf", "plain"})
	require.NoError(t, err)
	require.Equal(t, "\"a\"\"b\",\"c,d\",\"\",,\"e\nf\",plain\n", string(line))

	line, err = out(`COPY t TO STDOUT (FORMAT csv, ESCAPE '\', NULL 'N')`).encodeTextRow(nil, []any{`a"\b`, "N", nil})
	require.NoError(t, err)
	require.Equal(t, `"a\"\\b","N",N`+"\n", string(line))

	line, err = out("COPY t TO STDOUT (FORMAT csv)").encodeTextRow(nil, []any{`\.`})
	require.NoError(t, err)
	require.Equal(t, "\"\\.\"\n", string(line))
}

// startCopyServer starts a fake server whose table "cp" has copyTestCols.
// hook configures the appenders of all connections.
func startCopyServer(t *testing.T, hook func(a *fakeAppender) error) *testServer {
	return startTestServer(t, func(c *Config) {
		orig := c.Connector
		c.Connector = func(ctx context.Context, user, password string) (DBConn, error) {
			db, err := orig(ctx, user, password)
			if err != nil {
				return nil, err
			}
			f := db.(*fakeDB)
			f.appendHook = hook
			f.exec = func(sql string) (Result, error) {
				lower := strings.ToLower(sql)
				switch {
				case lower == "select * from cp" || lower == "select id, name from cp":
					cols := copyTestCols
					if strings.Contains(lower, "id, name") {
						cols = cols[:2]
					}
					ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
					arr, _ := api.NewArray(api.SqlTypeInt32, int32(1), int32(2))
					rows := [][]any{
						{int32(1), "tab\there", ts, []byte{0xde, 0xad}, arr},
						{int32(2), nil, nil, nil, nil},
					}
					for i := range rows {
						rows[i] = rows[i][:len(cols)]
					}
					return &fakeResult{kind: "select", cols: cols, rows: rows}, nil
				case strings.Contains(lower, "nope"):
					return nil, &DBError{Code: machbaseTableNotExistCode, Message: "Table NOPE does not exist."}
				case lower == "insert into cp values (1)":
					return &fakeResult{kind: "insert", affected: 1}, nil
				}
				return defaultExec(sql)
			}
			return f, nil
		}
	})
}

// appendedRows returns the rows of the last appender.
func (ts *testServer) lastAppender(t *testing.T) *fakeAppender {
	t.Helper()
	ts.mu.Lock()
	defer ts.mu.Unlock()
	for i := len(ts.dbs) - 1; i >= 0; i-- {
		if n := len(ts.dbs[i].appends); n > 0 {
			return ts.dbs[i].appends[n-1]
		}
	}
	t.Fatal("no appender")
	return nil
}

func TestCopyFromProtocol(t *testing.T) {
	ts := startCopyServer(t, nil)
	conn := ts.mustConnect(t)
	ctx := testCtx(t)

	tag, err := conn.CopyFrom(ctx, strings.NewReader("1\tone\n2\t\\N\n"), "COPY cp (id, name) FROM STDIN")
	require.NoError(t, err)
	require.Equal(t, "COPY 2", tag.String())
	app := ts.lastAppender(t)
	require.Equal(t, "CP", app.table)
	require.Equal(t, []string{"ID", "NAME"}, app.cols)
	require.Equal(t, [][]any{{"1", "one"}, {"2", nil}}, app.rows)
	require.True(t, app.closed)
	// The append connection is closed; the session connection is not.
	require.True(t, ts.lastDB().isClosed())

	// All columns of the table.
	tag, err = conn.CopyFrom(ctx, strings.NewReader("1\ta\t\\N\t\\N\t\\N\n"), "COPY cp FROM STDIN")
	require.NoError(t, err)
	require.Equal(t, "COPY 1", tag.String())
	require.Equal(t, []string{"ID", "NAME", "TS", "BIN", "ARR"}, ts.lastAppender(t).cols)

	// The client aborts the COPY.
	_, err = conn.CopyFrom(ctx, &failingReader{data: "1\tone\n"}, "COPY cp (id, name) FROM STDIN")
	require.Equal(t, codeQueryCanceled, pgErrCode(err))

	// A data error ends the COPY; the rest of the data is ignored.
	_, err = conn.CopyFrom(ctx, strings.NewReader("x\tone\n"+strings.Repeat("1\ta\n", 10000)), "COPY cp (id, name) FROM STDIN")
	require.Equal(t, codeInvalidTextRepresentation, pgErrCode(err))
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "COPY cp, line 1, column id", pgErr.Where)

	_, err = conn.CopyFrom(ctx, strings.NewReader(""), "COPY nope FROM STDIN")
	require.Equal(t, codeUndefinedTable, pgErrCode(err))

	_, err = execSimple(conn, "COPY cp FROM '/etc/passwd'")
	require.Equal(t, codeFeatureNotSupported, pgErrCode(err))

	_, err = execSimple(conn, "select * from t")
	require.NoError(t, err)
}

type failingReader struct {
	data string
	done bool
}

func (r *failingReader) Read(p []byte) (int, error) {
	if !r.done {
		r.done = true
		return copy(p, r.data), nil
	}
	return 0, errors.New("client gave up")
}

func TestCopyFromAppendErrors(t *testing.T) {
	var mu sync.Mutex
	var mode string
	ts := startCopyServer(t, func(a *fakeAppender) error {
		mu.Lock()
		defer mu.Unlock()
		switch mode {
		case "open":
			return &DBError{Code: machbaseTableNotExistCode, Message: "Table CP does not exist."}
		case "close":
			a.closeErr = &DBError{Code: 2279, Message: "Invalid tag name insertion"}
		case "fail":
			a.fail = 1
		}
		return nil
	})
	setMode := func(m string) {
		mu.Lock()
		mode = m
		mu.Unlock()
	}
	conn := ts.mustConnect(t)
	ctx := testCtx(t)
	data := "1\tone\n2\ttwo\n"

	setMode("open")
	_, err := conn.CopyFrom(ctx, strings.NewReader(data), "COPY cp (id, name) FROM STDIN")
	require.Equal(t, codeUndefinedTable, pgErrCode(err))

	setMode("close")
	_, err = conn.CopyFrom(ctx, strings.NewReader(data), "COPY cp (id, name) FROM STDIN")
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Contains(t, pgErr.Message, "Invalid tag name")
	require.Contains(t, pgErr.Detail, "2 rows were sent")

	setMode("fail")
	_, err = conn.CopyFrom(ctx, strings.NewReader(data), "COPY cp (id, name) FROM STDIN")
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, codeDataException, pgErr.Code)
	require.Equal(t, "Machbase rejected 1 of 2 rows", pgErr.Message)

	var notices []string
	ncfg := ts.connConfig(t)
	ncfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) { notices = append(notices, n.Message) }
	nconn, err := pgconn.ConnectConfig(ctx, ncfg)
	require.NoError(t, err)
	defer nconn.Close(ctx)
	tag, err := nconn.CopyFrom(ctx, strings.NewReader(data+"x\tthree\n"), "COPY cp (id, name) FROM STDIN (ON_ERROR ignore)")
	require.NoError(t, err)
	require.Equal(t, "COPY 1", tag.String())
	require.Equal(t, []string{"2 rows were skipped due to data type incompatibility"}, notices)
}

func (ts *testServer) connConfig(t *testing.T) *pgconn.Config {
	t.Helper()
	cfg, err := pgconn.ParseConfig("postgres://sys:manager@" + ts.addr + "/machbase?sslmode=disable")
	require.NoError(t, err)
	return cfg
}

func TestCopyInTransaction(t *testing.T) {
	ts := startCopyServer(t, nil)
	conn := ts.mustConnect(t)
	ctx := testCtx(t)
	_, err := execSimple(conn, "BEGIN")
	require.NoError(t, err)
	tag, err := conn.CopyFrom(ctx, strings.NewReader("1\tone\n"), "COPY cp (id, name) FROM STDIN")
	require.NoError(t, err)
	require.Equal(t, "COPY 1", tag.String())
	require.Equal(t, byte('T'), conn.TxStatus())

	_, err = execSimple(conn, "selec 1")
	require.Error(t, err)
	_, err = conn.CopyFrom(ctx, strings.NewReader("1\tone\n"), "COPY cp (id, name) FROM STDIN")
	require.Equal(t, codeInFailedSQLTransaction, pgErrCode(err))
	_, err = execSimple(conn, "ROLLBACK")
	require.NoError(t, err)
}

func TestCopyToProtocol(t *testing.T) {
	ts := startCopyServer(t, nil)
	conn := ts.mustConnect(t)
	ctx := testCtx(t)

	var buf bytes.Buffer
	tag, err := conn.CopyTo(ctx, &buf, "COPY cp (id, name) TO STDOUT WITH (FORMAT text, HEADER)")
	require.NoError(t, err)
	require.Equal(t, "COPY 2", tag.String())
	require.Equal(t, "id\tname\n1\ttab\\there\n2\t\\N\n", buf.String())

	buf.Reset()
	_, err = conn.CopyTo(ctx, &buf, "COPY cp TO STDOUT (FORMAT csv)")
	require.NoError(t, err)
	require.Equal(t, "1,tab\there,2024-01-02 03:04:05+00,\\xdead,\"{1,2}\"\n2,,,,\n", buf.String())

	buf.Reset()
	_, err = conn.CopyTo(ctx, &buf, "COPY (select id, name from cp) TO STDOUT BINARY")
	require.NoError(t, err)
	// Read the binary data back with COPY FROM.
	in, app := newTestCopyIn(t, "COPY t FROM STDIN BINARY", copyTestCols[:2])
	require.Nil(t, feedAll(in, buf.Bytes(), 3))
	require.Equal(t, [][]any{{int32(1), "tab\there"}, {int32(2), nil}}, app.rows)

	_, err = conn.CopyTo(ctx, &buf, "COPY (insert into cp values (1)) TO STDOUT")
	require.Equal(t, codeFeatureNotSupported, pgErrCode(err))
	_, err = conn.CopyTo(ctx, &buf, "COPY nope TO STDOUT")
	require.Equal(t, codeUndefinedTable, pgErrCode(err))
}

func TestCopyExtendedProtocol(t *testing.T) {
	ts := startCopyServer(t, nil)
	conn := ts.mustConnect(t)
	fe := conn.Frontend()

	// libpq sends Sync right after Execute and again after CopyDone; the
	// first Sync is ignored during COPY.
	fe.Send(&pgproto3.Parse{Query: "COPY cp (id, name) FROM STDIN"})
	fe.Send(&pgproto3.Bind{})
	fe.Send(&pgproto3.Describe{ObjectType: 'P'})
	fe.Send(&pgproto3.Execute{})
	fe.Send(&pgproto3.Sync{})
	fe.Send(&pgproto3.CopyData{Data: []byte("1\tone\n")})
	fe.Send(&pgproto3.Flush{})
	fe.Send(&pgproto3.CopyData{Data: []byte("2\ttwo\n")})
	fe.Send(&pgproto3.CopyDone{})
	fe.Send(&pgproto3.Sync{})
	require.NoError(t, fe.Flush())
	require.Equal(t, []string{"ParseComplete", "BindComplete", "NoData", "CopyInResponse",
		"CommandComplete:COPY 2", "ReadyForQuery:I"}, msgTypes(receiveUntilReady(t, fe)))

	msgs := roundTrip(t, conn,
		&pgproto3.Parse{Query: "COPY cp (id, name) TO STDOUT"},
		&pgproto3.Bind{},
		&pgproto3.Execute{},
	)
	require.Equal(t, []string{"ParseComplete", "BindComplete", "CopyOutResponse", "CopyData", "CopyData",
		"CopyDone", "CommandComplete:COPY 2", "ReadyForQuery:I"}, msgTypes(msgs))

	// An error during COPY skips messages until Sync.
	fe.Send(&pgproto3.Parse{Query: "COPY cp (id, name) FROM STDIN"})
	fe.Send(&pgproto3.Bind{})
	fe.Send(&pgproto3.Execute{})
	fe.Send(&pgproto3.CopyData{Data: []byte("x\tone\n")})
	fe.Send(&pgproto3.CopyData{Data: []byte("2\ttwo\n")})
	fe.Send(&pgproto3.CopyDone{})
	fe.Send(&pgproto3.Sync{})
	require.NoError(t, fe.Flush())
	require.Equal(t, []string{"ParseComplete", "BindComplete", "CopyInResponse", "ErrorResponse:22P02",
		"ReadyForQuery:I"}, msgTypes(receiveUntilReady(t, fe)))

	msgs = roundTrip(t, conn, &pgproto3.Parse{Query: "COPY cp TO 'file'"})
	require.Equal(t, []string{"ErrorResponse:0A000", "ReadyForQuery:I"}, msgTypes(msgs))
}

func receiveUntilReady(t *testing.T, fe *pgproto3.Frontend) []pgproto3.BackendMessage {
	t.Helper()
	var ret []pgproto3.BackendMessage
	for {
		msg, err := fe.Receive()
		require.NoError(t, err)
		ret = append(ret, copyBackend(msg))
		if _, ok := msg.(*pgproto3.ReadyForQuery); ok {
			return ret
		}
	}
}

func TestCopyUnexpectedMessage(t *testing.T) {
	ts := startCopyServer(t, nil)
	conn := ts.mustConnect(t)
	fe := conn.Frontend()
	fe.Send(&pgproto3.Query{String: "COPY cp (id, name) FROM STDIN"})
	fe.Send(&pgproto3.Query{String: "select 1"})
	require.NoError(t, fe.Flush())
	var types []string
	for {
		msg, err := fe.Receive()
		if err != nil {
			break
		}
		types = append(types, msgTypes([]pgproto3.BackendMessage{copyBackend(msg)})...)
	}
	require.Equal(t, []string{"CopyInResponse", "ErrorResponse:08P01"}, types)

	conn = ts.mustConnect(t)
	fe = conn.Frontend()
	fe.Send(&pgproto3.Query{String: "COPY cp (id, name) FROM STDIN"})
	fe.Send(&pgproto3.Terminate{})
	require.NoError(t, fe.Flush())
	msg, err := fe.Receive()
	require.NoError(t, err)
	require.IsType(t, &pgproto3.CopyInResponse{}, msg)
}

func TestCopyFromOversizedMessageAndEOF(t *testing.T) {
	ts := startCopyServer(t, nil)
	for _, oversized := range []bool{false, true} {
		c := ts.rawConnect(t)
		c.send(t, &pgproto3.Query{String: "COPY cp (id, name) FROM STDIN"})
		require.IsType(t, &pgproto3.CopyInResponse{}, c.receive(t))
		if oversized {
			_, err := c.conn.Write([]byte{'d', 0x7f, 0xff, 0xff, 0xff})
			require.NoError(t, err)
			c.expectFatal(t, codeProtocolViolation)
		} else {
			require.NoError(t, c.conn.Close())
		}
		waitFor(t, func() bool { return ts.sessionCount() == 0 })
		for _, db := range ts.allDBs() {
			require.True(t, db.isClosed())
		}
	}
}

func TestCopyAuxiliaryConnectionFailure(t *testing.T) {
	ts := startTestServer(t, func(c *Config) {
		orig := c.Connector
		opens := 0
		c.Connector = func(ctx context.Context, user, password string) (DBConn, error) {
			opens++
			if opens > 1 {
				return nil, errors.New("append connection unavailable")
			}
			return orig(ctx, user, password)
		}
	})
	conn := ts.mustConnect(t)
	_, err := conn.CopyFrom(testCtx(t), strings.NewReader("a\n"), "COPY t FROM STDIN")
	require.Equal(t, codeInternalError, pgErrCode(err))
	require.ErrorContains(t, err, "append connection unavailable")
	_, err = execSimple(conn, "select * from t")
	require.NoError(t, err)
}

func TestCopyAppendRejection(t *testing.T) {
	for _, tc := range []struct {
		sql   string
		alive bool
		code  string
	}{
		{"COPY t FROM STDIN", false, codeConnectionFailure},
		{"COPY t FROM STDIN (ON_ERROR ignore)", true, ""},
	} {
		in, app := newTestCopyIn(t, tc.sql, copyTestCols[:1])
		in.db = &fakeDB{alive: tc.alive}
		app.reject = func([]any) error { return errors.New("append rejected") }
		perr := in.feed([]byte("1\n"), true)
		if tc.code == "" {
			require.Nil(t, perr)
			require.EqualValues(t, 1, in.skipped)
			require.Zero(t, in.queued)
		} else {
			require.NotNil(t, perr)
			require.Equal(t, tc.code, perr.Code)
		}
		in.close()
		require.True(t, app.closed)
	}
	in, app := newTestCopyIn(t, "COPY t FROM STDIN", []Column{{Name: "V", Type: api.SqlTypeString, Size: 30}})
	require.Nil(t, in.feed([]byte("\\x6a\\x4B\\x9\\xZ\n"), true))
	require.Equal(t, [][]any{{"jK\txZ"}}, app.rows)
}

// slowReader yields a row every few milliseconds until closed.
type slowReader struct {
	stop chan struct{}
	sent chan struct{}
	once sync.Once
}

func (r *slowReader) Read(p []byte) (int, error) {
	select {
	case <-r.stop:
		return 0, io.EOF
	case <-time.After(5 * time.Millisecond):
	}
	r.once.Do(func() { close(r.sent) })
	return copy(p, "1\tone\n"), nil
}

func TestCopyCancel(t *testing.T) {
	ts := startCopyServer(t, nil)
	conn := ts.mustConnect(t)
	r := &slowReader{stop: make(chan struct{}), sent: make(chan struct{})}
	defer close(r.stop)
	errc := make(chan error, 1)
	go func() {
		_, err := conn.CopyFrom(context.Background(), r, "COPY cp (id, name) FROM STDIN")
		errc <- err
	}()
	<-r.sent
	require.NoError(t, conn.CancelRequest(testCtx(t)))
	select {
	case err := <-errc:
		require.Equal(t, codeQueryCanceled, pgErrCode(err))
	case <-time.After(5 * time.Second):
		t.Fatal("COPY was not canceled")
	}
}
