package workspace

import (
	"github.com/stretchr/testify/require"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAnalysisHandoff(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "docs"), nil)
	require.NoError(t, err)
	const content = `{"version":1,"table":"DB.SYS.LINE","kind":"TAG","asset":"Osan / Pump 7","name":"NAME","time":"TIME","value":"VALUE","aggregate":"avg","interval":60000,"start":1797667860000,"end":1797668700000,"shift":86400000,"zone":"Asia/Seoul","captured":1797700000000,"notes":"Check line 7","stats":[{"tag":"Vibration","count":28,"mean":4.2,"min":2,"max":7.1,"sigma":1.529}],"prior":[{"tag":"Vibration","count":28,"mean":3.04,"min":2.4,"max":3.6,"sigma":0.3}]}`
	create := Command{Action: "save", Kind: "analysis", Name: "Pump 7", Content: content}
	now := time.Now()
	for _, invalid := range []string{
		strings.Replace(content, `"version":1`, `"sql":"SELECT *","version":1`, 1),
		strings.Replace(content, `"end":1797668700000`, `"end":0`, 1),
		strings.Replace(content, "86400000", "200", 1),
		strings.Replace(content, `"tag":"Vibration"`, `"tag":"other"`, 1),
		strings.Replace(content, `"count":28`, `"count":-1`, 1)} {
		cmd := create
		cmd.Content = invalid
		_, err = s.Save("ALICE", "", cmd, now)
		require.ErrorIs(t, err, ErrInvalid)
	}
	doc, err := s.Save("ALICE", "", create, now)
	require.NoError(t, err)
	id := doc.ID
	_, err = s.Save("ALICE", id, Command{Expected: 1, Action: "share", Grants: map[string]string{"BOB": "viewer", "CAROL": "editor"}}, now)
	require.NoError(t, err)
	_, err = s.Read("BOB", id, 0)
	require.ErrorIs(t, err, ErrMissing)
	_, err = s.Save("ALICE", id, Command{Action: "publish", Revision: 1, Expected: 2}, now)
	require.NoError(t, err)
	_, err = s.Save("CAROL", id, Command{Action: "save", Expected: 3, Content: strings.Replace(content, "Check line 7", "New reading", 1)}, now)
	require.NoError(t, err)
	viewer, err := s.Read("BOB", id, 0)
	require.NoError(t, err)
	require.JSONEq(t, content, viewer.Content)
	_, err = s.Save("BOB", id, Command{Action: "save", Expected: 4, Content: content}, now)
	require.ErrorIs(t, err, ErrDenied)
	_, err = s.Save("ALICE", id, Command{Action: "save", Expected: 3, Content: content}, now)
	require.ErrorIs(t, err, ErrConflict)
}
