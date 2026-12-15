package pgwire

// COPY FROM STDIN and COPY TO STDOUT.
//
// COPY FROM STDIN writes rows with the Machbase append protocol on the
// session connection, which stays usable after the server rejects appended
// data. In legacy cancellation mode it uses a separate connection of the
// session user instead. The rows are not part of the session transaction.
// COPY TO STDOUT runs a SELECT on the session connection and streams the rows
// in CopyData messages.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/machbase/neo-client/v2/api"
)

type copyFormat int

const (
	copyText copyFormat = iota
	copyCSV
	copyBinary
)

func (f copyFormat) code() int16 {
	if f == copyBinary {
		return pgtype.BinaryFormatCode
	}
	return pgtype.TextFormatCode
}

// maxCopyRowSize limits the buffered bytes of one COPY FROM row.
const maxCopyRowSize = 128 << 20

// copyFlushThreshold is the amount of COPY TO data sent between flushes.
const copyFlushThreshold = 256 * 1024

var binaryCopySignature = []byte("PGCOPY\n\xff\r\n\x00")

// copyStmt is a parsed COPY statement.
type copyStmt struct {
	from bool
	// table and columns are kept as written for SQL; the append names are
	// upper-cased as Machbase stores them.
	table       string
	appendTable string
	columns     []string
	appendCols  []string
	query       string // COPY (query) TO STDOUT

	format        copyFormat
	delim         byte
	null          string
	header        bool
	headerMatch   bool
	quote         byte
	escape        byte
	onErrorIgnore bool

	// set tracks the options given explicitly.
	set map[string]bool
}

func isCopyStatement(toks []token) bool {
	return len(toks) > 0 && toks[0].Kind == tokWord && toks[0].Value == "copy"
}

func copySyntaxError(format string, args ...any) *pgError {
	return newError(codeSyntaxError, format, args...)
}

func copyUnsupported(format string, args ...any) *pgError {
	perr := newError(codeFeatureNotSupported, format, args...)
	perr.Hint = "Use COPY ... FROM STDIN or COPY ... TO STDOUT, e.g. \\copy in psql."
	return perr
}

// parseCopy parses COPY statements in the forms
//
//	COPY table [(column, ...)] FROM STDIN [[WITH] options]
//	COPY {table [(column, ...)] | (query)} TO STDOUT [[WITH] options]
//
// with options in the parenthesized syntax or the legacy syntax
// (BINARY, CSV, HEADER, DELIMITER, NULL, QUOTE, ESCAPE).
func parseCopy(sql string, toks []token) (*copyStmt, *pgError) {
	toks = trimSemicolon(toks)
	m := &tokenMatcher{toks: toks}
	if _, ok := m.word("copy"); !ok {
		return nil, copySyntaxError("syntax error in COPY statement")
	}
	cs := &copyStmt{set: map[string]bool{}}
	if m.punct("(") {
		start := m.pos
		depth := 1
		for ; m.pos < len(toks); m.pos++ {
			t := toks[m.pos]
			if t.Kind != tokPunct {
				continue
			}
			if t.Value == "(" {
				depth++
			} else if t.Value == ")" {
				depth--
				if depth == 0 {
					break
				}
			}
		}
		if depth != 0 || m.pos == start {
			return nil, copySyntaxError("syntax error in COPY query")
		}
		cs.query = strings.TrimSpace(sql[toks[start].Pos:toks[m.pos].Pos])
		m.pos++
	} else {
		var parts, upper []string
		for {
			if m.done() || (m.toks[m.pos].Kind != tokWord && m.toks[m.pos].Kind != tokIdent) {
				return nil, copySyntaxError("syntax error in COPY statement: table name expected")
			}
			t := toks[m.pos]
			m.pos++
			parts = append(parts, t.Raw)
			upper = append(upper, strings.ToUpper(t.Value))
			if !m.punct(".") {
				break
			}
		}
		cs.table = strings.Join(parts, ".")
		cs.appendTable = strings.Join(upper, ".")
		if m.punct("(") {
			seen := map[string]bool{}
			for {
				if m.done() || (toks[m.pos].Kind != tokWord && toks[m.pos].Kind != tokIdent) {
					return nil, copySyntaxError("syntax error in COPY column list")
				}
				t := toks[m.pos]
				m.pos++
				name := strings.ToUpper(t.Value)
				if seen[name] {
					return nil, newError(codeDuplicateColumn, "column %q specified more than once", t.Value)
				}
				seen[name] = true
				cs.columns = append(cs.columns, t.Raw)
				cs.appendCols = append(cs.appendCols, name)
				if m.punct(")") {
					break
				}
				if !m.punct(",") {
					return nil, copySyntaxError("syntax error in COPY column list")
				}
			}
		}
	}
	dir, ok := m.word("from", "to")
	if !ok {
		return nil, copySyntaxError("syntax error in COPY statement: FROM or TO expected")
	}
	cs.from = dir == "from"
	if cs.from && cs.query != "" {
		return nil, copySyntaxError("COPY FROM does not support a query")
	}
	if m.done() {
		return nil, copySyntaxError("syntax error in COPY statement")
	}
	switch t := toks[m.pos]; {
	case t.Kind == tokString:
		return nil, copyUnsupported("COPY %s a file is not supported", dir)
	case t.Kind == tokWord && t.Value == "program":
		return nil, copyUnsupported("COPY %s a program is not supported", dir)
	case t.Kind == tokWord && t.Value == "stdin" && cs.from,
		t.Kind == tokWord && t.Value == "stdout" && !cs.from:
		m.pos++
	default:
		return nil, copySyntaxError("syntax error in COPY statement at %q", t.Raw)
	}
	if perr := parseCopyOptions(m, cs); perr != nil {
		return nil, perr
	}
	if !m.done() {
		t := toks[m.pos]
		if t.Kind == tokWord && t.Value == "where" {
			return nil, newError(codeFeatureNotSupported, "COPY FROM ... WHERE is not supported")
		}
		return nil, copySyntaxError("syntax error in COPY statement at %q", t.Raw)
	}
	if perr := cs.finish(); perr != nil {
		return nil, perr
	}
	return cs, nil
}

