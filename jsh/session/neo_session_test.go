package session

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dop251/goja"
	"github.com/machbase/neo-server/v8/mods/model"
)

func TestNormalizeShellArgs(t *testing.T) {
	testCases := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "empty args",
			args: nil,
			want: nil,
		},
		{
			name: "non sql command unchanged",
			args: []string{"show", "tables"},
			want: []string{"show", "tables"},
		},
		{
			name: "select prepends sql",
			args: []string{"SELECT", "*", "FROM", "example"},
			want: []string{"sql", "SELECT", "*", "FROM", "example"},
		},
		{
			name: "exec prepends sql case insensitive",
			args: []string{"exec", "table_flush(example)"},
			want: []string{"sql", "exec", "table_flush(example)"},
		},
		{
			name: "single arg sql statement prepends sql",
			args: []string{"SELECT time, value FROM example WHERE name='my-car'"},
			want: []string{"sql", "SELECT time, value FROM example WHERE name='my-car'"},
		},
		{
			name: "cte prepends sql",
			args: []string{"WITH recent AS (SELECT * FROM example)", "SELECT", "*", "FROM", "recent"},
			want: []string{"sql", "WITH recent AS (SELECT * FROM example)", "SELECT", "*", "FROM", "recent"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeShellArgs(tc.args)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("normalizeShellArgs() = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestConfigureHandlesUnixServicePorts(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/web/api/login", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"accessToken":  "access-token",
			"refreshToken": "refresh-token",
		})
	})
	mux.HandleFunc("/web/api/rpc", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"result": []map[string]string{
				{"Service": "mach", "Address": "unix:///tmp/mach.sock"},
				{"Service": "mach", "Address": "tcp://127.0.0.1:5656"},
				{"Service": "servicectl", "Address": "tcp://127.0.0.1:9999"},
				{"Service": "servicectl", "Address": "unix:///tmp/servicectl.sock"},
			},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	serverAddr := strings.TrimPrefix(srv.URL, "http://")
	cfg := Config{
		Server:   serverAddr,
		User:     "sys",
		Password: "manager",
		env:      map[string]any{},
	}
	if err := Configure(cfg); err != nil {
		t.Fatalf("Configure() error = %v", err)
	}

	if got := defaultSession.env["SERVICE_CONTROLLER"]; got != "unix:///tmp/servicectl.sock" {
		t.Fatalf("SERVICE_CONTROLLER = %v", got)
	}
	if got := GetMachCliConfig(); got.Host != "127.0.0.1" || got.Port != 5656 {
		t.Fatalf("GetMachCliConfig() = %+v", got)
	}
}

func TestConfigureFailsWithoutTcpMachPort(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/web/api/login", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"accessToken":  "access-token",
			"refreshToken": "refresh-token",
		})
	})
	mux.HandleFunc("/web/api/rpc", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"result": []map[string]string{
				{"Service": "mach", "Address": "unix:///tmp/mach.sock"},
			},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	err := Configure(Config{
		Server:   strings.TrimPrefix(srv.URL, "http://"),
		User:     "sys",
		Password: "manager",
	})
	if err == nil {
		t.Fatal("Configure() error = nil")
	}
	if !strings.Contains(err.Error(), "tcp://") {
		t.Fatalf("Configure() error = %v", err)
	}
}

func TestConfigureInitializesEnvAndFallsBackToTcpServiceController(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/web/api/login", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"accessToken":  "access-token",
			"refreshToken": "refresh-token",
		})
	})
	mux.HandleFunc("/web/api/rpc", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"result": []map[string]string{
				{"Service": "mach", "Address": "tcp://127.0.0.1:5656"},
				{"Service": "servicectl", "Address": "tcp://127.0.0.1:9999"},
			},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	err := Configure(Config{
		Server:   strings.TrimPrefix(srv.URL, "http://"),
		User:     "sys",
		Password: "manager",
	})
	if err != nil {
		t.Fatalf("Configure() error = %v", err)
	}

	if defaultSession.env == nil {
		t.Fatal("defaultSession.env = nil")
	}
	if got := defaultSession.env["SERVICE_CONTROLLER"]; got != "tcp://127.0.0.1:9999" {
		t.Fatalf("SERVICE_CONTROLLER = %v", got)
	}
}

func TestConfigureLoginFails404(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/web/api/login", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	err := Configure(Config{
		Server:   strings.TrimPrefix(srv.URL, "http://"),
		User:     "sys",
		Password: "wrong",
		env:      map[string]any{},
	})
	if err != ErrUserOrPasswordIncorrect {
		t.Fatalf("Configure() error = %v, want ErrUserOrPasswordIncorrect", err)
	}
}

