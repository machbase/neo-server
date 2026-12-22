package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// SHOW STAGES and LIST STAGE answer with a result set, which has to reach the client.
func TestHttpQueryStageRows(t *testing.T) {
	token := HttpTestLogin(t, "sys", "manager").AccessToken
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(dir, "logs"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "logs", "x.csv"), []byte("a,b\n1,2\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "y.csv"), []byte("a\n1\n"), 0644))

	type result struct {
		Success bool   `json:"success"`
		Reason  string `json:"reason"`
		Data    struct {
			Columns []string `json:"columns"`
			Rows    [][]any  `json:"rows"`
		} `json:"data"`
	}
	do := func(method, address, body string) result {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, httpServerAddress+address, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		rsp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer rsp.Body.Close()
		text, err := io.ReadAll(rsp.Body)
		require.NoError(t, err)
		var ret result
		require.NoError(t, json.Unmarshal(text, &ret), string(text))
		require.True(t, ret.Success, string(text))
		return ret
	}
	query := func(sqlText string) result {
		t.Helper()
		return do(http.MethodGet, "/web/api/query?q="+url.QueryEscape(sqlText), "")
	}
	paths := func(r result) []any {
		ret := []any{}
		for _, row := range r.Data.Rows {
			ret = append(ret, row[0])
		}
		return ret
	}

	query("CREATE STAGE HTTP_ROWS_ST LOCATION '" + filepath.ToSlash(dir) + "'")
	defer query("DROP STAGE HTTP_ROWS_ST")

	stages := query("SHOW STAGES")
	require.Contains(t, stages.Data.Columns, "CAN_READ")
	require.Len(t, stages.Data.Rows, 1)
	require.Contains(t, stages.Data.Rows[0], "HTTP_ROWS_ST")

	files := query("LIST STAGE SYS.HTTP_ROWS_ST")
	require.Equal(t, []string{"RELATIVE_PATH", "SIZE_BYTES", "LAST_MODIFIED", "VERSION"}, files.Data.Columns)
	require.Equal(t, []any{"logs/x.csv", "y.csv"}, paths(files))
	require.Equal(t, []any{"logs/x.csv"}, paths(query("list stage SYS.HTTP_ROWS_ST PREFIX 'logs/' LIMIT 100")))
	require.Empty(t, query("LIST STAGE SYS.HTTP_ROWS_ST PREFIX 'none/'").Data.Rows)

	tql := do(http.MethodPost, "/web/api/tql", "SQL(`LIST STAGE SYS.HTTP_ROWS_ST`)\nJSON()")
	require.Equal(t, []any{"logs/x.csv", "y.csv"}, paths(tql))
	// the SQL editor runs its statements through TQL
	tql = do(http.MethodPost, "/web/api/tql", "SQL(`SHOW STAGES`)\nJSON()")
	require.Equal(t, stages.Data, tql.Data)
	tql = do(http.MethodPost, "/web/api/tql", "SQL(`DESC STAGE SYS.HTTP_ROWS_ST`)\nJSON()")
	require.Len(t, tql.Data.Rows, 1)
	require.Contains(t, tql.Data.Rows[0], "HTTP_ROWS_ST")
}
