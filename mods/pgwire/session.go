package pgwire

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	protocolVersion30 = 3 << 16
	sslRequestCode    = 80877103
	gssEncRequestCode = 80877104
	cancelRequestCode = 80877102

	maxStartupPacketLen = 10000
	rowFlushThreshold   = 64 * 1024
	cancelTimeout       = 10 * time.Second

	txIdle   = 'I'
	txActive = 'T'
	txFailed = 'E'
)

type savepoint struct {
	name   string
	writes int
}

// session serves one client connection. Each session owns exactly one
// Machbase connection which is opened when the client authenticates.
type session struct {
	srv  *Server
	conn net.Conn
	be   *pgproto3.Backend

	isTLS   bool
	counted bool
	// authed is set once the session has completed authentication.
	authed   bool
	started  time.Time
	user     string // user name as sent by the client
	dbUser   string // Machbase user name (upper case)
	database string
	params   sessionParams
	db       DBConn
	// startupSearchPath is the search_path of the startup packet, if any.
	startupSearchPath *string

	pid    uint32
	secret []byte
	// rawConn is the accepted socket. Unlike conn, it is never replaced by
	// the TLS upgrade, so Server.Stop may use it from another goroutine.
	rawConn net.Conn

	cancelMode cancelMode
	activeSeq  atomic.Uint64
	cancelRows atomic.Bool
	incoming   chan frontendPacket
	readerStop chan struct{}
	readerDone chan struct{}
	execMu     sync.Mutex
	running    bool
	// stmtTimer cancels the running statement when statement_timeout
	// expires; timedOut tells the error report that it did.
	stmtTimer *time.Timer
	stmtSeq   uint64
	timedOut  atomic.Bool
	// copying is set while COPY FROM STDIN reads data from the client; a
	// cancel request then sets copyCanceled instead of cancelling on
	// Machbase.
	copying      atomic.Bool
	copyCanceled atomic.Bool

	wd      *deadlineWriter
	typeMap *pgtype.Map
	stmts   map[string]*prepStmt
	portals map[string]*portal

	tx         byte
	savepoints []savepoint
	writes     int // engine statements that may have modified data in the current tx
	ddlWrites  int // writes counted for DDL run outside the engine tx (runDDLInTx)

	// stopping is set by Server.Stop; the session ends with 57P01 when it
	// next waits for a message.
	stopping atomic.Bool
	// waitingQuery is true after ReadyForQuery until the next message.
	waitingQuery bool

	closeOnce sync.Once
}

func newSession(srv *Server, conn net.Conn) *session {
	return &session{
		srv:     srv,
		conn:    conn,
		rawConn: conn,
		params:  defaultSessionParams(),
		tx:      txIdle,
		typeMap: pgtype.NewMap(),
		stmts:   map[string]*prepStmt{},
		portals: map[string]*portal{},
	}
}

// shutdown closes the client connection. It is safe to call concurrently.
func (s *session) shutdown() {
	s.closeOnce.Do(func() { s.rawConn.Close() })
}

// requestStop asks the session to end. A blocked read is interrupted at
// once; a running statement is not.
func (s *session) requestStop() {
	s.stopping.Store(true)
	s.rawConn.SetReadDeadline(time.Now())
}

// armReadDeadline sets the read deadline for the next message and reports
// whether the session is stopping. The stopping flag is checked after the
// deadline is set so that a concurrent requestStop is never lost.
func (s *session) armReadDeadline() bool {
	var d time.Duration
	if s.waitingQuery {
		if s.tx == txIdle {
			d = s.srv.cfg.IdleSessionTimeout
		} else {
			d = s.srv.cfg.IdleInTxTimeout
		}
	}
	if d > 0 {
		s.conn.SetReadDeadline(time.Now().Add(d))
	} else {
		s.conn.SetReadDeadline(time.Time{})
	}
	return s.stopping.Load()
}

// readTimeoutError converts a read deadline expiry into the FATAL error
// that ends the session, or returns nil for other errors.
func (s *session) readTimeoutError(err error) *pgError {
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		return nil
	}
	switch {
	case s.stopping.Load():
		return newFatal(codeAdminShutdown, "terminating connection due to administrator command")
	case s.tx == txIdle:
		return newFatal(codeIdleSessionTimeout, "terminating connection due to idle-session timeout")
	default:
		return newFatal(codeIdleInTxTimeout, "terminating connection due to idle-in-transaction timeout")
	}
}

func (s *session) matchCancelKey(pid uint32, secret []byte) bool {
	return s.pid != 0 && s.pid == pid && len(s.secret) == len(secret) &&
		subtle.ConstantTimeCompare(s.secret, secret) == 1
}