func TestConfigureLoginFailsNon404(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/web/api/login", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	err := Configure(Config{
		Server:   strings.TrimPrefix(srv.URL, "http://"),
		User:     "sys",
		Password: "manager",
		env:      map[string]any{},
	})
	if err == nil {
		t.Fatal("Configure() error = nil, want error")
	}
}

func TestSwitchUserUpdatesDefaultSession(t *testing.T) {
	prev := defaultSession
	t.Cleanup(func() {
		defaultSession = prev
	})

	var gotLoginName string
	var gotPassword string
	mux := http.NewServeMux()
	mux.HandleFunc("/web/api/login", func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode login payload: %v", err)
		}
		gotLoginName = payload["loginName"]
		gotPassword = payload["password"]
		_ = json.NewEncoder(w).Encode(map[string]string{
			"accessToken":  "new-access-token",
			"refreshToken": "new-refresh-token",
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	defaultSession = Config{
		Server:         strings.TrimPrefix(srv.URL, "http://"),
		User:           "sys",
		Password:       "$otp$test",
		IdentityFile:   "@/server-key",
		serverIdentity: true,
		accessToken:    "old-access-token",
		refreshToken:   "old-refresh-token",
	}

	if err := SwitchUser("demo", "secret"); err != nil {
		t.Fatalf("SwitchUser() error = %v", err)
	}
	if gotLoginName != "demo" {
		t.Fatalf("loginName = %q, want demo", gotLoginName)
	}
	if gotPassword != "secret" {
		t.Fatalf("password = %q, want secret", gotPassword)
	}
	if defaultSession.User != "demo" {
		t.Fatalf("defaultSession.User = %q, want demo", defaultSession.User)
	}
	if defaultSession.Password != "secret" {
		t.Fatalf("defaultSession.Password = %q, want secret", defaultSession.Password)
	}
	if got := GetMachCliConfig(); got.User != "demo" || got.Password != "secret" || got.IdentityFile != "" || defaultSession.serverIdentity {
		t.Fatalf("credentials retained after switching user: %+v", got)
	}
	if defaultSession.accessToken != "new-access-token" {
		t.Fatalf("defaultSession.accessToken = %q, want new-access-token", defaultSession.accessToken)
	}
	if defaultSession.refreshToken != "new-refresh-token" {
		t.Fatalf("defaultSession.refreshToken = %q, want new-refresh-token", defaultSession.refreshToken)
	}
}

func TestGetMachCliConfigServerKeyProxy(t *testing.T) {
	prev := defaultSession
	t.Cleanup(func() { defaultSession = prev })
	for _, tc := range []struct {
		name, user, password, identity string
		serverIdentity                 bool
		wantUser, wantPassword         string
	}{
		{"sys server key", "sys", "$otp$token", "@/server-key", true, "sys", ""},
		{"user server key", "demo", "$otp$token", "@/server-key", true, "sys as demo", ""},
		{"existing proxy", "sys as demo", "$otp$token", "@/server-key", true, "sys as demo", ""},
		{"sys as sys", "sys as sys", "$otp$token", "@/server-key", true, "sys as sys", ""},
		{"user key with otp", "demo", "$otp$token", "@/user-key", false, "demo", ""},
		{"password", "demo", "password", "", false, "demo", "password"},
		{"explicit identity", "demo", "password", "@/user-key", false, "demo", "password"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defaultSession = Config{User: tc.user, Password: tc.password, IdentityFile: tc.identity, serverIdentity: tc.serverIdentity}
			got := GetMachCliConfig()
			if got.User != tc.wantUser || got.Password != tc.wantPassword || got.IdentityFile != tc.identity {
				t.Fatalf("GetMachCliConfig() = %+v, want user %q, password %q, identity %q", got, tc.wantUser, tc.wantPassword, tc.identity)
			}
		})
	}
}

func TestSaveSessionRestoresAuthentication(t *testing.T) {
	prev := defaultSession
	t.Cleanup(func() { defaultSession = prev })
	defaultSession = Config{User: "demo", Password: "$otp$token", IdentityFile: "@/server-key", serverIdentity: true, Database: "TESTDB", accessToken: "original"}
	restore := SaveSession()
	defaultSession = Config{User: "other"}
	restore()
	if got := GetMachCliConfig(); got.User != "sys as demo" || got.IdentityFile != "@/server-key" || got.Database != "TESTDB" || defaultSession.accessToken != "original" {
		t.Fatalf("session not restored: %+v", got)
	}
}

// TestUserScopeContextReflectsSwitchUser guards ContextWithUserScopeFunc
// (machbase/neo#1468): a context built once via UserScopeContext must reflect
// a later SwitchUser call (the `connect`/`login` shell command) instead of
// staying pinned to the identity that was active when the context was created.
func TestUserScopeContextReflectsSwitchUser(t *testing.T) {
	prev := defaultSession
	t.Cleanup(func() {
		defaultSession = prev
	})

	mux := http.NewServeMux()
	mux.HandleFunc("/web/api/login", func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		_ = json.NewEncoder(w).Encode(map[string]string{
			"accessToken":  "new-access-token",
			"refreshToken": "new-refresh-token",
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	defaultSession = Config{
		Server:   strings.TrimPrefix(srv.URL, "http://"),
		User:     "sys",
		Password: "manager",
	}

	ctx := UserScopeContext(context.Background())

	scope, ok := model.UserScopeFromContext(ctx)
	if !ok || scope.User != "sys" {
		t.Fatalf("UserScopeFromContext before SwitchUser = %+v, ok=%v, want sys/true", scope, ok)
	}

	if err := SwitchUser("demo", "secret"); err != nil {
		t.Fatalf("SwitchUser() error = %v", err)
	}

	scope, ok = model.UserScopeFromContext(ctx)
	if !ok || scope.User != "demo" {
		t.Fatalf("UserScopeFromContext after SwitchUser = %+v, ok=%v, want demo/true (same ctx must not be stale)", scope, ok)
	}
}

func TestLoginWithHttpUnixSocket(t *testing.T) {
	socketPath := t.TempDir() + "/login.sock"
	l, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}

	var gotLoginName string
	var gotPassword string
	mux := http.NewServeMux()
	mux.HandleFunc("/web/api/login", func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode login payload: %v", err)
		}
		gotLoginName = payload["loginName"]
		gotPassword = payload["password"]
		_ = json.NewEncoder(w).Encode(map[string]string{
			"accessToken":  "unix-access-token",
			"refreshToken": "unix-refresh-token",
		})
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(l) //nolint:errcheck
	defer srv.Close()

	result, err := loginWithHttp("unix://"+socketPath, "demo", "secret")
	if err != nil {
		t.Fatalf("loginWithHttp() error = %v", err)
	}
	if gotLoginName != "demo" {
		t.Fatalf("loginName = %q, want demo", gotLoginName)
	}
	if gotPassword != "secret" {
		t.Fatalf("password = %q, want secret", gotPassword)
	}
	if result.accessToken != "unix-access-token" {
		t.Fatalf("accessToken = %q, want unix-access-token", result.accessToken)
	}
	if result.refreshToken != "unix-refresh-token" {
		t.Fatalf("refreshToken = %q, want unix-refresh-token", result.refreshToken)
	}
	if result.httpProto != "http" {
		t.Fatalf("httpProto = %q, want http", result.httpProto)
	}
	if result.httpHost != "unix" {
		t.Fatalf("httpHost = %q, want unix", result.httpHost)
	}
	if result.httpPort != 0 {
		t.Fatalf("httpPort = %d, want 0", result.httpPort)
	}
	if filepath.Clean(result.httpUnix) != filepath.Clean(socketPath) {
		t.Fatalf("httpUnix = %q, want %q", result.httpUnix, socketPath)
	}
}

func TestSwitchUserRequiresConfiguredSession(t *testing.T) {
	prev := defaultSession
	t.Cleanup(func() {
		defaultSession = prev
	})

	defaultSession = Config{}

	err := SwitchUser("demo", "secret")
	if err == nil {
		t.Fatal("SwitchUser() error = nil, want session does not exist")
	}
	if err.Error() != "session does not exist" {
		t.Fatalf("SwitchUser() error = %v, want session does not exist", err)
	}
}

func TestSwitchUserLoginFailurePreservesSession(t *testing.T) {
	prev := defaultSession
	t.Cleanup(func() {
		defaultSession = prev
	})

	mux := http.NewServeMux()
	mux.HandleFunc("/web/api/login", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	defaultSession = Config{
		Server:         strings.TrimPrefix(srv.URL, "http://"),
		User:           "sys",
		Password:       "$otp$test",
		IdentityFile:   "@/server-key",
		serverIdentity: true,
		accessToken:    "old-access-token",
		refreshToken:   "old-refresh-token",
	}

	if err := SwitchUser("demo", "secret"); err == nil {
		t.Fatal("SwitchUser() error = nil, want login failure")
	}
	if defaultSession.User != "sys" || defaultSession.Password != "$otp$test" || defaultSession.IdentityFile != "@/server-key" || !defaultSession.serverIdentity || defaultSession.accessToken != "old-access-token" || defaultSession.refreshToken != "old-refresh-token" {
		t.Fatalf("session changed after failed login: %+v", defaultSession)
	}
}

func TestConfigureRpcFails(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/web/api/login", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"accessToken":  "tok",
			"refreshToken": "rtok",
		})
	})
	mux.HandleFunc("/web/api/rpc", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	err := Configure(Config{
		Server:   strings.TrimPrefix(srv.URL, "http://"),
		User:     "sys",
		Password: "manager",
		env:      map[string]any{},
	})
	if err == nil {
		t.Fatal("Configure() error = nil, want error")
	}
}

func TestBuildHttpURL(t *testing.T) {
	tests := []struct {
		proto string
		host  string
		port  int
		path  string
		want  string
	}{
		{"http", "localhost", 5654, "/api/v1", "http://localhost:5654/api/v1"},
		{"https", "example.com", 0, "/api/v1", "https://example.com/api/v1"},
		{"http", "unix", 0, "/api/v1", "http://unix/api/v1"},
	}
	for _, tt := range tests {
		got := buildHttpURL(tt.proto, tt.host, tt.port, tt.path)
		if got != tt.want {
			t.Errorf("buildHttpURL(%q, %q, %d, %q) = %q, want %q", tt.proto, tt.host, tt.port, tt.path, got, tt.want)
		}
	}
}

func TestResolveUnixSocketPath(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantAbs bool // just check the result is absolute and not panicking
	}{
		{"unix:// absolute", "unix:///tmp/test.sock", true},
		{"absolute path", "/tmp/test.sock", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveUnixSocketPath(tt.input)
			if err != nil {
				t.Fatalf("resolveUnixSocketPath(%q) error = %v", tt.input, err)
			}
			if tt.wantAbs && !filepath.IsAbs(got) {
				t.Errorf("resolveUnixSocketPath(%q) = %q, want absolute path", tt.input, got)
			}
		})
	}
}

