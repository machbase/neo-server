package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/machbase/neo-server/v8/mods/workspace"
	"github.com/stretchr/testify/require"
)

func TestWorkspaceHistoryHTTP(t *testing.T) {
	token := HttpTestLogin(t, "sys", "manager").AccessToken
	const endpoint = "/workspace/history"
	request := func(method, path, body, label string) (string, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, httpServerAddress+"/web/api"+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		if path == "/query" {
			req.Header.Set("Content-Type", "application/json")
		}
		if label != "" {
			req.Header.Set(editorHeader, url.PathEscape(label))
		}
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		text, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.Equal(t, 200, res.StatusCode, string(text))
		return res.Header.Get("X-Neo-Execution"), string(text)
	}
	for _, body := range []string{
		`{"q":"SELECT EDITION FROM V$VERSION LIMIT :take","p":{"take":1.0}}`,
		`{"q":"SELECT EDITION FROM V$VERSION OFFSET ? ROWS FETCH FIRST ? ROW ONLY","p":[0.0,1.0]}`,
	} {
		_, text := request("POST", "/query", body, "")
		require.Contains(t, text, `"success":true`)
	}
	_, numeric := request("POST", "/tql", "SQL(`SELECT EDITION FROM V$VERSION LIMIT :take`,named('take',1))\nJSON()", "")
	require.Contains(t, numeric, `"success":true`)
	request("DELETE", endpoint, "", "")
	label := `{"clientId":"x","file":"query.sql","boardId":"t","zone":"UTC","format":"ns","take":200}`
	id, text := request("POST", "/tql", "SQL(`select 'not-in-history',1 from v$version`)\nTAKE(200)\nJSON()", label)
	require.NotEmpty(t, id)
	require.Contains(t, text, "not-in-history")
	_, body := request("POST", "/tql", "SQL(`SELECT missing_name FROM v$version`)\nJSON()", label)
	require.Contains(t, body, "false")
	id2, _ := request("POST", "/tql", "SQL(`EXPLAIN FULL SELECT ID FROM V$SESSION`)\nJSON()", strings.Replace(label, `"take":200`, `"parentId":"`+id+`"`, 1))
	require.NotEqual(t, id, id2)
	other, _ := request("POST", "/tql", "SQL(`select 7`)\nJSON()", "")
	require.Empty(t, other)
	_, body = request("GET", endpoint, "", "")
	require.NotContains(t, body, "not-in-history")
	var response struct {
		Data struct {
			Runs []workspace.Execution `json:"runs"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &response))
	runs := response.Data.Runs
	require.Len(t, runs, 3, body)
	require.Equal(t, id, runs[2].ID)
	require.Equal(t, "Completed", runs[2].Status)
	require.NotNil(t, runs[2].Rows)
	require.EqualValues(t, 1, *runs[2].Rows)
	require.Greater(t, runs[2].FirstRow, float64(0))
	require.Equal(t, "Failed", runs[1].Status)
	require.Nil(t, runs[1].Rows)
	require.NotEmpty(t, runs[1].Error)
	require.True(t, runs[0].HasPlan)
	require.Equal(t, id, runs[0].ParentID)
	_, plan := request("GET", endpoint+"/"+id2, "", "")
	require.Contains(t, plan, "COUNT")
	request("DELETE", endpoint, "", "")
	_, body = request("GET", endpoint, "", "")
	require.Contains(t, body, `"runs":[]`)
}
