package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	client "github.com/machbase/neo-client/v2"
	"github.com/machbase/neo-server/v8/jsh/engine"
	"github.com/machbase/neo-server/v8/jsh/service"
	"github.com/machbase/neo-server/v8/mods/logging"
	"github.com/machbase/neo-server/v8/mods/model"
	"github.com/machbase/neo-server/v8/mods/util"
	"github.com/machbase/neo-server/v8/spi"
	"github.com/machbase/neo-server/v8/test"
	"github.com/moby/moby/api/types/container"
	"github.com/ory/dockertest/v4"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

var projRootDir string
var testTimeTick = time.Unix(1705291859, 0)

var machServerAddress = ""

var mqttServer *mqttd
var mqttServerAddress = ""
var pgWireServerAddress = ""

var httpServer *httpd
var httpServerAddress = ""

var shellPort = 15622

var shellArgs = []string{}

func TestMain(m *testing.M) {
	if os.Getenv("GO_WANT_DO_RESTORE_HELPER") == "1" ||
		(runtime.GOOS == "windows" && len(os.Args) > 1 && os.Args[1] == "-test.run=^TestWindowsSCMHelper$") {
		os.Exit(m.Run())
	}
	serverAfterStartC = make(chan struct{})
	serverBeforeStopC = make(chan struct{})

	// get project root based current test case file path
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		panic("Failed to get current file path")
	}
	projRootDir = filepath.Join(filepath.Dir(filename), "../../")

	testTmpDir := filepath.Join(projRootDir, "tmp")
	if dir := os.Getenv("NEO_SERVER_TEST_TMP_DIR"); dir != "" {
		var err error
		testTmpDir, err = os.MkdirTemp(dir, "server-test-")
		if err != nil {
			panic(err)
		}
	}
	prefDir := filepath.Join(testTmpDir, "test", "pref")
	fileDir := filepath.Join(projRootDir, "mods", "server", "test")
	dataDir := filepath.Join(testTmpDir, "test", "machbase_home")
	binPath := filepath.Join(testTmpDir, "machbase-neo")
	if testTmpDir != filepath.Join(projRootDir, "tmp") {
		prefDir = filepath.Join(testTmpDir, "pref")
		dataDir = filepath.Join(testTmpDir, "db")
	}
	if runtime.GOOS == "windows" {
		binPath += ".exe"
	}

	// cleanup pref and files directories before test
	os.RemoveAll(prefDir)
	os.RemoveAll(dataDir)

	machPort := 15656
	pgWirePort := 15655
	httpPort := 15654
	mqttPort := 15653
	machServerAddress = fmt.Sprintf("tcp://127.0.0.1:%d", machPort)
	httpServerAddress = fmt.Sprintf("http://127.0.0.1:%d", httpPort)
	mqttServerAddress = fmt.Sprintf("127.0.0.1:%d", mqttPort)
	pgWireServerAddress = fmt.Sprintf("127.0.0.1:%d", pgWirePort)

	var server *Server
	go func() {
		Main([]string{binPath,
			"serve",
			"--data", dataDir,
			"--file", fileDir,
			"--pref", prefDir,
			"--mach-port", strconv.Itoa(machPort),
			"--pg-wire-port", strconv.Itoa(pgWirePort),
			"--http-port", strconv.Itoa(httpPort),
			"--mqtt-port", strconv.Itoa(mqttPort),
			"--shell-port", strconv.Itoa(shellPort),
			"--http-enable-token-auth", "false",
			"--mqtt-enable-token-auth", "false",
			"--jwt-secret", "__secr3t__",
			"--machbase-init-option", "1",
			"--http-query-cypher", "alg=AES key=1234567890abcdef pad=pkcs5",
			"--log-filename", "-",
			"--log-level", "INFO",
		})
	}()
	<-serverAfterStartC
	if lastStartedServer == nil {
		panic("server instance was not captured during startup")
	}
	server = lastStartedServer

	binExecutable = binPath
	httpServer = server.httpd
	mqttServer = server.mqttd

	// build shell binary for shell tests
	func() {
		buildShellCmd := []string{
			"go", "build", "-o", binPath, filepath.Join(projRootDir, "cmd", "machbase-neo"),
		}
		err := exec.Command(buildShellCmd[0], buildShellCmd[1:]...).Run()
		if err != nil {
			panic(err)
		}
		shellArgs = []string{
			binPath,
			"shell",
			"--server", httpServerAddress,
			"--user", "sys",
			"--password", "manager",
			"-v", fmt.Sprintf("/work=%s", fileDir),
		}
		server.models.SetDefaultShellCommand(
			fmt.Sprintf("%q shell --server %s -v %q", binPath, httpServerAddress, fmt.Sprintf("/work=%s", fileDir)),
		)
		server.models.SetDefaultJshCommand(
			fmt.Sprintf("%q jsh -v %q", binPath, fmt.Sprintf("/work=%s", fileDir)),
		)
	}()

	func() {
		ctx := context.TODO()
		conn, err := spi.Connect(ctx, "sys")
		if err != nil {
			panic(err)
		}
		defer conn.Close()

		_, err = conn.ExecContext(ctx, `CREATE TAG TABLE TAG_DATA(
			name            varchar(100) primary key, 
			time            datetime basetime, 
			value           double summarized,
			short_value     short,
			ushort_value    ushort,
			int_value       integer,
			uint_value 	    uinteger,
			long_value      long,
			ulong_value 	ulong,
			str_value       varchar(400),
			json_value      json,
			ipv4_value      ipv4,
			ipv6_value      ipv6,
			bin_value		binary
		) TAG_PARTITION_COUNT=1`)
		if err != nil {
			panic(err)
		}

		_, err = conn.ExecContext(ctx, `CREATE LOG TABLE LOG_DATA(
			time datetime,
			short_value short,
			ushort_value ushort,
			int_value integer,
			uint_value uinteger,
			long_value long,
			ulong_value ulong,
			double_value double,
			float_value float,
			str_value varchar(400),
			json_value json,
			ipv4_value ipv4,
			ipv6_value ipv6,
			text_value text,
			bin_value binary
		)`)
		if err != nil {
			panic(err)
		}

		_, err = conn.ExecContext(ctx, `CREATE TAG TABLE example (
			name VARCHAR(40) PRIMARY KEY,
			time DATETIME BASETIME,
			value DOUBLE SUMMARIZED
		) TAG_PARTITION_COUNT=1, TAG_DUPLICATE_CHECK_DURATION=1`)
		if err != nil {
			panic(err)
		}

		rows := [][]any{
			{"temp", testTimeTick, 3.14},
		}
		for i := 1; i <= 10; i++ {
			rows = append(rows,
				[]any{"test.query", testTimeTick.Add(time.Duration(i) * time.Second), 1.5 * float64(i)},
			)
		}
		for _, row := range rows {
			result, err := conn.ExecContext(ctx, `INSERT INTO example VALUES (?, ?, ?)`, row[0], row[1], row[2])
			if err != nil {
				panic(err)
			}
			affected, err := result.RowsAffected()
			if err != nil {
				panic(err)
			}
			if affected != 1 {
				panic(fmt.Sprintf("expected 1 row affected, got %d", affected))
			}
		}
		_, err = conn.ExecContext(ctx, `EXEC table_flush(example)`)
		if err != nil {
			panic(err)
		}
	}()

	// run tests
	exitCode := m.Run()

	// cleanup
	server.requestShutdown()
	<-serverBeforeStopC
	if testTmpDir != filepath.Join(projRootDir, "tmp") {
		if err := os.RemoveAll(testTmpDir); err != nil {
			fmt.Fprintln(os.Stderr, err)
			exitCode = 1
		}
	}
	os.Exit(exitCode)
}

func TestDoRestore(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestDoRestoreHelper$")
	cmd.Env = append(os.Environ(), "GO_WANT_DO_RESTORE_HELPER=1")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
	if len(output) > 0 {
		t.Log(string(output))
	}
}

func TestDoRestoreHelper(t *testing.T) {
	if os.Getenv("GO_WANT_DO_RESTORE_HELPER") != "1" {
		t.Skip("helper test")
	}

	restoreCmd := &RestoreCmd{
		DataDir:   "/definitely/not/real",
		BackupDir: "/definitely/not/real/backup",
	}

	require.Equal(t, -1, doRestore(restoreCmd))
}

func TestRepresentativePort(t *testing.T) {
	require.Equal(t, "  > Local:   http://127.0.0.1:1234", representativePort("tcp://127.0.0.1:1234"))
	require.Equal(t, "  > Network: http://192.168.1.100:1234", representativePort("http://192.168.1.100:1234"))
	if runtime.GOOS == "windows" {
		require.Equal(t, `  > Unix:    C:\var\run\neo-server.sock`, representativePort(`unix://C:\var\run\neo-server.sock`))
	} else {
		require.Equal(t, "  > Unix:    /var/run/neo-server.sock", representativePort("unix:///var/run/neo-server.sock"))
	}
}

func TestQuoteCommandArgKeepsPathVerbatim(t *testing.T) {
	exe := `C:\Program Files\machbase-neo\machbase-neo.exe`
	mount := `/work=C:\Users\testuser\my data`
	cmd := strings.Join([]string{quoteCommandArg(exe), "shell", "-v", quoteCommandArg(mount), "-server", "127.0.0.1:5654"}, " ")

	require.Equal(t, `"C:\Program Files\machbase-neo\machbase-neo.exe" shell -v "/work=C:\Users\testuser\my data" -server 127.0.0.1:5654`, cmd)
	require.Equal(t, []string{exe, "shell", "-v", mount, "-server", "127.0.0.1:5654"}, util.SplitFields(cmd, true))
}

func TestWithHttpAuthServerSharesRpcController(t *testing.T) {
	authSvc := &Server{
		serviceController: &service.Controller{},
	}
	authSvc.registerJsonRpcHandlers()

	httpSvc, err := NewHttp(WithHttpAuthServer(authSvc, false))
	require.NoError(t, err)
	require.Same(t, authSvc.serviceController, httpSvc.serviceController)

	result, rpcErr := httpSvc.serviceController.CallJsonRpc("markdown.render", []any{"# Hello", false}, nil)
	require.Nil(t, rpcErr)
	require.Contains(t, result.(string), "Hello")
}

func TestGetBestMachPortPrefersRemoteAddress(t *testing.T) {
	svr := &Server{
		servicePorts: map[string][]*spi.ServicePort{
			"mach": {
				{Service: "mach", Address: "tcp://127.0.0.1:5656"},
				{Service: "mach", Address: "tcp://192.168.0.10:5656"},
			},
		},
	}

	host, port, err := svr.getBestMachPort()
	require.NoError(t, err)
	require.Equal(t, "192.168.0.10", host)
	require.Equal(t, 5656, port)
}

func TestGetBestMachPortFallsBackToLoopback(t *testing.T) {
	svr := &Server{
		servicePorts: map[string][]*spi.ServicePort{
			"mach": {
				{Service: "mach", Address: "tcp://127.0.0.1:5656"},
			},
		},
	}

	host, port, err := svr.getBestMachPort()
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", host)
	require.Equal(t, 5656, port)
}

func TestGetBestMachPortReturnsErrorWhenUnavailable(t *testing.T) {
	svr := &Server{
		servicePorts: map[string][]*spi.ServicePort{},
	}

	_, _, err := svr.getBestMachPort()
	require.Error(t, err)
}

func TestGetBestMachPortSkipsInvalidEntries(t *testing.T) {
	svr := &Server{
		servicePorts: map[string][]*spi.ServicePort{
			"mach": {
				{Service: "mach", Address: "tcp://bad-host"},
				{Service: "mach", Address: "unix:///tmp/mach.sock"},
				{Service: "mach", Address: "tcp://127.0.0.1:5656"},
			},
		},
	}

	host, port, err := svr.getBestMachPort()
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", host)
	require.Equal(t, 5656, port)
}

func TestScoreMachServiceAddressAndHost(t *testing.T) {
	ifAddrs := []*util.InterfaceAddr{
		{IP: net.ParseIP("10.0.0.7"), Flags: net.FlagUp},
		{IP: net.ParseIP("2001:db8::5"), Flags: net.FlagUp},
		{IP: net.ParseIP("169.254.1.2"), Flags: net.FlagUp},
	}

	host, port, score, ok := scoreMachServiceAddress("tcp://10.0.0.7:5656", ifAddrs)
	require.True(t, ok)
	require.Equal(t, "10.0.0.7", host)
	require.Equal(t, 5656, port)
	require.Equal(t, 5, score)

	_, _, _, ok = scoreMachServiceAddress("tcp://bad-host", ifAddrs)
	require.False(t, ok)

	_, _, _, ok = scoreMachServiceAddress("unix:///tmp/mach.sock", ifAddrs)
	require.False(t, ok)

	require.Equal(t, 100, scoreMachHost("", ifAddrs))
	require.Equal(t, 90, scoreMachHost("localhost", ifAddrs))
	require.Equal(t, 30, scoreMachHost("db.internal", ifAddrs))
	require.Equal(t, 90, scoreMachHost("127.0.0.1", ifAddrs))
	require.Equal(t, 95, scoreMachHost("0.0.0.0", ifAddrs))
	require.Equal(t, 70, scoreMachHost("169.254.9.9", ifAddrs))
	require.Equal(t, 5, scoreMachHost("10.0.0.7", ifAddrs))
	require.Equal(t, 10, scoreMachHost("2001:db8::5", ifAddrs))
}

func TestWriteSharedInfo(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "services"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "shared-backend"), 0o755))

	ctl, err := service.NewController(&service.ControllerConfig{
		ConfigDir: "/work/services",
		SharedFS: service.ControllerSharedFSConfig{
			BackendDir: "/work/shared-backend",
		},
		Mounts: []engine.FSTab{
			{MountPoint: "/work", FS: os.DirFS(tmpDir)},
		},
	})
	require.NoError(t, err)

	svr := &Server{serviceController: ctl}

	require.NoError(t, svr.writeSharedInfo("/share/message.txt", "hello"))
	require.NoError(t, svr.writeSharedInfo("/share/config.json", map[string]any{
		"user": "sys",
		"port": 5656,
	}))

	message, err := os.ReadFile(filepath.Join(tmpDir, "shared-backend", "share", "message.txt"))
	require.NoError(t, err)
	require.Equal(t, "hello", string(message))

	configBody, err := os.ReadFile(filepath.Join(tmpDir, "shared-backend", "share", "config.json"))
	require.NoError(t, err)
	require.Contains(t, string(configBody), "\"user\": \"sys\"")
	require.Contains(t, string(configBody), "\"port\": 5656")
}

func TestWriteSharedInfoWithoutBackend(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "services"), 0o755))

	ctl, err := service.NewController(&service.ControllerConfig{
		ConfigDir: "/work/services",
		Mounts: []engine.FSTab{
			{MountPoint: "/work", FS: os.DirFS(tmpDir)},
		},
	})
	require.NoError(t, err)
	require.NoError(t, ctl.Start(nil))
	defer ctl.Stop(nil)

	svr := &Server{serviceController: ctl}
	require.NoError(t, svr.writeSharedInfo("/share/db.json", map[string]any{
		"host": "127.0.0.1",
		"port": 5656,
		"user": "sys",
	}))

	cfs, err := engine.NewControllerFS(ctl.Address())
	require.NoError(t, err)
	defer cfs.Close()

	body, err := cfs.ReadFile("/share/db.json")
	require.NoError(t, err)
	require.Contains(t, string(body), "\"host\": \"127.0.0.1\"")
	require.Contains(t, string(body), "\"port\": 5656")
	require.Contains(t, string(body), "\"user\": \"sys\"")
}

