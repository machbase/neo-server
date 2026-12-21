package pgwire

import (
	"context"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/machbase/neo-client/v2/api"
)

// maxNamedStatements limits the named statements of a session that hold a
// Machbase statement handle. Machbase allows 1024 handles per connection
// and some are needed for simple queries, portals and cursors.
const maxNamedStatements = 900

// maxNamedPortals limits the named portals and cursors of a session. Each
// one may hold a Machbase statement handle (see maxNamedStatements).
const maxNamedPortals = 100

// checkPortalLimit reports an error when another named portal cannot be
// opened.
func (s *session) checkPortalLimit() *pgError {
	n := 0
	for name := range s.portals {
		if name != "" {
			n++
		}
	}
	if n < maxNamedPortals {
		return nil
	}
	perr := newError(codeConfigLimitExceeded, "too many open portals or cursors (limit %d)", maxNamedPortals)
	perr.Hint = "Close unused cursors or portals."
	return perr
}

type stmtKind int

const (
	stmtEmpty   stmtKind = iota
	stmtEngine           // executed by Machbase
	stmtControl          // answered by the listener (parseControl)
	stmtCatalog          // catalog query answered by the listener
	stmtDeclare          // DECLARE CURSOR over an engine query
	stmtCopy             // COPY FROM STDIN or TO STDOUT
	stmtDDL              // schema statement without parameters (runDDLInTx)
)

// prepStmt is a statement created by a Parse message.
type prepStmt struct {
	name string
	sql  string
	kind stmtKind
	toks []token
	ctl  control // DECLARE options for stmtDeclare
	cat  *catalogQuery
	copy *copyStmt
	ret  *insertReturning // emulated INSERT ... RETURNING

	dynamic   []Column
	prep      Prepared
	positions []int // Machbase parameter -> PG parameter index

	paramOIDs  []uint32 // reported in ParameterDescription
	clientOIDs []uint32 // as sent in Parse, 0 when unspecified
}

func (st *prepStmt) close() {
	if st.prep != nil {
		st.prep.Close()
		st.prep = nil
	}
}

// portal is a statement bound to parameters, or a cursor.
type portal struct {
	name    string
	stmt    *prepStmt
	args    []BindArg // Machbase parameters for engine statements
	params  []any     // decoded PG parameters for catalog statements
	formats []int16   // result formats, nil means text
	cols    []Column
	res     Result
	tag     string // tag prefix of a row result: "" (SELECT) or FETCH
	doneTag string // tag of a completed statement without rows
	started bool
	done    bool
	cursor  bool
	hold    bool
}

func (p *portal) close() {
	if p.res != nil {
		p.res.Close()
		p.res = nil
	}
}

// resultTag returns the CommandComplete tag of a row result. Only SELECT
// and FETCH carry a row count; fixed tags such as SHOW are kept as is.
func resultTag(prefix string, n int64) string {
	switch prefix {
	case "":
		prefix = "SELECT"
	case "SELECT", "FETCH":
	default:
		return prefix
	}
	return prefix + " " + strconv.FormatInt(n, 10)
}

func isTxExit(kind controlKind) bool {
	switch kind {
	case ctlCommit, ctlRollback, ctlRollbackTo:
		return true
	}
	return false
}

func errFailedTx() *pgError {
	return newError(codeInFailedSQLTransaction,
		"current transaction is aborted, commands ignored until end of transaction block")
}

// handleExtended processes one extended query protocol message. A returned
// pgError is reported by the caller, which then skips messages until Sync.
func (s *session) handleExtended(msg pgproto3.FrontendMessage) *pgError {
	switch m := msg.(type) {
	case *pgproto3.Parse:
		s.setRunning(true)
		defer s.setRunning(false)
		return s.handleParse(m)
	case *pgproto3.Bind:
		return s.handleBind(m)
	case *pgproto3.Describe:
		return s.handleDescribe(m)
	case *pgproto3.Execute:
		s.setRunning(true)
		defer s.setRunning(false)
		return s.handleExecute(m)
	case *pgproto3.Close:
		return s.handleClose(m)
	}
	return newError(codeProtocolViolation, "unexpected message type %T", msg)
}

