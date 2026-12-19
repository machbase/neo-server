package workspace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/stretchr/testify/require"
)

func TestExecutionHistory(t *testing.T) {
	t.Setenv("NEO_QUERY_HISTORY_DAYS", "14")
	dir := filepath.Join(t.TempDir(), "private storage")
	store, err := Open(dir, nil)
	require.NoError(t, err)
	h, err := store.OpenHistory()
	require.NoError(t, err)
	ctx := t.Context()
	id := func() string { return uuid.Must(uuid.NewV4()).String() }
	e := Execution{ID: id(), At: time.Now().UnixMilli(), File: "A.sql", SQL: "SELECT 'private-value', 12 FROM t -- local-note", Status: "Failed", Error: "MACHCLI-ERR-2056, Column ('private-value') not found."}
	require.NoError(t, h.Record(ctx, "ALICE", e, " SELECT t WHERE key = 'private-value'\n  ***********\n  READ_TIME : 200 10.101 0.123"))
	require.NoError(t, h.Close())
	h, err = store.OpenHistory()
	require.NoError(t, err)
	defer h.Close()
	mine, err := h.List(ctx, "ALICE")
	require.NoError(t, err)
	require.Len(t, mine, 1)
	require.True(t, mine[0].Masked)
	require.Equal(t, "SELECT ?, ? FROM t", mine[0].SQL)
	require.Contains(t, mine[0].Error, "MACHCLI-ERR-2056")
	require.True(t, mine[0].HasPlan)
	plan, err := h.Plan(ctx, "ALICE", e.ID)
	require.NoError(t, err)
	require.Contains(t, plan, "10.101")
	require.NotContains(t, plan, "private-value")
	f, err := os.ReadFile(filepath.Join(dir, "query-history.sqlite"))
	require.NoError(t, err)
	require.NotContains(t, string(f), "private-value")
	require.NotContains(t, string(f), "local-note")
	others, err := h.List(ctx, "BOB")
	require.NoError(t, err)
	require.Empty(t, others)
	_, err = h.Plan(ctx, "BOB", e.ID)
	require.ErrorIs(t, err, ErrMissing)
	h.Limit = 2
	for i := range 3 {
		x := Execution{ID: id(), At: e.At + int64(i), Status: "Completed", SQL: "select * from t", File: fmt.Sprint(i)}
		require.NoError(t, h.Record(ctx, "BOB", x, ""))
	}
	old := Execution{ID: id(), At: time.Now().Add(-15 * 24 * time.Hour).UnixMilli(), SQL: "select a"}
	require.NoError(t, h.Record(ctx, "ALICE", old, ""))
	_, err = h.Plan(ctx, "ALICE", old.ID)
	require.ErrorIs(t, err, ErrMissing)
	require.NoError(t, h.Clear(ctx, "ALICE"))
	mine, err = h.List(ctx, "ALICE")
	require.NoError(t, err)
	require.Empty(t, mine)
	others, err = h.List(ctx, "BOB")
	require.NoError(t, err)
	require.Len(t, others, 2)
	require.Equal(t, "2", others[0].File)
	require.Equal(t, "1", others[1].File)
	require.ErrorIs(t, h.Clear(ctx, ""), ErrDenied)
}

func TestConcurrentHistory(t *testing.T) {
	t.Setenv("NEO_QUERY_HISTORY_DAYS", "0")
	store, err := Open(filepath.Join(t.TempDir(), "history"), nil)
	require.NoError(t, err)
	_, err = store.OpenHistory()
	require.True(t, errors.Is(err, ErrHistoryDisabled))
	t.Setenv("NEO_QUERY_HISTORY_DAYS", "7")
	h, err := store.OpenHistory()
	require.NoError(t, err)
	defer h.Close()
	var group sync.WaitGroup
	for i := range 16 {
		group.Go(func() {
			x := Execution{ID: uuid.Must(uuid.NewV4()).String(), At: time.Now().UnixMilli(), SQL: "select value from t", File: fmt.Sprint(i)}
			if err := h.Record(t.Context(), "USER", x, ""); err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
	rows, err := h.List(t.Context(), "USER")
	require.NoError(t, err)
	require.Len(t, rows, 16)
}