func parseCopyOptions(m *tokenMatcher, cs *copyStmt) *pgError {
	m.word("with")
	if m.punct("(") {
		for {
			name, ok := m.name()
			if !ok {
				return copySyntaxError("syntax error in COPY options")
			}
			var val string
			hasVal := false
			if !m.done() {
				t := m.toks[m.pos]
				switch t.Kind {
				case tokWord, tokNumber:
					val, hasVal = t.Raw, true
					m.pos++
				case tokString, tokIdent:
					val, hasVal = t.Value, true
					m.pos++
				case tokPunct:
					if t.Value == "*" || t.Value == "(" {
						return newError(codeFeatureNotSupported, "COPY option %q is not supported", name)
					}
				}
			}
			if perr := cs.setOption(strings.ToLower(name), val, hasVal); perr != nil {
				return perr
			}
			if m.punct(")") {
				return nil
			}
			if !m.punct(",") {
				return copySyntaxError("syntax error in COPY options")
			}
		}
	}
	for !m.done() {
		t := m.toks[m.pos]
		if t.Kind != tokWord {
			return nil
		}
		switch t.Value {
		case "binary", "csv":
			m.pos++
			if perr := cs.setOption("format", t.Value, true); perr != nil {
				return perr
			}
		case "header":
			m.pos++
			if perr := cs.setOption("header", "", false); perr != nil {
				return perr
			}
		case "delimiter", "null", "quote", "escape":
			m.pos++
			m.word("as")
			if m.done() || m.toks[m.pos].Kind != tokString {
				return copySyntaxError("syntax error in COPY %s option", strings.ToUpper(t.Value))
			}
			val := m.toks[m.pos].Value
			m.pos++
			if perr := cs.setOption(t.Value, val, true); perr != nil {
				return perr
			}
		case "force", "oids", "freeze":
			return newError(codeFeatureNotSupported, "COPY option %s is not supported", strings.ToUpper(t.Value))
		default:
			return nil
		}
	}
	return nil
}

func (cs *copyStmt) setOption(name, val string, hasVal bool) *pgError {
	if cs.set[name] {
		return copySyntaxError("conflicting or redundant options: %s", name)
	}
	cs.set[name] = true
	single := func() (byte, *pgError) {
		if !hasVal || len(val) != 1 {
			return 0, copySyntaxError("COPY %s must be a single one-byte character", name)
		}
		return val[0], nil
	}
	var perr *pgError
	switch name {
	case "format":
		switch strings.ToLower(val) {
		case "text":
			cs.format = copyText
		case "csv":
			cs.format = copyCSV
		case "binary":
			cs.format = copyBinary
		default:
			return newError(codeInvalidParameterValue, "COPY format %q not recognized", val)
		}
	case "delimiter":
		cs.delim, perr = single()
	case "quote":
		cs.quote, perr = single()
	case "escape":
		cs.escape, perr = single()
	case "null":
		if !hasVal {
			return copySyntaxError("COPY null requires a string value")
		}
		cs.null = val
	case "header":
		switch strings.ToLower(val) {
		case "", "true", "on", "1":
			cs.header = true
		case "false", "off", "0":
			cs.header = false
		case "match":
			cs.header, cs.headerMatch = true, true
		default:
			return newError(codeInvalidParameterValue, "header requires a Boolean value or \"match\"")
		}
	case "encoding":
		enc := strings.NewReplacer("-", "", "_", "").Replace(strings.ToUpper(val))
		if enc != "UTF8" && enc != "UNICODE" {
			return newError(codeFeatureNotSupported, "COPY encoding %q is not supported, only UTF8 is", val)
		}
	case "on_error":
		switch strings.ToLower(val) {
		case "stop":
			cs.onErrorIgnore = false
		case "ignore":
			cs.onErrorIgnore = true
		default:
			return newError(codeInvalidParameterValue, "COPY ON_ERROR %q not recognized", val)
		}
	case "freeze", "log_verbosity":
		// Accepted and ignored.
	case "force_quote", "force_not_null", "force_null", "default", "oids", "reject_limit":
		return newError(codeFeatureNotSupported, "COPY option %s is not supported", strings.ToUpper(name))
	default:
		return copySyntaxError("option %q not recognized", name)
	}
	return perr
}