func TestCleanupServiceProxies(t *testing.T) {
	svr := &Server{proxyMgr: NewProxyManager()}
	_, err := svr.proxyMgr.Register(ProxyRegisterRequest{Service: "alpha", Prefix: "/api/", Target: "http://127.0.0.1:8080"})
	require.NoError(t, err)
	_, err = svr.proxyMgr.Register(ProxyRegisterRequest{Service: "alpha", Prefix: "/ui/", Target: "http://127.0.0.1:8081"})
	require.NoError(t, err)
	_, err = svr.proxyMgr.Register(ProxyRegisterRequest{Service: "beta", Prefix: "/api/", Target: "http://127.0.0.1:9090"})
	require.NoError(t, err)

	svr.cleanupServiceProxies("alpha")

	require.Empty(t, svr.proxyMgr.List("alpha"))
	require.Len(t, svr.proxyMgr.List("beta"), 1)
}

func TestProxyRPCHandlers(t *testing.T) {
	svr := &Server{proxyMgr: NewProxyManager()}

	registered, err := svr.registerProxy(ProxyRegisterRequest{Service: "alpha", Prefix: "/api", Target: "http://127.0.0.1:8080"})
	require.NoError(t, err)
	require.Equal(t, "/api/", registered.Prefix)

	got, err := svr.getProxy(ProxyGetRequest{Service: "alpha", Prefix: "/api/"})
	require.NoError(t, err)
	require.Equal(t, registered.Target, got.Target)

	listed, err := svr.listProxies("alpha")
	require.NoError(t, err)
	require.Len(t, listed, 1)

	removed, err := svr.unregisterProxy(ProxyUnregisterRequest{Service: "alpha", Prefix: "/api/"})
	require.NoError(t, err)
	require.Len(t, removed, 1)

	_, err = svr.getProxy(ProxyGetRequest{Service: "alpha", Prefix: "/api/"})
	require.ErrorIs(t, err, errProxyNotFound)
}

func TestServiceLifecycleCleansProxies(t *testing.T) {
	tmpDir := t.TempDir()
	servicesDir := filepath.Join(tmpDir, "services")
	require.NoError(t, os.MkdirAll(servicesDir, 0o755))
	config := service.Config{Name: "alpha", Enable: false, Executable: "echo"}
	data, err := json.MarshalIndent(config, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(servicesDir, "alpha.json"), data, 0o644))

	ctl, err := service.NewController(&service.ControllerConfig{
		ConfigDir: "/work/services",
		Mounts: []engine.FSTab{
			{MountPoint: "/work", FS: os.DirFS(tmpDir)},
		},
	})
	require.NoError(t, err)
	svr := &Server{proxyMgr: NewProxyManager()}
	ctl.OnServiceLifecycle(func(event service.ServiceLifecycleEvent) {
		if event.Action == service.ServiceLifecycleStopped {
			svr.cleanupServiceProxies(event.Name)
		}
	})
	require.NoError(t, ctl.Start(nil))
	defer ctl.Stop(nil)

	_, err = svr.proxyMgr.Register(ProxyRegisterRequest{Service: "alpha", Prefix: "/api/", Target: "http://127.0.0.1:8080"})
	require.NoError(t, err)
	_, err = ctl.StartService("alpha")
	require.NoError(t, err)
	_, err = ctl.StopService("alpha")
	require.NoError(t, err)

	require.Empty(t, svr.proxyMgr.List("alpha"))
}

type ShellTestCase struct {
	name       string
	args       []string
	expect     []string
	expectErr  string
	expectFunc func(t *testing.T, output string) error
}

func (tt ShellTestCase) runShellTestCase(t *testing.T) {
	t.Helper()
	t.Run(tt.name, func(t *testing.T) {
		t.Helper()
		cmd := exec.Command(tt.args[0], tt.args[1:]...)
		output, err := cmd.CombinedOutput()
		if tt.expectErr != "" {
			require.Error(t, err, "Expected error: %s", tt.expectErr)
			require.Contains(t, string(output), tt.expectErr, "Expected error message not found")
			return
		}
		if tt.expectFunc != nil {
			require.NoError(t, tt.expectFunc(t, string(output)), "Output did not satisfy expectation function")
			return
		}
		require.NoError(t, err, "Shell command failed: %s", string(output))
		outputLines := strings.Split(string(output), "\n")
		for i, outputLine := range outputLines {
			if i >= len(tt.expect) {
				if outputLine != "" || i != len(outputLines)-1 {
					require.Fail(t, "Unexpected extra output", "Line: %s", outputLine)
				}
				continue
			}
			expect := tt.expect[i]
			if strings.HasPrefix(expect, "/r/") {
				// regular expression match
				pattern := expect[3:]
				matched, err := regexp.MatchString(pattern, outputLine)
				require.NoError(t, err, "Invalid regular expression: %s", pattern)
				require.True(t, matched, "Output line does not match pattern. Line: %s, Pattern: %s", outputLine, pattern)
			} else {
				require.Equal(t, expect, outputLine, "Outputs:\n%s", strings.Join(outputLines, "\n"))
			}
		}
	})
}

// runShellTestCaseWithRetries retries a plain expect-list ShellTestCase (expectErr
// and expectFunc are not supported here) up to attempts times before failing.
// Some cross-connection integration scripts run every statement over a brand-new
// connection (see usr/bin/sql.js), so a statement can very rarely lose the race
// against the engine's catalog visibility right after another connection's DDL
// commits, causing sporadic CI-only flakes. The script is self-contained (it
// creates and drops its own temp user/table regardless of the assertion
// outcome), so re-running it from scratch is safe.
func (tt ShellTestCase) runShellTestCaseWithRetries(t *testing.T, attempts int) {
	t.Helper()
	t.Run(tt.name, func(t *testing.T) {
		t.Helper()
		var lastErr error
		for attempt := 1; attempt <= attempts; attempt++ {
			lastErr = tt.compareShellOutput()
			if lastErr == nil {
				return
			}
			t.Logf("attempt %d/%d failed: %v", attempt, attempts, lastErr)
		}
		require.NoError(t, lastErr)
	})
}

// compareShellOutput runs the command once and compares its output against
// tt.expect, returning a diagnostic error instead of asserting so callers can
// retry before failing the test.
func (tt ShellTestCase) compareShellOutput() error {
	cmd := exec.Command(tt.args[0], tt.args[1:]...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("shell command failed: %s: %w", output, err)
	}
	outputLines := strings.Split(string(output), "\n")
	for i, outputLine := range outputLines {
		if i >= len(tt.expect) {
			if outputLine != "" || i != len(outputLines)-1 {
				return fmt.Errorf("unexpected extra output line %d: %q", i, outputLine)
			}
			continue
		}
		expect := tt.expect[i]
		if strings.HasPrefix(expect, "/r/") {
			pattern := expect[3:]
			matched, rerr := regexp.MatchString(pattern, outputLine)
			if rerr != nil {
				return fmt.Errorf("invalid regular expression %q: %w", pattern, rerr)
			}
			if !matched {
				return fmt.Errorf("line %d does not match pattern %q: %q", i, pattern, outputLine)
			}
		} else if expect != outputLine {
			return fmt.Errorf("line %d mismatch: expected %q, got %q\nfull output:\n%s", i, expect, outputLine, strings.Join(outputLines, "\n"))
		}
	}
	return nil
}

func TestSharedInfo(t *testing.T) {
	ShellTestCase{
		name: "share_boot_json",
		args: append(shellArgs, "/sbin/cat", "/proc/share/boot.json"),
		expectFunc: func(t *testing.T, output string) error {
			require.Contains(t, output, `"http": {`)
			require.Contains(t, output, `"mqtt": {`)
			require.Contains(t, output, `"process": {`)
			require.Contains(t, output, `"machbase": {`)
			return nil
		},
	}.runShellTestCase(t)
}

func TestShellShow(t *testing.T) {
	ShellTestCase{
		name: "show_license",
		args: append(shellArgs, "show", "license", "--box-style", "simple"),
		expect: []string{
			"+--------+----------+-----------+----------+---------+--------------+---------------------+------------+--------+",
			"| ROWNUM | ID       | TYPE      | CUSTOMER | PROJECT | COUNTRY_CODE | INSTALL_DATE        | ISSUE_DATE | STATUS |",
			"+--------+----------+-----------+----------+---------+--------------+---------------------+------------+--------+",
			`/r/|      1 | 00000000 | COMMUNITY | NONE     | NONE    | KR           | [0-9\- :]+ | 20991231   | VALID  |`,
			"+--------+----------+-----------+----------+---------+--------------+---------------------+------------+--------+",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "show_tables",
		args: append(shellArgs, "show", "table", "--format", "csv", "example"),
		expect: []string{
			"ROWNUM,COLUMN,TYPE,LENGTH,FLAG,INDEX",
			"1,NAME,varchar,40,tag name,",
			"2,TIME,datetime,31,base time,",
			"3,VALUE,double,17,summarized,",
		},
	}.runShellTestCase(t)
}

func TestShellUser(t *testing.T) {
	scriptFile, err := os.CreateTemp(filepath.Join(projRootDir, "mods", "server", "test"), "user_script_*.sql")
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = os.Remove(scriptFile.Name())
	})

	scriptText := strings.Join([]string{
		"create user user_x identified by 'password';",
		"",
		"connect user_x/password;",
		"",
		"create table table_x (id integer);",
		"insert into table_x values (1);",
		"insert into table_x values (2);",
		"insert into table_x values (3);",
		"",
		"select * from table_x;",
		"",
		"connect sys/manager;",
		"",
		"env NEOSHELL_USER;",
		"",
		"sql --format csv select * from table_x;",
		"",
		"insert into user_x.table_x values (4);",
		"",
		"sql --format csv select * from user_x.table_x;",
		"",
		"drop table user_x.table_x;",
		"drop user user_x;",
		"",
	}, "\n")
	_, err = scriptFile.WriteString(scriptText)
	require.NoError(t, err)
	require.NoError(t, scriptFile.Close())

	scriptPath := "/work/" + filepath.Base(scriptFile.Name())

	ShellTestCase{
		name: "run_user_script",
		args: append(shellArgs, "run", scriptPath),
		expect: []string{
			"create user user_x identified by 'password'",
			"user created.",
			"",
			"connect user_x/password",
			"",
			"create table table_x (id integer)",
			"table created.",
			"",
			"insert into table_x values (1)",
			"a row inserted.",
			"",
			"insert into table_x values (2)",
			"a row inserted.",
			"",
			"insert into table_x values (3)",
			"a row inserted.",
			"",
			"select * from table_x",
			"┌────────┬────┐",
			"│ ROWNUM │ ID │",
			"├────────┼────┤",
			"│      1 │  1 │",
			"│      2 │  2 │",
			"│      3 │  3 │",
			"└────────┴────┘",
			"3 rows selected.",
			"",
			"connect sys/manager",
			"",
			"env NEOSHELL_USER",
			"NEOSHELL_USER=sys",
			"",
			"sql --format csv select * from table_x",
			"Error:  MACHCLI-ERR-2025, Table TABLE_X does not exist.",
			"",
			"insert into user_x.table_x values (4)",
			"a row inserted.",
			"",
			"sql --format csv select * from user_x.table_x",
			"ROWNUM,ID",
			"1,1",
			"2,2",
			"3,3",
			"4,4",
			"4 rows selected.",
			"",
			"drop table user_x.table_x",
			"table dropped.",
			"",
			"drop user user_x",
			"user dropped.",
			"",
		},
	}.runShellTestCaseWithRetries(t, 3)
}