func (s *session) handleParse(m *pgproto3.Parse) *pgError {
	if s.srv.log.TraceEnabled() {
		s.srv.log.Tracef("session %d parse %q: %s", s.pid, m.Name, m.Query)
	}
	if m.Name != "" {
		if _, ok := s.stmts[m.Name]; ok {
			return newError(codeDuplicatePreparedStmt, "prepared statement %q already exists", m.Name)
		}
	}
	parts := splitStatements(m.Query)
	if len(parts) > 1 {
		return newError(codeSyntaxError, "cannot insert multiple commands into a prepared statement")
	}
	st := &prepStmt{name: m.Name, clientOIDs: m.ParameterOIDs}
	if len(parts) == 1 {
		st.sql = strings.TrimSpace(parts[0])
		st.toks = tokenize(st.sql)
		ctl := s.parseControl(st.toks)
		if s.tx == txFailed && !isTxExit(ctl.kind) {
			return errFailedTx()
		}
		switch {
		case ctl.kind == ctlDeclare:
			if ctl.err != nil {
				return ctl.err
			}
			st.kind, st.ctl = stmtDeclare, ctl
			// SQLAlchemy wraps its reflection queries in DECLARE when
			// stream_results is enabled.
			if cat := matchCatalog(tokenize(st.sql[ctl.pos:])); cat != nil {
				st.cat = cat
				oids, perr := cat.paramTypes(st.sql, m.ParameterOIDs)
				if perr != nil {
					return perr
				}
				st.paramOIDs = oids
			} else if perr := s.prepareEngine(st, st.sql[ctl.pos:]); perr != nil {
				return perr
			}
		case ctl.kind != ctlNone:
			if ctl.err != nil {
				return ctl.err
			}
			st.kind = stmtControl
			st.paramOIDs = make([]uint32, len(m.ParameterOIDs))
			copy(st.paramOIDs, m.ParameterOIDs)
		case isCopyStatement(st.toks):
			cs, perr := parseCopy(st.sql, st.toks)
			if perr != nil {
				return perr
			}
			st.kind, st.copy = stmtCopy, cs
		default:
			if cat := matchCatalog(st.toks); cat != nil {
				st.kind, st.cat = stmtCatalog, cat
				oids, perr := cat.paramTypes(st.sql, m.ParameterOIDs)
				if perr != nil {
					return perr
				}
				st.paramOIDs = oids
			} else if ph, perr := rewritePlaceholders(st.sql); perr == nil && ph.numParams == 0 && isDDL(st.toks) {
				// DDL is executed at Execute time, outside an engine
				// transaction if needed.
				st.kind, st.sql = stmtDDL, rewriteCreateTable(st.sql, st.toks)
			} else if ir := parseInsertReturning(st.sql, st.toks); ir != nil {
				st.kind, st.ret = stmtEngine, ir
				if e := s.planReturning(ir); e != nil {
					return e
				}
				if perr := s.prepareEngine(st, ir.sql); perr != nil {
					return perr
				}
			} else {
				st.kind = stmtEngine
				if perr := s.prepareEngine(st, st.sql); perr != nil {
					return perr
				}
			}
		}
	}
	if m.Name != "" && st.prep != nil {
		n := 0
		for _, o := range s.stmts {
			if o.name != "" && o.prep != nil {
				n++
			}
		}
		if n >= maxNamedStatements {
			st.close()
			perr := newError(codeConfigLimitExceeded, "too many prepared statements (limit %d)", maxNamedStatements)
			perr.Hint = "Deallocate unused prepared statements."
			return perr
		}
	}
	if old, ok := s.stmts[m.Name]; ok {
		old.close()
	}
	s.stmts[m.Name] = st
	s.be.Send(&pgproto3.ParseComplete{})
	return nil
}

// paramTypes returns the parameter types of a catalog statement.
func (cq *catalogQuery) paramTypes(sql string, clientOIDs []uint32) ([]uint32, *pgError) {
	if cq.paramOIDs != nil {
		return append([]uint32(nil), cq.paramOIDs...), nil
	}
	return catalogParamOIDs(sql, clientOIDs)
}

