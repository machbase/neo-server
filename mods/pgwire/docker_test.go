package pgwire

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/machbase/neo-server/v8/test"
	"github.com/moby/moby/api/types/container"
	"github.com/ory/dockertest/v4"
	"github.com/stretchr/testify/require"
)

// Docker based checks with client stacks that cannot run in the Go test
// process: Npgsql (.NET) and the Grafana PostgreSQL data source. Both run
// in containers and connect back to a listener on the host.

var (
	dotnetSDKDockerImage = test.DockerImageConfig{
		RepositoryEnvVar:  "TEST_DOTNET_SDK_IMAGE_REPOSITORY",
		TagEnvVar:         "TEST_DOTNET_SDK_IMAGE_TAG",
		DefaultRepository: "mcr.microsoft.com/dotnet/sdk",
		DefaultTag:        "8.0",
	}
	grafanaDockerImage = test.DockerImageConfig{
		RepositoryEnvVar:  "TEST_GRAFANA_IMAGE_REPOSITORY",
		TagEnvVar:         "TEST_GRAFANA_IMAGE_TAG",
		DefaultRepository: "grafana/grafana",
		DefaultTag:        "11.6.0",
	}
)

const dockerHostName = "host.docker.internal"

// startDockerServer starts a listener backed by the real engine that
// containers reach as dockerHostName. It returns the listener port.
func startDockerServer(t *testing.T) string {
	t.Helper()
	if !test.SupportDockerTest() {
		t.Skip("dockertest does not work in this environment")
	}
	srv, err := New(Config{
		Connector:           machConnector(),
		ProductVersion:      "v8.0.0-test",
		AllowInsecureRemote: true,
	})
	require.NoError(t, err)
	// Docker Desktop forwards host.docker.internal to the host loopback;
	// on Linux the container connects through the bridge gateway.
	addr := "127.0.0.1:0"
	if runtime.GOOS == "linux" {
		addr = "0.0.0.0:0"
	}
	ln, err := net.Listen("tcp", addr)
	require.NoError(t, err)
	require.NoError(t, srv.Start(ln))
	t.Cleanup(srv.Stop)
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return port
}

// withDockerHost makes dockerHostName resolve to the host on Linux, where
// Docker does not define it by default.
func withDockerHost() dockertest.RunOption {
	return dockertest.WithHostConfig(func(hc *container.HostConfig) {
		hc.ExtraHosts = append(hc.ExtraHosts, dockerHostName+":host-gateway")
	})
}

// copyDir copies the files of the testdata directory src into dst.
func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	entries, err := os.ReadDir(src)
	require.NoError(t, err)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(src, e.Name()))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dst, e.Name()), b, 0o644))
	}
}

// checkLines verifies the "PASS|name|detail" / "FAIL|name|error" report of
// a driver check program.
func checkLines(t *testing.T, out string, minPass int) {
	t.Helper()
	pass := 0
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "PASS|"):
			pass++
			t.Log(line)
		case strings.HasPrefix(line, "FAIL|"):
			t.Error(line)
		}
	}
	require.GreaterOrEqual(t, pass, minPass, out)
}

func TestDockerNpgsql(t *testing.T) {
	port := startDockerServer(t)
	dir := t.TempDir()
	copyDir(t, "testdata/npgsql", dir)

	pool := dockertest.NewPoolT(t, "", dockertest.WithMaxWait(2*time.Minute))
	repo, tag := dotnetSDKDockerImage.Resolve()
	sdk := pool.RunT(t, repo,
		dockertest.WithTag(tag),
		dockertest.WithoutReuse(),
		dockertest.WithEntrypoint([]string{"sleep", "900"}),
		dockertest.WithEnv([]string{"DOTNET_CLI_TELEMETRY_OPTOUT=1", "DOTNET_NOLOGO=1"}),
		// Read-only: build output written by the root user of the
		// container could not be removed by the TempDir cleanup on Linux.
		dockertest.WithMounts([]string{dir + ":/src:ro"}),
		withDockerHost(),
	)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	connStr := "Host=" + dockerHostName + ";Port=" + port +
		";Username=sys;Password=manager;Database=machbase;SSL Mode=Disable;Server Compatibility Mode=NoTypeLoading"
	res, err := sdk.Exec(ctx, []string{"sh", "-c",
		`cp -r /src /build && exec dotnet run --project /build -- "$1"`, "sh", connStr})
	require.NoError(t, err)
	if res.ExitCode != 0 {
		t.Log(res.StdErr)
	}
	checkLines(t, res.StdOut, 13)
	require.Contains(t, res.StdOut, "DONE|failures|0")
}

const grafanaDataSource = `apiVersion: 1
datasources:
  - name: machbase
    uid: machbase
    type: grafana-postgresql-datasource
    url: ` + dockerHostName + `:PORT
    user: sys
    jsonData:
      database: machbase
      sslmode: disable
      postgresVersion: 1500
    secureJsonData:
      password: manager
`