// finish applies the defaults and checks the option combination.
func (cs *copyStmt) finish() *pgError {
	if cs.format == copyBinary {
		for _, o := range []string{"delimiter", "null", "header", "quote", "escape"} {
			if cs.set[o] {
				return copySyntaxError("cannot specify %s in BINARY mode", strings.ToUpper(o))
			}
		}
		if cs.onErrorIgnore {
			return newError(codeFeatureNotSupported, "only ON_ERROR STOP is allowed in BINARY mode")
		}
		return nil
	}
	if cs.format != copyCSV {
		for _, o := range []string{"quote", "escape"} {
			if cs.set[o] {
				return newError(codeFeatureNotSupported, "COPY %s available only in CSV mode", o)
			}
		}
	}
	if !cs.set["delimiter"] {
		cs.delim = '\t'
		if cs.format == copyCSV {
			cs.delim = ','
		}
	}
	if !cs.set["null"] && cs.format == copyText {
		cs.null = `\N`
	}
	if cs.format == copyCSV {
		if !cs.set["quote"] {
			cs.quote = '"'
		}
		if !cs.set["escape"] {
			cs.escape = cs.quote
		}
		if cs.delim == cs.quote {
			return newError(codeFeatureNotSupported, "COPY delimiter and quote must be different")
		}
	}
	switch cs.delim {
	case '\n', '\r':
		return newError(codeInvalidParameterValue, "COPY delimiter cannot be newline or carriage return")
	case '\\':
		if cs.format == copyText {
			return newError(codeInvalidParameterValue, "COPY delimiter cannot be backslash")
		}
	}
	if strings.ContainsAny(cs.null, "\r\n") {
		return newError(codeInvalidParameterValue, "COPY null representation cannot use newline or carriage return")
	}
	if cs.headerMatch && !cs.from {
		return newError(codeFeatureNotSupported, "cannot use \"match\" with HEADER in COPY TO")
	}
	return nil
}

// execCopy runs a COPY statement and returns its command tag.
func (s *session) execCopy(sql string, toks []token) (string, *pgError) {
	cs, perr := parseCopy(sql, toks)
	if perr != nil {
		return "", perr
	}
	return s.runCopy(cs)
}

func (s *session) runCopy(cs *copyStmt) (string, *pgError) {
	if s.srv.log.DebugEnabled() {
		target, dir := cs.table, "TO STDOUT"
		if cs.query != "" {
			target = "(" + cs.query + ")"
		}
		if cs.from {
			dir = "FROM STDIN"
		}
		s.srv.log.Debugf("session %d COPY %s %s format %d", s.pid, target, dir, cs.format)
	}
	if cs.from {
		return s.copyFrom(cs)
	}
	return s.copyTo(cs)
}

// copySelect returns the SELECT that reads the columns of cs.
func (cs *copyStmt) copySelect() string {
	if cs.query != "" {
		return cs.query
	}
	cols := "*"
	if len(cs.columns) > 0 {
		cols = strings.Join(cs.columns, ", ")
	}
	return "SELECT " + cols + " FROM " + cs.table
}

