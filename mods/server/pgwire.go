package server

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/machbase/neo-server/v8/mods"
	"github.com/machbase/neo-server/v8/mods/pgwire"
	"github.com/machbase/neo-server/v8/mods/util"
)

const (
	defaultPgWireListener     = "tcp://127.0.0.1:5655"
	defaultPgWireWriteTimeout = 5 * time.Minute
)

// PgWireConfig configures the PostgreSQL wire protocol listener.
type PgWireConfig struct {
	// Listeners are "tcp://host:port" or "unix:///path" addresses, like the
	// other services. A tcp address with port -1 is ignored, so that
	// --pg-wire-port -1 disables the listener; no address disables it too.
	Listeners []string
	// MaxConns limits concurrent PG sessions; zero means the default.
	MaxConns int
	// AllowInsecureRemote allows cleartext passwords from non-loopback
	// clients without TLS.
	AllowInsecureRemote bool
	// AllowLegacyCancel permits retaining credentials only for older engines.
	AllowLegacyCancel bool
	// Databases lists accepted database names in addition to the user name.
	Databases []string
	// IdleTimeout ends sessions idle outside a transaction; zero disables.
	IdleTimeout time.Duration
	// IdleInTxTimeout ends sessions idle inside a transaction; zero disables.
	IdleInTxTimeout time.Duration
	// WriteTimeout ends sessions whose client stops reading results; zero
	// disables.
	WriteTimeout time.Duration
}

func defaultPgWireConfig() PgWireConfig {
	return PgWireConfig{Listeners: []string{defaultPgWireListener}, WriteTimeout: defaultPgWireWriteTimeout}
}

// listeners returns the configured addresses without the disabled ones.
func (c PgWireConfig) listeners() []string {
	var ret []string
	for _, addr := range c.Listeners {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			continue
		}
		if strings.HasPrefix(addr, "tcp://") {
			if _, port, err := net.SplitHostPort(strings.TrimPrefix(addr, "tcp://")); err == nil && port == "-1" {
				continue
			}
		}
		ret = append(ret, addr)
	}
	return ret
}

func (c PgWireConfig) enabled() bool {
	return len(c.listeners()) > 0
}

func (c PgWireConfig) validate() error {
	for _, addr := range c.listeners() {
		if err := validatePgWireListener(addr); err != nil {
			return err
		}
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
	if c.WriteTimeout < 0 {
		return fmt.Errorf("PgWire WriteTimeout must not be negative")
	}
	return nil
}

func validatePgWireListener(addr string) error {
	switch {
	case strings.HasPrefix(addr, "unix://"):
		if strings.TrimPrefix(addr, "unix://") == "" {
			return fmt.Errorf("invalid PgWire listener %q, socket path is empty", addr)
		}
		return nil
	case strings.HasPrefix(addr, "tcp://"):
		u, err := url.Parse(addr)
		if err != nil {
			return fmt.Errorf("invalid PgWire listener %q, %w", addr, err)
		}
		_, portStr, err := net.SplitHostPort(u.Host)
		if err != nil {
			return fmt.Errorf("invalid PgWire listener %q, %w", addr, err)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return fmt.Errorf("invalid PgWire listener %q, use port 1-65535 or -1 to disable", addr)
		}
		return nil
	default:
		return fmt.Errorf("invalid PgWire listener %q, use tcp:// or unix://", addr)
	}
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
		AllowLegacyCancel:   s.PgWire.AllowLegacyCancel,
		MaxConns:            s.PgWire.MaxConns,
		Databases:           s.PgWire.Databases,
		ProductVersion:      mods.VersionString(),
		IdleSessionTimeout:  s.PgWire.IdleTimeout,
		IdleInTxTimeout:     s.PgWire.IdleInTxTimeout,
		WriteTimeout:        s.PgWire.WriteTimeout,
	})
	if err != nil {
		return err
	}
	for _, addr := range s.PgWire.listeners() {
		ln, err := util.MakeListener(addr)
		if err != nil {
			srv.Stop()
			return err
		}
		if err := srv.Start(ln); err != nil {
			ln.Close()
			srv.Stop()
			return err
		}
	}
	s.pgwired.Store(srv)
	util.AddShutdownHook(srv.Stop)
	return nil
}
