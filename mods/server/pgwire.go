package server

import (
	"crypto/tls"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/machbase/neo-server/v8/mods"
	"github.com/machbase/neo-server/v8/mods/pgwire"
	"github.com/machbase/neo-server/v8/mods/util"
)

const defaultPgWirePort = 5655

// PgWireConfig configures the PostgreSQL wire protocol listener.
type PgWireConfig struct {
	ListenHost string
	// Port is the TCP port to listen on; -1 disables the listener.
	Port int
	// MaxConns limits concurrent PG sessions; zero means the default.
	MaxConns int
	// AllowInsecureRemote allows cleartext passwords from non-loopback
	// clients without TLS.
	AllowInsecureRemote bool
	// Databases lists accepted database names in addition to the user name.
	Databases []string
	// IdleTimeout ends sessions idle outside a transaction; zero disables.
	IdleTimeout time.Duration
	// IdleInTxTimeout ends sessions idle inside a transaction; zero disables.
	IdleInTxTimeout time.Duration
}

func defaultPgWireConfig() PgWireConfig {
	return PgWireConfig{ListenHost: "127.0.0.1", Port: defaultPgWirePort}
}

func (c PgWireConfig) enabled() bool {
	return c.Port != -1
}

func (c PgWireConfig) validate() error {
	if c.Port == -1 {
		return nil
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("invalid --pg-wire-port %d, use 1-65535 or -1 to disable", c.Port)
	}
	if c.MaxConns < 0 {
		return fmt.Errorf("invalid PgWire MaxConns %d", c.MaxConns)
	}
	if c.IdleTimeout < 0 {
		return fmt.Errorf("PgWire IdleTimeout must not be negative")
	}
	if c.IdleInTxTimeout < 0 {
		return fmt.Errorf("PgWire IdleInTxTimeout must not be negative")
	}
	return nil
}

func (c PgWireConfig) address() string {
	return "tcp://" + net.JoinHostPort(c.ListenHost, strconv.Itoa(c.Port))
}

func (s *Server) startPgWireServer() error {
	if !s.PgWire.enabled() {
		s.log.Info("PgWire listener is disabled")
		return nil
	}
	machHost, machPort, err := s.getBestMachPort()
	if err != nil {
		return err
	}
	cert, err := tls.LoadX509KeyPair(s.ServerCertificatePath(), s.ServerPrivateKeyPath())
	if err != nil {
		return fmt.Errorf("load server certificate, %w", err)
	}
	srv, err := pgwire.New(pgwire.Config{
		Connector:           pgwire.MachnetConnector(machHost, machPort),
		TLSConfig:           &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
		AllowInsecureRemote: s.PgWire.AllowInsecureRemote,
		MaxConns:            s.PgWire.MaxConns,
		Databases:           s.PgWire.Databases,
		ProductVersion:      mods.VersionString(),
		IdleSessionTimeout:  s.PgWire.IdleTimeout,
		IdleInTxTimeout:     s.PgWire.IdleInTxTimeout,
	})
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(s.PgWire.ListenHost, strconv.Itoa(s.PgWire.Port)))
	if err != nil {
		return err
	}
	if err := srv.Start(ln); err != nil {
		ln.Close()
		return err
	}
	s.pgwired.Store(srv)
	util.AddShutdownHook(srv.Stop)
	return nil
}
