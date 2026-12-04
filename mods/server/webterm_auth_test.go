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
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/machbase/neo-server/v8/spi"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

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
		user.db, err = sql.Open("machbase", spi.DefaultDSN(map[string]string{"user": user.name, "password": password}, "auth_key_pem", "auth_key_file"))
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
	require.Error(t, err)
	privateError := err.Error()

	t.Run("proxy_database_connection", func(t *testing.T) {
		db, err := sql.Open("machbase", spi.DefaultDSN(map[string]string{"user": "sys as " + users[0].name}))
		require.NoError(t, err)
		defer db.Close()
		var value int
		require.NoError(t, db.QueryRowContext(t.Context(), "SELECT VALUE FROM WEB_TERM_AUTH_TEST").Scan(&value))
		require.Equal(t, users[0].value, value)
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
		name, user, password, query string
		value                       int
		private                     bool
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
				if err := ws.WriteMessage(websocket.BinaryMessage, []byte("exit\n")); err == nil {
					require.NoError(t, ws.SetReadDeadline(time.Now().Add(3*time.Second)))
					for {
						if _, _, err := ws.ReadMessage(); err != nil {
							if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
								t.Errorf("terminal did not close: %v", err)
							}
							break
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
				require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte("sql "+query+";\n")))
				return readUntil(func(output string) bool {
					return strings.Contains(output, "a row selected.") || strings.Contains(output, "MACHCLI-ERR-")
				})
			}
			output := runSQL(tc.query)
			require.NotContains(t, output, "MACHCLI-ERR-")
			require.Regexp(t, regexp.MustCompile(fmt.Sprintf(`│\s+1\s+│\s+%d\s+│`, tc.value)), output)
			if tc.private {
				output = runSQL("SELECT VALUE FROM " + users[1].name + ".WEB_TERM_PRIVATE")
				require.Contains(t, output, privateError)
				require.NotContains(t, output, "a row selected.")
			}
			if tc.name == "sys" {
				require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte("connect "+users[0].name+"/wrong;\n")))
				readUntil(func(output string) bool { return strings.Contains(output, "Error: failed to connect:") })
				output = runSQL(tc.query)
				require.Contains(t, output, "a row selected.")
				require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte("connect "+users[0].name+"/"+password+";\n")))
				readUntil(func(output string) bool { return strings.Contains(output, users[0].name+" machbase-neo") })
				output = runSQL("SELECT VALUE FROM WEB_TERM_AUTH_TEST")
				require.Regexp(t, regexp.MustCompile(`│\s+1\s+│\s+46\s+│`), output)
				require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte("connect sys/manager;\n")))
				readUntil(func(output string) bool { return strings.Contains(output, "sys machbase-neo") })
				output = runSQL(tc.query)
				require.Contains(t, output, "a row selected.")
			}
		})
	}

	t.Run("script_switch_after_server_key_login", func(t *testing.T) {
		dir := t.TempDir()
		script := strings.Join([]string{
			"connect " + users[0].name + "/" + password + ";",
			"select value from WEB_TERM_AUTH_TEST;",
			"connect sys/manager;",
			"select value from " + users[1].name + ".WEB_TERM_AUTH_TEST;",
		}, "\n")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "switch.sql"), []byte(script), 0600))
		token := spi.IssueToken()
		require.NotEmpty(t, token)
		args := append([]string{}, shellArgs...)
		args = append(args, "--password", "$otp$"+token, "--identity-file", "@"+httpServer.authServer.ServerPrivateKeyPath(),
			"-v", "/auth-test="+dir, "run", "/auth-test/switch.sql")
		output, err := exec.Command(args[0], args[1:]...).CombinedOutput()
		require.NoError(t, err, string(output))
		require.NotContains(t, string(output), "Error:")
		require.Contains(t, string(output), "│      1 │    46 │")
		require.Contains(t, string(output), "│      1 │    73 │")
	})
	t.Run("ssh_api_token_owner", func(t *testing.T) {
		owner := contextWithModelUser(context.Background(), users[0].name)
		token, err := httpServer.authServer.generateApiToken(owner, "web-term-auth-test", 0)
		require.NoError(t, err)
		command := &SSHTestCommand{user: "neo-mcp", password: token.Token, cmd: "sql SELECT VALUE FROM WEB_TERM_AUTH_TEST"}
		output, err := command.Exec(t)
		require.NoError(t, err, string(output))
		require.Contains(t, removeTerminalControlCharacters(string(output)), "│      1 │    46 │")
		client, err := ssh.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", shellPort), &ssh.ClientConfig{
			User: users[1].name, Auth: []ssh.AuthMethod{ssh.Password(token.Token)},
			HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 5 * time.Second,
		})
		if client != nil {
			client.Close()
		}
		require.Error(t, err)
	})
	t.Run("ssh_proxy_password", func(t *testing.T) {
		session := &SSHTestSession{user: "sys as " + users[0].name, password: "manager"}
		require.NoError(t, session.Connect())
		t.Cleanup(func() { require.NoError(t, session.Close()) })
		require.NoError(t, session.Run(t, "sql SELECT VALUE FROM WEB_TERM_AUTH_TEST;", []string{
			"│      1 │    46 │", "a row selected.",
		}, 5*time.Second))
	})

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
			require.NoError(t, session.Run(t, "sql SELECT VALUE FROM WEB_TERM_AUTH_TEST;", []string{
				"│      1 │    46 │", "a row selected.",
			}, 5*time.Second))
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
