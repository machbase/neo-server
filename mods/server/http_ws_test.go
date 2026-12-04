package server

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"database/sql"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/machbase/neo-server/v8/mods/eventbus"
	"github.com/machbase/neo-server/v8/mods/logging"
	"github.com/machbase/neo-server/v8/spi"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func newTestWebsocketPair(t *testing.T) (*websocket.Conn, *websocket.Conn) {
	t.Helper()

	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	serverConnCh := make(chan *websocket.Conn, 1)
	errCh := make(chan error, 1)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			errCh <- err
			return
		}
		serverConnCh <- conn
	}))
	t.Cleanup(ts.Close)

	clientConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http"), nil)
	require.NoError(t, err)

	var serverConn *websocket.Conn
	select {
	case err := <-errCh:
		require.NoError(t, err)
	case serverConn = <-serverConnCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for websocket upgrade")
	}

	t.Cleanup(func() {
		clientConn.Close()
		if serverConn != nil {
			serverConn.Close()
		}
	})

	return clientConn, serverConn
}

func newTestWebConsole(conn *websocket.Conn) *WebConsole {
	return &WebConsole{
		log:           logging.GetLog("test-web-console"),
		topic:         "console:test:ws",
		conn:          conn,
		messages:      []*eventbus.Event{},
		lastFlushTime: time.Now(),
		flushPeriod:   time.Hour,
	}
}

func TestWsReadWriterRead(t *testing.T) {
	t.Run("continues across frame boundaries", func(t *testing.T) {
		clientConn, serverConn := newTestWebsocketPair(t)
		reader := &WsReadWriter{Conn: clientConn}

		require.NoError(t, serverConn.WriteMessage(websocket.BinaryMessage, []byte("hello")))
		require.NoError(t, serverConn.WriteMessage(websocket.BinaryMessage, []byte("world")))
		require.NoError(t, clientConn.SetReadDeadline(time.Now().Add(time.Second)))

		buf := make([]byte, 3)
		n, err := reader.Read(buf)
		require.NoError(t, err)
		require.Equal(t, "hel", string(buf[:n]))

		buf = make([]byte, 2)
		n, err = reader.Read(buf)
		require.NoError(t, err)
		require.Equal(t, "lo", string(buf[:n]))

		buf = make([]byte, 5)
		n, err = reader.Read(buf)
		require.NoError(t, err)
		require.Equal(t, "world", string(buf[:n]))
	})

	t.Run("propagates next reader errors after frame eof", func(t *testing.T) {
		clientConn, serverConn := newTestWebsocketPair(t)
		reader := &WsReadWriter{Conn: clientConn}

		require.NoError(t, serverConn.WriteMessage(websocket.BinaryMessage, []byte("hello")))
		require.NoError(t, clientConn.SetReadDeadline(time.Now().Add(time.Second)))

		buf := make([]byte, 3)
		n, err := reader.Read(buf)
		require.NoError(t, err)
		require.Equal(t, 3, n)
		require.Equal(t, "hel", string(buf[:n]))

		buf = make([]byte, 2)
		n, err = reader.Read(buf)
		require.NoError(t, err)
		require.Equal(t, 2, n)
		require.Equal(t, "lo", string(buf[:n]))

		require.NoError(t, serverConn.Close())

		buf = make([]byte, 8)
		n, err = reader.Read(buf)
		require.Zero(t, n)
		require.Error(t, err)
	})
}

func TestWsReadWriterWrite(t *testing.T) {
	t.Run("writes binary frames", func(t *testing.T) {
		clientConn, serverConn := newTestWebsocketPair(t)
		writer := &WsReadWriter{Conn: clientConn}

		require.NoError(t, serverConn.SetReadDeadline(time.Now().Add(time.Second)))
		n, err := writer.Write([]byte("payload"))
		require.NoError(t, err)
		require.Equal(t, len("payload"), n)

		msgType, payload, err := serverConn.ReadMessage()
		require.NoError(t, err)
		require.Equal(t, websocket.BinaryMessage, msgType)
		require.Equal(t, []byte("payload"), payload)
	})

	t.Run("returns write errors", func(t *testing.T) {
		clientConn, _ := newTestWebsocketPair(t)
		writer := &WsReadWriter{Conn: clientConn}

		require.NoError(t, clientConn.Close())
		n, err := writer.Write([]byte("payload"))
		require.Zero(t, n)
		require.Error(t, err)
	})
}