func (s *session) copyFrom(cs *copyStmt) (string, *pgError) {
	ctx := context.Background()
	prep, err := s.db.Prepare(ctx, cs.copySelect())
	if err != nil {
		return "", s.engineError(err)
	}
	cols := prep.Columns()
	prep.Close()
	if len(cols) == 0 {
		return "", newError(codeUndefinedTable, "relation %q has no columns", cs.table)
	}
	names := cs.appendCols
	if names == nil {
		names = make([]string, len(cols))
		for i, c := range cols {
			names[i] = strings.ToUpper(c.Name)
		}
	}
	// Without reusable credentials the session owns the APPEND handle.
	db := s.db
	if s.cancelMode == cancelLegacy {
		db, err = s.srv.cfg.Connector(ctx, s.dbUser, s.legacyPassword)
		if err != nil {
			return "", toPgError(err)
		}
		defer db.Close()
	}
	app, err := db.Append(ctx, cs.appendTable, names)
	if err != nil {
		return "", toPgError(err)
	}
	in := newCopyIn(s, cs, cols, app, db)
	defer in.close()

	formats := make([]uint16, len(cols))
	for i := range formats {
		formats[i] = uint16(cs.format.code())
	}
	s.be.Send(&pgproto3.CopyInResponse{OverallFormat: byte(cs.format.code()), ColumnFormatCodes: formats})
	if err := s.be.Flush(); err != nil {
		return "", newFatal(codeConnectionFailure, "could not send data to client: %v", err)
	}
	s.copyCanceled.Store(false)
	s.copying.Store(true)
	defer s.copying.Store(false)
	if s.tx != txIdle {
		s.writes++
	}
	for {
		if s.armReadDeadline() {
			return "", newFatal(codeAdminShutdown, "terminating connection due to administrator command")
		}
		msg, err := s.receiveFrontend()
		if err != nil {
			var tooLong *pgproto3.ExceededMaxBodyLenErr
			if errors.As(err, &tooLong) {
				return "", newFatal(codeProtocolViolation, "message is too large")
			}
			return "", newFatal(codeConnectionFailure, "unexpected EOF on client connection with an open transaction")
		}
		if s.copyCanceled.Load() {
			return "", newError(codeQueryCanceled, "canceling statement due to user request")
		}
		switch m := msg.(type) {
		case *pgproto3.CopyData:
			if perr := in.feed(m.Data, false); perr != nil {
				return "", perr
			}
		case *pgproto3.CopyDone:
			if perr := in.feed(nil, true); perr != nil {
				return "", perr
			}
			return in.finish()
		case *pgproto3.CopyFail:
			return "", newError(codeQueryCanceled, "COPY from stdin failed: %s", m.Message)
		case *pgproto3.Flush, *pgproto3.Sync:
			// Ignored during COPY, as PostgreSQL does.
		case *pgproto3.Terminate:
			return "", newFatal(codeConnectionFailure, "client terminated the connection during COPY")
		default:
			return "", newFatal(codeProtocolViolation, "unexpected message type %T during COPY from stdin", msg)
		}
	}
}

// copyIn parses COPY FROM data and appends the rows.
type copyIn struct {
	s      *session
	cs     *copyStmt
	cols   []Column
	params []Param
	oids   []uint32
	app    Appender
	db     DBConn
	closed bool

	buf        []byte
	line       int64 // input line (text, csv) or tuple (binary) number
	queued     int64 // rows passed to the appender
	skipped    int64
	headerDone bool
	binHeader  bool
	ended      bool
	values     []any
}

func newCopyIn(s *session, cs *copyStmt, cols []Column, app Appender, db DBConn) *copyIn {
	in := &copyIn{
		s:      s,
		cs:     cs,
		cols:   cols,
		params: make([]Param, len(cols)),
		oids:   make([]uint32, len(cols)),
		app:    app,
		db:     db,
		values: make([]any, len(cols)),
	}
	for i, c := range cols {
		in.params[i] = Param{Type: c.Type, Precision: c.Size, Scale: c.Scale}
		in.oids[i] = pgTypeOf(c).OID
	}
	in.headerDone = !cs.header
	return in
}

func (in *copyIn) close() {
	if !in.closed {
		in.closed = true
		in.app.Close()
	}
}

// feed adds data and processes the complete rows. eof is set after
// CopyDone, when a final row without a line end is processed.
func (in *copyIn) feed(data []byte, eof bool) *pgError {
	if in.ended {
		return nil
	}
	in.buf = append(in.buf, data...)
	pos := 0
	defer func() {
		// Keep the incomplete row at the start of the buffer.
		n := copy(in.buf, in.buf[pos:])
		in.buf = in.buf[:n]
	}()
	for !in.ended {
		var fields []any
		var n int
		var perr *pgError
		switch in.cs.format {
		case copyText:
			fields, n, perr = in.nextText(in.buf[pos:], eof)
		case copyCSV:
			fields, n, perr = in.nextCSV(in.buf[pos:], eof)
		default:
			fields, n, perr = in.nextBinary(in.buf[pos:], eof)
		}
		if perr != nil {
			return in.context(perr, -1)
		}
		if n == 0 {
			break
		}
		pos += n
		if fields == nil {
			continue
		}
		if !in.headerDone {
			in.headerDone = true
			if perr := in.matchHeader(fields); perr != nil {
				return in.context(perr, -1)
			}
			in.line++
			continue
		}
		if perr := in.appendRow(fields); perr != nil {
			return perr
		}
		in.line++
	}
	if !in.ended && len(in.buf)-pos > maxCopyRowSize {
		return in.context(newError(codeProgramLimitExceeded, "COPY row is too large (limit %d bytes)", maxCopyRowSize), -1)
	}
	return nil
}