func TestResolveUnixSocketPathRelative(t *testing.T) {
	// unix://./relative.sock and ../relative.sock should produce absolute paths
	tests := []string{
		"unix://./relative.sock",
		"unix://../relative.sock",
		"./relative.sock",
		"../relative.sock",
	}
	for _, input := range tests {
		got, err := resolveUnixSocketPath(input)
		if err != nil {
			t.Errorf("resolveUnixSocketPath(%q) error = %v", input, err)
			continue
		}
		if !filepath.IsAbs(got) {
			t.Errorf("resolveUnixSocketPath(%q) = %q, want absolute path", input, got)
		}
	}
}

func TestIsLoopback(t *testing.T) {
	tests := []struct {
		host string
		want bool
	}{
		{"localhost", true},
		{"localhost.localdomain", true},
		{"127.0.0.1", true},
		{"::1", true},
		{"192.168.1.1", false},
		{"example.com", false},
		{"10.0.0.1", false},
	}
	for _, tt := range tests {
		got := isLoopback(tt.host)
		if got != tt.want {
			t.Errorf("isLoopback(%q) = %v, want %v", tt.host, got, tt.want)
		}
	}
}

func TestGetHttpConfigAndTokens(t *testing.T) {
	// Set up a known defaultSession state
	defaultSession = Config{
		httpProto:    "http",
		httpHost:     "myhost",
		httpPort:     1234,
		User:         "admin",
		Password:     "secret",
		accessToken:  "at",
		refreshToken: "rt",
		machHost:     "machhost",
		machPort:     5656,
	}

	cfg := GetHttpConfig()
	if cfg.Protocol != "http:" || cfg.Host != "myhost" || cfg.Port != 1234 || cfg.User != "admin" || cfg.Password != "secret" {
		t.Fatalf("GetHttpConfig() = %+v", cfg)
	}

	SetHttpToken("new-at", "new-rt")
	if got := GetHttpAccessToken(); got != "new-at" {
		t.Fatalf("GetHttpAccessToken() = %q, want %q", got, "new-at")
	}
	if got := GetHttpRefreshToken(); got != "new-rt" {
		t.Fatalf("GetHttpRefreshToken() = %q, want %q", got, "new-rt")
	}

	mach := GetMachCliConfig()
	if mach.Host != "machhost" || mach.Port != 5656 || mach.User != "admin" || mach.Password != "secret" {
		t.Fatalf("GetMachCliConfig() = %+v", mach)
	}
}