func TestWebConsoleSend(t *testing.T) {
	t.Run("coalesces repeated log messages", func(t *testing.T) {
		clientConn, serverConn := newTestWebsocketPair(t)
		cons := newTestWebConsole(clientConn)

		cons.Send(eventbus.NewLog("INFO", "same message"))
		cons.Send(eventbus.NewLog("INFO", "same message"))

		require.Len(t, cons.messages, 1)
		require.Equal(t, 2, cons.messages[0].Log.Repeat)

		cons.lastFlushTime = time.Now().Add(-2 * time.Hour)
		require.NoError(t, serverConn.SetReadDeadline(time.Now().Add(time.Second)))
		cons.Send(nil)

		evt := &eventbus.Event{}
		require.NoError(t, serverConn.ReadJSON(evt))
		require.Equal(t, eventbus.EVT_LOG, evt.Type)
		require.Equal(t, "same message", evt.Log.Message)
		require.Equal(t, 2, evt.Log.Repeat)
		require.Empty(t, cons.messages)
	})

	t.Run("non log events force pending logs to flush", func(t *testing.T) {
		clientConn, serverConn := newTestWebsocketPair(t)
		cons := newTestWebConsole(clientConn)

		cons.Send(eventbus.NewLog("INFO", "pending log"))
		require.NoError(t, serverConn.SetReadDeadline(time.Now().Add(time.Second)))
		cons.Send(&eventbus.Event{Type: eventbus.EVT_OPEN_FILE, OpenFile: &eventbus.OpenFile{Path: "/tmp/result.txt"}})

		first := &eventbus.Event{}
		second := &eventbus.Event{}
		require.NoError(t, serverConn.ReadJSON(first))
		require.NoError(t, serverConn.ReadJSON(second))
		require.Equal(t, eventbus.EVT_LOG, first.Type)
		require.Equal(t, "pending log", first.Log.Message)
		require.Equal(t, eventbus.EVT_OPEN_FILE, second.Type)
		require.Equal(t, "/tmp/result.txt", second.OpenFile.Path)
	})

	t.Run("write failure closes the console", func(t *testing.T) {
		clientConn, _ := newTestWebsocketPair(t)
		cons := newTestWebConsole(clientConn)
		cons.flushPeriod = 0
		cons.lastFlushTime = time.Now().Add(-time.Second)

		require.NoError(t, clientConn.Close())
		cons.Send(eventbus.NewLog("INFO", "will fail"))

		require.True(t, cons.closed.Load())
	})
}

func TestWebTermCoverage_NewSetWindowSizeClose(t *testing.T) {
	hostPort := fmt.Sprintf("127.0.0.1:%d", shellPort)

	term, err := NewWebTerm(hostPort, "", "sys")
	require.NoError(t, err)
	require.NotNil(t, term)

	err = term.SetWindowSize(32, 96)
	require.NoError(t, err)
	require.Equal(t, 32, term.Rows)
	require.Equal(t, 96, term.Cols)

	term.Close()
}

func TestWebTermCoverage_NewWebTermErrorPath(t *testing.T) {
	_, err := NewWebTerm("127.0.0.1:1", "", "sys")
	require.Error(t, err)
	require.Contains(t, err.Error(), "NewTerm dial")
}