// context adds the COPY position to an error.
func (in *copyIn) context(perr *pgError, col int) *pgError {
	where := fmt.Sprintf("COPY %s, line %d", in.cs.table, in.line+1)
	if in.cs.format == copyBinary {
		where = fmt.Sprintf("COPY %s, tuple %d", in.cs.table, in.line+1)
	}
	if col >= 0 {
		where += ", column " + pgColumnName(in.cols[col].Name)
	}
	perr.Where = where
	return perr
}

func (in *copyIn) matchHeader(fields []any) *pgError {
	if !in.cs.headerMatch {
		return nil
	}
	if len(fields) != len(in.cols) {
		return newError(codeBadCopyFileFormat, "wrong number of fields in header line: got %d, expected %d", len(fields), len(in.cols))
	}
	for i, f := range fields {
		name, _ := f.(string)
		if !strings.EqualFold(name, in.cols[i].Name) {
			return newError(codeBadCopyFileFormat, "column name mismatch in header line field %d: got %q, expected %q",
				i+1, name, pgColumnName(in.cols[i].Name))
		}
	}
	return nil
}

func (in *copyIn) appendRow(fields []any) *pgError {
	if len(fields) < len(in.cols) {
		return in.context(newError(codeBadCopyFileFormat, "missing data for column %q",
			pgColumnName(in.cols[len(fields)].Name)), -1)
	}
	if len(fields) > len(in.cols) {
		return in.context(newError(codeBadCopyFileFormat, "extra data after last expected column"), -1)
	}
	for i, f := range fields {
		v, perr := in.convert(i, f)
		if perr != nil {
			if in.cs.onErrorIgnore {
				in.skipped++
				return nil
			}
			return in.context(perr, i)
		}
		in.values[i] = v
	}
	if err := in.app.Append(in.values); err != nil {
		if !in.db.Alive() {
			return newError(codeConnectionFailure, "Machbase append failed: %v", err)
		}
		if in.cs.onErrorIgnore {
			in.skipped++
			return nil
		}
		return in.context(newError(codeDataException, "%v", err), -1)
	}
	in.queued++
	return nil
}

// convert converts a COPY field (string in text and csv, raw bytes in
// binary) to a value for the append protocol.
func (in *copyIn) convert(i int, f any) (any, *pgError) {
	if f == nil {
		return nil, nil
	}
	col := in.cols[i]
	s := in.s
	var v any
	var src uint32
	var perr *pgError
	switch x := f.(type) {
	case string:
		if col.Type == api.SqlTypeBinary {
			v, perr = s.decodeParam(i, oidBytea, pgtype.TextFormatCode, []byte(x))
			src = oidBytea
		} else {
			v, src = x, oidText
		}
	case []byte:
		src = in.oids[i]
		v, perr = s.decodeParam(i, src, pgtype.BinaryFormatCode, x)
	}
	if perr != nil {
		return nil, copyValueError(perr, i)
	}
	arg, perr := s.bindArg(i, v, src, in.params[i])
	if perr != nil {
		return nil, copyValueError(perr, i)
	}
	val := arg.Value
	switch {
	case col.Type.IsArray():
		if str, ok := val.(string); ok {
			arr, err := api.ParseArray(str, col.ElemType, 0, 0, col.Scale)
			if err != nil {
				return nil, newError(codeInvalidTextRepresentation, "invalid array value %q: %v", str, err)
			}
			val = arr
		}
	case col.Type == api.SqlTypeString && col.Size > 0:
		if str, ok := val.(string); ok && len(str) > col.Size {
			return nil, newError(codeStringDataRightTrunc, "value too long for type character varying(%d)", col.Size)
		}
	}
	return val, nil
}

// copyValueError rewrites a parameter conversion error for COPY, which
// reports the column in the error context instead.
func copyValueError(perr *pgError, i int) *pgError {
	ret := *perr
	ret.Message = strings.Replace(ret.Message, " for parameter $"+strconv.Itoa(i+1), "", 1)
	ret.Message = strings.Replace(ret.Message, "parameter $"+strconv.Itoa(i+1)+" ", "value ", 1)
	return &ret
}

