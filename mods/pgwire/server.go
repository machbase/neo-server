package pgwire

import (
	"crypto/tls"
	"errors"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/machbase/neo-server/v8/mods/logging"
)

const (
	defaultMaxConns       = 100
	defaultStartupTimeout = 30 * time.Second
	defaultMaxMessageSize = 64 * 1024 * 1024
	defaultShutdownGrace  = 5 * time.Second
)

// Config configures the PostgreSQL wire protocol listener.
type Config struct {
	// Connector opens a Machbase connection for an authenticated session.
	Connector Connector
	// TLSConfig enables SSLRequest negotiation when it is not nil.
	TLSConfig *tls.Config
	// AllowInsecureRemote allows cleartext passwords over non-TLS
	// connections from non-loopback peers.
	AllowInsecureRemote bool
	// AllowLegacyCancel permits retaining credentials only for older engines.
	AllowLegacyCancel bool
	// MaxConns limits concurrent sessions; zero means the default.
	MaxConns int
	// Databases lists the accepted database names in addition to an empty
	// name and the user name. Nil means the default list.
	Databases []string
	// ProductVersion is shown in version().
	ProductVersion string
	// StartupTimeout bounds the time from accept to ReadyForQuery.
	StartupTimeout time.Duration
	// MaxMessageSize bounds a single frontend message.
	MaxMessageSize int
	// IdleSessionTimeout terminates a session that waits for a query
	// outside a transaction block longer than this; zero disables it.
	IdleSessionTimeout time.Duration
	// IdleInTxTimeout terminates a session that waits for a query inside an
	// open transaction block longer than this; zero disables it.
	IdleInTxTimeout time.Duration
	// ShutdownGrace is how long Stop lets running statements finish before
	// it closes the remaining connections.
	ShutdownGrace time.Duration
	// WriteTimeout bounds a single write to the client, so that a client
	// that stops reading results cannot hold its session forever; zero
	// disables it.
	WriteTimeout time.Duration
}

var defaultDatabases = []string{"machbase", "machbasedb"}

// Server accepts PostgreSQL clients and serves them with Machbase sessions.
type Server struct {
	cfg Config
	log logging.Log

	mu       sync.Mutex
	lns      []net.Listener
	sessions map[*session]struct{}
	closed   bool
	wg       sync.WaitGroup

	stats stats
}

// New creates a Server.
func New(cfg Config) (*Server, error) {
	if cfg.Connector == nil {
		return nil, errors.New("pgwire: connector is required")
	}
	if cfg.MaxConns <= 0 {
		cfg.MaxConns = defaultMaxConns
	}
	if cfg.StartupTimeout <= 0 {
		cfg.StartupTimeout = defaultStartupTimeout
	}
	if cfg.MaxMessageSize <= 0 {
		cfg.MaxMessageSize = defaultMaxMessageSize
	}
	if cfg.Databases == nil {
		cfg.Databases = defaultDatabases
	}
	if cfg.IdleSessionTimeout < 0 || cfg.IdleInTxTimeout < 0 {
		return nil, errors.New("pgwire: idle timeouts must not be negative")
	}
	if cfg.ShutdownGrace <= 0 {
		cfg.ShutdownGrace = defaultShutdownGrace
	}
	return &Server{
		cfg:      cfg,
		log:      logging.GetLog("pgwire"),
		sessions: map[*session]struct{}{},
	}, nil
}

// Start serves ln in the background until Stop is called. It may be called
// once per listener to serve several addresses.
func (s *Server) Start(ln net.Listener) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("pgwire: server is closed")
	}
	s.lns = append(s.lns, ln)
	s.wg.Add(1)
	go s.acceptLoop(ln)
	s.log.Infof("PgWire listener started on %s", ln.Addr().String())
	return nil
}

// Addr returns the address of the first listener, or nil before Start.
func (s *Server) Addr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.lns) == 0 {
		return nil
	}
	return s.lns[0].Addr()
}

// stopCancelWait bounds how long Stop waits for sessions after it has
// canceled their statements at the end of ShutdownGrace.
var stopCancelWait = cancelTimeout