func (s *session) run() {
	defer func() {
		if r := recover(); r != nil {
			s.srv.log.Errorf("session panic: %v", r)
		}
		if s.readerStop != nil {
			close(s.readerStop)
			s.shutdown()
			<-s.readerDone
		}
		if s.db != nil {
			s.closePortals(true, false)
			s.closeStatements(true)
			s.db.Close()
		}
		if s.authed {
			s.srv.stats.active.Add(-1)
			s.srv.log.Debugf("session %d ended after %s", s.pid, time.Since(s.started).Round(time.Millisecond))
		}
		s.shutdown()
	}()
	s.conn.SetDeadline(time.Now().Add(s.srv.cfg.StartupTimeout))
	ok, err := s.startup()
	if err != nil {
		s.logIOError("startup", err)
		return
	}
	if !ok {
		return
	}
	s.conn.SetDeadline(time.Time{})
	s.waitingQuery = true
	s.incoming = make(chan frontendPacket, 8)
	s.readerStop = make(chan struct{})
	s.readerDone = make(chan struct{})
	go s.readFrontend()
	if err := s.serve(); err != nil {
		s.logIOError("session", err)
	}
}

func (s *session) logIOError(phase string, err error) {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return
	}
	var pe *pgError
	if errors.As(err, &pe) {
		return
	}
	s.srv.log.Debugf("%s %s: %v", phase, s.conn.RemoteAddr(), err)
}