func TestGetMachCliConfigUsesIdentityFileForOtpPassword(t *testing.T) {
	prev := defaultSession
	t.Cleanup(func() {
		defaultSession = prev
	})
	defaultSession = Config{
		Password:     "$otp$123456",
		IdentityFile: "/tmp/id_rsa",
	}

	got := GetMachCliConfig()
	if got.Password != "" {
		t.Fatalf("GetMachCliConfig().Password = %q, want empty for OTP with identity file", got.Password)
	}
	if got.IdentityFile != "/tmp/id_rsa" {
		t.Fatalf("GetMachCliConfig().IdentityFile = %q, want /tmp/id_rsa", got.IdentityFile)
	}
}

func TestConfigureRpcJsonDecodeError(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/web/api/login", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"accessToken":  "tok",
			"refreshToken": "rtok",
		})
	})
	mux.HandleFunc("/web/api/rpc", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("not-json")) //nolint:errcheck
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	err := Configure(Config{
		Server:   strings.TrimPrefix(srv.URL, "http://"),
		User:     "sys",
		Password: "manager",
		env:      map[string]any{},
	})
	if err == nil {
		t.Fatal("Configure() error = nil, want JSON decode error")
	}
}

func TestConfigureInvalidServer(t *testing.T) {
	err := Configure(Config{
		Server:   "not-a-valid-host:port",
		User:     "sys",
		Password: "manager",
		env:      map[string]any{},
	})
	if err == nil {
		t.Fatal("Configure() error = nil, want error for invalid server address")
	}
}