func TestDockerGrafana(t *testing.T) {
	port := startDockerServer(t)
	ctx := t.Context()

	db, err := machConnector()(ctx, "SYS", "manager")
	require.NoError(t, err)
	defer db.Close()
	exec := func(sql string) {
		res, err := db.Exec(ctx, sql)
		require.NoError(t, err, sql)
		require.NoError(t, res.Close())
	}
	exec("CREATE TAG TABLE gf_tag (name VARCHAR(40) PRIMARY KEY, time DATETIME BASETIME, value DOUBLE SUMMARIZED)")
	t.Cleanup(func() {
		if res, err := db.Exec(context.Background(), "DROP TABLE gf_tag"); err == nil {
			res.Close()
		}
	})
	t0 := time.Date(2024, 5, 6, 7, 0, 0, 0, time.UTC)
	for i := 0; i < 60; i++ {
		exec(fmt.Sprintf("INSERT INTO gf_tag VALUES ('s1', %d, %d)", t0.Add(time.Duration(i)*time.Minute).UnixNano(), i))
	}

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "machbase.yaml"),
		[]byte(strings.Replace(grafanaDataSource, "PORT", port, 1)), 0o644))
	pool := dockertest.NewPoolT(t, "", dockertest.WithMaxWait(2*time.Minute))
	repo, tag := grafanaDockerImage.Resolve()
	gf := pool.RunT(t, repo,
		dockertest.WithTag(tag),
		dockertest.WithoutReuse(),
		dockertest.WithMounts([]string{dir + ":/etc/grafana/provisioning/datasources:ro"}),
		withDockerHost(),
	)
	base := "http://" + gf.GetHostPort("3000/tcp")
	call := func(method, path, body string) (int, map[string]any, error) {
		req, err := http.NewRequestWithContext(ctx, method, base+path, strings.NewReader(body))
		if err != nil {
			return 0, nil, err
		}
		req.SetBasicAuth("admin", "admin")
		req.Header.Set("Content-Type", "application/json")
		rsp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer rsp.Body.Close()
		var ret map[string]any
		b, _ := io.ReadAll(rsp.Body)
		if err := json.Unmarshal(b, &ret); err != nil {
			return rsp.StatusCode, nil, fmt.Errorf("%s: %w", b, err)
		}
		return rsp.StatusCode, ret, nil
	}
	require.NoError(t, pool.Retry(ctx, 2*time.Minute, func() error {
		code, _, err := call(http.MethodGet, "/api/datasources/uid/machbase", "")
		if err == nil && code != http.StatusOK {
			err = fmt.Errorf("status %d", code)
		}
		return err
	}))

	code, health, err := call(http.MethodGet, "/api/datasources/uid/machbase/health", "")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, code, "%v", health)
	require.Equal(t, "OK", health["status"], "%v", health)

	from := t0.UnixMilli()
	to := t0.Add(time.Hour).UnixMilli()
	for _, tc := range []struct {
		name   string
		format string
		sql    string
		rows   int
	}{
		{"time series", "time_series",
			"SELECT time, value FROM gf_tag WHERE name = 's1' AND $__unixEpochNanoFilter(time) ORDER BY time", 60},
		{"time series by range", "time_series",
			"SELECT time AS time, value AS s1 FROM gf_tag WHERE name = 's1' AND time BETWEEN $__unixEpochNanoFrom() AND $__unixEpochNanoTo()", 60},
		{"table", "table",
			"SELECT name, count(*) AS n, max(value) AS mx FROM gf_tag WHERE name = 's1' GROUP BY name", 1},
		{"10 minute average", "time_series",
			"SELECT DATE_TRUNC('minute', time, 10) AS time, avg(value) AS avg FROM gf_tag WHERE name = 's1' AND $__unixEpochNanoFilter(time) GROUP BY DATE_TRUNC('minute', time, 10) ORDER BY 1", 6},
	} {
		body, _ := json.Marshal(map[string]any{
			"from": strconv.FormatInt(from, 10),
			"to":   strconv.FormatInt(to, 10),
			"queries": []map[string]any{{
				"refId":      "A",
				"datasource": map[string]string{"uid": "machbase"},
				"rawSql":     tc.sql,
				"format":     tc.format,
				"rawQuery":   true,
				"editorMode": "code",
			}},
		})
		code, ret, err := call(http.MethodPost, "/api/ds/query", string(body))
		require.NoError(t, err, tc.name)
		require.Equal(t, http.StatusOK, code, "%s: %v", tc.name, ret)
		res := ret["results"].(map[string]any)["A"].(map[string]any)
		require.Nil(t, res["error"], "%s: %v", tc.name, res["error"])
		frames := res["frames"].([]any)
		require.NotEmpty(t, frames, tc.name)
		values := frames[0].(map[string]any)["data"].(map[string]any)["values"].([]any)
		require.Len(t, values[0], tc.rows, "%s: %v", tc.name, values)
		t.Logf("%s: %d fields, %d rows", tc.name, len(values), len(values[0].([]any)))
	}
}