// catalogParamOIDs returns the parameter types of a catalog query, which
// are text unless the client or a "$n::TYPE" cast tells otherwise.
func catalogParamOIDs(sql string, clientOIDs []uint32) ([]uint32, *pgError) {
	ph, perr := rewritePlaceholders(sql)
	if perr != nil {
		return nil, perr
	}
	oids := make([]uint32, max(ph.numParams, len(clientOIDs)))
	for i := range oids {
		oids[i] = oidText
		if i < len(clientOIDs) && clientOIDs[i] != 0 {
			oids[i] = clientOIDs[i]
		} else if h, ok := ph.hints[i]; ok && h != 0 {
			oids[i] = h
		}
	}
	return oids, nil
}

// prepareEngine prepares sql on Machbase after converting "$n" to '?' and
// computes the parameter types reported to the client.
func (s *session) prepareEngine(st *prepStmt, sql string) *pgError {
	ph, perr := rewritePlaceholders(sql)
	if perr != nil {
		return perr
	}
	prep, err := s.db.Prepare(context.Background(), ph.sql)
	if err != nil {
		return s.engineError(err)
	}
	params := prep.Params()
	n := ph.numParams
	positions := ph.positions
	if positions == nil {
		n = len(params)
		positions = make([]int, n)
		for i := range positions {
			positions[i] = i
		}
	} else if len(positions) != len(params) {
		prep.Close()
		return newError(codeSyntaxError, "statement has %d placeholders but Machbase reports %d parameters",
			len(positions), len(params))
	}
	n = max(n, len(st.clientOIDs))
	st.prep, st.positions = prep, positions
	st.paramOIDs = make([]uint32, n)
	described := make([]bool, n)
	for i := 0; i < n; i++ {
		if i < len(st.clientOIDs) && st.clientOIDs[i] != 0 {
			st.paramOIDs[i], described[i] = st.clientOIDs[i], true
		} else if h, ok := ph.hints[i]; ok && h != 0 {
			st.paramOIDs[i], described[i] = h, true
		}
	}
	for j, pg := range positions {
		if !described[pg] {
			st.paramOIDs[pg], described[pg] = paramOIDOf(params[j]), true
		}
	}
	if prep.IsSelect() {
		if e := s.describeDynamic(st, ph.sql); e != nil {
			st.close()
			return e
		}
	}
	return nil
}

// stmtColumns returns the columns of the rows that st returns, or nil.
func (s *session) stmtColumns(st *prepStmt) ([]Column, *pgError) {
	switch st.kind {
	case stmtEngine:
		if st.ret != nil {
			return st.ret.cols, nil
		}
		if st.prep != nil && st.prep.IsSelect() {
			if st.dynamic != nil {
				return st.dynamic, nil
			}
			return st.prep.Columns(), nil
		}
	case stmtCatalog:
		return st.cat.cols, nil
	case stmtControl:
		ctl := s.parseControl(st.toks)
		switch ctl.kind {
		case ctlShow:
			return []Column{textColumn(showColumnName(ctl.name))}, nil
		case ctlSelectValue:
			cols, _ := ctl.selectValue()
			return cols, nil
		case ctlFetch:
			p, perr := s.lookupCursor(ctl.name)
			if perr != nil {
				return nil, perr
			}
			return p.cols, nil
		}
	}
	return nil, nil
}