func TestConfigureLoginJsonDecodeError(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/web/api/login", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("not-json")) //nolint:errcheck
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	err := Configure(Config{
		Server:   strings.TrimPrefix(srv.URL, "http://"),
		User:     "sys",
		Password: "manager",
		env:      map[string]any{},
	})
	if err == nil {
		t.Fatal("Configure() error = nil, want JSON decode error")
	}
}

func TestConfigureSortsCandidatesPreferringHttpHost(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/web/api/login", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"accessToken":  "tok",
			"refreshToken": "rtok",
		})
	})
	mux.HandleFunc("/web/api/rpc", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"result": []map[string]string{
				{"Service": "mach", "Address": "tcp://192.168.1.10:5656"},
				{"Service": "mach", "Address": "tcp://127.0.0.1:5657"},
			},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfg := Config{
		Server:   strings.TrimPrefix(srv.URL, "http://"),
		User:     "sys",
		Password: "manager",
		env:      map[string]any{},
	}
	if err := Configure(cfg); err != nil {
		t.Fatalf("Configure() error = %v", err)
	}
	// loopback should be preferred over non-loopback
	if defaultSession.machHost != "127.0.0.1" {
		t.Fatalf("machHost = %q, want 127.0.0.1", defaultSession.machHost)
	}
}

func TestConfigureWithUnixSocket(t *testing.T) {
	socketPath := t.TempDir() + "/test.sock"
	l, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/web/api/login", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"accessToken":  "unix-at",
			"refreshToken": "unix-rt",
		})
	})
	mux.HandleFunc("/web/api/rpc", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"result": []map[string]string{
				{"Service": "mach", "Address": "tcp://127.0.0.1:5656"},
			},
		})
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(l) //nolint:errcheck
	defer srv.Close()

	err = Configure(Config{
		Server:   "unix://" + socketPath,
		User:     "sys",
		Password: "manager",
		env:      map[string]any{},
	})
	if err != nil {
		t.Fatalf("Configure() error = %v", err)
	}
	if filepath.Clean(defaultSession.httpUnix) != filepath.Clean(socketPath) {
		t.Fatalf("httpUnix = %q, want %q", defaultSession.httpUnix, socketPath)
	}
}

func TestResolveUnixSocketPathAbsoluteNoPrefix(t *testing.T) {
	// A plain absolute path (starting with /) should be resolved correctly
	got, err := resolveUnixSocketPath("/var/run/test.sock")
	if err != nil {
		t.Fatalf("resolveUnixSocketPath error = %v", err)
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("got = %q, want absolute path", got)
	}
	if !strings.HasSuffix(filepath.Clean(got), filepath.Clean(filepath.Join("var", "run", "test.sock"))) {
		t.Fatalf("got = %q, want path ending with %q", got, filepath.Join("var", "run", "test.sock"))
	}
}