func (in *copyIn) finish() (string, *pgError) {
	in.closed = true
	success, fail, err := in.app.Close()
	if err != nil {
		perr := toPgError(err)
		perr.Detail = strings.TrimSpace(perr.Detail + fmt.Sprintf(
			" %d rows were sent; rows sent before the error may have been stored because COPY into Machbase is not transactional.",
			in.queued))
		return "", perr
	}
	if fail > 0 && !in.cs.onErrorIgnore {
		perr := newError(codeDataException, "Machbase rejected %d of %d rows", fail, success+fail)
		perr.Detail = fmt.Sprintf("%d rows were stored; COPY into Machbase is not transactional.", success)
		return "", perr
	}
	if skipped := in.skipped + fail; skipped > 0 && in.s.params.noticeAllowed("NOTICE") {
		in.s.be.Send(&pgproto3.NoticeResponse{
			Severity:            "NOTICE",
			SeverityUnlocalized: "NOTICE",
			Code:                "00000",
			Message:             fmt.Sprintf("%d rows were skipped due to data type incompatibility", skipped),
		})
	}
	return "COPY " + strconv.FormatInt(success, 10), nil
}

// lineEnd finds the end of the line at the start of buf. It returns the
// line length and the length including the line end, or -1 when more data
// is needed.
func lineEnd(buf []byte, start int, eof bool) (int, int) {
	for i := start; i < len(buf); i++ {
		switch buf[i] {
		case '\n':
			return i, i + 1
		case '\r':
			if i+1 < len(buf) {
				if buf[i+1] == '\n' {
					return i, i + 2
				}
				return i, i + 1
			}
			if eof {
				return i, i + 1
			}
			return -1, -1
		}
	}
	if eof && len(buf) > 0 {
		return len(buf), len(buf)
	}
	return -1, -1
}

// nextText parses one line of the text format. It returns n == 0 when
// more data is needed.
func (in *copyIn) nextText(buf []byte, eof bool) ([]any, int, *pgError) {
	end, n := lineEnd(buf, 0, eof)
	if n < 0 {
		return nil, 0, nil
	}
	line := buf[:end]
	if string(line) == `\.` {
		in.ended = true
		return nil, n, nil
	}
	var fields []any
	start := 0
	for i := 0; ; i++ {
		if i < len(line) && line[i] == '\\' {
			i++
			continue
		}
		if i >= len(line) || line[i] == in.cs.delim {
			raw := line[start:min(i, len(line))]
			if string(raw) == in.cs.null {
				fields = append(fields, nil)
			} else {
				fields = append(fields, unescapeCopyText(raw))
			}
			if i >= len(line) {
				break
			}
			start = i + 1
		}
	}
	return fields, n, nil
}

func unescapeCopyText(raw []byte) string {
	if bytes.IndexByte(raw, '\\') < 0 {
		return string(raw)
	}
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c != '\\' || i+1 >= len(raw) {
			out = append(out, c)
			continue
		}
		i++
		c = raw[i]
		switch c {
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'v':
			out = append(out, '\v')
		case 'x':
			v, n := 0, 0
			for n < 2 && i+1 < len(raw) && isHexDigit(raw[i+1]) {
				i++
				v = v*16 + hexValue(raw[i])
				n++
			}
			if n == 0 {
				out = append(out, 'x')
			} else {
				out = append(out, byte(v))
			}
		case '0', '1', '2', '3', '4', '5', '6', '7':
			v := int(c - '0')
			for n := 1; n < 3 && i+1 < len(raw) && raw[i+1] >= '0' && raw[i+1] <= '7'; n++ {
				i++
				v = v*8 + int(raw[i]-'0')
			}
			out = append(out, byte(v))
		default:
			out = append(out, c)
		}
	}
	return string(out)
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func hexValue(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	default:
		return int(c-'A') + 10
	}
}

