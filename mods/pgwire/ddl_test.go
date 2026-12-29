package pgwire

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRewriteCreateTable(t *testing.T) {
	for in, want := range map[string]string{
		// pandas to_sql through SQLAlchemy
		"CREATE TABLE tx_pd (\n\ti64 BIGINT, \n\tf64 FLOAT(53), \n\ts TEXT, \n\tts TIMESTAMP WITHOUT TIME ZONE, \n\ttsz TIMESTAMP WITH TIME ZONE\n)": "CREATE TABLE tx_pd (\n\ti64 LONG, \n\tf64 DOUBLE, \n\ts TEXT, \n\tts TIMESTAMP WITHOUT TIME ZONE, \n\ttsz DATETIME\n)",
		"create table t (a smallint, b real, c float(24), d double precision, e timestamp(6))":                                                       "create table t (a SHORT, b FLOAT, c FLOAT, d DOUBLE, e DATETIME)",
		"create table t (a timestamptz, b timestamptz(3) not null)":                                                                                  "create table t (a DATETIME, b DATETIME not null)",
		"CREATE TABLE IF NOT EXISTS t (\"bigint\" bigint not null, b numeric(10, 2), c boolean)":                                                     "CREATE TABLE IF NOT EXISTS t (\"bigint\" LONG not null, b numeric(10, 2), c boolean)",
		"CREATE TAG TABLE t (name varchar(40) primary key, time timestamp basetime, value double summarized) METADATA (n bigint)":                    "CREATE TAG TABLE t (name varchar(40) primary key, time DATETIME basetime, value double summarized) METADATA (n LONG)",
		// Machbase types and other statements are left alone.
		"create table t (a long, b float, c datetime, d varchar(10))": "create table t (a long, b float, c datetime, d varchar(10))",
		"create index ix on t (bigint)":                               "create index ix on t (bigint)",
		"drop table t":                                                "drop table t",
	} {
		require.Equal(t, want, rewriteCreateTable(in, tokenize(in)), in)
	}
	require.True(t, isDDL(tokenize("ALTER TABLE t ADD COLUMN (a int)")))
	require.False(t, isDDL(tokenize("select 1")))
	require.False(t, isDDL(tokenize("create")))
}
