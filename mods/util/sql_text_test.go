package util

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPageBinds(t *testing.T) {
	for _, tail := range []string{"limit :one", "limit 0, :one", "LIMIT (:one), (:one)", "offset (:one) rows", "OFFSET 1 ROW FETCH NEXT (:one) ROW ONLY", "fetch first :one rows only", "limit /* a */ :one offset :one"} {
		args := []any{sql.Named("sensor", "007"), sql.Named("one", float64(1))}
		got := NormalizeSQLPageBinds("select v from t where sensor=:sensor "+tail, args)
		require.Equal(t, []any{sql.Named("sensor", "007"), sql.Named("one", int64(1))}, got, tail)
		require.Equal(t, float64(1), args[1].(sql.NamedArg).Value)
	}
	got := NormalizeSQLPageBinds("select 'limit ?', ?, 'x''?z', \"a?\" from t -- limit ?\n where x=? limit ?, ?",
		[]any{0.0, 1.5, 0.0, 8.0})
	require.Equal(t, []any{0.0, 1.5, int64(0), int64(8)}, got)
	for _, n := range []any{1.1, -1.0, 9007199254740992.0, "1", "007", nil} {
		require.Equal(t, []any{n}, NormalizeSQLPageBinds("select 1 limit ?", []any{n}))
	}
	require.Equal(t, []any{1.0}, NormalizeSQLPageBinds("select ? /* limit ? */", []any{1.0}))
}

func TestSQLHistoryText(t *testing.T) {
	for _, q := range []string{"select 'not-for-disk',42 from t", "select 'a''not-for-disk'", "SELECT 'a\\'not-for-disk'", "select \"not-for-disk\"", "select 1 /*not-for-disk*/", "select a // not-for-disk", "select a --not-for-disk\nfrom t", "select 'not-for-disk", "CREATE USER u IDENTIFIED BY not-for-disk", "alter user u password not-for-disk", "select 12345.12e+4"} {
		actual, masked := SQLHistoryText(q)
		require.True(t, masked, q)
		require.NotContains(t, actual, "not-for-disk")
		require.NotContains(t, actual, "12345")
	}
	q := "SELECT t1.NAME, t1.TEMP FROM test1 t1 WHERE name = :signal"
	actual, masked := SQLHistoryText(q)
	require.False(t, masked)
	require.Equal(t, q, actual)
}