// nextCSV parses one record of the CSV format. Quoted fields may contain
// line ends. It returns n == 0 when more data is needed.
func (in *copyIn) nextCSV(buf []byte, eof bool) ([]any, int, *pgError) {
	cs := in.cs
	var fields []any
	var cur []byte
	quoted, inQuote := false, false
	finishField := func() {
		if !quoted && string(cur) == cs.null {
			fields = append(fields, nil)
		} else {
			fields = append(fields, string(cur))
		}
		cur, quoted = nil, false
	}
	i := 0
	for {
		if i >= len(buf) {
			if !eof || len(buf) == 0 {
				return nil, 0, nil
			}
			if inQuote {
				return nil, 0, newError(codeBadCopyFileFormat, "unterminated CSV quoted field")
			}
			finishField()
			return in.csvRecord(fields, buf[:i]), i, nil
		}
		c := buf[i]
		if inQuote {
			if c == cs.escape && cs.escape != cs.quote {
				if i+1 >= len(buf) {
					if !eof {
						return nil, 0, nil
					}
				} else if buf[i+1] == cs.quote || buf[i+1] == cs.escape {
					cur = append(cur, buf[i+1])
					i += 2
					continue
				}
			}
			if c == cs.quote {
				if cs.escape == cs.quote {
					if i+1 >= len(buf) && !eof {
						return nil, 0, nil
					}
					if i+1 < len(buf) && buf[i+1] == cs.quote {
						cur = append(cur, c)
						i += 2
						continue
					}
				}
				inQuote = false
				i++
				continue
			}
			cur = append(cur, c)
			i++
			continue
		}
		switch c {
		case cs.quote:
			inQuote, quoted = true, true
			i++
		case cs.delim:
			finishField()
			i++
		case '\n', '\r':
			end, n := lineEnd(buf, i, eof)
			if n < 0 {
				return nil, 0, nil
			}
			finishField()
			return in.csvRecord(fields, buf[:end]), n, nil
		default:
			cur = append(cur, c)
			i++
		}
	}
}

// csvRecord handles the end-of-data marker, a line with only "\.".
func (in *copyIn) csvRecord(fields []any, line []byte) []any {
	if string(line) == `\.` {
		in.ended = true
		return nil
	}
	return fields
}

// nextBinary parses the header or one tuple of the binary format. It
// returns n == 0 when more data is needed.
func (in *copyIn) nextBinary(buf []byte, eof bool) ([]any, int, *pgError) {
	pos := 0
	if !in.binHeader {
		const fixed = 11 + 4 + 4
		if len(buf) < fixed {
			return nil, 0, in.binaryEOF(buf, eof)
		}
		if !bytes.Equal(buf[:11], binaryCopySignature) {
			return nil, 0, newError(codeBadCopyFileFormat, "COPY file signature not recognized")
		}
		flags := binary.BigEndian.Uint32(buf[11:15])
		if flags&(1<<16) != 0 {
			return nil, 0, newError(codeFeatureNotSupported, "COPY data with OIDs is not supported")
		}
		ext := int(binary.BigEndian.Uint32(buf[15:19]))
		if ext < 0 || len(buf) < fixed+ext {
			return nil, 0, in.binaryEOF(buf, eof)
		}
		in.binHeader = true
		return nil, fixed + ext, nil
	}
	if len(buf) < 2 {
		return nil, 0, in.binaryEOF(buf, eof)
	}
	count := int16(binary.BigEndian.Uint16(buf))
	pos += 2
	if count == -1 {
		in.ended = true
		return nil, pos, nil
	}
	if int(count) != len(in.cols) {
		return nil, 0, newError(codeBadCopyFileFormat, "row field count is %d, expected %d", count, len(in.cols))
	}
	fields := make([]any, count)
	for i := range fields {
		if len(buf)-pos < 4 {
			return nil, 0, in.binaryEOF(buf, eof)
		}
		size := int32(binary.BigEndian.Uint32(buf[pos:]))
		pos += 4
		if size == -1 {
			continue
		}
		if size < 0 {
			return nil, 0, newError(codeBadCopyFileFormat, "invalid field size")
		}
		if len(buf)-pos < int(size) {
			return nil, 0, in.binaryEOF(buf, eof)
		}
		fields[i] = buf[pos : pos+int(size) : pos+int(size)]
		pos += int(size)
	}
	return fields, pos, nil
}

// binaryEOF reports truncated binary data at the end of the input.
func (in *copyIn) binaryEOF(buf []byte, eof bool) *pgError {
	if !eof || len(buf) == 0 && in.binHeader {
		return nil
	}
	return newError(codeBadCopyFileFormat, "unexpected EOF in COPY data")
}

