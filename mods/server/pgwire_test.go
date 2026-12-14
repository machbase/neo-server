package server

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestPgWireLegacyCancelConfig(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		args := []string{"neo", "serve"}
		if enabled {
			args = append(args, "--pg-wire-allow-legacy-cancel", "true")
		}
		_, config, err := loadServerConfiguration(args, "edge", false, serverBootOptions{pname: "neo-test"}, nil)
		require.NoError(t, err)
		require.Equal(t, enabled, config.PgWire.AllowLegacyCancel)
	}
}

func TestPgWireConfig(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		addrs   []string
		wantErr bool
	}{
		{name: "default", args: nil, addrs: []string{"tcp://127.0.0.1:5655"}},
		{name: "custom", args: []string{"--pg-wire-port", "25655", "--pg-wire-listen-host", "0.0.0.0"}, addrs: []string{"tcp://0.0.0.0:25655"}},
		{name: "host follows --host", args: []string{"--host", "0.0.0.0"}, addrs: []string{"tcp://0.0.0.0:5655"}},
		{name: "listen port", args: []string{"--pg-wire-listen-port", "25655"}, addrs: []string{"tcp://127.0.0.1:25655"}},
		{name: "disabled", args: []string{"--pg-wire-port", "-1"}, addrs: nil},
		{name: "invalid", args: []string{"--pg-wire-port", "0"}, addrs: []string{"tcp://127.0.0.1:0"}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"neo", "serve"}, tc.args...)
			_, config, err := loadServerConfiguration(args, "edge", false, serverBootOptions{pname: "neo-test"}, nil)
			require.NoError(t, err)
			require.Equal(t, tc.addrs, config.PgWire.listeners())
			require.Equal(t, len(tc.addrs) > 0, config.PgWire.enabled())
			if tc.wantErr {
				require.Error(t, config.PgWire.validate())
			} else {
				require.NoError(t, config.PgWire.validate())
			}
		})
	}
}

func TestPgWireListenerValidation(t *testing.T) {
	tests := []struct {
		listeners []string
		enabled   bool
		wantErr   bool
	}{
		{listeners: nil, enabled: false},
		{listeners: []string{"", " "}, enabled: false},
		{listeners: []string{"tcp://127.0.0.1:-1", "unix:///tmp/.s.PGSQL.5655"}, enabled: true},
		{listeners: []string{"tcp://127.0.0.1:5655", "tcp://[::1]:5655"}, enabled: true},
		{listeners: []string{"tcp://127.0.0.1:65536"}, enabled: true, wantErr: true},
		{listeners: []string{"tcp://127.0.0.1"}, enabled: true, wantErr: true},
		{listeners: []string{"unix://"}, enabled: true, wantErr: true},
		{listeners: []string{"http://127.0.0.1:5655"}, enabled: true, wantErr: true},
	}
	for _, tc := range tests {
		c := defaultPgWireConfig()
		c.Listeners = tc.listeners
		require.Equal(t, tc.enabled, c.enabled(), "%v", tc.listeners)
		if tc.wantErr {
			require.Error(t, c.validate(), "%v", tc.listeners)
		} else {
			require.NoError(t, c.validate(), "%v", tc.listeners)
		}
	}
}

func TestPgWireLimitConfig(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		maxConns int
		idle     time.Duration
		idleTx   time.Duration
		write    time.Duration
		wantErr  bool
	}{
		{name: "defaults", maxConns: 100, write: 5 * time.Minute},
		{name: "custom", args: []string{"--pg-wire-max-conns", "20", "--pg-wire-idle-timeout", "10m", "--pg-wire-idle-in-tx-timeout", "30s", "--pg-wire-write-timeout", "0"},
			maxConns: 20, idle: 10 * time.Minute, idleTx: 30 * time.Second},
		{name: "negative", args: []string{"--pg-wire-idle-in-tx-timeout", "-1s"}, maxConns: 100, idleTx: -time.Second, write: 5 * time.Minute, wantErr: true},
		{name: "negative write", args: []string{"--pg-wire-write-timeout", "-1s"}, maxConns: 100, write: -time.Second, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"neo", "serve"}, tc.args...)
			_, config, err := loadServerConfiguration(args, "edge", false, serverBootOptions{pname: "neo-test"}, nil)
			require.NoError(t, err)
			require.Equal(t, tc.maxConns, config.PgWire.MaxConns)
			require.Equal(t, tc.idle, config.PgWire.IdleTimeout)
			require.Equal(t, tc.idleTx, config.PgWire.IdleInTxTimeout)
			require.Equal(t, tc.write, config.PgWire.WriteTimeout)
			if tc.wantErr {
				require.Error(t, config.PgWire.validate())
			} else {
				require.NoError(t, config.PgWire.validate())
			}
		})
	}
}

func TestPgWireDefaultsWithoutConfigBlock(t *testing.T) {
	// Configuration files written by older versions have no PgWire block.
	conf := NewConfig()
	require.Equal(t, []string{"tcp://127.0.0.1:5655"}, conf.PgWire.listeners())
	require.NoError(t, conf.PgWire.validate())
}

func TestPgWireSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, err := pgconn.Connect(ctx, fmt.Sprintf("postgres://sys:wrong@%s/machbase?sslmode=disable", pgWireServerAddress))
	var pe *pgconn.PgError
	require.True(t, errors.As(err, &pe), "%v", err)
	require.Equal(t, "28P01", pe.Code)

	conn, err := pgconn.Connect(ctx, fmt.Sprintf("postgres://sys:manager@%s/machbase?sslmode=disable", pgWireServerAddress))
	require.NoError(t, err)
	defer conn.Close(context.Background())
	require.Equal(t, "17.12", conn.ParameterStatus("server_version"))

	rs, err := conn.Exec(ctx, "select 1 + 1 as two, 'abc' as s").ReadAll()
	require.NoError(t, err)
	require.Len(t, rs, 1)
	require.Equal(t, "SELECT 1", rs[0].CommandTag.String())
	require.Equal(t, "two", rs[0].FieldDescriptions[0].Name)
	require.Equal(t, "2", string(rs[0].Rows[0][0]))
	require.Equal(t, "abc", string(rs[0].Rows[0][1]))

	_, err = conn.Exec(ctx, "create log table pgwire_log (id integer, name varchar(20))").ReadAll()
	require.NoError(t, err)
	defer func() {
		conn.Exec(context.Background(), "drop table pgwire_log").ReadAll()
	}()
	rs, err = conn.Exec(ctx, "insert into pgwire_log values (1, 'a')").ReadAll()
	require.NoError(t, err)
	require.Equal(t, "INSERT 0 1", rs[0].CommandTag.String())

	_, err = conn.Exec(ctx, "BEGIN").ReadAll()
	require.NoError(t, err)
	require.Equal(t, byte('T'), conn.TxStatus())
	_, err = conn.Exec(ctx, "select * from no_such_table").ReadAll()
	require.Error(t, err)
	require.Equal(t, byte('E'), conn.TxStatus())
	_, err = conn.Exec(ctx, "ROLLBACK").ReadAll()
	require.NoError(t, err)
	require.Equal(t, byte('I'), conn.TxStatus())

	rs, err = conn.Exec(ctx, "select id, name from pgwire_log").ReadAll()
	require.NoError(t, err)
	require.Equal(t, "SELECT 1", rs[0].CommandTag.String())
	require.Equal(t, "1", string(rs[0].Rows[0][0]))
	require.Equal(t, "a", string(rs[0].Rows[0][1]))
}