func (s *session) handleBind(m *pgproto3.Bind) *pgError {
	st, ok := s.stmts[m.PreparedStatement]
	if !ok {
		return newError(codeInvalidSQLStatementName, "prepared statement %q does not exist", m.PreparedStatement)
	}
	if m.DestinationPortal != "" {
		if _, ok := s.portals[m.DestinationPortal]; ok {
			return newError(codeDuplicateCursor, "portal %q already exists", m.DestinationPortal)
		}
		if perr := s.checkPortalLimit(); perr != nil {
			return perr
		}
	}
	if s.tx == txFailed && !(st.kind == stmtControl && isTxExit(s.parseControl(st.toks).kind)) {
		return errFailedTx()
	}
	n := len(st.paramOIDs)
	if len(m.Parameters) != n {
		return newError(codeProtocolViolation, "bind message supplies %d parameters, but prepared statement %q requires %d",
			len(m.Parameters), st.name, n)
	}
	pfmts, perr := expandFormats(m.ParameterFormatCodes, n, "parameter")
	if perr != nil {
		return perr
	}
	values := make([]any, n)
	srcOIDs := make([]uint32, n)
	for i, src := range m.Parameters {
		if src == nil {
			srcOIDs[i] = st.paramOIDs[i]
			continue
		}
		oid := st.paramOIDs[i]
		var client uint32
		if i < len(st.clientOIDs) {
			client = st.clientOIDs[i]
		}
		if pfmts[i] == pgtype.TextFormatCode && client == 0 && oid != oidBytea {
			// Values of unspecified type are converted from text by bindArg.
			values[i] = string(src)
			continue
		}
		v, perr := s.decodeParam(i, oid, pfmts[i], src)
		if perr != nil {
			return perr
		}
		values[i], srcOIDs[i] = v, oid
	}
	cols, perr := s.stmtColumns(st)
	if perr != nil {
		return perr
	}
	rfmts, perr := expandFormats(m.ResultFormatCodes, len(cols), "result")
	if perr != nil {
		return perr
	}
	p := &portal{name: m.DestinationPortal, stmt: st, formats: rfmts, cols: cols, params: values}
	if st.prep != nil {
		params := st.prep.Params()
		p.args = make([]BindArg, len(params))
		for j, pg := range st.positions {
			arg, perr := s.bindArg(pg, values[pg], srcOIDs[pg], params[j])
			if perr != nil {
				return perr
			}
			p.args[j] = arg
		}
	}
	if old, ok := s.portals[p.name]; ok {
		old.close()
	}
	s.portals[p.name] = p
	s.be.Send(&pgproto3.BindComplete{})
	return nil
}

func (s *session) handleDescribe(m *pgproto3.Describe) *pgError {
	var cols []Column
	var formats []int16
	switch m.ObjectType {
	case 'S':
		st, ok := s.stmts[m.Name]
		if !ok {
			return newError(codeInvalidSQLStatementName, "prepared statement %q does not exist", m.Name)
		}
		c, perr := s.stmtColumns(st)
		if perr != nil {
			return perr
		}
		cols = c
		oids := st.paramOIDs
		if oids == nil {
			oids = []uint32{}
		}
		s.be.Send(&pgproto3.ParameterDescription{ParameterOIDs: oids})
	case 'P':
		p, ok := s.portals[m.Name]
		if !ok {
			return newError(codeInvalidCursorName, "portal %q does not exist", m.Name)
		}
		cols, formats = p.cols, p.formats
	default:
		return newError(codeProtocolViolation, "invalid DESCRIBE message subtype %d", m.ObjectType)
	}
	if len(cols) == 0 {
		s.be.Send(&pgproto3.NoData{})
	} else {
		s.be.Send(rowDescription(cols, formats))
	}
	return nil
}

func (s *session) handleExecute(m *pgproto3.Execute) *pgError {
	p, ok := s.portals[m.Portal]
	if !ok {
		return newError(codeInvalidCursorName, "portal %q does not exist", m.Portal)
	}
	if s.tx == txFailed {
		if p.stmt == nil || p.stmt.kind != stmtControl || !isTxExit(s.parseControl(p.stmt.toks).kind) {
			return errFailedTx()
		}
	}
	if !p.started {
		p.started = true
		s.srv.stats.queries.Add(1)
		if perr := s.startPortal(p); perr != nil {
			p.done = true
			p.close()
			return perr
		}
		if p.res == nil {
			return nil
		}
	} else if p.res == nil {
		// Executing a completed portal again returns no more rows.
		switch p.doneTag {
		case "-":
			s.be.Send(&pgproto3.EmptyQueryResponse{})
		case "":
			s.commandComplete(resultTag(p.tag, 0))
		default:
			s.commandComplete(p.doneTag)
		}
		return nil
	}
	n, eof, perr := s.sendRowsFrom(p.res, s.newRowWriter(p.cols, p.formats), int64(m.MaxRows))
	if perr != nil {
		p.close()
		p.done = true
		return perr
	}
	if !eof {
		s.be.Send(&pgproto3.PortalSuspended{})
		return nil
	}
	if !p.cursor {
		p.close()
		p.done = true
	}
	s.commandComplete(resultTag(p.tag, n))
	return nil
}