func TestWebTermSQLWithNonSysUser(t *testing.T) {
	const password = "web_term_auth_password"
	sysConn, err := spi.Connect(t.Context(), "sys")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sysConn.Close()) })
	users := []struct {
		name  string
		value int
		db    *sql.DB
	}{
		{name: "web_term_auth_a", value: 46},
		{name: "web_term_auth_b", value: 73},
	}
	for i := range users {
		user := &users[i]
		_, err := sysConn.ExecContext(t.Context(), "CREATE USER "+user.name+" IDENTIFIED BY '"+password+"'")
		require.NoError(t, err)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := sysConn.ExecContext(ctx, "DROP USER "+user.name)
			require.NoError(t, err)
		})
		dsn := spi.DefaultDSN(map[string]string{"user": user.name, "password": password}, "auth_key_pem", "auth_key_file")
		user.db, err = sql.Open("machbase", dsn)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, user.db.Close()) })
		_, err = user.db.ExecContext(t.Context(), "CREATE TABLE WEB_TERM_AUTH_TEST (VALUE INTEGER)")
		require.NoError(t, err)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := user.db.ExecContext(ctx, "DROP TABLE WEB_TERM_AUTH_TEST")
			require.NoError(t, err)
		})
		_, err = user.db.ExecContext(t.Context(), "INSERT INTO WEB_TERM_AUTH_TEST VALUES (?)", user.value)
		require.NoError(t, err)
	}
	_, err = users[1].db.ExecContext(t.Context(), "CREATE TABLE WEB_TERM_PRIVATE (VALUE INTEGER)")
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := users[1].db.ExecContext(ctx, "DROP TABLE WEB_TERM_PRIVATE")
		require.NoError(t, err)
	})
	_, err = users[1].db.ExecContext(t.Context(), "INSERT INTO WEB_TERM_PRIVATE VALUES (99)")
	require.NoError(t, err)
	var privateValue int
	err = users[0].db.QueryRowContext(t.Context(), "SELECT VALUE FROM "+users[1].name+".WEB_TERM_PRIVATE").Scan(&privateValue)
	require.Error(t, err, "the password-authenticated user must not access the other user's private table")
	privateError := err.Error()

	t.Run("proxy_database_connection", func(t *testing.T) {
		proxyDB, err := sql.Open("machbase", spi.DefaultDSN(map[string]string{"user": "sys as " + users[0].name}))
		require.NoError(t, err)
		defer proxyDB.Close()
		var value int
		err = proxyDB.QueryRowContext(t.Context(), "SELECT VALUE FROM WEB_TERM_AUTH_TEST").Scan(&value)
		require.NoError(t, err)
		require.Equal(t, 46, value)
	})

	webTermURL := func(id, token string) string {
		values := url.Values{"token": {token}, "shell": {"SHELL"}}
		return "ws" + strings.TrimPrefix(httpServerAddress, "http") +
			"/web/api/term/" + id + "/data?" + values.Encode()
	}
	t.Run("invalid_credentials", func(t *testing.T) {
		body := bytes.NewBufferString(fmt.Sprintf(`{"loginName":"%s","password":"wrong"}`, users[0].name))
		rsp, err := http.Post(httpServerAddress+"/web/api/login", "application/json", body)
		require.NoError(t, err)
		defer rsp.Body.Close()
		require.Equal(t, http.StatusNotFound, rsp.StatusCode)
	})
	t.Run("invalid_token", func(t *testing.T) {
		ws, rsp, err := websocket.DefaultDialer.Dial(webTermURL("invalid-token", "invalid"), nil)
		require.Error(t, err)
		require.Nil(t, ws)
		require.NotNil(t, rsp)
		defer rsp.Body.Close()
		require.Equal(t, http.StatusUnauthorized, rsp.StatusCode)
	})

	for _, tc := range []struct {
		name     string
		user     string
		password string
		query    string
		value    int
		private  bool
	}{
		{"sys", "sys", "manager", "SELECT 12 + 34 AS VALUE", 46, false},
		{"user_a", users[0].name, password, "SELECT VALUE FROM WEB_TERM_AUTH_TEST", users[0].value, true},
		{"user_b", users[1].name, password, "SELECT VALUE FROM WEB_TERM_AUTH_TEST", users[1].value, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token, _, err := jwtLogin(tc.user, tc.password)
			require.NoError(t, err)
			require.NotEmpty(t, token)

			ws, _, err := websocket.DefaultDialer.Dial(webTermURL("web-term-auth-"+tc.name, token), nil)
			require.NoError(t, err)
			defer func() {
				if err := ws.WriteMessage(websocket.BinaryMessage, []byte("exit\nexit\n")); err == nil {
					if err := ws.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
						t.Errorf("set terminal cleanup deadline: %v", err)
					} else {
						for {
							if _, _, err := ws.ReadMessage(); err != nil {
								if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
									t.Errorf("terminal did not close: %v", err)
								}
								break
							}
						}
					}
				} else if !t.Failed() {
					t.Errorf("close terminal: %v", err)
				}
				ws.Close()
			}()
			require.NoError(t, ws.SetReadDeadline(time.Now().Add(20*time.Second)))

			readUntil := func(done func(string) bool) string {
				t.Helper()
				var output strings.Builder
				for {
					_, message, err := ws.ReadMessage()
					require.NoError(t, err, "terminal output: %s", output.String())
					output.Write(message)
					text := removeTerminalControlCharacters(output.String())
					if done(text) {
						return text
					}
				}
			}
			readUntil(func(output string) bool { return strings.Contains(output, "machbase-neo") })
			runSQL := func(query string) string {
				t.Helper()
				require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte("sql "+query+"\n")))
				return readUntil(func(output string) bool {
					return strings.Contains(output, "a row selected.") ||
						strings.Contains(output, privateError) ||
						strings.Contains(output, "Failed to verify auth signature.")
				})
			}
			output := runSQL(tc.query)
			require.NotContains(t, output, "MACHCLI-ERR-")
			require.Contains(t, output, "a row selected.")
			require.Regexp(t, regexp.MustCompile(fmt.Sprintf(`│\s+1\s+│\s+%d\s+│`, tc.value)), output)
			if tc.name == "sys" {
				require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte("connect "+users[0].name+"/wrong\n")))
				output = readUntil(func(output string) bool { return strings.Contains(output, "disconnected from neo-shell") })
				require.Contains(t, output, "Login failed: user or password is incorrect")
				output = runSQL("SELECT 12 + 34 AS VALUE")
				require.Contains(t, output, "a row selected.")
				require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte("connect "+users[0].name+"/"+password+"\n")))
				readUntil(func(output string) bool { return strings.Contains(output, users[0].name+" machbase-neo") })
				output = runSQL("SELECT VALUE FROM WEB_TERM_AUTH_TEST")
				require.Contains(t, output, "a row selected.")
				require.Regexp(t, regexp.MustCompile(`│\s+1\s+│\s+46\s+│`), output)
				require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte("exit\n")))
				readUntil(func(output string) bool { return strings.Contains(output, "disconnected from neo-shell") })
				output = runSQL("SELECT 12 + 34 AS VALUE")
				require.Contains(t, output, "a row selected.")
				require.Regexp(t, regexp.MustCompile(`│\s+1\s+│\s+46\s+│`), output)
			}
			if tc.private {
				output = runSQL("SELECT VALUE FROM " + users[1].name + ".WEB_TERM_PRIVATE")
				require.Contains(t, output, privateError)
				require.NotContains(t, output, "a row selected.")
			}
		})
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	pubPEM, err := ConvertSshPublicKeyToPem(signer.PublicKey())
	require.NoError(t, err)
	_, err = sysConn.ExecContext(t.Context(), fmt.Sprintf(
		"ALTER USER %s ADD AUTH KEY (KEY = '%s', VALID_BEFORE = '2100-01-01', COMMENT = 'web term test')",
		users[0].name, pubPEM))
	require.NoError(t, err)
	t.Run("user_key_with_otp", func(t *testing.T) {
		privateDER, err := x509.MarshalECPrivateKey(key)
		require.NoError(t, err)
		keyPath := filepath.Join(t.TempDir(), "user-key.pem")
		require.NoError(t, os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{
			Type: "EC PRIVATE KEY", Bytes: privateDER,
		}), 0600))
		token := spi.IssueToken()
		require.NotEmpty(t, token)
		cmd := exec.Command(shellArgs[0], "shell", "--server", httpServerAddress,
			"--user", users[0].name, "--password", "$otp$"+token, "--identity-file", "@"+keyPath,
			"sql", "SELECT VALUE FROM WEB_TERM_AUTH_TEST")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, string(output))
		require.Contains(t, string(output), "│      1 │    46 │")
	})
	for _, tc := range []struct {
		name   string
		signer ssh.Signer
	}{
		{"ssh_password", nil},
		{"ssh_public_key", signer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := &SSHTestSession{user: users[0].name, password: password, privateKey: tc.signer}
			require.NoError(t, session.Connect())
			t.Cleanup(func() { require.NoError(t, session.Close()) })
			err := session.Run(t, "sql SELECT VALUE FROM WEB_TERM_AUTH_TEST", []string{
				"│      1 │    46 │", "a row selected.",
			}, 5*time.Second)
			require.NoError(t, err)
		})
		t.Run(tc.name+"_command", func(t *testing.T) {
			command := &SSHTestCommand{
				user: users[0].name, password: password, privateKey: tc.signer,
				cmd: "sql SELECT VALUE FROM WEB_TERM_AUTH_TEST",
			}
			output, err := command.Exec(t)
			require.NoError(t, err, string(output))
			require.Contains(t, removeTerminalControlCharacters(string(output)), "│      1 │    46 │")
		})
	}
}
