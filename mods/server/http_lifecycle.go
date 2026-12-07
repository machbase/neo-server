package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"

	"github.com/machbase/neo-server/v8/mods/logging"
)

type httpShutdownContextKey struct{}

type httpConnections struct {
	mu       sync.Mutex
	closing  bool
	hijacked map[*trackedHTTPConn]struct{}
	active   int
	idle     chan struct{}
	ctx      context.Context
	cancel   context.CancelFunc
	log      logging.Log
}

func newHTTPConnections(log logging.Log) *httpConnections {
	ctx, cancel := context.WithCancel(context.Background())
	return &httpConnections{
		hijacked: make(map[*trackedHTTPConn]struct{}),
		idle:     make(chan struct{}),
		ctx:      ctx,
		cancel:   cancel,
		log:      log,
	}
}

func (c *httpConnections) handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		if c.closing {
			c.mu.Unlock()
			http.Error(w, "server is shutting down", http.StatusServiceUnavailable)
			return
		}
		c.active++
		c.mu.Unlock()
		defer func() {
			c.mu.Lock()
			c.active--
			if c.closing && c.active == 0 {
				close(c.idle)
			}
			c.mu.Unlock()
		}()
		next.ServeHTTP(w, r)
	})
}

func (c *httpConnections) connState(conn net.Conn, state http.ConnState) {
	if state != http.StateHijacked {
		return
	}
	tracked := conn.(*trackedHTTPConn)
	c.mu.Lock()
	if tracked.closed {
		c.mu.Unlock()
		return
	}
	if c.closing {
		c.mu.Unlock()
		c.closeConn(tracked)
		return
	}
	c.hijacked[tracked] = struct{}{}
	c.mu.Unlock()
}

func (c *httpConnections) closeConn(conn *trackedHTTPConn) {
	if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		c.log.Warnf("HTTP upgraded connection close: %s", err)
	}
}

func (c *httpConnections) stop() <-chan struct{} {
	c.mu.Lock()
	c.closing = true
	if c.active == 0 {
		close(c.idle)
	}
	conns := make([]*trackedHTTPConn, 0, len(c.hijacked))
	for conn := range c.hijacked {
		conns = append(conns, conn)
	}
	c.mu.Unlock()
	c.cancel()

	done := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		for _, conn := range conns {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c.closeConn(conn)
			}()
		}
		wg.Wait()
		close(done)
	}()
	return done
}

type trackedHTTPListener struct {
	net.Listener
	connections *httpConnections
}

func (l *trackedHTTPListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &trackedHTTPConn{Conn: conn, connections: l.connections}, nil
}

type trackedHTTPConn struct {
	net.Conn
	connections *httpConnections
	closeOnce   sync.Once
	closeErr    error
	closed      bool
}

func (c *trackedHTTPConn) Close() error {
	c.closeOnce.Do(func() {
		c.connections.mu.Lock()
		c.closed = true
		delete(c.connections.hijacked, c)
		c.connections.mu.Unlock()
		c.closeErr = c.Conn.Close()
	})
	return c.closeErr
}

func (c *trackedHTTPConn) CloseWrite() error {
	if conn, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return conn.CloseWrite()
	}
	return errors.New("HTTP connection does not support closing its write side")
}