// Stop closes the listener and ends all sessions. Idle sessions receive
// FATAL 57P01 at once; a running statement may finish within ShutdownGrace,
// after which it is canceled and the remaining connections are closed.
func (s *Server) Stop() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	for _, ln := range s.lns {
		ln.Close()
	}
	for sess := range s.sessions {
		sess.requestStop()
	}
	s.mu.Unlock()

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(s.cfg.ShutdownGrace):
		// Statements still running are canceled like a CancelRequest, so
		// that Stop does not wait for long queries.
		s.mu.Lock()
		n := len(s.sessions)
		for sess := range s.sessions {
			sess.shutdown()
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				if sess.activeSeq.Load() != 0 {
					sess.cancelAndAbort()
				}
			}()
		}
		s.mu.Unlock()
		s.log.Infof("PgWire listener closing %d session(s) after the shutdown grace period", n)
		// A statement blocked in Machbase is not released by closing the
		// client socket; do not let it hold up the server shutdown.
		select {
		case <-done:
		case <-time.After(stopCancelWait):
			s.log.Warnf("PgWire listener stopped with session(s) still running in Machbase")
			return
		}
	}
	s.log.Info("PgWire listener stopped")
}

func (s *Server) acceptLoop(ln net.Listener) {
	defer s.wg.Done()
	var delay time.Duration
	for {
		conn, err := ln.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed || errors.Is(err, net.ErrClosed) {
				return
			}
			// Back off on temporary errors such as EMFILE.
			if delay == 0 {
				delay = 5 * time.Millisecond
			} else if delay *= 2; delay > time.Second {
				delay = time.Second
			}
			s.log.Warnf("accept failed: %v", err)
			time.Sleep(delay)
			continue
		}
		delay = 0
		sess := newSession(s, conn)
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			conn.Close()
			return
		}
		s.sessions[sess] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go func() {
			defer s.wg.Done()
			sess.run()
			s.mu.Lock()
			delete(s.sessions, sess)
			s.mu.Unlock()
		}()
	}
}

// reserveSlot marks sess as an active (authenticating) session and reports
// whether the connection limit allows it.
func (s *Server) reserveSlot(sess *session) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for o := range s.sessions {
		if o.counted {
			n++
		}
	}
	if n >= s.cfg.MaxConns {
		return false
	}
	sess.counted = true
	return true
}

// cancel handles a CancelRequest. The key is matched in constant time
// against registered sessions; the statement that the matching session is
// running is canceled in the background.
func (s *Server) cancel(pid uint32, secret []byte) {
	s.mu.Lock()
	var target *session
	for sess := range s.sessions {
		if sess.matchCancelKey(pid, secret) {
			target = sess
			break
		}
	}
	if target == nil || s.closed {
		s.mu.Unlock()
		return
	}
	seq := target.activeSeq.Load()
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		target.cancelGeneration(seq)
	}()
}

// cancelBackend handles pg_cancel_backend(pid) of the session from: the
// statement of the session pid is canceled when it belongs to the same user,
// or from is SYS. It reports whether the session was found and allowed.
func (s *Server) cancelBackend(pid uint32, from *session) bool {
	s.mu.Lock()
	var target *session
	for sess := range s.sessions {
		if sess.pid != 0 && sess.pid == pid {
			target = sess
			break
		}
	}
	if target == nil || s.closed || target.cancelMode == cancelUnsupported || target.dbUser == "" ||
		target.dbUser != from.dbUser && from.dbUser != "SYS" {
		s.mu.Unlock()
		return false
	}
	seq := target.activeSeq.Load()
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		target.cancelGeneration(seq)
	}()
	return true
}

// databaseAllowed reports whether a startup database name is accepted.
func (s *Server) databaseAllowed(database, user string) bool {
	if database == "" || strings.EqualFold(database, user) {
		return true
	}
	for _, d := range s.cfg.Databases {
		if strings.EqualFold(d, database) {
			return true
		}
	}
	return false
}