func (s *session) copyTo(cs *copyStmt) (string, *pgError) {
	res, err := s.db.Exec(context.Background(), cs.copySelect())
	if err != nil {
		return "", s.engineError(err)
	}
	defer res.Close()
	if !res.IsSelect() {
		return "", newError(codeFeatureNotSupported, "COPY query must return rows")
	}
	cols := res.Columns()
	formats := make([]uint16, len(cols))
	oids := make([]uint32, len(cols))
	for i, c := range cols {
		formats[i] = uint16(cs.format.code())
		oids[i] = pgTypeOf(c).OID
	}
	s.be.Send(&pgproto3.CopyOutResponse{OverallFormat: byte(cs.format.code()), ColumnFormatCodes: formats})
	out := &copyOut{s: s, cs: cs, text: textEncoder{loc: s.params.loc}, bin: binaryEncoder{m: s.typeMap}}
	switch {
	case cs.format == copyBinary:
		hdr := append([]byte(nil), binaryCopySignature...)
		hdr = binary.BigEndian.AppendUint32(hdr, 0)
		hdr = binary.BigEndian.AppendUint32(hdr, 0)
		if perr := out.send(hdr); perr != nil {
			return "", perr
		}
	case cs.header:
		row := make([]any, len(cols))
		for i, c := range cols {
			row[i] = pgColumnName(c.Name)
		}
		if perr := out.send(out.textRow(nil, row)); perr != nil {
			return "", perr
		}
	}
	ctx := context.Background()
	var count int64
	var line []byte
	for {
		row, err := res.Next(ctx)
		if err != nil {
			return "", s.engineError(err)
		}
		if row == nil {
			break
		}
		if cs.format == copyBinary {
			line, err = out.binaryRow(line[:0], row, oids)
		} else {
			line, err = out.encodeTextRow(line[:0], row)
		}
		if err != nil {
			return "", newError(codeInternalError, "cannot encode row: %v", err)
		}
		if perr := out.send(line); perr != nil {
			return "", perr
		}
		count++
	}
	if cs.format == copyBinary {
		if perr := out.send([]byte{0xff, 0xff}); perr != nil {
			return "", perr
		}
	}
	s.be.Send(&pgproto3.CopyDone{})
	return "COPY " + strconv.FormatInt(count, 10), nil
}

type copyOut struct {
	s       *session
	cs      *copyStmt
	text    textEncoder
	bin     binaryEncoder
	pending int
}

func (o *copyOut) send(data []byte) *pgError {
	o.s.be.Send(&pgproto3.CopyData{Data: data})
	o.pending += len(data)
	if o.pending >= copyFlushThreshold {
		o.pending = 0
		if err := o.s.be.Flush(); err != nil {
			return newFatal(codeConnectionFailure, "could not send data to client: %v", err)
		}
	}
	return nil
}

func (o *copyOut) encodeTextRow(buf []byte, row []any) ([]byte, error) {
	vals := make([]any, len(row))
	for i, v := range row {
		b, err := o.text.encode(v)
		if err != nil {
			return nil, err
		}
		if b != nil {
			vals[i] = string(b)
		}
	}
	return o.textRow(buf, vals), nil
}

// textRow formats encoded values (strings or nil) as a text or CSV line.
func (o *copyOut) textRow(buf []byte, vals []any) []byte {
	cs := o.cs
	for i, v := range vals {
		if i > 0 {
			buf = append(buf, cs.delim)
		}
		str, ok := v.(string)
		if !ok {
			buf = append(buf, cs.null...)
			continue
		}
		if cs.format == copyCSV {
			buf = o.appendCSVField(buf, str, len(vals) == 1)
		} else {
			buf = appendCopyText(buf, str, cs.delim)
		}
	}
	return append(buf, '\n')
}

func appendCopyText(buf []byte, s string, delim byte) []byte {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\\':
			buf = append(buf, '\\', '\\')
		case '\b':
			buf = append(buf, '\\', 'b')
		case '\f':
			buf = append(buf, '\\', 'f')
		case '\n':
			buf = append(buf, '\\', 'n')
		case '\r':
			buf = append(buf, '\\', 'r')
		case '\t':
			buf = append(buf, '\\', 't')
		case '\v':
			buf = append(buf, '\\', 'v')
		default:
			if c == delim {
				buf = append(buf, '\\')
			}
			buf = append(buf, c)
		}
	}
	return buf
}

func (o *copyOut) appendCSVField(buf []byte, s string, single bool) []byte {
	cs := o.cs
	need := s == cs.null || (single && s == `\.`)
	for i := 0; i < len(s) && !need; i++ {
		switch c := s[i]; c {
		case cs.delim, cs.quote, '\n', '\r':
			need = true
		}
	}
	if !need {
		return append(buf, s...)
	}
	buf = append(buf, cs.quote)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == cs.quote || c == cs.escape {
			buf = append(buf, cs.escape)
		}
		buf = append(buf, c)
	}
	return append(buf, cs.quote)
}

func (o *copyOut) binaryRow(buf []byte, row []any, oids []uint32) ([]byte, error) {
	buf = binary.BigEndian.AppendUint16(buf, uint16(len(oids)))
	for i, oid := range oids {
		var v any
		if i < len(row) {
			v = row[i]
		}
		b, err := o.bin.encode(v, oid)
		if err != nil {
			return nil, err
		}
		if b == nil {
			buf = binary.BigEndian.AppendUint32(buf, 0xffffffff)
			continue
		}
		buf = binary.BigEndian.AppendUint32(buf, uint32(len(b)))
		buf = append(buf, b...)
	}
	return buf, nil
}
