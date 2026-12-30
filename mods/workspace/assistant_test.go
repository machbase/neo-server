package workspace

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAssistant(t *testing.T) {
	t.Setenv("NEO_ASSISTANT_BASE_URL", "")
	t.Setenv("NEO_ASSISTANT_MODEL", "example")
	if ConfiguredAssistant() != nil {
		t.Fatal("must be offline by default")
	}
	var got string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Method != "POST" {
			t.Error(r.Method, r.URL)
		}
		data, _ := io.ReadAll(r.Body)
		got = string(data)
		io.WriteString(w, `{"choices":[{"message":{"content":"SELECT 42;"}}]}`)
	}))
	defer fake.Close()
	t.Setenv("NEO_ASSISTANT_BASE_URL", fake.URL+"/v1")
	draft, err := ConfiguredAssistant().Draft(t.Context(), Question{Language: "SQL", Prompt: "show 42", Schema: "empty"})
	if err != nil || draft != "SELECT 42;" || !strings.Contains(got, "show 42") {
		t.Fatal(draft, err)
	}
}