func TestResolveUnixSocketPathBareRelative(t *testing.T) {
	// A bare relative path (no ./ or unix:// prefix) should be joined with cwd
	pwd, _ := os.Getwd()
	got, err := resolveUnixSocketPath("relative.sock")
	if err != nil {
		t.Fatalf("resolveUnixSocketPath error = %v", err)
	}
	if !strings.HasPrefix(got, pwd) {
		t.Fatalf("got = %q, expected to start with %q", got, pwd)
	}
}

func TestModuleRegistersExports(t *testing.T) {
	rt := goja.New()
	module := rt.NewObject()
	exports := rt.NewObject()
	_ = module.Set("exports", exports)

	Module(context.Background(), rt, module)

	for _, name := range []string{"getHttpConfig", "setHttpToken", "getHttpAccessToken", "getHttpRefreshToken", "getMachCliConfig", "switchUser", "reconnect", "useDatabase", "getCurrentDatabase"} {
		if exports.Get(name) == nil {
			t.Errorf("exports.%s is not set", name)
		}
	}
}

func TestUseDatabaseAndGetCurrentDatabase(t *testing.T) {
	prev := defaultSession
	t.Cleanup(func() {
		defaultSession = prev
	})
	defaultSession = Config{}

	if got := GetCurrentDatabase(); got != "" {
		t.Fatalf("GetCurrentDatabase() = %q, want empty before use", got)
	}

	UseDatabase("DATABASE_A")
	if got := GetCurrentDatabase(); got != "DATABASE_A" {
		t.Fatalf("GetCurrentDatabase() = %q, want DATABASE_A", got)
	}

	mach := GetMachCliConfig()
	if mach.Database != "DATABASE_A" {
		t.Fatalf("GetMachCliConfig().Database = %q, want DATABASE_A", mach.Database)
	}
}

func TestReconnectReplacesSession(t *testing.T) {
	prev := defaultSession
	t.Cleanup(func() {
		defaultSession = prev
	})

	var gotLoginName string
	mux := http.NewServeMux()
	mux.HandleFunc("/web/api/login", func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode login payload: %v", err)
		}
		gotLoginName = payload["loginName"]
		_ = json.NewEncoder(w).Encode(map[string]string{
			"accessToken":  "reconnect-access-token",
			"refreshToken": "reconnect-refresh-token",
		})
	})
	mux.HandleFunc("/web/api/rpc", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"result": []map[string]string{
				{"Service": "mach", "Address": "tcp://127.0.0.1:5656"},
			},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	defaultSession = Config{IdentityFile: "/tmp/id_rsa"}

	serverAddr := strings.TrimPrefix(srv.URL, "http://")
	if err := Reconnect(serverAddr, "demo", "secret"); err != nil {
		t.Fatalf("Reconnect() error = %v", err)
	}
	if gotLoginName != "demo" {
		t.Fatalf("loginName = %q, want demo", gotLoginName)
	}
	if defaultSession.Server != serverAddr {
		t.Fatalf("defaultSession.Server = %q, want %q", defaultSession.Server, serverAddr)
	}
	if defaultSession.User != "demo" || defaultSession.Password != "secret" {
		t.Fatalf("defaultSession user/password = %q/%q, want demo/secret", defaultSession.User, defaultSession.Password)
	}
	if defaultSession.IdentityFile != "" {
		t.Fatalf("defaultSession.IdentityFile = %q, want cleared identity", defaultSession.IdentityFile)
	}
	if defaultSession.accessToken != "reconnect-access-token" {
		t.Fatalf("defaultSession.accessToken = %q, want reconnect-access-token", defaultSession.accessToken)
	}
	defaultSession.IdentityFile = "@/server-key"
	defaultSession.serverIdentity = true
	defaultSession.Database = "TESTDB"
	if err := Reconnect(serverAddr, "demo", "secret"); err != nil {
		t.Fatalf("Reconnect() with unchanged credentials error = %v", err)
	}
	if defaultSession.IdentityFile != "@/server-key" || !defaultSession.serverIdentity || defaultSession.Database != "TESTDB" {
		t.Fatalf("Reconnect() lost existing connection context: %+v", defaultSession)
	}
}
