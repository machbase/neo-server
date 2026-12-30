package server

import (
	"bytes"
	"encoding/json"
	"github.com/stretchr/testify/require"
	"io"
	"net/http"
	"testing"
)

// Use the normal JWT and SQL paths against the isolated server created by TestMain.
func TestWorkspaceHTTP(t *testing.T) {
	token := HttpTestLogin(t, "sys", "manager").AccessToken
	call := func(method, path, body string, status int) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, httpServerAddress+"/web/api/workspace/"+path, bytes.NewBufferString(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		r, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer r.Body.Close()
		data, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, status, r.StatusCode, string(data))
		return data
	}
	res := call("POST", "preview", `{"csv":"NAME,VALUE\nP1,4.5\n"}`, 200)
	require.Contains(t, string(res), `"P1",4.5`)
	const target = `"table":["MACHBASEDB","SYS","EXAMPLE"],"fields":["NAME","TIME","VALUE"]`
	call("POST", "import", "{"+target+`,"rows":[["A",42]]}`, 400)
	reply := call("POST", "import", "{"+target+`,"rows":[["Pump1610",1797663400795039199,1.25]]}`, 200)
	require.JSONEq(t, `{"success":true,"data":{"errors":[""]}}`, string(reply))
	for _, format := range []string{"csv", "parquet"} {
		out := call("POST", "export", "{"+target+`,"format":"`+format+`","tag":"Pump1610","tagField":"NAME"}`, 200)
		if format == "csv" {
			require.Contains(t, string(out), "Pump1610")
			require.Contains(t, string(out), "795039199")
		} else {
			require.True(t, bytes.HasPrefix(out, []byte("PAR1")))
		}
	}
	doc := call("POST", "docs", `{"name":"View","kind":"sql","action":"save","content":"SELECT 1;"}`, 200)
	var payload struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(doc, &payload))
	require.NotEmpty(t, payload.Data.ID)
	path := "docs/" + payload.Data.ID
	call("PUT", path, `{"action":"save","expected":0,"content":"stale"}`, 409)
	require.Contains(t, string(call("GET", path, "", 200)), "SELECT 1;")
	call("DELETE", path, `{"expected":1}`, 200)
	call("GET", path, "", 404)
	token = ""
	call("GET", "docs", "", 401)
}