// readStartupPacket reads one untyped startup packet. It reads the exact
// number of bytes so that nothing is buffered before a TLS handshake.
func (s *session) readStartupPacket() (uint32, []byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(s.conn, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := int(int32(binary.BigEndian.Uint32(hdr[:])))
	if n < 8 || n > maxStartupPacketLen {
		return 0, nil, fmt.Errorf("invalid startup packet length %d", n)
	}
	body := make([]byte, n-4)
	if _, err := io.ReadFull(s.conn, body); err != nil {
		return 0, nil, err
	}
	return binary.BigEndian.Uint32(body[:4]), body[4:], nil
}

// startup runs the startup phase. ok is false when the connection must be
// closed without error (e.g. a CancelRequest).
func (s *session) startup() (bool, error) {
	var code uint32
	var body []byte
	for {
		var err error
		code, body, err = s.readStartupPacket()
		if err != nil {
			return false, err
		}
		switch code {
		case sslRequestCode:
			if s.isTLS || s.srv.cfg.TLSConfig == nil {
				if _, err := s.conn.Write([]byte{'N'}); err != nil {
					return false, err
				}
				continue
			}
			if _, err := s.conn.Write([]byte{'S'}); err != nil {
				return false, err
			}
			tlsConn := tls.Server(s.conn, s.srv.cfg.TLSConfig)
			if err := tlsConn.Handshake(); err != nil {
				return false, err
			}
			s.conn, s.isTLS = tlsConn, true
			continue
		case gssEncRequestCode:
			if _, err := s.conn.Write([]byte{'N'}); err != nil {
				return false, err
			}
			continue
		case cancelRequestCode:
			if len(body) >= 8 {
				s.srv.cancel(binary.BigEndian.Uint32(body[:4]), body[4:])
			}
			return false, nil
		}
		break
	}

	s.wd = &deadlineWriter{conn: s.conn, timeout: s.srv.cfg.WriteTimeout}
	s.be = pgproto3.NewBackend(s.conn, s.wd)
	// Until the client is authenticated, only a small password message is
	// expected; a large length must not make the server allocate memory.
	s.be.SetMaxBodyLen(maxStartupPacketLen)

	if code>>16 != 3 {
		return false, s.fatal(newFatal(codeFeatureNotSupported,
			"unsupported frontend protocol %d.%d: server supports 3.0", code>>16, code&0xFFFF))
	}
	params, err := parseStartupParams(body)
	if err != nil {
		return false, s.fatal(newFatal(codeProtocolViolation, "invalid startup packet layout: %v", err))
	}

	var unrecognized []string
	for _, kv := range params {
		if strings.HasPrefix(kv[0], "_pq_.") {
			unrecognized = append(unrecognized, kv[0])
			continue
		}
		if perr := s.applyStartupParam(kv[0], kv[1]); perr != nil {
			return false, s.fatal(perr)
		}
	}
	if code != protocolVersion30 || len(unrecognized) > 0 {
		s.be.Send(&pgproto3.NegotiateProtocolVersion{NewestMinorProtocol: 0, UnrecognizedOptions: unrecognized})
	}
	if s.user == "" {
		return false, s.fatal(newFatal(codeInvalidAuthorization, "no PostgreSQL user name specified in startup packet"))
	}
	if s.startupSearchPath != nil {
		s.dbUser = strings.ToUpper(s.user)
		if perr := s.setSearchPath(*s.startupSearchPath); perr != nil {
			return false, s.fatal(&pgError{Severity: severityFatal, Code: perr.Code, Message: perr.Message, Hint: perr.Hint, Fatal: true})
		}
	}
	if !s.srv.databaseAllowed(s.database, s.user) {
		return false, s.fatal(newFatal(codeInvalidCatalogName, "database %q does not exist", s.database))
	}
	if s.database == "" {
		s.database = s.user
	}
	if !s.isTLS && !s.srv.cfg.AllowInsecureRemote && !isLocalAddr(s.conn.RemoteAddr()) {
		perr := newFatal(codeInvalidAuthorization, "SSL connection is required for remote clients")
		perr.Hint = "Connect with sslmode=require."
		return false, s.fatal(perr)
	}
	if !s.srv.reserveSlot(s) {
		return false, s.fatal(newFatal(codeTooManyConnections, "sorry, too many clients already"))
	}

	// Authentication: cleartext password checked by Machbase login.
	s.be.Send(&pgproto3.AuthenticationCleartextPassword{})
	if err := s.be.Flush(); err != nil {
		return false, err
	}
	if err := s.be.SetAuthType(pgproto3.AuthTypeCleartextPassword); err != nil {
		return false, err
	}
	msg, err := s.be.Receive()
	if err != nil {
		return false, err
	}
	pw, isPw := msg.(*pgproto3.PasswordMessage)
	if !isPw {
		return false, s.fatal(newFatal(codeProtocolViolation, "expected password response, got message type %T", msg))
	}
	s.dbUser = strings.ToUpper(s.user)
	db, err := s.srv.cfg.Connector(context.Background(), s.dbUser, pw.Password)
	if err != nil {
		if isLoginFailure(err) {
			s.srv.log.Infof("authentication failed for user %q from %s", s.user, s.conn.RemoteAddr())
			return false, s.fatal(newFatal(codeInvalidPassword, "password authentication failed for user %q", s.user))
		}
		s.srv.log.Warnf("connect to Machbase failed for user %q: %v", s.user, err)
		return false, s.fatal(newFatal(codeConnectionFailure, "could not connect to Machbase: %v", err))
	}
	s.db = db
	if s.nativeSession() {
		for _, sql := range []string{"ALTER SESSION SET STANDARD_CONFORMING_STRINGS=ON", "ALTER SESSION SET DETAILED_ERRORS=ON"} {
			if perr := s.execEngineSilent(sql); perr != nil {
				return false, s.fatal(newFatal(perr.Code, "%s", perr.Message))
			}
		}
	}
	if perr := s.syncEngineZone(s.params.loc); perr != nil {
		return false, s.fatal(newFatal(perr.Code, "%s", perr.Message))
	}
	s.be.SetMaxBodyLen(s.srv.cfg.MaxMessageSize)

	pid, secret := newCancelKey()
	s.srv.mu.Lock()
	s.pid, s.secret = pid, secret
	if supportsNativeCancel(db) {
		s.cancelMode = cancelNative
	}
	pw.Password = ""
	s.srv.mu.Unlock()
	if s.cancelMode == cancelUnsupported && s.params.statementTimeout > 0 {
		return false, s.fatal(newFatal(codeFeatureNotSupported, "statement_timeout requires query cancellation"))
	}
	s.authed = true
	s.started = time.Now()
	s.srv.stats.sessions.Add(1)
	s.srv.stats.active.Add(1)
	s.be.Send(&pgproto3.AuthenticationOk{})
	if s.cancelMode == cancelUnsupported {
		s.sendNotice(codeFeatureNotSupported, "server does not support query cancellation or statement_timeout")
	}
	for _, name := range reportedParams {
		v, _ := s.paramValue(name)
		s.be.Send(&pgproto3.ParameterStatus{Name: name, Value: v})
	}
	s.be.Send(&pgproto3.BackendKeyData{ProcessID: s.pid, SecretKey: s.secret})
	s.be.Send(&pgproto3.ReadyForQuery{TxStatus: s.tx})
	if err := s.be.Flush(); err != nil {
		return false, err
	}
	s.srv.log.Debugf("session %d started user=%s app=%q from %s tls=%v",
		s.pid, s.user, s.params.applicationName, s.conn.RemoteAddr(), s.isTLS)
	return true, nil
}

func newCancelKey() (uint32, []byte) {
	var b [8]byte
	for {
		if _, err := rand.Read(b[:]); err != nil {
			panic(err)
		}
		pid := binary.BigEndian.Uint32(b[:4]) & 0x7FFFFFFF
		if pid != 0 {
			return pid, append([]byte(nil), b[4:]...)
		}
	}
}

func isLocalAddr(addr net.Addr) bool {
	switch a := addr.(type) {
	case *net.TCPAddr:
		return a.IP.IsLoopback()
	case *net.UnixAddr:
		return true
	case nil:
		return false
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		// e.g. net.Pipe
		return addr.Network() == "pipe"
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// parseStartupParams parses the null terminated key/value pairs.
func parseStartupParams(b []byte) ([][2]string, error) {
	var ret [][2]string
	for {
		i := indexZero(b)
		if i < 0 {
			return nil, errors.New("missing terminator")
		}
		key := string(b[:i])
		b = b[i+1:]
		if key == "" {
			if len(b) != 0 {
				return nil, errors.New("trailing data")
			}
			return ret, nil
		}
		i = indexZero(b)
		if i < 0 {
			return nil, fmt.Errorf("missing value for %q", key)
		}
		ret = append(ret, [2]string{key, string(b[:i])})
		b = b[i+1:]
	}
}

func indexZero(b []byte) int {
	for i, c := range b {
		if c == 0 {
			return i
		}
	}
	return -1
}

func (s *session) applyStartupParam(key, value string) *pgError {
	switch key {
	case "user":
		s.user = value
		return nil
	case "database":
		s.database = value
		return nil
	case "search_path":
		// Validated against the user name after all parameters are read.
		s.startupSearchPath = &value
		return nil
	case "replication":
		return newFatal(codeFeatureNotSupported, "replication connections are not supported")
	case "options":
		opts, err := parseOptions(value)
		if err != nil {
			return newFatal(codeProtocolViolation, "invalid options %q: %v", value, err)
		}
		for _, kv := range opts {
			if perr := s.applyStartupParam(kv[0], kv[1]); perr != nil {
				return perr
			}
		}
		return nil
	}
	switch strings.ToLower(key) {
	case "application_name", "client_encoding", "datestyle", "timezone", "intervalstyle",
		"extra_float_digits", "standard_conforming_strings",
		"statement_timeout", "lock_timeout", "idle_in_transaction_session_timeout":
		if _, err := s.params.setParam(key, value); err != nil {
			pe := toPgError(err)
			return &pgError{Severity: severityFatal, Code: pe.Code, Message: pe.Message, Fatal: true}
		}
		return nil
	}
	return newFatal(codeUndefinedObject, "unrecognized configuration parameter %q", key)
}

// parseOptions parses the "options" startup parameter: "-c name=value" or
// "--name=value" items separated by spaces; a backslash escapes the next byte.
func parseOptions(s string) ([][2]string, error) {
	var words []string
	var cur strings.Builder
	inWord := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s):
			i++
			cur.WriteByte(s[i])
			inWord = true
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	if inWord {
		words = append(words, cur.String())
	}
	var ret [][2]string
	for i := 0; i < len(words); i++ {
		var item string
		switch {
		case words[i] == "-c":
			if i+1 >= len(words) {
				return nil, errors.New("missing argument for -c")
			}
			i++
			item = words[i]
		case strings.HasPrefix(words[i], "-c"):
			item = words[i][2:]
		case strings.HasPrefix(words[i], "--"):
			item = words[i][2:]
		default:
			return nil, fmt.Errorf("unsupported option %q", words[i])
		}
		k, v, ok := strings.Cut(item, "=")
		if !ok {
			return nil, fmt.Errorf("missing value for %q", k)
		}
		ret = append(ret, [2]string{strings.ReplaceAll(k, "-", "_"), v})
	}
	return ret, nil
}

// fatal reports a FATAL error and returns it so that the session ends.
func (s *session) fatal(perr *pgError) error {
	s.logError(perr)
	s.be.Send(perr.response())
	if err := s.be.Flush(); err != nil {
		return err
	}
	return perr
}

func (s *session) logError(perr *pgError) {
	s.srv.stats.countError(perr)
	if s.srv.log.DebugEnabled() {
		s.srv.log.Debugf("session %d %s %s: %s", s.pid, perr.Severity, perr.Code, perr.Message)
	}
}

func (s *session) sendError(perr *pgError) {
	if perr.Code == codeQueryCanceled && s.timedOut.Load() {
		perr = &pgError{Severity: perr.Severity, Code: perr.Code,
			Message: "canceling statement due to statement timeout"}
	}
	s.logError(perr)
	s.be.Send(perr.response())
}

func (s *session) sendNotice(code, msg string) {
	if !s.params.noticeAllowed(severityWarning) {
		return
	}
	s.be.Send(&pgproto3.NoticeResponse{
		Severity:            severityWarning,
		SeverityUnlocalized: severityWarning,
		Code:                code,
		Message:             msg,
	})
}

func (s *session) readyForQuery() error {
	s.waitingQuery = true
	s.be.Send(&pgproto3.ReadyForQuery{TxStatus: s.tx})
	return s.be.Flush()
}

// serve runs the main message loop after a successful startup.
func (s *session) serve() error {
	skipUntilSync := false
	for {
		if s.armReadDeadline() {
			return s.fatal(newFatal(codeAdminShutdown, "terminating connection due to administrator command"))
		}
		msg, err := s.receiveFrontend()
		if err != nil {
			var tooLong *pgproto3.ExceededMaxBodyLenErr
			if errors.As(err, &tooLong) {
				return s.fatal(newFatal(codeProtocolViolation, "message is too large"))
			}
			if perr := s.readTimeoutError(err); perr != nil {
				s.wd.timeout = time.Second
				return s.fatal(perr)
			}
			return err
		}
		s.waitingQuery = false
		switch m := msg.(type) {
		case *pgproto3.Query:
			if err := s.handleQuery(m.String); err != nil {
				return err
			}
		case *pgproto3.Terminate:
			return nil
		case *pgproto3.Parse, *pgproto3.Bind, *pgproto3.Describe, *pgproto3.Execute, *pgproto3.Close:
			if skipUntilSync {
				continue
			}
			if perr := s.handleExtended(m); perr != nil {
				if perr.Fatal {
					return s.fatal(perr)
				}
				skipUntilSync = true
				s.sendError(perr)
				s.failTx()
			}
		case *pgproto3.Flush:
			if err := s.be.Flush(); err != nil {
				return err
			}
		case *pgproto3.Sync:
			skipUntilSync = false
			if s.tx == txIdle {
				// The implicit transaction ends: protocol portals are closed.
				s.closePortals(false, false)
			}
			if err := s.readyForQuery(); err != nil {
				return err
			}
		case *pgproto3.FunctionCall:
			s.sendError(newError(codeFeatureNotSupported, "function call protocol is not supported"))
			s.failTx()
			if err := s.readyForQuery(); err != nil {
				return err
			}
		case *pgproto3.CopyData, *pgproto3.CopyDone, *pgproto3.CopyFail:
			// Ignored outside of COPY, as PostgreSQL does.
		default:
			return s.fatal(newFatal(codeProtocolViolation, "unexpected message type %T", msg))
		}
	}
}

// failTx moves an open transaction block to the failed state.
func (s *session) failTx() {
	if s.tx == txActive {
		s.tx = txFailed
	}
}

func (s *session) handleQuery(sql string) error {
	// A simple query destroys the unnamed statement and portal.
	if st, ok := s.stmts[""]; ok {
		st.close()
		delete(s.stmts, "")
	}
	if p, ok := s.portals[""]; ok {
		p.close()
		delete(s.portals, "")
	}
	s.srv.stats.queries.Add(1)
	if s.srv.log.TraceEnabled() {
		s.srv.log.Tracef("session %d query: %s", s.pid, sql)
	}
	s.setRunning(true)
	defer s.setRunning(false)
	stmts := splitStatements(sql)
	switch {
	case len(stmts) == 0:
		s.be.Send(&pgproto3.EmptyQueryResponse{})
	case len(stmts) > 1 && s.allListenerAnswered(stmts):
		// Scripts that the listener answers without Machbase, such as the
		// connection reset of asyncpg pools or the connection setup of
		// pgAdmin, run one by one. Nothing reaches Machbase, so splitting
		// cannot differ from how Machbase would parse the script.
		for _, stmt := range stmts {
			if perr := s.execStatement(stmt); perr != nil {
				if perr.Fatal {
					return s.fatal(perr)
				}
				s.sendError(perr)
				s.failTx()
				break
			}
		}
	case len(stmts) > 1:
		perr := newError(codeFeatureNotSupported, "multiple statements in a single query are not supported")
		perr.Hint = "Send one statement per query."
		if isNpgsqlTypeLoading(stmts) {
			perr.Hint = "Npgsql: add \"Server Compatibility Mode=NoTypeLoading\" to the connection string."
		}
		s.sendError(perr)
		s.failTx()
	default:
		if perr := s.execStatement(stmts[0]); perr != nil {
			if perr.Fatal {
				return s.fatal(perr)
			}
			s.sendError(perr)
			s.failTx()
		}
	}
	if s.tx == txIdle {
		s.closePortals(false, false)
	}
	return s.readyForQuery()
}

// isNpgsqlTypeLoading reports whether stmts is the type loading batch that
// Npgsql sends when it bootstraps a data source.
func isNpgsqlTypeLoading(stmts []string) bool {
	return joinTokens(trimSemicolon(tokenize(stmts[0]))) == "select version ( )" &&
		strings.Contains(strings.ToLower(stmts[1]), "pg_type")
}

// allListenerAnswered reports whether every statement is answered by the
// listener itself: a control statement other than DECLARE (whose query may
// run on Machbase), or a recognized catalog query without parameters.
// Transaction control sends only fixed statements to Machbase. The empty
// answer of an unrecognized system catalog query does not count, so that a
// batch cannot hide unsupported queries.
func (s *session) allListenerAnswered(stmts []string) bool {
	for _, stmt := range stmts {
		toks := tokenize(strings.TrimSpace(stmt))
		ctl := s.parseControl(toks)
		switch ctl.kind {
		case ctlDeclare:
			return false
		case ctlNone:
			cat := matchCatalog(toks)
			if cat == nil || cat.fallback {
				return false
			}
			if ph, perr := rewritePlaceholders(stmt); perr != nil || ph.numParams > 0 {
				return false
			}
		}
	}
	return true
}

func (s *session) execStatement(stmt string) *pgError {
	stmt = strings.TrimSpace(stmt)
	toks := tokenize(stmt)
	ctl := s.parseControl(toks)
	if s.tx == txFailed && !isTxExit(ctl.kind) {
		return errFailedTx()
	}
	if ctl.kind != ctlNone {
		if ctl.err != nil {
			return ctl.err
		}
		res, tag, perr := s.execControl(ctl, stmt)
		if perr != nil {
			return perr
		}
		if res == nil {
			s.commandComplete(tag)
			return nil
		}
		defer res.Close()
		var formats []int16
		if lr, ok := res.(*limitResult); ok {
			formats = lr.p.formats
		}
		cols := res.Columns()
		s.be.Send(rowDescription(cols, formats))
		n, _, perr := s.sendRowsFrom(res, s.newRowWriter(cols, formats), 0)
		if perr != nil {
			return perr
		}
		s.commandComplete(resultTag(tag, n))
		return nil
	}
	if isCopyStatement(toks) {
		tag, perr := s.execCopy(stmt, toks)
		if perr != nil {
			return perr
		}
		s.commandComplete(tag)
		return nil
	}
	if cat := matchCatalog(toks); cat != nil {
		if ph, perr := rewritePlaceholders(stmt); perr == nil && ph.numParams == 0 {
			res, perr := cat.run(s, nil)
			if perr != nil {
				return perr
			}
			defer res.Close()
			return s.sendResult(res, nil)
		}
	}
	if isDDL(toks) {
		stmt = rewriteCreateTable(stmt, toks)
		return s.runDDLInTx(toks, func() *pgError { return s.execEngine(stmt, toks) })
	}
	return s.execEngine(stmt, toks)
}

func (s *session) commandComplete(tag string) {
	s.be.Send(&pgproto3.CommandComplete{CommandTag: []byte(tag)})
}

// execEngineSilent runs a statement on Machbase without sending a result.
func (s *session) execEngineSilent(sql string) *pgError {
	res, err := s.db.Exec(context.Background(), sql)
	if err != nil {
		return s.engineError(err)
	}
	res.Close()
	return nil
}

func (s *session) engineError(err error) *pgError {
	if !s.db.Alive() {
		s.srv.log.Warnf("session %d lost the Machbase connection: %v", s.pid, err)
		return newFatal(codeConnectionFailure, "connection to Machbase was lost: %v", err)
	}
	perr := toPgError(err)
	var de *DBError
	if errors.As(err, &de) && de.Code == 2860 {
		return newFatal(codeConnectionFailure, "%s", de.Message)
	}
	if s.tx != txIdle && errors.As(err, &de) && de.Code == machbaseNotSupportedInTxCode {
		// Machbase rejects DDL and similar statements inside its transaction.
		perr.Code = codeActiveSQLTransaction
		perr.Hint = "Run the statement outside a transaction block (autocommit)."
	}
	return perr
}

// execControl runs a statement answered by the listener. It returns either
// a row result (tag "" for "SELECT n", "FETCH" for "FETCH n" or a fixed tag)
// or the command tag of a statement without rows.
func (s *session) execControl(ctl control, sql string) (Result, string, *pgError) {
	switch ctl.kind {
	case ctlBegin:
		if s.tx != txIdle {
			s.sendNotice(codeActiveSQLTransaction, "there is already a transaction in progress")
			return nil, ctl.tag, nil
		}
		if perr := s.execEngineSilent("BEGIN"); perr != nil {
			return nil, "", perr
		}
		s.tx, s.savepoints, s.writes, s.ddlWrites = txActive, nil, 0, 0
	case ctlCommit, ctlRollback:
		if s.tx == txIdle {
			s.sendNotice(codeNoActiveSQLTransaction, "there is no transaction in progress")
			return nil, ctl.tag, nil
		}
		tag := ctl.tag
		stmt := "COMMIT"
		if ctl.kind == ctlRollback || s.tx == txFailed {
			stmt, tag = "ROLLBACK", "ROLLBACK"
		}
		perr := s.execEngineSilent(stmt)
		s.tx, s.savepoints, s.writes, s.ddlWrites = txIdle, nil, 0, 0
		// Cursors without HOLD end with the transaction.
		s.closePortals(false, true)
		if perr != nil {
			if stmt == "COMMIT" && !perr.Fatal {
				// Do not leave the engine inside a transaction.
				_ = s.execEngineSilent("ROLLBACK")
			}
			return nil, "", perr
		}
		return nil, tag, nil
	case ctlSavepoint:
		if s.tx == txIdle {
			return nil, "", newError(codeNoActiveSQLTransaction, "SAVEPOINT can only be used in transaction blocks")
		}
		// Keep PG identifier semantics (including shadowed and quoted names)
		// independent of the engine's identifier case and length rules.
		if s.nativeSession() {
			if e := s.execEngineSilent("SAVEPOINT pgwire_sp_" + strconv.Itoa(len(s.savepoints))); e != nil {
				return nil, "", e
			}
		}
		s.savepoints = append(s.savepoints, savepoint{name: ctl.name, writes: s.writes})
	case ctlRelease:
		if s.tx == txIdle {
			return nil, "", newError(codeNoActiveSQLTransaction, "RELEASE SAVEPOINT can only be used in transaction blocks")
		}
		i := s.findSavepoint(ctl.name)
		if i < 0 {
			return nil, "", newError(codeInvalidSavepointSpec, "savepoint %q does not exist", ctl.name)
		}
		if s.nativeSession() {
			if e := s.execEngineSilent("RELEASE SAVEPOINT pgwire_sp_" + strconv.Itoa(i)); e != nil {
				return nil, "", e
			}
		}
		s.savepoints = s.savepoints[:i]
	case ctlRollbackTo:
		if s.tx == txIdle {
			return nil, "", newError(codeNoActiveSQLTransaction, "ROLLBACK TO SAVEPOINT can only be used in transaction blocks")
		}
		i := s.findSavepoint(ctl.name)
		if i < 0 {
			return nil, "", newError(codeInvalidSavepointSpec, "savepoint %q does not exist", ctl.name)
		}
		if s.nativeSession() {
			if e := s.execEngineSilent("ROLLBACK TO SAVEPOINT pgwire_sp_" + strconv.Itoa(i)); e != nil {
				return nil, "", e
			}
			s.writes = s.savepoints[i].writes
		} else if s.writes > s.savepoints[i].writes {
			perr := newError(codeFeatureNotSupported,
				"ROLLBACK TO SAVEPOINT is not supported after statements that may modify data")
			perr.Hint = "Roll back the whole transaction."
			return nil, "", perr
		}
		s.savepoints = s.savepoints[:i+1]
		s.tx = txActive
	case ctlSet:
		if perr := s.setParam(ctl.name, ctl.value); perr != nil {
			return nil, "", perr
		}
	case ctlReset:
		if perr := s.resetParam(ctl.name); perr != nil {
			return nil, "", perr
		}
	case ctlShow:
		if strings.EqualFold(ctl.name, "all") {
			return nil, "", newError(codeFeatureNotSupported, "SHOW ALL is not supported")
		}
		v, ok := s.paramValue(ctl.name)
		if !ok {
			return nil, "", newError(codeUndefinedObject, "unrecognized configuration parameter %q", ctl.name)
		}
		return newStaticResult([]Column{textColumn(showColumnName(ctl.name))}, []any{v}), ctl.tag, nil
	case ctlSelectValue:
		if ctl.setConfig {
			if perr := s.setParam(ctl.name, ctl.value); perr != nil {
				return nil, "", perr
			}
			ctl.text, _ = s.paramValue(ctl.name)
		}
		s.runCancels(&ctl)
		cols, vals := ctl.selectValue()
		return newStaticResult(cols, vals), ctl.tag, nil
	case ctlDeallocate:
		if ctl.name == "" {
			s.closeStatements(false)
			break
		}
		st, ok := s.stmts[ctl.name]
		if !ok {
			return nil, "", newError(codeInvalidSQLStatementName, "prepared statement %q does not exist", ctl.name)
		}
		st.close()
		delete(s.stmts, ctl.name)
	case ctlDiscardAll:
		if s.tx != txIdle {
			return nil, "", newError(codeActiveSQLTransaction, "DISCARD ALL cannot run inside a transaction block")
		}
		if perr := s.resetParam("all"); perr != nil {
			return nil, "", perr
		}
		s.closePortals(true, false)
		s.closeStatements(true)
	case ctlDeclare:
		if ctl.pos <= 0 || ctl.pos >= len(sql) {
			return nil, "", newError(codeSyntaxError, "missing query in DECLARE")
		}
		var res Result
		if cat := matchCatalog(tokenize(sql[ctl.pos:])); cat != nil {
			r, perr := cat.run(s, nil)
			if perr != nil {
				return nil, "", perr
			}
			res = r
		} else {
			r, err := s.db.Exec(context.Background(), sql[ctl.pos:])
			if err != nil {
				return nil, "", s.engineError(err)
			}
			res = r
		}
		if perr := s.openCursor(ctl, res); perr != nil {
			return nil, "", perr
		}
	case ctlFetch, ctlMove:
		return s.fetchCursor(ctl)
	case ctlClose:
		if perr := s.closeCursor(ctl); perr != nil {
			return nil, "", perr
		}
	case ctlUnlisten:
	default:
		return nil, "", newError(codeInternalError, "unhandled control statement")
	}
	return nil, ctl.tag, nil
}

func (s *session) findSavepoint(name string) int {
	for i := len(s.savepoints) - 1; i >= 0; i-- {
		if s.savepoints[i].name == name {
			return i
		}
	}
	return -1
}

func (s *session) syncEngineZone(loc *time.Location) *pgError {
	if engine, ok := s.db.(interface {
		setEngineZone(context.Context, string) error
	}); ok {
		if err := engine.setEngineZone(context.Background(), loc.String()); err != nil {
			return s.engineError(err)
		}
	}
	return nil
}

// setParam applies "SET name = value" or "set_config(name, value, false)".
func (s *session) setParam(name, value string) *pgError {
	if strings.EqualFold(name, "search_path") {
		return s.setSearchPath(value)
	}
	if s.cancelMode == cancelUnsupported && strings.EqualFold(name, "statement_timeout") {
		if d, err := parsePgDuration(value); err == nil && d > 0 {
			return newError(codeFeatureNotSupported, "statement_timeout requires query cancellation")
		}
	}
	previous := s.params
	reported, err := s.params.setParam(name, value)
	if err != nil {
		return toPgError(err)
	}
	if reported == "TimeZone" {
		if perr := s.syncEngineZone(s.params.loc); perr != nil {
			s.params = previous
			return perr
		}
	}
	s.reportParam(reported)
	return nil
}

func (s *session) reportParam(name string) {
	if name == "" {
		return
	}
	v, ok := s.paramValue(name)
	if !ok {
		return
	}
	s.be.Send(&pgproto3.ParameterStatus{Name: canonicalParamName(name), Value: v})
}

func (s *session) resetParam(name string) *pgError {
	if strings.EqualFold(name, "all") || strings.EqualFold(name, "timezone") {
		if perr := s.syncEngineZone(time.UTC); perr != nil {
			return perr
		}
	}
	switch strings.ToLower(name) {
	case "all":
		s.params = defaultSessionParams()
		s.reportParam("application_name")
		s.reportParam("TimeZone")
		return nil
	case "application_name":
		s.params.applicationName = ""
	case "timezone":
		s.params.timeZone, s.params.loc = defaultTimeZone, time.UTC
	case "extra_float_digits":
		s.params.extraFloatDigits = "1"
	case "statement_timeout":
		s.params.statementTimeout = 0
	case "search_path":
		s.params.searchPath = ""
		return nil
	case "client_min_messages":
		s.params.clientMinMsgs = defaultClientMinMessages
		return nil
	case "client_encoding", "datestyle", "intervalstyle", "standard_conforming_strings",
		"lock_timeout", "idle_in_transaction_session_timeout", "bytea_output":
	default:
		return newError(codeFeatureNotSupported, "parameter %q is not supported", name)
	}
	s.reportParam(canonicalParamName(name))
	return nil
}

func (s *session) execEngine(sql string, toks []token) *pgError {
	if ir := parseInsertReturning(sql, toks); ir != nil && ir.literal() {
		return s.execInsertReturning(ir, toks)
	}
	res, err := s.execInput(sql, toks)
	if err != nil {
		if s.tx != txIdle && !isReadOnlyStatement(toks) {
			s.writes++
		}
		return s.engineError(err)
	}
	defer res.Close()
	if res.IsSelect() {
		return s.sendResult(res, nil)
	}
	s.commandComplete(s.completionTag(res, toks))
	return nil
}

// completionTag returns the tag of a statement without rows and counts it
// as a possible write in a transaction block.
func (s *session) completionTag(res Result, toks []token) string {
	if s.tx != txIdle {
		if isDDL(toks) && s.engineCommitsDDL() {
			s.writes, s.ddlWrites = 0, 0
			s.sendNotice(codeWarning, "Machbase commits pending changes before DDL. ROLLBACK cannot undo prior changes or this DDL.")
		} else {
			s.writes++
		}
	}
	n := res.RowsAffected()
	switch {
	case res.IsInsert():
		return "INSERT 0 " + strconv.FormatInt(n, 10)
	case res.IsUpdate():
		return "UPDATE " + strconv.FormatInt(n, 10)
	case res.IsDelete():
		return "DELETE " + strconv.FormatInt(n, 10)
	}
	return commandTag(toks)
}

func isReadOnlyStatement(toks []token) bool {
	if len(toks) == 0 || toks[0].Kind != tokWord {
		return false
	}
	switch toks[0].Value {
	case "select", "desc", "describe", "explain", "show":
		return true
	}
	return false
}

// commandTag builds the tag for statements other than SELECT and DML, e.g.
// "CREATE TABLE" for "create tag table ...".
func commandTag(toks []token) string {
	var words []string
	for _, t := range toks {
		if t.Kind != tokWord {
			break
		}
		words = append(words, t.Value)
	}
	if len(words) == 0 {
		return "OK"
	}
	tag := strings.ToUpper(words[0])
	switch words[0] {
	case "create", "drop", "alter", "truncate":
	loop:
		for _, w := range words[1:] {
			switch w {
			case "or", "replace", "tag", "log", "transaction", "volatile", "lookup", "unique", "bitmap", "keyword", "redblack", "lsm":
				continue
			}
			tag += " " + strings.ToUpper(w)
			break loop
		}
	}
	return tag
}

func (s *session) setRunning(v bool) {
	s.execMu.Lock()
	defer s.execMu.Unlock()
	s.running = v
	s.stmtSeq++
	if v {
		s.cancelRows.Store(false)
		s.activeSeq.Store(s.stmtSeq)
	} else {
		s.activeSeq.Store(0)
	}
	if s.stmtTimer != nil {
		s.stmtTimer.Stop()
		s.stmtTimer = nil
	}
	if v {
		s.timedOut.Store(false)
		if d := s.params.statementTimeout; d > 0 {
			seq := s.stmtSeq
			s.stmtTimer = time.AfterFunc(d, func() {
				s.execMu.Lock()
				defer s.execMu.Unlock()
				if seq != s.stmtSeq || !s.running {
					return
				}
				s.timedOut.Store(true)
				s.cancelLocked()
			})
		}
	}
}

// runCancels runs the pg_cancel_backend() calls of a value SELECT.
func (s *session) runCancels(ctl *control) {
	if ctl.cancel != nil {
		ctl.canceled = s.srv.cancelBackend(*ctl.cancel, s)
	}
	for i := range ctl.more {
		s.runCancels(&ctl.more[i])
	}
}

// Match the execution observed before scheduling the cancel goroutine.
func (s *session) cancelGeneration(seq uint64) {
	s.execMu.Lock()
	if seq == 0 || seq != s.stmtSeq {
		s.execMu.Unlock()
		return
	}
	defer s.execMu.Unlock()
	s.cancelLocked()
}

func (s *session) cancelLocked() {
	if !s.running {
		return
	}
	if s.copying.Load() {
		s.copyCanceled.Store(true)
		return
	}
	if s.cancelMode == cancelUnsupported {
		s.srv.log.Debugf("session %d: query cancellation unavailable", s.pid)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), cancelTimeout)
	defer cancel()
	s.cancelRows.Store(true)
	if err := s.db.(QueryCanceler).Cancel(ctx); err != nil {
		s.srv.log.Warnf("session %d: native cancel failed: %v", s.pid, err)
	}
}

// deadlineWriter sets a write deadline before each write to the client.
type deadlineWriter struct {
	conn    net.Conn
	timeout time.Duration
}

func (w *deadlineWriter) Write(p []byte) (int, error) {
	if w.timeout > 0 {
		w.conn.SetWriteDeadline(time.Now().Add(w.timeout))
	}
	return w.conn.Write(p)
}