// startPortal executes the statement of p. Statements that return rows
// leave p.res open; the others send their CommandComplete here.
func (s *session) startPortal(p *portal) *pgError {
	st := p.stmt
	if st == nil {
		return nil
	}
	finish := func(tag string) {
		p.done, p.doneTag = true, tag
		s.commandComplete(tag)
	}
	switch st.kind {
	case stmtEmpty:
		p.done, p.doneTag = true, "-"
		s.be.Send(&pgproto3.EmptyQueryResponse{})
	case stmtControl:
		ctl := s.parseControl(st.toks)
		if ctl.err != nil {
			return ctl.err
		}
		res, tag, perr := s.execControl(ctl, st.sql)
		if perr != nil {
			return perr
		}
		if res == nil {
			finish(tag)
			return nil
		}
		p.res, p.tag = res, tag
		if cols := res.Columns(); len(p.cols) != len(cols) {
			res.Close()
			return newError(codeInternalError, "result shape changed after describe")
		}
	case stmtCatalog:
		res, perr := st.cat.run(s, p.params)
		if perr != nil {
			return perr
		}
		p.res = res
	case stmtCopy:
		tag, perr := s.runCopy(st.copy)
		if perr != nil {
			return perr
		}
		finish(tag)
	case stmtDDL:
		return s.runDDLInTx(st.toks, func() *pgError {
			res, err := s.db.Exec(context.Background(), st.sql)
			if err != nil {
				if s.tx != txIdle {
					s.writes++
				}
				return s.engineError(err)
			}
			tag := s.completionTag(res, st.toks)
			res.Close()
			finish(tag)
			return nil
		})
	case stmtEngine, stmtDeclare:
		var res Result
		if st.cat != nil {
			r, perr := st.cat.run(s, p.params)
			if perr != nil {
				return perr
			}
			res = r
		} else {
			if st.prep == nil {
				return newError(codeInvalidSQLStatementName, "prepared statement %q was deallocated", st.name)
			}
			if st.ret != nil {
				out, tag, e := s.insertAndRead(st.ret, st.toks, p.params, func() (Result, error) { return st.prep.Execute(context.Background(), p.args) })
				if e != nil {
					return e
				}
				p.res, p.tag = out, tag
				return nil
			}
			r, err := st.prep.Execute(context.Background(), p.args)
			if err != nil {
				if s.tx != txIdle && !isReadOnlyStatement(st.toks) {
					s.writes++
				}
				return s.engineError(err)
			}
			res = r
		}
		if st.kind == stmtDeclare {
			if perr := s.openCursor(st.ctl, res); perr != nil {
				return perr
			}
			finish(st.ctl.tag)
			return nil
		}
		if res.IsSelect() {
			if st.dynamic != nil {
				cols := res.Columns()
				if len(cols) != len(p.cols) {
					res.Close()
					return newError(codeDatatypeMismatch, "dynamic result shape changed")
				}
				for i, col := range cols {
					if p.cols[i].Type != api.SqlTypeUnknown && pgTypeOf(col).OID != pgTypeOf(p.cols[i]).OID {
						res.Close()
						return newError(codeDatatypeMismatch, "dynamic result type changed at column %d", i+1)
					}
				}
			}
			p.res = res
			return nil
		}
		tag := s.completionTag(res, st.toks)
		res.Close()
		finish(tag)
	}
	return nil
}

func (s *session) handleClose(m *pgproto3.Close) *pgError {
	switch m.ObjectType {
	case 'S':
		if st, ok := s.stmts[m.Name]; ok {
			st.close()
			delete(s.stmts, m.Name)
		}
	case 'P':
		if p, ok := s.portals[m.Name]; ok {
			p.close()
			delete(s.portals, m.Name)
		}
	default:
		return newError(codeProtocolViolation, "invalid CLOSE message subtype %d", m.ObjectType)
	}
	s.be.Send(&pgproto3.CloseComplete{})
	return nil
}

// closePortals closes portals. With all false, cursors are kept.
// With keepHold, only cursors declared WITH HOLD (or outside a transaction
// block) survive.
func (s *session) closePortals(all, keepHold bool) {
	for name, p := range s.portals {
		if p.cursor && !all && (!keepHold || p.hold) {
			continue
		}
		p.close()
		delete(s.portals, name)
	}
}

// closeStatements deallocates named statements, or all when all is true.
func (s *session) closeStatements(all bool) {
	for name, st := range s.stmts {
		if name == "" && !all {
			continue
		}
		st.close()
		delete(s.stmts, name)
	}
}