func TestShellImportExport(t *testing.T) {
	ShellTestCase{
		name: "ix_sql_cre_table",
		args: append(shellArgs, "sql", `CREATE TAG TABLE tag (name varchar(100) primary key, time datetime basetime, value double)`),
		expect: []string{
			"table created.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "ix_sql_cre_table_copy",
		args: append(shellArgs, "sql", `CREATE TAG TABLE tag_copy (name varchar(100) primary key, time datetime basetime, value double)`),
		expect: []string{
			"table created.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "ix_sql_import",
		args: append(shellArgs, "import",
			"--input", "/work/example.csv.gz",
			"--compress", "gzip", "--timeformat", "s", "tag"),
		expect: []string{
			"Import 19 rows completed. 19,0",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "ix_sql_drop_table_copy",
		args: append(shellArgs, "sql", `DROP TABLE tag_copy`),
		expect: []string{
			"table dropped.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "ix_sql_drop_table",
		args: append(shellArgs, "sql", `DROP TABLE tag`),
		expect: []string{
			"table dropped.",
		},
	}.runShellTestCase(t)
}

func TestShellBridge(t *testing.T) {
	if !test.SupportDockerTest() {
		t.Skip("dockertest does not work in this environment")
	}
	// dockertest pool
	pool := dockertest.NewPoolT(t, "")
	//
	// start postgreSQL
	//
	postgresRepository, postgresTag := test.PostgresDockerImage.Resolve()
	postgres := pool.RunT(t, postgresRepository,
		dockertest.WithTag(postgresTag),
		dockertest.WithEnv([]string{
			"POSTGRES_USER=dbuser",
			"POSTGRES_PASSWORD=secret",
			"POSTGRES_DB=db",
		}),
	)
	//
	// start MSSQL
	//
	mssqlImage, mssqlTag := test.MSSQLDockerImage.Resolve()
	// azure-sql-edge was deprecated
	//
	// if runtime.GOARCH == "arm64" { // for arm64, use azure-sql-edge which supports arm64
	// 	mssqlImage = "mcr.microsoft.com/azure-sql-edge"
	// 	mssqlTag = "2.0.0"
	// }
	mssql := pool.RunT(t, mssqlImage,
		dockertest.WithTag(mssqlTag),
		dockertest.WithEnv([]string{
			"ACCEPT_EULA=Y",
			"MSSQL_SA_PASSWORD=Your_password123",
		}),
	)
	//
	// start MYSQL
	//
	mysqlRepository, mysqlTag := test.MySQLDockerImage.Resolve()
	mysql := pool.RunT(t, mysqlRepository,
		dockertest.WithTag(mysqlTag),
		dockertest.WithEnv([]string{
			"MYSQL_ROOT_PASSWORD=secret",
			"MYSQL_DATABASE=db",
			"MYSQL_USER=dbuser",
			"MYSQL_PASSWORD=secret",
		}),
	)
	//
	// start Mosquitto MQTT broker
	//
	// find directory neo-server/mods/server/test
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		panic("Failed to get current file path")
	}
	testDir := filepath.Join(filepath.Dir(filename), "test")

	mosquittoRepository, mosquittoTag := test.MosquittoDockerImage.Resolve()
	mosquitto := pool.RunT(t, mosquittoRepository,
		dockertest.WithTag(mosquittoTag),
		dockertest.WithMounts([]string{filepath.Join(testDir, "mosquitto.conf") + ":/mosquitto/config/mosquitto.conf:ro"}),
	)
	//
	// start NATS server
	//
	natsRepository, natsTag := test.NATSDockerImage.Resolve()
	nats := pool.RunT(t, natsRepository,
		dockertest.WithTag(natsTag),
	)

	// wait for mosquitto to be ready
	var mosquittoHostPort string
	err := pool.Retry(t.Context(), 60*time.Second, func() error {
		mosquittoHostPort = mosquitto.GetHostPort("1883/tcp")
		conn, err := net.Dial("tcp", mosquittoHostPort)
		if err != nil {
			return err
		}
		conn.Close()
		return nil
	})
	require.NoError(t, err, "Mosquitto did not start in time")

	// wait for nats to be ready
	var natsHostPort string
	err = pool.Retry(t.Context(), 60*time.Second, func() error {
		natsHostPort = nats.GetHostPort("4222/tcp")
		conn, err := net.Dial("tcp", natsHostPort)
		if err != nil {
			return err
		}
		conn.Close()
		return nil
	})

	// wait for postgres to be ready
	var postgresDSN string
	err = pool.Retry(t.Context(), 60*time.Second, func() error {
		hostPort := postgres.GetHostPort("5432/tcp")
		host, port, _ := net.SplitHostPort(hostPort)
		postgresDSN = fmt.Sprintf("host=%s port=%s dbname=db user=dbuser password=secret sslmode=disable", host, port)
		db, err := sql.Open("postgres", postgresDSN)
		if err != nil {
			return err
		}
		return db.Ping()
	})
	if err != nil {
		t.Fatalf("could not connect to postgres: %v", err)
	}

	// wait for mssql to be ready
	// MSSQL's own startup can occasionally exceed 180s on a busy shared CI
	// runner (e.g. when several other DB containers/tests run concurrently),
	// so give it more headroom than the other services.
	var mssqlDSN string
	err = pool.Retry(t.Context(), 300*time.Second, func() error {
		hostPort := mssql.GetHostPort("1433/tcp")
		db, err := sql.Open("sqlserver", fmt.Sprintf("sqlserver://sa:Your_password123@%s?database=master", hostPort))
		if err != nil {
			return err
		}
		mssqlDSN = fmt.Sprintf("server=%s user=sa password=Your_password123 database=master encrypt=disable", hostPort)
		pingErr := db.Ping()
		db.Close()
		return pingErr
	})
	if err != nil {
		t.Fatalf("could not connect to mssql: %v", err)
	}

	// wait for mysql to be ready
	var mysqlDSN string
	err = pool.Retry(t.Context(), 60*time.Second, func() error {
		hostPort := mysql.GetHostPort("3306/tcp")
		mysqlDSN = fmt.Sprintf("dbuser:secret@tcp(%s)/db?parseTime=true", hostPort)
		db, err := sql.Open("mysql", mysqlDSN)
		if err != nil {
			return err
		}
		return db.Ping()
	})
	if err != nil {
		t.Fatalf("could not connect to mysql: %v", err)
	}
	t.Run("shellBridgeSqliteTest", func(t *testing.T) {
		shellBridgeSqliteTest(t)
	})
	t.Run("shellBridgePostgresTest", func(t *testing.T) {
		shellBridgePostgresTest(t, postgresDSN)
	})
	t.Run("sshBridgePostgresTest", func(t *testing.T) {
		sshBridgePostgresTest(t, postgresDSN)
	})
	t.Run("shellBridgeMSSqlTest", func(t *testing.T) {
		shellBridgeMSSqlTest(t, mssqlDSN)
	})
	t.Run("shellBridgeMySqlTest", func(t *testing.T) {
		shellBridgeMySqlTest(t, mysqlDSN)
	})
	t.Run("sshBridgeMySqlTest", func(t *testing.T) {
		sshBridgeMySqlTest(t, mysqlDSN)
	})
	t.Run("shellBridgeMqttTest", func(t *testing.T) {
		shellBridgeMqttTest(t, mosquittoHostPort)
	})
	t.Run("shellBridgeNatsTest", func(t *testing.T) {
		shellBridgeNatsTest(t, natsHostPort)
	})

}

func TestPrometheusScrapeWithDocker(t *testing.T) {
	if !test.SupportDockerTest() {
		t.Skip("dockertest does not work in this environment")
	}

	prevToken := spi.PrometheusBearerToken()
	prevAllowed := append([]string(nil), httpServer.statzAllowed...)
	t.Cleanup(func() {
		spi.SetPrometheusBearerToken(prevToken)
		httpServer.statzAllowed = prevAllowed
	})

	token := "prom-scrape-token"
	spi.SetPrometheusBearerToken(token)

	pool := dockertest.NewPoolT(t, "")

	// On Linux, use --network=host so Prometheus can reach services bound to 127.0.0.1.
	// Docker containers on Linux cannot reach the host loopback via host-gateway;
	// they can only access services bound to 0.0.0.0 through the bridge.
	// With host network mode, the container shares the host network namespace,
	// so 127.0.0.1 resolves directly, and incoming requests appear as 127.0.0.1
	// which is always allowed by the allowDebug middleware.
	httpHostPort := strings.TrimPrefix(httpServerAddress, "http://")
	var promTargetAddr string
	if runtime.GOOS == "linux" {
		promTargetAddr = httpHostPort // e.g. 127.0.0.1:15654 — reachable via host network
	} else {
		promTargetAddr = "host.docker.internal:" + strings.Split(httpHostPort, ":")[1]
	}

	config := fmt.Sprintf(`global:
  scrape_interval: 1s
  scrape_timeout: 1s

scrape_configs:
  - job_name: machbase-neo
    metrics_path: /debug/metrics
    static_configs:
      - targets: ["%s"]
    authorization:
      type: Bearer
      credentials: "%s"
`, promTargetAddr, token)

	configPath := filepath.Join(t.TempDir(), "prometheus.yml")
	require.NoError(t, os.WriteFile(configPath, []byte(config), 0o644))

	repo, tag := test.PrometheusDockerImage.Resolve()
	prom := pool.RunT(t, repo,
		dockertest.WithTag(tag),
		dockertest.WithMounts([]string{configPath + ":/etc/prometheus/prometheus.yml:ro"}),
		dockertest.WithHostConfig(func(cfg *container.HostConfig) {
			if runtime.GOOS == "linux" {
				// Host network mode: shares host network namespace.
				// ExtraHosts is not supported (and not needed) in this mode.
				cfg.NetworkMode = "host"
			}
		}),
	)

	// On non-Linux, Prometheus runs in its own network and we must whitelist its IP
	// in statzAllowed so the allowDebug middleware permits scrape requests.
	// On Linux with host network mode, source IP is 127.0.0.1 and always allowed.
	if runtime.GOOS != "linux" {
		settings := prom.Container().NetworkSettings
		require.NotNil(t, settings, "prometheus container has no network settings")
		for _, nw := range settings.Networks {
			if nw != nil && nw.IPAddress.IsValid() {
				httpServer.statzAllowed = append(httpServer.statzAllowed, nw.IPAddress.String())
				break
			}
		}
	}

	// With host network mode on Linux, Prometheus binds directly to the host's port 9090.
	// There is no Docker port mapping, so GetHostPort returns empty; use localhost directly.
	var promURL string
	if runtime.GOOS == "linux" {
		promURL = "http://127.0.0.1:9090"
	} else {
		promURL = "http://" + prom.GetHostPort("9090/tcp")
	}

	err := pool.Retry(t.Context(), 45*time.Second, func() error {
		rsp, err := http.Get(promURL + "/-/ready")
		if err != nil {
			return err
		}
		defer rsp.Body.Close()
		if rsp.StatusCode != http.StatusOK {
			return fmt.Errorf("prometheus not ready: %d", rsp.StatusCode)
		}
		return nil
	})
	require.NoError(t, err)

	err = pool.Retry(t.Context(), 45*time.Second, func() error {
		rsp, err := http.Get(promURL + "/api/v1/targets")
		if err != nil {
			return err
		}
		defer rsp.Body.Close()
		body, err := io.ReadAll(rsp.Body)
		if err != nil {
			return err
		}
		var payload struct {
			Status string `json:"status"`
			Data   struct {
				ActiveTargets []struct {
					Health string `json:"health"`
					Labels struct {
						Job string `json:"job"`
					} `json:"labels"`
				} `json:"activeTargets"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			return err
		}
		if payload.Status != "success" {
			return fmt.Errorf("targets api failed: %s", string(body))
		}
		up := false
		for _, target := range payload.Data.ActiveTargets {
			if target.Labels.Job == "machbase-neo" && strings.EqualFold(target.Health, "up") {
				up = true
				break
			}
		}
		if !up {
			return fmt.Errorf("target is not up yet: %s", string(body))
		}
		return nil
	})
	require.NoError(t, err)

	err = pool.Retry(t.Context(), 45*time.Second, func() error {
		rsp, err := http.Get(promURL + "/api/v1/query?query=up%7Bjob%3D%22machbase-neo%22%7D")
		if err != nil {
			return err
		}
		defer rsp.Body.Close()
		body, err := io.ReadAll(rsp.Body)
		if err != nil {
			return err
		}
		var payload struct {
			Status string `json:"status"`
			Data   struct {
				Result []struct {
					Value []any `json:"value"`
				} `json:"result"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			return err
		}
		if payload.Status != "success" {
			return fmt.Errorf("query api failed: %s", string(body))
		}
		if len(payload.Data.Result) == 0 || len(payload.Data.Result[0].Value) < 2 {
			return fmt.Errorf("up metric not scraped yet: %s", string(body))
		}
		if fmt.Sprint(payload.Data.Result[0].Value[1]) != "1" {
			return fmt.Errorf("up metric not scraped yet: %s", string(body))
		}
		return nil
	})
	if err != nil {
		if stdout, stderr, logErr := prom.Logs(t.Context()); logErr == nil {
			t.Logf("prometheus stdout:\n%s\nprometheus stderr:\n%s", stdout, stderr)
		} else {
			t.Logf("failed to retrieve prometheus logs: %v", logErr)
		}
	}
	require.NoError(t, err)
}

func shellBridgeSqliteTest(t *testing.T) {
	ShellTestCase{
		name: "bridge_list",
		args: append(shellArgs, "bridge", "list"),
		expect: []string{
			"┌────────┬────┬──────┬───────────┬──────────────┬──────┬────────────┐",
			"│ ROWNUM │ ID │ NAME │ IS_PUBLIC │ ALLOWED_USER │ TYPE │ CONNECTION │",
			"├────────┼────┼──────┼───────────┼──────────────┼──────┼────────────┤",
			"└────────┴────┴──────┴───────────┴──────────────┴──────┴────────────┘",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_add_sqlite",
		args: append(shellArgs, "bridge", "add", "br-sqlite", "--type", "sqlite", "file::memory:?cache=shared"),
		expect: []string{
			"Adding bridge... br-sqlite type: sqlite path: file::memory:?cache=shared",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_list_after_add",
		args: append(shellArgs, "bridge", "list"),
		expect: []string{
			"┌────────┬────┬───────────┬───────────┬──────────────┬────────┬────────────────────────────┐",
			"│ ROWNUM │ ID │ NAME      │ IS_PUBLIC │ ALLOWED_USER │ TYPE   │ CONNECTION                 │",
			"├────────┼────┼───────────┼───────────┼──────────────┼────────┼────────────────────────────┤",
			"/r/^│\\s+1 │\\s+\\d+ │ br-sqlite │ false     │ NULL         │ sqlite │ file::memory:\\?cache=shared │$",
			"└────────┴────┴───────────┴───────────┴──────────────┴────────┴────────────────────────────┘",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_test_sqlite",
		args: append(shellArgs, "bridge", "test", "br-sqlite"),
		expect: []string{
			"Testing bridge... br-sqlite",
			"OK.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_sqlite_create_table",
		args: append(shellArgs, "bridge", "exec", "br-sqlite", "CREATE TABLE IF NOT EXISTS ids(id INTEGER NOT NULL PRIMARY KEY, memo TEXT)"),
		expect: []string{
			"executed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_sqlite_insert_1",
		args: append(shellArgs, "bridge", "exec", "br-sqlite", "INSERT INTO ids(id, memo) VALUES(1, 'test-1')"),
		expect: []string{
			"executed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_sqlite_insert_2",
		args: append(shellArgs, "bridge", "exec", "br-sqlite", "INSERT INTO ids(id, memo) VALUES(2, 'test-2')"),
		expect: []string{
			"executed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_sqlite_query",
		args: append(shellArgs, "bridge", "query", "br-sqlite", "SELECT * FROM ids ORDER BY id"),
		expect: []string{
			"┌────────┬────┬────────┐",
			"│ ROWNUM │ ID │ MEMO   │",
			"├────────┼────┼────────┤",
			"│      1 │  1 │ test-1 │",
			"│      2 │  2 │ test-2 │",
			"└────────┴────┴────────┘",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_sqlite_create_supported_table",
		args: append(shellArgs, "bridge", "exec", "br-sqlite", "CREATE TABLE IF NOT EXISTS typed_ids(id INTEGER NOT NULL PRIMARY KEY, event_bool BOOLEAN, event_integer INTEGER, event_real REAL, event_text TEXT, event_blob BLOB, event_datetime DATETIME)"),
		expect: []string{
			"executed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_sqlite_insert_supported_row",
		args: append(shellArgs, "bridge", "exec", "br-sqlite", "INSERT INTO typed_ids(id, event_bool, event_integer, event_real, event_text, event_blob, event_datetime) VALUES(1, TRUE, 42, 3.25, 'sqlite-text', X'0A0B0C', '2026-03-14 05:29:01')"),
		expect: []string{
			"executed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_sqlite_query_supported_types",
		args: append(shellArgs, "bridge", "query", "br-sqlite", "SELECT id, event_bool, event_integer, event_real, event_text, HEX(event_blob) AS event_blob_hex, strftime('%Y-%m-%d %H:%M:%S', event_datetime) AS event_datetime FROM typed_ids ORDER BY id"),
		expect: []string{
			"/r/^┌.*┐$",
			"/r/^│ ROWNUM │ ID │ EVENT_BOOL │ EVENT_INTEGER │ EVENT_REAL │ EVENT_TEXT  │ EVENT_BLOB_HEX │ EVENT_DATETIME\\s*│$",
			"/r/^├.*┤$",
			"/r/^│\\s+1 │\\s+1 │ (true|1)\\s+│\\s+42\\s+│\\s+3\\.25\\s+│ sqlite-text │ 0A0B0C\\s+│ 2026-03-14 05:29:01 │$",
			"/r/^└.*┘$",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_del_sqlite",
		args: append(shellArgs, "bridge", "del", "br-sqlite"),
		expect: []string{
			"Deleted.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_list_after_del",
		args: append(shellArgs, "bridge", "list"),
		expect: []string{
			"┌────────┬────┬──────┬───────────┬──────────────┬──────┬────────────┐",
			"│ ROWNUM │ ID │ NAME │ IS_PUBLIC │ ALLOWED_USER │ TYPE │ CONNECTION │",
			"├────────┼────┼──────┼───────────┼──────────────┼──────┼────────────┤",
			"└────────┴────┴──────┴───────────┴──────────────┴──────┴────────────┘",
		},
	}.runShellTestCase(t)
}

func shellBridgePostgresTest(t *testing.T, dsn string) {
	ShellTestCase{
		name: "bridge_list",
		args: append(shellArgs, "bridge", "list"),
		expect: []string{
			"┌────────┬────┬──────┬───────────┬──────────────┬──────┬────────────┐",
			"│ ROWNUM │ ID │ NAME │ IS_PUBLIC │ ALLOWED_USER │ TYPE │ CONNECTION │",
			"├────────┼────┼──────┼───────────┼──────────────┼──────┼────────────┤",
			"└────────┴────┴──────┴───────────┴──────────────┴──────┴────────────┘",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_add_postgres",
		args: append(shellArgs, "bridge", "add", "br-postgres", "--type", "postgres", dsn),
		expect: []string{
			"Adding bridge... br-postgres type: postgres path: " + dsn,
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_list_after_add",
		args: append(shellArgs, "bridge", "list"),
		expect: []string{
			"┌────────┬────┬─────────────┬───────────┬──────────────┬──────────┬─────────────────────────────────────────────────────────────────────────────────┐",
			"│ ROWNUM │ ID │ NAME        │ IS_PUBLIC │ ALLOWED_USER │ TYPE     │ CONNECTION                                                                      │",
			"├────────┼────┼─────────────┼───────────┼──────────────┼──────────┼─────────────────────────────────────────────────────────────────────────────────┤",
			"/r/^│\\s+1 │\\s+\\d+ │ br-postgres │ false     │ NULL         │ postgres │ " + dsn + " │",
			"└────────┴────┴─────────────┴───────────┴──────────────┴──────────┴─────────────────────────────────────────────────────────────────────────────────┘",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_test_postgres",
		args: append(shellArgs, "bridge", "test", "br-postgres"),
		expect: []string{
			"Testing bridge... br-postgres",
			"OK.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_postgres_create_table",
		args: append(shellArgs, "bridge", "exec", "br-postgres", "CREATE TABLE IF NOT EXISTS ids(id SERIAL PRIMARY KEY, memo TEXT)"),
		expect: []string{
			"executed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_postgres_insert_1",
		args: append(shellArgs, "bridge", "exec", "br-postgres", "INSERT INTO ids(memo) VALUES('pg-1')"),
		expect: []string{
			"executed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_postgres_insert_2",
		args: append(shellArgs, "bridge", "exec", "br-postgres", "INSERT INTO ids(memo) VALUES('pg-2')"),
		expect: []string{
			"executed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_postgres_query",
		args: append(shellArgs, "bridge", "query", "br-postgres", "SELECT * FROM ids ORDER BY id"),
		expect: []string{
			"┌────────┬────┬──────┐",
			"│ ROWNUM │ ID │ MEMO │",
			"├────────┼────┼──────┤",
			"│      1 │  1 │ pg-1 │",
			"│      2 │  2 │ pg-2 │",
			"└────────┴────┴──────┘",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_postgres_create_supported_table",
		args: append(shellArgs, "bridge", "exec", "br-postgres", "CREATE TABLE IF NOT EXISTS typed_ids(id SERIAL PRIMARY KEY, event_bool BOOLEAN, event_int INTEGER, event_bigint BIGINT, event_real REAL, event_text TEXT, event_uuid UUID, event_date DATE, event_timestamp TIMESTAMP, event_timestamptz TIMESTAMPTZ)"),
		expect: []string{
			"executed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_postgres_insert_supported_row",
		args: append(shellArgs, "bridge", "exec", "br-postgres", "INSERT INTO typed_ids(event_bool, event_int, event_bigint, event_real, event_text, event_uuid, event_date, event_timestamp, event_timestamptz) VALUES(TRUE, 42, 4200000000, 3.25, 'pg-text', '550e8400-e29b-41d4-a716-446655440000', DATE '2026-03-14', TIMESTAMP '2026-03-14 05:29:01', TIMESTAMPTZ '2026-03-14 05:29:01+00')"),
		expect: []string{
			"executed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_postgres_query_supported_types",
		args: append(shellArgs, "bridge", "query", "br-postgres", "SELECT id, event_bool, event_int, event_bigint, event_real, event_text, event_uuid::text AS event_uuid, TO_CHAR(event_date, 'YYYY-MM-DD') AS event_date, TO_CHAR(event_timestamp, 'YYYY-MM-DD HH24:MI:SS') AS event_timestamp, TO_CHAR(event_timestamptz AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS') AS event_timestamptz FROM typed_ids ORDER BY id"),
		expect: []string{
			"/r/^┌.*┐$",
			"/r/^│ ROWNUM │ ID │ EVENT_BOOL │ EVENT_INT │ EVENT_BIGINT │ EVENT_REAL │ EVENT_TEXT │ EVENT_UUID\\s+│ EVENT_DATE │ EVENT_TIMESTAMP\\s+│ EVENT_TIMESTAMPTZ\\s+│$",
			"/r/^├.*┤$",
			"/r/^│\\s+1 │\\s+1 │ true\\s+│\\s+42\\s+│\\s+(4200000000|4\\.2e\\+09)\\s+│\\s+3\\.25\\s+│ pg-text\\s+│ 550e8400-e29b-41d4-a716-446655440000 │ 2026-03-14 │ 2026-03-14 05:29:01 │ 2026-03-14 05:29:01 │$",
			"/r/^└.*┘$",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_postgres_query_timestamp_string",
		args: append(shellArgs, "bridge", "query", "br-postgres", "SELECT id, memo, TO_CHAR(TIMESTAMP '2026-03-14 05:29:01', 'YYYY-MM-DD HH24:MI:SS') AS ts FROM ids WHERE id = 1 ORDER BY id"),
		expect: []string{
			"/r/^┌.*┐$",
			"/r/^│ ROWNUM │ ID │ MEMO │ TS\\s*│$",
			"/r/^├.*┤$",
			"/r/^│\\s+1 │\\s+1 │ pg-1 │ 2026-03-14 05:29:01 │$",
			"/r/^└.*┘$",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_postgres_query_null_timestamp",
		args: append(shellArgs, "bridge", "query", "br-postgres", "SELECT id, memo, CAST(NULL AS TIMESTAMP) AS ts FROM ids WHERE id = 1 ORDER BY id"),
		expect: []string{
			"/r/^┌.*┐$",
			"/r/^│ ROWNUM │ ID │ MEMO │ TS\\s*│$",
			"/r/^├.*┤$",
			"/r/^│\\s+1 │\\s+1 │ pg-1 │ NULL\\s*│$",
			"/r/^└.*┘$",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_postgres_query_no_rows",
		args: append(shellArgs, "bridge", "query", "br-postgres", "SELECT * FROM ids WHERE id < 0 ORDER BY id"),
		expect: []string{
			"┌────────┬────┬──────┐",
			"│ ROWNUM │ ID │ MEMO │",
			"├────────┼────┼──────┤",
			"└────────┴────┴──────┘",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_del_postgres",
		args: append(shellArgs, "bridge", "del", "br-postgres"),
		expect: []string{
			"Deleted.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_list_after_del",
		args: append(shellArgs, "bridge", "list"),
		expect: []string{
			"┌────────┬────┬──────┬───────────┬──────────────┬──────┬────────────┐",
			"│ ROWNUM │ ID │ NAME │ IS_PUBLIC │ ALLOWED_USER │ TYPE │ CONNECTION │",
			"├────────┼────┼──────┼───────────┼──────────────┼──────┼────────────┤",
			"└────────┴────┴──────┴───────────┴──────────────┴──────┴────────────┘",
		},
	}.runShellTestCase(t)
}

func shellBridgeMSSqlTest(t *testing.T, dsn string) {
	ShellTestCase{
		name: "bridge_list",
		args: append(shellArgs, "bridge", "list"),
		expect: []string{
			"┌────────┬────┬──────┬───────────┬──────────────┬──────┬────────────┐",
			"│ ROWNUM │ ID │ NAME │ IS_PUBLIC │ ALLOWED_USER │ TYPE │ CONNECTION │",
			"├────────┼────┼──────┼───────────┼──────────────┼──────┼────────────┤",
			"└────────┴────┴──────┴───────────┴──────────────┴──────┴────────────┘",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_add_mssql",
		args: append(shellArgs, "bridge", "add", "br-ms", "--type", "mssql", dsn),
		expect: []string{
			"Adding bridge... br-ms type: mssql path: " + dsn,
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_list_after_add",
		args: append(shellArgs, "bridge", "list"),
		expect: []string{
			"┌────────┬────┬───────┬───────────┬──────────────┬───────┬──────────────────────────────────────────────────────────────────────────────────────────┐",
			"│ ROWNUM │ ID │ NAME  │ IS_PUBLIC │ ALLOWED_USER │ TYPE  │ CONNECTION                                                                               │",
			"├────────┼────┼───────┼───────────┼──────────────┼───────┼──────────────────────────────────────────────────────────────────────────────────────────┤",
			"/r/^│\\s+1 │\\s+\\d+ │ br-ms │ false     │ NULL         │ mssql │ " + dsn + " │",
			"└────────┴────┴───────┴───────────┴──────────────┴───────┴──────────────────────────────────────────────────────────────────────────────────────────┘",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_test_mssql",
		args: append(shellArgs, "bridge", "test", "br-ms"),
		expect: []string{
			"Testing bridge... br-ms",
			"OK.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_mssql_create_table",
		args: append(shellArgs, "bridge", "exec", "br-ms", `
				CREATE TABLE ids(
					id INT NOT NULL PRIMARY KEY,
					company VARCHAR(50) UNIQUE NOT NULL,
					discount REAL,
					pricePlan NUMERIC(7,2),
					code BINARY,
					memo TEXT,
					created_on DATETIME NOT NULL,
					CONSTRAINT uk_company UNIQUE(company)
				)
			`),
		expect: []string{
			"executed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_mssql_insert_1",
		args: append(shellArgs, "bridge", "exec", "br-ms", "INSERT INTO ids(id, company, discount, pricePlan, code, memo, created_on) "+
			"VALUES(1, 'acme', 0.1, 100.00, 0x01, 'ms-1', '2026-03-14 05:29:01')"),
		expect: []string{
			"executed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_mssql_insert_2",
		args: append(shellArgs, "bridge", "exec", "br-ms", "INSERT INTO ids(id, company, memo, created_on) VALUES(2, 'company', 'ms-2', '2026-03-14 05:29:01')"),
		expect: []string{
			"executed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_mssql_query",
		args: append(shellArgs, "bridge", "query", "br-ms", "SELECT * FROM ids ORDER BY id"),
		expect: []string{
			"┌────────┬────┬─────────┬──────────┬───────────┬──────┬──────┬──────────────────────┐",
			"│ ROWNUM │ ID │ COMPANY │ DISCOUNT │ PRICEPLAN │ CODE │ MEMO │ CREATED_ON           │",
			"├────────┼────┼─────────┼──────────┼───────────┼──────┼──────┼──────────────────────┤",
			"│      1 │  1 │ acme    │ 0.1      │ 100       │ AQ== │ ms-1 │ 2026-03-14T05:29:01Z │",
			"│      2 │  2 │ company │ NULL     │ NULL      │ NULL │ ms-2 │ 2026-03-14T05:29:01Z │",
			"└────────┴────┴─────────┴──────────┴───────────┴──────┴──────┴──────────────────────┘",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_mssql_create_supported_table",
		args: append(shellArgs, "bridge", "exec", "br-ms", "CREATE TABLE typed_ids(id INT NOT NULL PRIMARY KEY, event_smallint SMALLINT NULL, event_decimal DECIMAL(10,2) NULL, event_real REAL NULL, event_varchar VARCHAR(100) NULL, event_text TEXT NULL, event_datetime DATETIME NULL)"),
		expect: []string{
			"executed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_mssql_insert_supported_row",
		args: append(shellArgs, "bridge", "exec", "br-ms", "INSERT INTO typed_ids(id, event_smallint, event_decimal, event_real, event_varchar, event_text, event_datetime) VALUES(1, 7, 123.45, 9.5, 'ms-varchar', 'ms-text', '2026-03-14 05:29:01')"),
		expect: []string{
			"executed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_mssql_query_supported_types",
		args: append(shellArgs, "bridge", "query", "br-ms", "SELECT id, event_smallint, event_decimal, event_real, event_varchar, event_text, CONVERT(VARCHAR(19), event_datetime, 120) AS event_datetime FROM typed_ids ORDER BY id"),
		expect: []string{
			"/r/^┌.*┐$",
			"/r/^│ ROWNUM │ ID │ EVENT_SMALLINT │ EVENT_DECIMAL │ EVENT_REAL │ EVENT_VARCHAR │ EVENT_TEXT │ EVENT_DATETIME\\s*│$",
			"/r/^├.*┤$",
			"/r/^│\\s+1 │\\s+1 │\\s+7\\s+│\\s+123\\.45\\s+│\\s+9\\.5\\s+│ ms-varchar\\s+│ ms-text\\s+│ 2026-03-14 05:29:01 │$",
			"/r/^└.*┘$",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_mssql_query_null_datetime",
		args: append(shellArgs, "bridge", "query", "br-ms", "SELECT id, memo, CAST(NULL AS DATETIME) AS dt FROM ids WHERE id = 1 ORDER BY id"),
		expect: []string{
			"/r/^┌.*┐$",
			"/r/^│ ROWNUM │ ID │ MEMO │ DT\\s*│$",
			"/r/^├.*┤$",
			"/r/^│\\s+1 │\\s+1 │ ms-1 │ NULL\\s*│$",
			"/r/^└.*┘$",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_mssql_query_no_rows",
		args: append(shellArgs, "bridge", "query", "br-ms", "SELECT * FROM ids WHERE id < 0 ORDER BY id"),
		expect: []string{
			"┌────────┬────┬─────────┬──────────┬───────────┬──────┬──────┬────────────┐",
			"│ ROWNUM │ ID │ COMPANY │ DISCOUNT │ PRICEPLAN │ CODE │ MEMO │ CREATED_ON │",
			"├────────┼────┼─────────┼──────────┼───────────┼──────┼──────┼────────────┤",
			"└────────┴────┴─────────┴──────────┴───────────┴──────┴──────┴────────────┘",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_del_mssql",
		args: append(shellArgs, "bridge", "del", "br-ms"),
		expect: []string{
			"Deleted.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_list_after_del",
		args: append(shellArgs, "bridge", "list"),
		expect: []string{
			"┌────────┬────┬──────┬───────────┬──────────────┬──────┬────────────┐",
			"│ ROWNUM │ ID │ NAME │ IS_PUBLIC │ ALLOWED_USER │ TYPE │ CONNECTION │",
			"├────────┼────┼──────┼───────────┼──────────────┼──────┼────────────┤",
			"└────────┴────┴──────┴───────────┴──────────────┴──────┴────────────┘",
		},
	}.runShellTestCase(t)
}

func shellBridgeMySqlTest(t *testing.T, dsn string) {
	ShellTestCase{
		name: "bridge_list",
		args: append(shellArgs, "bridge", "list"),
		expect: []string{
			"┌────────┬────┬──────┬───────────┬──────────────┬──────┬────────────┐",
			"│ ROWNUM │ ID │ NAME │ IS_PUBLIC │ ALLOWED_USER │ TYPE │ CONNECTION │",
			"├────────┼────┼──────┼───────────┼──────────────┼──────┼────────────┤",
			"└────────┴────┴──────┴───────────┴──────────────┴──────┴────────────┘",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_add_mysql",
		args: append(shellArgs, "bridge", "add", "br-my", "--type", "mysql", dsn),
		expect: []string{
			"Adding bridge... br-my type: mysql path: " + dsn,
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_list_after_add",
		args: append(shellArgs, "bridge", "list"),
		expect: []string{
			"┌────────┬────┬───────┬───────────┬──────────────┬───────┬──────────────────────────────────────────────────────┐",
			"│ ROWNUM │ ID │ NAME  │ IS_PUBLIC │ ALLOWED_USER │ TYPE  │ CONNECTION                                           │",
			"├────────┼────┼───────┼───────────┼──────────────┼───────┼──────────────────────────────────────────────────────┤",
			"/r/^│\\s+1 │\\s+\\d+ │ br-my │ false     │ NULL         │ mysql │ \\S+ │$",
			"└────────┴────┴───────┴───────────┴──────────────┴───────┴──────────────────────────────────────────────────────┘",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_test_mysql",
		args: append(shellArgs, "bridge", "test", "br-my"),
		expect: []string{
			"Testing bridge... br-my",
			"OK.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_mysql_create_table",
		args: append(shellArgs, "bridge", "exec", "br-my", "CREATE TABLE IF NOT EXISTS ids(id INT NOT NULL AUTO_INCREMENT PRIMARY KEY, memo TEXT, event_date DATE, event_datetime DATETIME, event_timestamp TIMESTAMP NULL)"),
		expect: []string{
			"executed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_mysql_insert_1",
		args: append(shellArgs, "bridge", "exec", "br-my", "INSERT INTO ids(memo, event_date, event_datetime, event_timestamp) VALUES('my-1', '2026-03-14', '2026-03-14 05:29:01', '2026-03-14 05:29:01')"),
		expect: []string{
			"executed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_mysql_insert_2",
		args: append(shellArgs, "bridge", "exec", "br-my", "INSERT INTO ids(memo, event_date, event_datetime, event_timestamp) VALUES('my-2', '2026-03-15', '2026-03-15 06:30:02', '2026-03-15 06:30:02')"),
		expect: []string{
			"executed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_mysql_insert_3_null_timestamp",
		args: append(shellArgs, "bridge", "exec", "br-my", "INSERT INTO ids(memo, event_date, event_datetime, event_timestamp) VALUES('my-3', '2026-03-16', '2026-03-16 07:31:03', NULL)"),
		expect: []string{
			"executed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_mysql_query",
		args: append(shellArgs, "bridge", "query", "br-my", "SELECT id, memo, DATE_FORMAT(event_date, '%Y-%m-%d') AS dt, DATE_FORMAT(event_datetime, '%Y-%m-%d %H:%i:%s') AS dttm, DATE_FORMAT(event_timestamp, '%Y-%m-%d %H:%i:%s') AS ts FROM ids ORDER BY id"),
		expect: []string{
			"/r/^┌.*┐$",
			"/r/^│ ROWNUM │ ID │ MEMO │ DT\\s+│ DTTM\\s+│ TS\\s+│$",
			"/r/^├.*┤$",
			"/r/^│\\s+1 │\\s+1 │ my-1 │ 2026-03-14 │ 2026-03-14 05:29:01 │ 2026-03-14 05:29:01 │$",
			"/r/^│\\s+2 │\\s+2 │ my-2 │ 2026-03-15 │ 2026-03-15 06:30:02 │ 2026-03-15 06:30:02 │$",
			"/r/^│\\s+3 │\\s+3 │ my-3 │ 2026-03-16 │ 2026-03-16 07:31:03 │ NULL\\s*│$",
			"/r/^└.*┘$",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_mysql_create_supported_table",
		args: append(shellArgs, "bridge", "exec", "br-my", "CREATE TABLE IF NOT EXISTS typed_ids(id INT NOT NULL AUTO_INCREMENT PRIMARY KEY, event_bigint BIGINT, event_int INT, event_smallint SMALLINT, event_double DOUBLE, event_varchar VARCHAR(64), event_char CHAR(4), event_text TEXT, event_blob BLOB, event_date DATE, event_datetime DATETIME, event_timestamp TIMESTAMP NULL)"),
		expect: []string{
			"executed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_mysql_insert_supported_row",
		args: append(shellArgs, "bridge", "exec", "br-my", "INSERT INTO typed_ids(event_bigint, event_int, event_smallint, event_double, event_varchar, event_char, event_text, event_blob, event_date, event_datetime, event_timestamp) VALUES(4200000000, 123456, 12, 3.5, 'my-varchar', 'ABCD', 'my-text', X'010203', '2026-03-14', '2026-03-14 05:29:01', '2026-03-14 05:29:01')"),
		expect: []string{
			"executed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_mysql_query_supported_types",
		args: append(shellArgs, "bridge", "query", "br-my", "SELECT id, event_bigint, event_int, event_smallint, event_double, event_varchar, event_char, event_text, TO_BASE64(event_blob) AS event_blob_b64, DATE_FORMAT(event_date, '%Y-%m-%d') AS event_date, DATE_FORMAT(event_datetime, '%Y-%m-%d %H:%i:%s') AS event_datetime, DATE_FORMAT(event_timestamp, '%Y-%m-%d %H:%i:%s') AS event_timestamp FROM typed_ids ORDER BY id"),
		expect: []string{
			"/r/^┌.*┐$",
			"/r/^│ ROWNUM │ ID │ EVENT_BIGINT │ EVENT_INT │ EVENT_SMALLINT │ EVENT_DOUBLE │ EVENT_VARCHAR │ EVENT_CHAR │ EVENT_TEXT │ EVENT_BLOB_B64 │ EVENT_DATE │ EVENT_DATETIME\\s+│ EVENT_TIMESTAMP\\s+│$",
			"/r/^├.*┤$",
			"/r/^│\\s+1 │\\s+1 │\\s+(4200000000|4\\.2e\\+09)\\s+│\\s+123456\\s+│\\s+12\\s+│\\s+3\\.5\\s+│ my-varchar\\s+│ ABCD\\s+│ my-text\\s+│ AQID\\s+│ 2026-03-14 │ 2026-03-14 05:29:01 │ 2026-03-14 05:29:01 │$",
			"/r/^└.*┘$",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_exec_mysql_query_no_rows",
		args: append(shellArgs, "bridge", "query", "br-my", "SELECT id, memo, DATE_FORMAT(event_date, '%Y-%m-%d') AS dt, DATE_FORMAT(event_datetime, '%Y-%m-%d %H:%i:%s') AS dttm, DATE_FORMAT(event_timestamp, '%Y-%m-%d %H:%i:%s') AS ts FROM ids WHERE id < 0 ORDER BY id"),
		expect: []string{
			"/r/^┌.*┐$",
			"/r/^│ ROWNUM │ ID │ MEMO │ DT\\s*│ DTTM\\s*│ TS\\s*│$",
			"/r/^├.*┤$",
			"/r/^└.*┘$",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_del_mysql",
		args: append(shellArgs, "bridge", "del", "br-my"),
		expect: []string{
			"Deleted.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_list_after_del",
		args: append(shellArgs, "bridge", "list"),
		expect: []string{
			"┌────────┬────┬──────┬───────────┬──────────────┬──────┬────────────┐",
			"│ ROWNUM │ ID │ NAME │ IS_PUBLIC │ ALLOWED_USER │ TYPE │ CONNECTION │",
			"├────────┼────┼──────┼───────────┼──────────────┼──────┼────────────┤",
			"└────────┴────┴──────┴───────────┴──────────────┴──────┴────────────┘",
		},
	}.runShellTestCase(t)
}

func shellBridgeMqttTest(t *testing.T, broker string) {
	ShellTestCase{
		name: "bridge_list",
		args: append(shellArgs, "bridge", "list"),
		expect: []string{
			"┌────────┬────┬──────┬───────────┬──────────────┬──────┬────────────┐",
			"│ ROWNUM │ ID │ NAME │ IS_PUBLIC │ ALLOWED_USER │ TYPE │ CONNECTION │",
			"├────────┼────┼──────┼───────────┼──────────────┼──────┼────────────┤",
			"└────────┴────┴──────┴───────────┴──────────────┴──────┴────────────┘",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_add_mqtt",
		args: append(shellArgs, "bridge", "add", "br-mqtt", "--type", "mqtt", fmt.Sprintf("broker=%s", broker)),
		expect: []string{
			"Adding bridge... br-mqtt type: mqtt path: " + fmt.Sprintf("broker=%s", broker),
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_list_after_add",
		args: append(shellArgs, "bridge", "list"),
		expect: []string{
			"┌────────┬────┬─────────┬───────────┬──────────────┬──────┬────────────────────────┐",
			"│ ROWNUM │ ID │ NAME    │ IS_PUBLIC │ ALLOWED_USER │ TYPE │ CONNECTION             │",
			"├────────┼────┼─────────┼───────────┼──────────────┼──────┼────────────────────────┤",
			"/r/^│\\s+1 │\\s+\\d+ │ br-mqtt │ false     │ NULL         │ mqtt │ broker=" + strings.ReplaceAll(broker, "?", "\\?") + " │",
			"└────────┴────┴─────────┴───────────┴──────────────┴──────┴────────────────────────┘",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "subscriber_add",
		args: append(shellArgs, "subscriber", "add", "--autostart", "--qos", "1", "sub-mqtt", "br-mqtt", "test/topic", "db/write/example"),
		expect: []string{
			"Subscriber 'sub-mqtt' added successfully.",
		},
	}.runShellTestCase(t)
	mqttSubscriber, err := httpServer.authServer.models.LoadSubscriber(contextWithModelUser(context.Background(), "sys"), "sub-mqtt")
	require.NoError(t, err)
	mqttSubscriberId := strconv.FormatInt(mqttSubscriber.Id, 10)
	ShellTestCase{
		name:   "wait_for_mqtt_subscribe",
		args:   append(shellArgs, "sleep", "3"), // wait for data to arrive and be processed
		expect: []string{},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "subscriber_list_after_add",
		args: append(shellArgs, "subscriber", "list"),
		expect: []string{
			"┌────────┬────┬──────────┬─────────┬────────────┬──────────────────┬───────────┬─────────┐",
			"│ ROWNUM │ ID │ NAME     │ BRIDGE  │ TOPIC      │ DESTINATION      │ AUTOSTART │ STATE   │",
			"├────────┼────┼──────────┼─────────┼────────────┼──────────────────┼───────────┼─────────┤",
			"/r/^│\\s+1 │\\s+" + mqttSubscriberId + " │ SUB-MQTT │ br-mqtt │ test/topic │ db/write/example │ YES       │ RUNNING │",
			"└────────┴────┴──────────┴─────────┴────────────┴──────────────────┴───────────┴─────────┘",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "mqtt_pub",
		args: append(shellArgs, "mqtt_pub",
			"--broker", broker,
			"--topic", "test/topic",
			"--message", `[["mqtt-test",1773466141000000000,42],["mqtt-test",1773466142000000000,43]]`),
		expect: []string{},
	}.runShellTestCase(t)
	ShellTestCase{
		name:   "wait_for_mqtt_publish",
		args:   append(shellArgs, "sleep", "3"), // wait for data to arrive and be processed
		expect: []string{},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "mqtt_pub_result",
		args: append(shellArgs, "sql", "--tz", "GMT", "SELECT * FROM example WHERE name='mqtt-test' ORDER BY time"),
		expect: []string{
			"┌────────┬───────────┬─────────────────────┬───────┐",
			"│ ROWNUM │ NAME      │ TIME                │ VALUE │",
			"├────────┼───────────┼─────────────────────┼───────┤",
			"│      1 │ mqtt-test │ 2026-03-14 05:29:01 │    42 │",
			"│      2 │ mqtt-test │ 2026-03-14 05:29:02 │    43 │",
			"└────────┴───────────┴─────────────────────┴───────┘",
			"2 rows selected.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "mqtt_pub_clean",
		args: append(shellArgs, "sql", "DELETE FROM example WHERE name='mqtt-test'"),
		expect: []string{
			"2 rows deleted.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "subscriber_stop",
		args: append(shellArgs, "subscriber", "stop", mqttSubscriberId),
		expect: []string{
			"Subscriber '" + mqttSubscriberId + "' stopped successfully.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "subscriber_list_after_stop",
		args: append(shellArgs, "subscriber", "list"),
		expect: []string{
			"┌────────┬────┬──────────┬─────────┬────────────┬──────────────────┬───────────┬───────┐",
			"│ ROWNUM │ ID │ NAME     │ BRIDGE  │ TOPIC      │ DESTINATION      │ AUTOSTART │ STATE │",
			"├────────┼────┼──────────┼─────────┼────────────┼──────────────────┼───────────┼───────┤",
			"/r/^│\\s+1 │\\s+" + mqttSubscriberId + " │ SUB-MQTT │ br-mqtt │ test/topic │ db/write/example │ YES       │ STOP  │",
			"└────────┴────┴──────────┴─────────┴────────────┴──────────────────┴───────────┴───────┘",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "subscriber_del",
		args: append(shellArgs, "subscriber", "del", mqttSubscriberId),
		expect: []string{
			"Subscriber '" + mqttSubscriberId + "' deleted successfully.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_del_mqtt",
		args: append(shellArgs, "bridge", "del", "br-mqtt"),
		expect: []string{
			"Deleted.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_list_after_del",
		args: append(shellArgs, "bridge", "list"),
		expect: []string{
			"┌────────┬────┬──────┬───────────┬──────────────┬──────┬────────────┐",
			"│ ROWNUM │ ID │ NAME │ IS_PUBLIC │ ALLOWED_USER │ TYPE │ CONNECTION │",
			"├────────┼────┼──────┼───────────┼──────────────┼──────┼────────────┤",
			"└────────┴────┴──────┴───────────┴──────────────┴──────┴────────────┘",
		},
	}.runShellTestCase(t)
}

func shellBridgeNatsTest(t *testing.T, natsHostPort string) {
	ShellTestCase{
		name: "bridge_list",
		args: append(shellArgs, "bridge", "list"),
		expect: []string{
			"┌────────┬────┬──────┬───────────┬──────────────┬──────┬────────────┐",
			"│ ROWNUM │ ID │ NAME │ IS_PUBLIC │ ALLOWED_USER │ TYPE │ CONNECTION │",
			"├────────┼────┼──────┼───────────┼──────────────┼──────┼────────────┤",
			"└────────┴────┴──────┴───────────┴──────────────┴──────┴────────────┘",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_add_nats",
		args: append(shellArgs, "bridge", "add", "br-nats", "--type", "nats", fmt.Sprintf("server=%s name=nats-client", natsHostPort)),
		expect: []string{
			"Adding bridge... br-nats type: nats path: " + fmt.Sprintf("server=%s name=nats-client", natsHostPort),
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_list_after_add",
		args: append(shellArgs, "bridge", "list"),
		expect: []string{
			"┌────────┬────┬─────────┬───────────┬──────────────┬──────┬─────────────────────────────────────────┐",
			"│ ROWNUM │ ID │ NAME    │ IS_PUBLIC │ ALLOWED_USER │ TYPE │ CONNECTION                              │",
			"├────────┼────┼─────────┼───────────┼──────────────┼──────┼─────────────────────────────────────────┤",
			"/r/^│\\s+1 │\\s+\\d+ │ br-nats │ false     │ NULL         │ nats │ server=" + natsHostPort + " name=nats-client │",
			"└────────┴────┴─────────┴───────────┴──────────────┴──────┴─────────────────────────────────────────┘",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "subscriber_add",
		args: append(shellArgs, "subscriber", "add", "--autostart", "sub-nats", "br-nats", "iot.sensor", "db/write/example"),
		expect: []string{
			"Subscriber 'sub-nats' added successfully.",
		},
	}.runShellTestCase(t)
	natsSubscriber, err := httpServer.authServer.models.LoadSubscriber(contextWithModelUser(context.Background(), "sys"), "sub-nats")
	require.NoError(t, err)
	natsSubscriberId := strconv.FormatInt(natsSubscriber.Id, 10)
	ShellTestCase{
		name:   "wait_for_nats_subscribe", // wait for subscriber to start and subscribe before publishing
		args:   append(shellArgs, "sleep", "3"),
		expect: []string{},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "subscriber_list_after_add",
		args: append(shellArgs, "subscriber", "list"),
		expect: []string{
			"┌────────┬────┬──────────┬─────────┬────────────┬──────────────────┬───────────┬─────────┐",
			"│ ROWNUM │ ID │ NAME     │ BRIDGE  │ TOPIC      │ DESTINATION      │ AUTOSTART │ STATE   │",
			"├────────┼────┼──────────┼─────────┼────────────┼──────────────────┼───────────┼─────────┤",
			"/r/^│\\s+1 │\\s+" + natsSubscriberId + " │ SUB-NATS │ br-nats │ iot.sensor │ db/write/example │ YES       │ RUNNING │",
			"└────────┴────┴──────────┴─────────┴────────────┴──────────────────┴───────────┴─────────┘",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "nats_pub",
		args: append(shellArgs, "nats_pub",
			"--broker", natsHostPort,
			"--topic", "iot.sensor",
			"--message", `[["nats-test",1773466141000000000,42],["nats-test",1773466142000000000,43]]`),
		expect: []string{},
	}.runShellTestCase(t)
	ShellTestCase{
		name:   "wait_for_nats_publish",
		args:   append(shellArgs, "sleep", "3"), // wait for data to arrive and be processed
		expect: []string{},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "nats_pub_result",
		args: append(shellArgs, "sql", "--tz", "GMT", "SELECT * FROM example WHERE name='nats-test' ORDER BY time"),
		expect: []string{
			"┌────────┬───────────┬─────────────────────┬───────┐",
			"│ ROWNUM │ NAME      │ TIME                │ VALUE │",
			"├────────┼───────────┼─────────────────────┼───────┤",
			"│      1 │ nats-test │ 2026-03-14 05:29:01 │    42 │",
			"│      2 │ nats-test │ 2026-03-14 05:29:02 │    43 │",
			"└────────┴───────────┴─────────────────────┴───────┘",
			"2 rows selected.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "nats_pub_clean",
		args: append(shellArgs, "sql", "DELETE FROM example WHERE name='nats-test'"),
		expect: []string{
			"2 rows deleted.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "subscriber_stop",
		args: append(shellArgs, "subscriber", "stop", natsSubscriberId),
		expect: []string{
			"Subscriber '" + natsSubscriberId + "' stopped successfully.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "subscriber_list_after_stop",
		args: append(shellArgs, "subscriber", "list"),
		expect: []string{
			"┌────────┬────┬──────────┬─────────┬────────────┬──────────────────┬───────────┬───────┐",
			"│ ROWNUM │ ID │ NAME     │ BRIDGE  │ TOPIC      │ DESTINATION      │ AUTOSTART │ STATE │",
			"├────────┼────┼──────────┼─────────┼────────────┼──────────────────┼───────────┼───────┤",
			"/r/^│\\s+1 │\\s+" + natsSubscriberId + " │ SUB-NATS │ br-nats │ iot.sensor │ db/write/example │ YES       │ STOP  │",
			"└────────┴────┴──────────┴─────────┴────────────┴──────────────────┴───────────┴───────┘",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "subscriber_del",
		args: append(shellArgs, "subscriber", "del", natsSubscriberId),
		expect: []string{
			"Subscriber '" + natsSubscriberId + "' deleted successfully.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_del_nats",
		args: append(shellArgs, "bridge", "del", "br-nats"),
		expect: []string{
			"Deleted.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "bridge_list_after_del",
		args: append(shellArgs, "bridge", "list"),
		expect: []string{
			"┌────────┬────┬──────┬───────────┬──────────────┬──────┬────────────┐",
			"│ ROWNUM │ ID │ NAME │ IS_PUBLIC │ ALLOWED_USER │ TYPE │ CONNECTION │",
			"├────────┼────┼──────┼───────────┼──────────────┼──────┼────────────┤",
			"└────────┴────┴──────┴───────────┴──────────────┴──────┴────────────┘",
		},
	}.runShellTestCase(t)
}

func TestShellTimer(t *testing.T) {
	ShellTestCase{

		name: "timer_list",
		args: append(shellArgs, "timer", "list"),
		expect: []string{
			"┌────────┬────┬──────┬──────┬─────┬───────────┬───────────────────┬───────┐",
			"│ ROWNUM │ ID │ NAME │ SPEC │ TQL │ AUTOSTART │ CONTINUE ON ERROR │ STATE │",
			"├────────┼────┼──────┼──────┼─────┼───────────┼───────────────────┼───────┤",
			"└────────┴────┴──────┴──────┴─────┴───────────┴───────────────────┴───────┘",
		},
	}.runShellTestCase(t)
}

func TestShellKey(t *testing.T) {
	const keyName = "shell_key_test"
	var keyID int64
	t.Cleanup(func() {
		if keyID != 0 {
			args := append(shellArgs, "key", "del", strconv.FormatInt(keyID, 10))
			_ = exec.Command(args[0], args[1:]...).Run()
		}
	})

	ShellTestCase{
		name: "key_list",
		args: append(shellArgs, "key", "list"),
		expect: []string{
			"┌────────┬────┬──────┬──────────────────┬─────────────────┐",
			"│ ROWNUM │ ID │ NAME │ NOT VALID BEFORE │ NOT VALID AFTER │",
			"├────────┼────┼──────┼──────────────────┼─────────────────┤",
			"└────────┴────┴──────┴──────────────────┴─────────────────┘",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "key_gen_ecdsa",
		args: append(shellArgs, "key", "gen", "-t", "ecdsa", keyName),
		expectFunc: func(t *testing.T, output string) error {
			require.NotContains(t, output, "Error generating key:")
			require.Contains(t, output, "BEGIN CERTIFICATE")
			require.Contains(t, output, "PRIVATE KEY")
			matches := regexp.MustCompile(`(?m)^id=(\d+)$`).FindStringSubmatch(output)
			require.Len(t, matches, 2, "output:\n%s", output)
			var err error
			keyID, err = strconv.ParseInt(matches[1], 10, 64)
			return err
		},
	}.runShellTestCase(t)
	require.NotZero(t, keyID)

	ShellTestCase{
		name: "key_list_after_gen",
		args: append(shellArgs, "key", "list", "--format", "csv"),
		expectFunc: func(t *testing.T, output string) error {
			require.Contains(t, output, keyName)
			require.Contains(t, output, strconv.FormatInt(keyID, 10))
			return nil
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "key_del",
		args: append(shellArgs, "key", "del", strconv.FormatInt(keyID, 10)),
		expect: []string{
			"Key deleted successfully.",
		},
	}.runShellTestCase(t)

	keyID = 0
	ShellTestCase{
		name: "key_list_after_del",
		args: append(shellArgs, "key", "list", "--format", "csv"),
		expectFunc: func(t *testing.T, output string) error {
			require.NotContains(t, output, keyName)
			return nil
		},
	}.runShellTestCase(t)
}

func TestShellToken(t *testing.T) {
	const tokenName = "shell_token_test"
	var tokenID int64
	t.Cleanup(func() {
		if tokenID != 0 {
			args := append(shellArgs, "token", "del", strconv.FormatInt(tokenID, 10))
			_ = exec.Command(args[0], args[1:]...).Run()
		}
	})

	ShellTestCase{
		name: "token_gen",
		args: append(shellArgs, "token", "gen", tokenName),
		expectFunc: func(t *testing.T, output string) error {
			require.NotContains(t, output, "Error:")
			for _, field := range strings.Fields(output) {
				id, _, ok := ParseApiToken(field)
				if ok {
					tokenID = id
					break
				}
			}
			require.NotZero(t, tokenID, "output:\n%s", output)
			return nil
		},
	}.runShellTestCase(t)
	require.NotZero(t, tokenID)

	ShellTestCase{
		name: "token_list",
		args: append(shellArgs, "token", "list", "--format", "csv"),
		expectFunc: func(t *testing.T, output string) error {
			require.Contains(t, output, tokenName)
			require.Contains(t, output, strconv.FormatInt(tokenID, 10))
			return nil
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "token_del",
		args: append(shellArgs, "token", "del", strconv.FormatInt(tokenID, 10)),
		expect: []string{
			"Token deleted successfully.",
		},
	}.runShellTestCase(t)

	tokenID = 0
	ShellTestCase{
		name: "token_list_after_del",
		args: append(shellArgs, "token", "list", "--format", "csv"),
		expectFunc: func(t *testing.T, output string) error {
			require.NotContains(t, output, tokenName)
			return nil
		},
	}.runShellTestCase(t)
}

func TestShellRun(t *testing.T) {
	ShellTestCase{
		name:      "run_invalid_command",
		args:      append(shellArgs, "run", "invalid-command"),
		expectErr: "ENOENT: no such file or directory, open '/work/invalid-command'",
	}.runShellTestCase(t)
	ShellTestCase{
		name: "shell_run.txt",
		args: append(shellArgs, "run", "shell_run.txt"),
		expect: []string{
			"desc example",
			"┌────────┬────────┬──────────┬────────┬────────────┬───────┐",
			"│ ROWNUM │ COLUMN │ TYPE     │ LENGTH │ FLAG       │ INDEX │",
			"├────────┼────────┼──────────┼────────┼────────────┼───────┤",
			"│      1 │ NAME   │ varchar  │     40 │ tag name   │       │",
			"│      2 │ TIME   │ datetime │     31 │ base time  │       │",
			"│      3 │ VALUE  │ double   │     17 │ summarized │       │",
			"└────────┴────────┴──────────┴────────┴────────────┴───────┘",
			"",
			"INSERT INTO EXAMPLE VALUES('shell_run', 1773722371000000000, 1.234)",
			"a row inserted.",
			"",
			"exec table_flush(example)",
			"table flushed.",
			"",
			"sql --timeformat kitchen --tz Asia/Seoul -Z --no-pause",
			"SELECT",
			"    *",
			"FROM",
			"    EXAMPLE",
			"WHERE",
			"    NAME = 'shell_run'",
			"┌────────┬───────────┬──────────────────┬───────┐",
			"│ ROWNUM │ NAME      │ TIME(ASIA/SEOUL) │ VALUE │",
			"├────────┼───────────┼──────────────────┼───────┤",
			"│      1 │ shell_run │ 1:39PM           │ 1.234 │",
			"└────────┴───────────┴──────────────────┴───────┘",
			"a row selected.",
			"",
			"DELETE FROM EXAMPLE WHERE NAME = 'shell_run'",
			"a row deleted.",
			"",
		},
	}.runShellTestCase(t)
}

func TestShellSql(t *testing.T) {
	ShellTestCase{
		name:      "sql_invalid_query",
		args:      append(shellArgs, "sql", "SELECT * FROM non_existent_table"),
		expectErr: "MACHCLI-ERR-2025, Table NON_EXISTENT_TABLE does not exist.",
	}.runShellTestCase(t)
	ShellTestCase{
		name: "sql_valid_query",
		args: append(shellArgs, "sql", "SELECT 1 AS COL1, 'test' AS COL2"),
		expect: []string{
			"┌────────┬──────┬──────┐",
			"│ ROWNUM │ COL1 │ COL2 │",
			"├────────┼──────┼──────┤",
			"│      1 │    1 │ test │",
			"└────────┴──────┴──────┘",
			"a row selected.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "sql_crud_insert",
		args: append(shellArgs, "sql", "INSERT INTO example VALUES('my-crd', to_date('2023-08-03'), 1.2345)"),
		expect: []string{
			"a row inserted.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "sql_crud_flush",
		args: append(shellArgs, "sql", "EXEC table_flush(example)"),
		expect: []string{
			"table flushed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "sql_crud_select",
		args: append(shellArgs, "sql", "SELECT * FROM example WHERE name='my-crd'"),
		expect: []string{
			"┌────────┬────────┬─────────────────────┬────────┐",
			"│ ROWNUM │ NAME   │ TIME                │  VALUE │",
			"├────────┼────────┼─────────────────────┼────────┤",
			"│      1 │ my-crd │ 2023-08-03 00:00:00 │ 1.2345 │",
			"└────────┴────────┴─────────────────────┴────────┘",
			"a row selected.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "sql_crud_select",
		args: append(shellArgs, "SELECT time, value FROM example WHERE name='my-crd'"),
		expect: []string{
			"┌────────┬─────────────────────┬────────┐",
			"│ ROWNUM │ TIME                │  VALUE │",
			"├────────┼─────────────────────┼────────┤",
			"│      1 │ 2023-08-03 00:00:00 │ 1.2345 │",
			"└────────┴─────────────────────┴────────┘",
			"a row selected.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "sql_crud_delete",
		args: append(shellArgs, "sql", "DELETE FROM example WHERE name='my-crd'"),
		expect: []string{
			"a row deleted.",
			"",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "sql_crud_flush_after_delete",
		args: append(shellArgs, "EXEC table_flush(example)"),
		expect: []string{
			"table flushed.",
		},
	}.runShellTestCase(t)
	ShellTestCase{
		name: "sql_crud_select_after_delete",
		args: append(shellArgs, "SELECT count(*) FROM example WHERE name='my-crd'"),
		expect: []string{
			"┌────────┬──────────┐",
			"│ ROWNUM │ COUNT(*) │",
			"├────────┼──────────┤",
			"│      1 │        0 │",
			"└────────┴──────────┘",
			"a row selected.",
		},
	}.runShellTestCase(t)
}

func TestParseMachbaseAddress(t *testing.T) {
	t.Run("parses full address", func(t *testing.T) {
		host, port, user, pass, err := parseMachbaseAddress("machbase://sys:manager@127.0.0.1:5656")
		require.NoError(t, err)
		require.Equal(t, "127.0.0.1", host)
		require.Equal(t, 5656, port)
		require.Equal(t, "sys", user)
		require.Equal(t, "manager", pass)
	})

	t.Run("parses address without credentials", func(t *testing.T) {
		host, port, user, pass, err := parseMachbaseAddress("machbase://localhost:7777")
		require.NoError(t, err)
		require.Equal(t, "localhost", host)
		require.Equal(t, 7777, port)
		require.Equal(t, "", user)
		require.Equal(t, "", pass)
	})

	for _, tc := range []struct {
		name string
		addr string
	}{
		{name: "invalid scheme", addr: "http://127.0.0.1:5656"},
		{name: "missing host", addr: "machbase://"},
		{name: "missing port", addr: "machbase://127.0.0.1"},
		{name: "invalid port", addr: "machbase://127.0.0.1:abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, _, err := parseMachbaseAddress(tc.addr)
			require.Error(t, err)
			require.Contains(t, err.Error(), "invalid --data address for headless mode")
		})
	}
}

func TestLoadSqlScriptFile(t *testing.T) {
	t.Run("ignores comments and joins multi-line statements", func(t *testing.T) {
		input := strings.NewReader(`
# shell style comment
-- sql style comment

CREATE TABLE demo (
  id INTEGER,
  name VARCHAR(20)
);

INSERT INTO demo VALUES
(1, 'neo');
`)

		stmts, err := loadSqlScriptFile(input)
		require.NoError(t, err)
		require.Equal(t, []string{
			"CREATE TABLE demo ( id INTEGER, name VARCHAR(20) )",
			"INSERT INTO demo VALUES (1, 'neo')",
		}, stmts)
	})

	t.Run("drops unterminated trailing statement", func(t *testing.T) {
		stmts, err := loadSqlScriptFile(strings.NewReader("SELECT 1\n"))
		require.NoError(t, err)
		require.Empty(t, stmts)
	})
}

type coverageResult struct {
	err error
}

func (r *coverageResult) Err() error          { return r.err }
func (r *coverageResult) RowsAffected() int64 { return 1 }
func (r *coverageResult) Message() string     { return "ok" }

type coverageConn struct {
	execCount int
}

func (c *coverageConn) Close() error { return nil }
func (c *coverageConn) Exec(ctx context.Context, sqlText string, params ...any) *coverageResult {
	c.execCount++
	return &coverageResult{}
}
func (c *coverageConn) Query(ctx context.Context, sqlText string, params ...any) (*client.Rows, error) {
	panic("unexpected Query")
}
func (c *coverageConn) QueryRow(ctx context.Context, sqlText string, params ...any) *client.Row {
	panic("unexpected QueryRow")
}
func (c *coverageConn) Prepare(ctx context.Context, query string) (*client.Stmt, error) {
	panic("unexpected Prepare")
}
func (c *coverageConn) Appender(ctx context.Context, tableName string) (*client.Appender, error) {
	panic("unexpected Appender")
}
func (c *coverageConn) Explain(ctx context.Context, sqlText string, full bool) (string, error) {
	panic("unexpected Explain")
}

func coverageRunningServer(t *testing.T) *Server {
	t.Helper()
	require.NotNil(t, lastStartedServer)
	return lastStartedServer
}

func TestServerCoverage_ScheduleWrappers(t *testing.T) {
	svr := coverageRunningServer(t)
	ctx := contextWithModelUser(context.Background(), "sys")

	name := fmt.Sprintf("cov_timer_%d", time.Now().UnixNano())
	_, err := svr.addTimer(ctx, addTimerRequest{
		Name:      name,
		Spec:      "@every 1m",
		Command:   "definitely_not_existing_command",
		AutoStart: false,
	})
	require.Error(t, err)

	_, err = svr.listTimers(ctx)
	require.NoError(t, err)
}

func TestServerCoverage_RunSqlScriptWrappers(t *testing.T) {
	svr := coverageRunningServer(t)

	require.NoError(t, svr.runSqlScripts("cov-empty", nil))
	require.NoError(t, svr.runSqlScripts("cov-empty-one", []string{""}))
	require.NoError(t, svr.runSqlScripts("cov-query", []string{"SELECT 1"}))

	require.NoError(t, svr.runSqlScriptFile("cov-file", ""))
	require.NoError(t, svr.runSqlScriptFile("cov-file", filepath.Join(t.TempDir(), "missing.sql")))

	dir := t.TempDir()
	require.NoError(t, svr.runSqlScriptFile("cov-file", dir))

	scriptPath := filepath.Join(t.TempDir(), "startup.sql")
	script := strings.Join([]string{
		"-- comment",
		"SELECT 1;",
		"",
	}, "\n")
	require.NoError(t, os.WriteFile(scriptPath, []byte(script), 0o644))
	require.NoError(t, svr.runSqlScriptFile("cov-file", scriptPath))
}

func TestApiTokenCodec(t *testing.T) {
	secret, err := NewApiTokenSecret()
	require.NoError(t, err)
	require.Len(t, secret, 43)
	token := FormatApiToken(1234, secret)
	id, parsedSecret, ok := ParseApiToken(token)
	require.True(t, ok)
	require.Equal(t, int64(1234), id)
	require.Equal(t, secret, parsedSecret)
	require.Equal(t, HashApiTokenSecret(secret), HashApiTokenSecret(secret))
	require.Equal(t, "nt_ya_"+secret[:4]+"****"+secret[len(secret)-4:], HintApiToken(1234, secret))

	for _, invalid := range []string{"", "client:b:signature", "nt__" + secret, "nt_bad!_" + secret, "nt_1_short", "nt_0_" + secret, "nt_1_" + strings.Repeat("-", 43)} {
		_, _, ok := ParseApiToken(invalid)
		require.False(t, ok, invalid)
	}
}

func TestApiTokenVerifier(t *testing.T) {
	server := coverageRunningServer(t)
	ctx := contextWithModelUser(context.Background(), "sys")
	secret, err := NewApiTokenSecret()
	require.NoError(t, err)
	definition := &model.ApiTokenDefinition{
		Name:      "verifier-test",
		TokenHash: HashApiTokenSecret(secret),
		TokenHint: "pending",
		CreatedAt: time.Now(),
		NotBefore: time.Now().Add(-time.Minute),
		NotAfter:  time.Now().Add(time.Hour),
	}
	require.NoError(t, server.models.SaveApiToken(ctx, model.UserScope{User: "sys"}, definition))
	require.NoError(t, server.models.UpdateApiTokenHint(ctx, model.UserScope{User: "sys"}, definition.Id, HintApiToken(definition.Id, secret)))

	user, ok, err := server.apiTokenVerifier.Verify(ctx, FormatApiToken(definition.Id, secret))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "SYS", user)

	_, ok, err = server.apiTokenVerifier.Verify(ctx, FormatApiToken(definition.Id, strings.Repeat("a", 43)))
	require.NoError(t, err)
	require.False(t, ok)

	require.NoError(t, server.models.RemoveApiToken(ctx, model.UserScope{User: "sys"}, definition.Id))
	server.apiTokenVerifier.Invalidate(definition.Id)
	_, ok, err = server.apiTokenVerifier.Verify(ctx, FormatApiToken(definition.Id, secret))
	require.NoError(t, err)
	require.False(t, ok)
}

func TestApiTokenRPC(t *testing.T) {
	server := coverageRunningServer(t)
	alice := contextWithModelUser(context.Background(), "alice")
	bob := contextWithModelUser(context.Background(), "bob")

	generated, err := server.generateApiToken(alice, "ci", 0)
	require.NoError(t, err)
	require.NotEmpty(t, generated.Token)
	require.NotEmpty(t, generated.Hint)
	require.Equal(t, "ALICE", generated.User)

	list, err := server.listApiTokens(alice)
	require.NoError(t, err)
	require.Len(t, list, 1)
	_, err = server.listApiTokens(bob)
	require.NoError(t, err)
	require.Error(t, server.deleteApiToken(bob, generated.Id))
	require.NoError(t, server.deleteApiToken(alice, generated.Id))
	list, err = server.listApiTokens(alice)
	require.NoError(t, err)
	require.Empty(t, list)

	_, err = server.generateApiToken(context.Background(), "missing-user", 0)
	require.Error(t, err)
	_, err = server.generateApiToken(alice, "", 0)
	require.Error(t, err)
}

func TestX509CertVerifier(t *testing.T) {
	server := coverageRunningServer(t)
	ctx := contextWithModelUser(context.Background(), "sys")
	ec := NewEllipticCurveP256()
	privateKey, publicKey, err := ec.GenerateKeys()
	require.NoError(t, err)
	certificatePEM, err := GenerateServerCertificate(privateKey, publicKey)
	require.NoError(t, err)
	certificate, err := parseCertificatePEM(certificatePEM)
	require.NoError(t, err)
	hash, err := HashCertificate(certificate)
	require.NoError(t, err)
	definition := &model.X509CertDefinition{Name: "certificate-test", CertPEM: string(certificatePEM), CertHash: hash, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour)}
	require.NoError(t, server.models.SaveX509Cert(ctx, model.UserScope{User: "sys"}, definition))
	t.Cleanup(func() {
		_, _ = server.models.RemoveX509Cert(ctx, model.UserScope{User: "sys"}, definition.Id)
		server.x509CertVerifier.Invalidate(hash)
	})

	record, ok, err := server.x509CertVerifier.Resolve(ctx, hash)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "SYS", record.UserName)
	ok, err = server.x509CertVerifier.Validate(ctx, "wrong-hash")
	require.NoError(t, err)
	require.False(t, ok)
	_, ok, err = server.x509CertVerifier.Resolve(ctx, "missing-hash")
	require.NoError(t, err)
	require.False(t, ok)

	definition.NotAfter = time.Now().Add(-time.Minute)
	_, err = server.models.RemoveX509Cert(ctx, model.UserScope{User: "sys"}, definition.Id)
	require.NoError(t, err)
	require.NoError(t, server.models.SaveX509Cert(ctx, model.UserScope{User: "sys"}, definition))
	server.x509CertVerifier.Invalidate(hash)
	_, ok, err = server.x509CertVerifier.Resolve(ctx, hash)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestServerCoverage_ValidateClientCertificate(t *testing.T) {
	svr := coverageRunningServer(t)

	ok, err := svr.ValidateClientCertificate("missing", "hash")
	require.False(t, ok)
	require.NoError(t, err)

	ec := NewEllipticCurveP256()
	pri, pub, err := ec.GenerateKeys()
	require.NoError(t, err)

	certPem, err := GenerateServerCertificate(pri, pub)
	require.NoError(t, err)
	cert, err := parseCertificatePEM(certPem)
	require.NoError(t, err)
	hash, err := HashCertificate(cert)
	require.NoError(t, err)
	ctx := contextWithModelUser(t.Context(), "sys")
	definition := &model.X509CertDefinition{
		Name: "client-a", CertPEM: string(certPem), CertHash: hash, NotBefore: cert.NotBefore, NotAfter: cert.NotAfter,
	}
	require.NoError(t, svr.models.SaveX509Cert(ctx, model.UserScope{User: "sys"}, definition))
	t.Cleanup(func() {
		_, _ = svr.models.RemoveX509Cert(ctx, model.UserScope{User: "sys"}, definition.Id)
		svr.x509CertVerifier.Invalidate(hash)
	})

	ok, err = svr.ValidateClientCertificate("client-a", hash)
	require.NoError(t, err)
	require.True(t, ok)

	ok, err = svr.ValidateClientCertificate("client-a", "bad-hash")
	require.NoError(t, err)
	require.False(t, ok)
}

func TestServerCoverage_MigrateAuthorizedSshKeys(t *testing.T) {
	svr := &Server{authorizedKeysDir: t.TempDir()}
	conn, err := spi.Connect(t.Context(), "sys")
	require.NoError(t, err)

	err = svr.migrateAuthorizedSshKeys(t.Context(), conn, "sys")
	require.NoError(t, err)

	pri, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	pub, err := ssh.NewPublicKey(&pri.PublicKey)
	require.NoError(t, err)

	authorizedLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))) + " coverage@local"
	filePath := filepath.Join(svr.authorizedKeysDir, authorized_ssh_keys)
	body := strings.Join([]string{
		authorizedLine,
		"invalid ssh line",
	}, "\n")
	require.NoError(t, os.WriteFile(filePath, []byte(body), 0o600))

	err = svr.migrateAuthorizedSshKeys(t.Context(), conn, "sys")
	require.NoError(t, err)
	_, statErr := os.Stat(filePath)
	require.Error(t, statErr)
	require.True(t, os.IsNotExist(statErr))
}

func TestServerCoverage_NewServerAndExecutable(t *testing.T) {
	base := NewConfig()
	base.DataDir = t.TempDir()
	base.PrefDir = filepath.Join(t.TempDir(), "pref")

	t.Setenv(NAVEL_ENV, "10001")
	svr, err := NewServer(base)
	require.NoError(t, err)
	require.NotNil(t, svr.NavelCord)
	require.Equal(t, 10001, svr.NavelCord.Port)

	b, err := svr.Executable()
	require.NoError(t, err)
	require.NotEmpty(t, b)
}

func TestServerCoverage_NewServerFileDirs(t *testing.T) {
	root := t.TempDir()
	other := t.TempDir()

	base := NewConfig()
	// the config template wraps the --file value as "/=<value>"
	base.FileDirs = []string{"/=/=" + root + ",/a=" + other}
	svr, err := NewServer(base)
	require.NoError(t, err)
	require.Equal(t, []string{"/=" + root, "/a=" + other}, svr.FileDirs)
	require.Equal(t, root, svr.fileRootDir())

	base = NewConfig()
	base.FileDirs = []string{"/=/a=" + other}
	svr, err = NewServer(base)
	require.NoError(t, err)
	require.Equal(t, []string{"/a=" + other}, svr.FileDirs)
	require.Equal(t, "", svr.fileRootDir())

	base = NewConfig()
	base.fileFlagSet = true
	base.FileDirs = []string{"/=/data=" + other}
	svr, err = NewServer(base)
	require.NoError(t, err)
	executable, err := os.Executable()
	require.NoError(t, err)
	execDir, err := filepath.Abs(filepath.Dir(executable))
	require.NoError(t, err)
	require.Equal(t, []string{"/=" + execDir, "/data=" + other}, svr.FileDirs)
	require.Equal(t, execDir, svr.fileRootDir())
	require.Equal(t, execDir, svr.implicitFileRoot)

	base = NewConfig()
	base.fileFlagSet = true
	base.FileDirs = []string{"/=/=" + root + ",/a=" + other}
	svr, err = NewServer(base)
	require.NoError(t, err)
	require.Equal(t, []string{"/=" + root, "/a=" + other}, svr.FileDirs)
	require.Empty(t, svr.implicitFileRoot)

	base = NewConfig()
	base.FileDirs = []string{"/=" + root + ",/../etc=" + other}
	_, err = NewServer(base)
	require.Error(t, err)
}

func TestInitServiceControllerRootlessUsesVirtualWorkspace(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)

	config := NewConfig()
	config.DataDir = t.TempDir()
	config.PrefDir = filepath.Join(t.TempDir(), "pref")
	config.FileDirs = []string{"/data=" + t.TempDir()}
	svr, err := NewServer(config)
	require.NoError(t, err)
	svr.log = logging.GetLog("rootless-service-test")

	require.NoError(t, svr.initServiceController())
	require.NotNil(t, svr.serviceController)
	t.Cleanup(func() { svr.serviceController.Stop(nil) })

	require.NoDirExists(t, filepath.Join(cwd, "etc"))
	require.Equal(t, []string{"neo", "jsh", "-v", "/work="}, serviceLauncher("neo", svr.fileRootDir()))
	require.Equal(t, []string{"neo", "jsh", "-v", "/work=/ws"}, serviceLauncher("neo", "/ws"))
	require.NoError(t, svr.serviceController.Install(&service.Config{Name: "volatile"}))
	require.NotNil(t, svr.serviceController.StatusOf("volatile"))
	require.NoError(t, svr.serviceController.Read())
	require.NotNil(t, svr.serviceController.StatusOf("volatile"))
}

func TestServerCoverage_StartServerFileSystemConflict(t *testing.T) {
	root := t.TempDir()
	other := t.TempDir()

	newSvr := func() *Server {
		base := NewConfig()
		base.FileDirs = []string{"/=/=" + root + ",/a=" + other}
		svr, err := NewServer(base)
		require.NoError(t, err)
		svr.log = logging.GetLog("serverfs-conflict-test")
		return svr
	}
	require.NoError(t, newSvr().startServerFileSystem())

	require.NoError(t, os.Mkdir(filepath.Join(root, "a"), 0755))
	err := newSvr().startServerFileSystem()
	require.Error(t, err)
	require.Contains(t, err.Error(), "nested file mount conflict")
	require.ErrorIs(t, err, engine.ErrMountConflict)
	require.Contains(t, err.Error(), fmt.Sprintf("%q", root))
	require.Contains(t, err.Error(), fmt.Sprintf("%q", other))
	require.Contains(t, err.Error(), "move or rename the conflicting host entry")
	require.NotContains(t, err.Error(), "added implicitly")

	implicitSvr := newSvr()
	implicitSvr.implicitFileRoot = root
	err = implicitSvr.startServerFileSystem()
	require.ErrorIs(t, err, engine.ErrMountConflict)
	require.Contains(t, err.Error(), fmt.Sprintf("%q", root))
	require.Contains(t, err.Error(), fmt.Sprintf("%q", other))
	require.Contains(t, err.Error(), "added implicitly from the executable directory")
	require.Contains(t, err.Error(), "--file has no '/' mount")
	require.Contains(t, err.Error(), "--file '/=/path/to/workspace,...'")
}

func TestServerCoverage_PrepareDirectoriesAndPorts(t *testing.T) {
	home := filepath.Join(t.TempDir(), "machbase_home")
	pref := filepath.Join(t.TempDir(), "pref")

	svr := &Server{
		Config: Config{
			DataDir: home,
			PrefDir: pref,
			Machbase: MachbaseConfig{
				BIND_IP_ADDRESS: "127.0.0.1",
				PORT_NO:         0,
			},
			Http:  HttpConfig{Listeners: []string{"tcp://127.0.0.1:0"}},
			Mqtt:  MqttConfig{Listeners: []string{"tcp://127.0.0.1:0"}},
			Shell: ShellConfig{Listeners: []string{"tcp://127.0.0.1:0"}},
		},
		servicePorts: make(map[string][]*spi.ServicePort),
		hasEngine:    true,
		hasHead:      false,
	}

	require.NoError(t, svr.preparePrefDir())
	require.DirExists(t, svr.certDirPath)
	require.DirExists(t, svr.authorizedKeysDir)
	require.FileExists(t, svr.ServerPrivateKeyPath())
	require.FileExists(t, svr.ServerPublicKeyPath())
	require.FileExists(t, svr.ServerCertificatePath())

	require.NoError(t, svr.prepareHomeDir())
	require.DirExists(t, filepath.Join(svr.homeDirPath, "conf"))
	require.DirExists(t, filepath.Join(svr.homeDirPath, "dbs"))
	require.DirExists(t, filepath.Join(svr.homeDirPath, "trc"))

	require.NoError(t, svr.preparePorts())
	ports, err := svr.getServicePorts("")
	require.NoError(t, err)
	require.NotEmpty(t, ports)
}

func TestServerCoverage_StartMachbaseCliErrorPaths(t *testing.T) {
	t.Run("invalid_data_address", func(t *testing.T) {
		svr := &Server{Config: Config{DataDir: "invalid-data-address"}}
		err := svr.startMachbaseCli()
		require.Error(t, err)
	})

	t.Run("auth_connect_failure", func(t *testing.T) {
		svr := &Server{
			Config: Config{DataDir: "machbase://sys:manager@127.0.0.1:1"},
		}
		err := svr.startMachbaseCli()
		require.Error(t, err)
		if runtime.GOOS == "windows" {
			require.Contains(t, err.Error(), "No connection could be made because the target machine actively refused it")
		} else {
			require.Contains(t, err.Error(), "connection refused")
		}
	})

	t.Run("missing_server_key", func(t *testing.T) {
		svr := &Server{
			Config:      Config{DataDir: "machbase://127.0.0.1:15656"},
			certDirPath: t.TempDir(),
		}
		err := svr.startMachbaseCli()
		require.Error(t, err)
		require.Contains(t, err.Error(), "failed to read server public key")
	})
}

func TestServerCoverage_AddSubscriberScheduleAndRunInitScripts(t *testing.T) {
	svr := coverageRunningServer(t)
	ctx := contextWithModelUser(context.Background(), "sys")

	name := fmt.Sprintf("cov_sub_%d", time.Now().UnixNano())
	id, err := svr.addSubscriber(ctx, addSubscriberRequest{
		Name:      name,
		Bridge:    "missing-bridge",
		Command:   "csv_map.tql",
		AutoStart: false,
		MQTT:      &subscriberMqttRequest{Topic: "test/topic", QoS: 1},
	})
	require.NoError(t, err)
	legacyDef, err := svr.models.LoadSubscriber(ctx, strings.ToLower(name))
	require.NoError(t, err)
	require.Equal(t, "test/topic", legacyDef.Topic)
	require.Equal(t, 1, legacyDef.QoS)
	t.Cleanup(func() {
		_ = svr.stopSubscriber(ctx, id)
		_ = svr.deleteSubscriber(ctx, id)
	})

	origCreated := svr.databaseCreated
	origCreateQueries := append([]string{}, svr.CreateDBQueries...)
	origCreateFiles := append([]string{}, svr.CreateDBScriptFiles...)
	origStartupQueries := append([]string{}, svr.StartupQueries...)
	origStartupFiles := append([]string{}, svr.StartupScriptFiles...)
	t.Cleanup(func() {
		svr.databaseCreated = origCreated
		svr.CreateDBQueries = origCreateQueries
		svr.CreateDBScriptFiles = origCreateFiles
		svr.StartupQueries = origStartupQueries
		svr.StartupScriptFiles = origStartupFiles
	})

	scriptPath := filepath.Join(t.TempDir(), "init.sql")
	require.NoError(t, os.WriteFile(scriptPath, []byte("SELECT 1;\n"), 0o644))

	svr.databaseCreated = true
	svr.CreateDBQueries = []string{"SELECT 1"}
	svr.CreateDBScriptFiles = []string{"", scriptPath}
	svr.StartupQueries = []string{"SELECT 1"}
	svr.StartupScriptFiles = []string{"", scriptPath}

	require.NoError(t, svr.runInitScripts())
}

func TestServerCoverage_AddSubscriberSchedule(t *testing.T) {
	svr := coverageRunningServer(t)
	ctx := contextWithModelUser(context.Background(), "sys")

	t.Run("nats_only", func(t *testing.T) {
		name := fmt.Sprintf("cov_sub_v2_nats_%d", time.Now().UnixNano())
		id, err := svr.addSubscriber(ctx, addSubscriberRequest{
			Name:      name,
			Bridge:    "missing-bridge",
			Command:   "csv_map.tql",
			AutoStart: false,
			NATS:      &subscriberNatsRequest{Subject: "subject.>", Queue: "workers", Stream: "events"},
		})
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = svr.stopSubscriber(ctx, id)
			_ = svr.deleteSubscriber(ctx, id)
		})

		def, err := svr.models.LoadSubscriber(ctx, strings.ToLower(name))
		require.NoError(t, err)
		require.Equal(t, "subject.>", def.Topic)
		require.Equal(t, "workers", def.QueueName)
		require.Equal(t, "events", def.StreamName)
	})

	t.Run("mqtt_only", func(t *testing.T) {
		name := fmt.Sprintf("cov_sub_v2_mqtt_%d", time.Now().UnixNano())
		bridgeName := fmt.Sprintf("cov_mqtt_%d", time.Now().UnixNano())
		require.NoError(t, svr.addBridge(ctx, bridgeName, "mqtt", fmt.Sprintf("broker=%s", mqttServerAddress)))
		t.Cleanup(func() {
			_ = svr.deleteBridge(ctx, bridgeName)
		})
		id, err := svr.addSubscriber(ctx, addSubscriberRequest{
			Name:      name,
			Bridge:    bridgeName,
			Command:   "csv_map.tql",
			AutoStart: true,
			MQTT:      &subscriberMqttRequest{Topic: "factory/#", QoS: 2},
		})
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = svr.stopSubscriber(ctx, id)
			_ = svr.deleteSubscriber(ctx, id)
		})

		def, err := svr.models.LoadSubscriber(ctx, strings.ToLower(name))
		require.NoError(t, err)
		require.Equal(t, true, def.AutoStart)
		require.Equal(t, "factory/#", def.Topic)
		require.Equal(t, 2, def.QoS)
	})
}

func TestServerCoverage_PreparePortsHeadOnlyInvalid(t *testing.T) {
	svr := &Server{
		Config:    Config{DataDir: "invalid-headonly-address"},
		hasEngine: false,
		hasHead:   true,
	}
	err := svr.preparePorts()
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid --data address")
}

func TestServerCoverage_StartModelAndBackupAndMqttTlsError(t *testing.T) {
	svr := &Server{
		Config: Config{
			BackupDir: t.TempDir(),
			Mqtt: MqttConfig{
				EnableTls:      true,
				Listeners:      []string{"tcp://127.0.0.1:0"},
				ServerCertPath: filepath.Join(t.TempDir(), "missing-cert.pem"),
				ServerKeyPath:  filepath.Join(t.TempDir(), "missing-key.pem"),
			},
		},
		log:         logging.GetLog("server-coverage"),
		prefDirPath: t.TempDir(),
		hasHead:     true,
	}

	require.NoError(t, svr.startModelService())
	require.NotNil(t, svr.models)

	require.NoError(t, svr.startBackupService())
	if svr.bakd != nil {
		defer svr.bakd.Stop()
	}

	err := svr.startMqttServer()
	require.Error(t, err)
	require.Contains(t, err.Error(), "mqtt server")
}

func newShellTestServer(t *testing.T) *Server {
	t.Helper()
	models := model.NewProvider()
	return &Server{
		log:    logging.GetLog("svrshells-test"),
		models: models,
		Config: Config{Http: HttpConfig{Listeners: []string{}}},
	}
}

func withReservedShellCommands(t *testing.T, svr *Server, shellCmd string, jshCmd string) {
	t.Helper()
	scope := model.UserScope{User: "sys"}
	shellDef, err := svr.models.GetShell(context.Background(), scope, model.SHELLID_SHELL)
	require.NoError(t, err)
	jshDef, err := svr.models.GetShell(context.Background(), scope, model.SHELLID_JSH)
	require.NoError(t, err)
	prevShell := shellDef.Command
	prevJsh := jshDef.Command
	svr.models.SetDefaultShellCommand(shellCmd)
	svr.models.SetDefaultJshCommand(jshCmd)
	t.Cleanup(func() {
		svr.models.SetDefaultShellCommand(prevShell)
		svr.models.SetDefaultJshCommand(prevJsh)
	})
}

func TestShellAddressCandidates(t *testing.T) {
	tests := []struct {
		name      string
		candidate string
		loopback  bool
		anyIface  bool
	}{
		{name: "localhost", candidate: "localhost:5655", loopback: true, anyIface: false},
		{name: "ipv4_loopback", candidate: "127.0.0.1:5655", loopback: true, anyIface: false},
		{name: "ipv6_loopback", candidate: "[::1]:5655", loopback: true, anyIface: false},
		{name: "ipv4_any", candidate: "0.0.0.0:5655", loopback: false, anyIface: true},
		{name: "ipv6_any", candidate: "[::]:5655", loopback: false, anyIface: true},
		{name: "remote", candidate: "10.0.0.10:5655", loopback: false, anyIface: false},
		{name: "invalid", candidate: "not-an-addr", loopback: false, anyIface: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.loopback, isLoopbackCandidate(tt.candidate))
			require.Equal(t, tt.anyIface, isAnyIfaceCandidate(tt.candidate))
		})
	}
}

func TestInitShellProvider(t *testing.T) {
	t.Run("prefers_loopback_listener", func(t *testing.T) {
		svr := newShellTestServer(t)
		svr.Http.Listeners = []string{"http://ignored", "tcp://10.0.0.10:5655", "tcp://127.0.0.1:7777"}
		withReservedShellCommands(t, svr, "", "")

		err := svr.initShellProvider()
		require.NoError(t, err)

		shellDef, err := svr.models.GetShell(context.Background(), model.UserScope{User: "sys"}, model.SHELLID_SHELL)
		require.NoError(t, err)
		require.Contains(t, shellDef.Command, "shell")
		require.Contains(t, shellDef.Command, "-server 127.0.0.1:7777")

		jshDef, err := svr.models.GetShell(context.Background(), model.UserScope{User: "sys"}, model.SHELLID_JSH)
		require.NoError(t, err)
		require.Contains(t, jshDef.Command, "jsh")
		require.NotContains(t, jshDef.Command, " -server ")
		executable, err := os.Executable()
		require.NoError(t, err)
		for _, command := range []string{shellDef.Command, jshDef.Command} {
			args := util.SplitFields(command, true)
			require.NotEmpty(t, args)
			require.Equal(t, executable, args[0])
		}
		// rootless: an explicit virtual "/work" prevents the current directory fallback
		require.Contains(t, shellDef.Command, `-v "/work="`)
		require.Contains(t, jshDef.Command, `-v "/work="`)
	})

	t.Run("rewrites_any_interface_to_loopback", func(t *testing.T) {
		svr := newShellTestServer(t)
		svr.Http.Listeners = []string{"tcp://0.0.0.0:5655"}
		withReservedShellCommands(t, svr, "", "")

		err := svr.initShellProvider()
		require.NoError(t, err)

		shellDef, err := svr.models.GetShell(context.Background(), model.UserScope{User: "sys"}, model.SHELLID_SHELL)
		require.NoError(t, err)
		require.Contains(t, shellDef.Command, "-server 127.0.0.1:5655")
	})

	t.Run("falls_back_to_first_tcp_candidate", func(t *testing.T) {
		svr := newShellTestServer(t)
		svr.Http.Listeners = []string{"tcp://10.10.1.20:5655", "tcp://10.10.1.21:5656"}
		withReservedShellCommands(t, svr, "", "")

		err := svr.initShellProvider()
		require.NoError(t, err)

		shellDef, err := svr.models.GetShell(context.Background(), model.UserScope{User: "sys"}, model.SHELLID_SHELL)
		require.NoError(t, err)
		require.Contains(t, shellDef.Command, "-server 10.10.1.20:5655")
	})

	t.Run("keeps_existing_when_no_tcp_listener", func(t *testing.T) {
		svr := newShellTestServer(t)
		svr.Http.Listeners = []string{"unix:///tmp/neo.sock"}
		withReservedShellCommands(t, svr, "keep-shell", "keep-jsh")

		err := svr.initShellProvider()
		require.NoError(t, err)

		shellDef, err := svr.models.GetShell(context.Background(), model.UserScope{User: "sys"}, model.SHELLID_SHELL)
		require.NoError(t, err)
		require.Equal(t, "keep-shell", shellDef.Command)

		jshDef, err := svr.models.GetShell(context.Background(), model.UserScope{User: "sys"}, model.SHELLID_JSH)
		require.NoError(t, err)
		require.Equal(t, "keep-jsh", jshDef.Command)
	})
}

func TestProvideShellForSsh(t *testing.T) {
	t.Run("missing_shell_returns_nil", func(t *testing.T) {
		svr := newShellTestServer(t)
		require.Nil(t, svr.provideShellForSsh("sys", "missing"))
	})

	t.Run("empty_command_returns_nil", func(t *testing.T) {
		svr := newShellTestServer(t)
		withReservedShellCommands(t, svr, "", "")
		require.Nil(t, svr.provideShellForSsh("sys", model.SHELLID_SHELL))
	})

	t.Run("parses_reserved_shell_command", func(t *testing.T) {
		svr := newShellTestServer(t)
		withReservedShellCommands(t, svr, `"/bin/sh" -l -c "echo ok"`, "")

		shell := svr.provideShellForSsh("sys", strings.ToLower(model.SHELLID_SHELL))
		require.NotNil(t, shell)
		require.Equal(t, "/bin/sh", shell.Cmd)
		require.Equal(t, []string{"-l", "-c", "echo ok"}, shell.Args)
		require.NotEmpty(t, shell.Envs)
	})

	t.Run("command_without_args_keeps_empty_args", func(t *testing.T) {
		svr := newShellTestServer(t)
		withReservedShellCommands(t, svr, "/bin/sh", "")

		shell := svr.provideShellForSsh("sys", model.SHELLID_SHELL)
		require.NotNil(t, shell)
		require.Equal(t, "/bin/sh", shell.Cmd)
		require.Empty(t, shell.Args)
	})
}

func TestShellManagementRpcHandlers(t *testing.T) {
	svr := newShellTestServer(t)

	exePath, err := os.Executable()
	require.NoError(t, err)

	command := fmt.Sprintf("%q --help", exePath)

	t.Run("add_and_copy_shell", func(t *testing.T) {
		ctx := contextWithModelUser(context.Background(), "sys")
		addedID, err := svr.addShell(ctx, "my-shell", command)
		require.NoError(t, err)
		require.NotEmpty(t, addedID)

		addedShell, err := svr.models.GetShell(ctx, model.UserScope{User: "sys"}, addedID)
		require.NoError(t, err)
		require.NotNil(t, addedShell)
		require.Equal(t, "my-shell", addedShell.Label)
		require.Equal(t, command, addedShell.Command)

		copiedShell, err := svr.copyShell(ctx, addedID)
		require.NoError(t, err)
		require.NotNil(t, copiedShell)
		require.NotEqual(t, addedID, copiedShell.Id)
		require.Equal(t, "CUSTOM SHELL", copiedShell.Label)
		require.Equal(t, command, copiedShell.Command)
		require.NotNil(t, copiedShell.Attributes)
		require.True(t, copiedShell.Attributes.Removable)
		require.True(t, copiedShell.Attributes.Editable)
		require.True(t, copiedShell.Attributes.Cloneable)

		persistedCopiedShell, err := svr.models.GetShell(ctx, model.UserScope{User: "sys"}, copiedShell.Id)
		require.NoError(t, err)
		require.NotNil(t, persistedCopiedShell)
		require.Equal(t, copiedShell.Id, persistedCopiedShell.Id)
	})

	t.Run("copy_shell_validation", func(t *testing.T) {
		ctx := contextWithModelUser(context.Background(), "sys")
		_, err := svr.copyShell(ctx, "")
		require.Error(t, err)
		require.Contains(t, err.Error(), "source shell id not specified")

		_, err = svr.copyShell(ctx, "missing-shell")
		require.Error(t, err)
		require.Contains(t, strings.ToLower(err.Error()), "invalid shell id")
	})

	t.Run("update_shell", func(t *testing.T) {
		ctx := contextWithModelUser(context.Background(), "sys")
		id, err := svr.addShell(ctx, "old-name", command)
		require.NoError(t, err)

		shell, err := svr.models.GetShell(ctx, model.UserScope{User: "sys"}, id)
		require.NoError(t, err)
		require.NotNil(t, shell)

		shell.Label = "new-name"
		shell.Command = command
		updated, err := svr.updateShell(ctx, shell)
		require.NoError(t, err)
		require.NotNil(t, updated)
		require.Equal(t, "new-name", updated.Label)

		persisted, err := svr.models.GetShell(ctx, model.UserScope{User: "sys"}, id)
		require.NoError(t, err)
		require.NotNil(t, persisted)
		require.Equal(t, "new-name", persisted.Label)
		require.Equal(t, command, persisted.Command)
	})

	t.Run("update_shell_validation", func(t *testing.T) {
		ctx := contextWithModelUser(context.Background(), "sys")
		_, err := svr.updateShell(ctx, nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "shell definition not specified")

		_, err = svr.updateShell(ctx, &model.ShellDefinition{Label: strings.Repeat("a", 17), Command: command})
		require.Error(t, err)
		require.Contains(t, err.Error(), "name is too long")

		_, err = svr.updateShell(ctx, &model.ShellDefinition{Label: "ok-name", Command: "   "})
		require.Error(t, err)
		require.Contains(t, err.Error(), "command not specified")
	})
}
