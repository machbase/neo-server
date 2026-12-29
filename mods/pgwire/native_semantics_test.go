package pgwire

import (
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestMachnetNativeSemantics(t *testing.T) {
	ts := startMachServer(t)
	ctx := testCtx(t)
	b := ts.pgxConnect(t, 0).PgConn()
	_, err := execSimple(b, "CREATE TABLE pgsem(id INTEGER PRIMARY KEY,n INTEGER,v VARCHAR(80),tm TIME(3))")
	require.NoError(t, err)
	defer execSimple(b, "DROP TABLE pgsem")
	_, err = execSimple(b, "INSERT INTO pgsem(id,n) VALUES(1,1)")
	require.NoError(t, err)
	t.Run("jdbc catalog", func(t *testing.T) {
		for _, name := range []string{"jdbc_42714_pk", "jdbc_42714_index"} {
			r := b.ExecParams(ctx, metaSQL(t, name), [][]byte{[]byte("sys"), []byte("pgsem")}, nil, nil, nil).Read()
			require.NoError(t, r.Err)
			require.Equal(t, []string{"id"}, toMetaResult(t, r).col("COLUMN_NAME"))
		}
	})
	for _, extended := range []bool{false, true} {
		mode := "simple"
		if extended {
			mode = "extended"
		}
		t.Run(mode, func(t *testing.T) {
			c := ts.pgxConnect(t, 0).PgConn()
			run := func(q string) *pgconn.Result {
				if extended {
					return c.ExecParams(ctx, q, nil, nil, nil, nil).Read()
				}
				r, e := execSimple(c, q)
				if e != nil {
					return &pgconn.Result{Err: e}
				}
				return r[0]
			}
			value := func(t *testing.T, q string) string {
				t.Helper()
				r := run(q)
				require.NoError(t, r.Err, q)
				require.Len(t, r.Rows, 1, q)
				return string(r.Rows[0][0])
			}
			t.Run("strings", func(t *testing.T) {
				for _, cmd := range []string{"SHOW standard_conforming_strings", "SET standard_conforming_strings=on", "RESET ALL", "DISCARD ALL"} {
					require.NoError(t, run(cmd).Err)
					require.Equal(t, "4", value(t, `SELECT LENGTH('a\nb')`))
					require.Equal(t, "3", value(t, `SELECT LENGTH(E'a\nb')`))
				}
			})
			t.Run("catalog", func(t *testing.T) {
				require.Equal(t, "1", value(t, "SELECT COUNT(*) FROM pg_catalog.pg_class WHERE relname='pgsem'"))
				require.Equal(t, "4", value(t, "SELECT COUNT(*) FROM information_schema.columns WHERE table_name='pgsem'"))
				require.Error(t, run("SELECT COUNT(*) FROM pgsem WHERE EXISTS (SELECT 1 FROM pg_catalog.pg_class WHERE relname='pgsem')").Err)
				require.Error(t, run("SELECT bad_field FROM pg_catalog.pg_class").Err)
				require.Error(t, run("SELECT * FROM pg_catalog.pg_no_such_relation").Err)
			})
			t.Run("returning", func(t *testing.T) {
				require.NoError(t, run("BEGIN").Err)
				defer run("ROLLBACK")
				r := run("INSERT INTO pgsem(id,n,tm) VALUES(2,'00042','12:34:56.123789') RETURNING n,tm")
				require.NoError(t, r.Err)
				require.Len(t, r.Rows, 1)
				stored := run("SELECT n,tm FROM pgsem WHERE id=2")
				require.NoError(t, stored.Err)
				require.Equal(t, stored.Rows, r.Rows)
				require.Equal(t, oidInt4, r.FieldDescriptions[0].DataTypeOID)
				require.Equal(t, oidTime, r.FieldDescriptions[1].DataTypeOID)
			})
			t.Run("savepoint", func(t *testing.T) {
				require.NoError(t, run("BEGIN").Err)
				defer run("ROLLBACK")
				for _, q := range []string{"SAVEPOINT s", "INSERT INTO pgsem(id) VALUES(3)", "SAVEPOINT s", "INSERT INTO pgsem(id) VALUES(4)", "ROLLBACK TO s", "RELEASE SAVEPOINT s"} {
					require.NoError(t, run(q).Err, q)
				}
				require.Equal(t, "1", value(t, "SELECT count(*) FROM pgsem WHERE id>2"))
				require.NoError(t, run("ROLLBACK TO SAVEPOINT s").Err)
				require.Equal(t, "0", value(t, "SELECT count(*) FROM pgsem WHERE id>2"))
				require.NoError(t, run("RELEASE s").Err)
			})
			t.Run("diagnostics", func(t *testing.T) {
				for _, v := range []struct{ q, state string }{{"SELECT 1/0", "22012"}, {"SELECT TO_DATE('2024-02-30')", "22007"}, {"INSERT INTO pgsem(id) VALUES(1)", "23505"}} {
					var e *pgconn.PgError
					require.ErrorAs(t, run(v.q).Err, &e)
					require.Equal(t, v.state, e.Code)
				}
				require.NoError(t, run("ALTER SESSION SET DETAILED_ERRORS=ON").Err)
				var e *pgconn.PgError
				require.ErrorAs(t, run("SELECT wrong FROM pgsem").Err, &e)
				require.Equal(t, int32(8), e.Position)
			})
			t.Run("timezone", func(t *testing.T) {
				require.NoError(t, run("ALTER SESSION SET TIMEZONE='+09:00'").Err)
				require.Equal(t, "+09:00", value(t, "SHOW TimeZone"))
				require.Equal(t, "1704034800000000000", value(t, "SELECT TO_TIMESTAMP(TO_DATE('2024-01-01 00:00:00'))"))
				require.NoError(t, run("RESET TIME ZONE").Err)
			})
		})
	}
	t.Run("empty", func(t *testing.T) {
		c := ts.pgxConnect(t, 0).PgConn()
		r := c.ExecParams(ctx, "SELECT LENGTH($1)", [][]byte{{}}, []uint32{oidVarchar}, nil, nil).Read()
		require.NoError(t, r.Err)
		require.Equal(t, "0", string(r.Rows[0][0]))
		// Standard (transaction) tables preserve empty strings distinctly from NULL.
		r = c.ExecParams(ctx, "INSERT INTO pgsem(id,v) VALUES(5,$1)", [][]byte{{}}, []uint32{oidVarchar}, nil, nil).Read()
		require.NoError(t, r.Err)
		_, err := execSimple(c, "INSERT INTO pgsem(id,v) VALUES(6,(''))")
		require.NoError(t, err)
		_, err = execSimple(c, "UPDATE pgsem SET v=('') WHERE id=1")
		require.NoError(t, err)
		r = c.ExecParams(ctx, "SELECT id, v IS NULL, LENGTH(v) FROM pgsem WHERE id IN (1,5,6) ORDER BY id", nil, nil, nil, nil).Read()
		require.NoError(t, r.Err)
		require.Len(t, r.Rows, 3)
		for _, row := range r.Rows {
			require.Equal(t, "f", string(row[1]), string(row[0]))
			require.Equal(t, "0", string(row[2]), string(row[0]))
		}
		// Log tables cannot store empty values and must reject them instead of storing NULL.
		_, err = execSimple(c, "CREATE LOG TABLE pgsem_log(id INTEGER, v VARCHAR(20))")
		require.NoError(t, err)
		defer execSimple(c, "DROP TABLE pgsem_log")
		r = c.ExecParams(ctx, "INSERT INTO pgsem_log(id,v) VALUES(1,$1)", [][]byte{{}}, []uint32{oidVarchar}, nil, nil).Read()
		require.Equal(t, "22000", pgErrCode(r.Err))
		r = c.ExecParams(ctx, "SELECT id FROM pgsem_log", nil, nil, nil, nil).Read()
		require.NoError(t, r.Err)
		require.Empty(t, r.Rows)
	})
	t.Run("stored values", func(t *testing.T) {
		c := ts.pgxConnect(t, 0).PgConn()
		q := "INSERT INTO pgsem(id,n,v,tm) VALUES($1,$2,$3,$4) RETURNING n,tm"
		r := c.ExecParams(ctx, q, [][]byte{[]byte("10"), []byte("00042"), []byte("x"), []byte("12:34:56.123789")}, nil, nil, nil).Read()
		require.NoError(t, r.Err)
		other := b.ExecParams(ctx, "SELECT n,tm FROM pgsem WHERE id=10", nil, nil, nil, nil).Read()
		require.NoError(t, other.Err)
		require.Len(t, other.Rows, 1)
		require.Equal(t, other.Rows, r.Rows)
		r = c.ExecParams(ctx, "INSERT INTO pgsem VALUES(11,7,'a','12:34:56.123789') RETURNING tm", nil, nil, nil, nil).Read()
		require.NoError(t, r.Err)
		require.Equal(t, other.Rows[0][1], r.Rows[0][0])
		r = c.ExecParams(ctx, "INSERT INTO pgsem(n) VALUES(12) RETURNING n", nil, nil, nil, nil).Read()
		require.Equal(t, codeFeatureNotSupported, pgErrCode(r.Err))
	})
	t.Run("dynamic", func(t *testing.T) {
		c := ts.pgxConnect(t, 0).PgConn()
		r := c.ExecParams(ctx, "SELECT $1 AS v", [][]byte{[]byte("42")}, []uint32{oidInt4}, nil, nil).Read()
		require.NoError(t, r.Err)
		require.Equal(t, oidInt4, r.FieldDescriptions[0].DataTypeOID)
		r = c.ExecParams(ctx, "SELECT $1+$2 AS v", [][]byte{[]byte("2"), []byte("4")}, []uint32{oidInt4, oidInt4}, nil, nil).Read()
		require.NoError(t, r.Err)
		require.Equal(t, "6", string(r.Rows[0][0]))
		require.Equal(t, oidInt8, r.FieldDescriptions[0].DataTypeOID)
	})
}

func TestMachnetReturningBoundary(t *testing.T) {
	ts := startMachServer(t)
	c := ts.pgxConnect(t, 0).PgConn()
	other := ts.pgxConnect(t, 0).PgConn()
	ctx := testCtx(t)
	for _, ddl := range []string{
		"CREATE TABLE pgretkey(a INTEGER,b VARCHAR(20),n INTEGER,PRIMARY KEY(a,b))",
		"CREATE TABLE pgretplain(a INTEGER,n INTEGER)",
	} {
		_, err := execSimple(c, ddl)
		require.NoError(t, err)
	}
	defer execSimple(c, "DROP TABLE pgretkey")
	defer execSimple(c, "DROP TABLE pgretplain")
	for _, q := range []string{
		"INSERT INTO pgretplain(a,n) VALUES(1,2) RETURNING n",
		"INSERT INTO pgretkey(a,n) VALUES(1,2) RETURNING n",
	} {
		_, err := execSimple(c, q)
		require.Equal(t, codeFeatureNotSupported, pgErrCode(err))
	}
	r := other.ExecParams(ctx, "SELECT COUNT(*) FROM pgretplain", nil, nil, nil, nil).Read()
	require.NoError(t, r.Err)
	require.Equal(t, "0", string(r.Rows[0][0]))
	q := "INSERT INTO pgretkey(a,b,n) VALUES($2,$1,$3) RETURNING b,n"
	_, err := c.Prepare(ctx, "ret", q, nil)
	require.NoError(t, err)
	for _, key := range []string{"a'b", "next"} {
		r = c.ExecPrepared(ctx, "ret", [][]byte{[]byte(key), []byte("1"), []byte("00042")}, nil, nil).Read()
		require.NoError(t, r.Err)
		require.Equal(t, [][][]byte{{[]byte(key), []byte("42")}}, r.Rows)
	}
	r = other.ExecParams(ctx, "SELECT COUNT(*) FROM pgretkey", nil, nil, nil, nil).Read()
	require.NoError(t, r.Err)
	require.Equal(t, "2", string(r.Rows[0][0]))
}

func TestMachnetTypedNullAndReuse(t *testing.T) {
	ts := startMachServer(t)
	c := ts.pgxConnect(t, 0).PgConn()
	ctx := testCtx(t)
	r := c.ExecParams(ctx, "SELECT $1 AS v", [][]byte{nil}, []uint32{oidInt4}, nil, nil).Read()
	require.NoError(t, r.Err)
	require.Equal(t, oidInt4, r.FieldDescriptions[0].DataTypeOID)
	require.Nil(t, r.Rows[0][0])
	r = c.ExecParams(ctx, "SELECT $1 AS v", [][]byte{nil}, nil, nil, nil).Read()
	require.Equal(t, "42P18", pgErrCode(r.Err))
	_, err := c.Prepare(ctx, "twice", "SELECT $1+$1 AS v", []uint32{oidInt4})
	require.NoError(t, err)
	for _, in := range []byte{1, 2, 3} {
		r = c.ExecPrepared(ctx, "twice", [][]byte{{0, 0, 0, in}}, []int16{1}, []int16{1}).Read()
		require.NoError(t, r.Err)
		require.Equal(t, [][][]byte{{{0, 0, 0, 0, 0, 0, 0, 2 * in}}}, r.Rows)
	}
}

func TestMachnetBooleanIntegers(t *testing.T) {
	ts := startMachServer(t)
	ctx := testCtx(t)
	c := ts.pgxConnect(t, 0).PgConn()
	_, err := execSimple(c, "CREATE TABLE pg_bool_int(id INTEGER PRIMARY KEY,flag BOOLEAN DEFAULT 0)")
	require.NoError(t, err)
	defer execSimple(c, "DROP TABLE pg_bool_int")
	for i, oid := range []uint32{oidInt2, oidInt4, oidInt8} {
		name := string(rune('a' + i))
		_, err := c.Prepare(ctx, name, "INSERT INTO pg_bool_int(id,flag) VALUES($1,$2)", []uint32{oidInt4, oid})
		require.NoError(t, err)
		for _, v := range []string{"0", "2", "1"} {
			id := []byte{byte('1' + i), v[0]}
			r := c.ExecPrepared(ctx, name, [][]byte{id, []byte(v)}, nil, nil).Read()
			if v == "2" {
				require.Error(t, r.Err)
				continue
			}
			require.NoError(t, r.Err)
		}
		r := c.ExecParams(ctx, "SELECT COUNT(*) FROM pg_bool_int WHERE flag=$1", [][]byte{[]byte("1")}, []uint32{oid}, nil, nil).Read()
		require.NoError(t, r.Err)
		require.Equal(t, string(rune('1'+i)), string(r.Rows[0][0]))
	}
	for _, oid := range []uint32{oidFloat4, oidFloat8, oidNumeric} {
		r := c.ExecParams(ctx, "INSERT INTO pg_bool_int(id,flag) VALUES(90,$1)", [][]byte{[]byte("1.0")}, []uint32{oid}, nil, nil).Read()
		require.Error(t, r.Err)
	}
	r := c.ExecParams(ctx, "SELECT flag FROM pg_bool_int ORDER BY id", nil, nil, nil, nil).Read()
	require.NoError(t, r.Err)
	require.Equal(t, oidBool, r.FieldDescriptions[0].DataTypeOID)
	require.Equal(t, [][]string{{"f"}, {"t"}, {"f"}, {"t"}, {"f"}, {"t"}}, toMetaResult(t, r).rows)
}

// JDBC sends local timestamps as OID 1114 even for wall times that never
// occurred in the session zone. Do not normalize them through an instant.
func TestNativeLocalTimestamp(t *testing.T) {
	ts := startMachServer(t)
	c := ts.pgxConnect(t, 0).PgConn()
	ctx := testCtx(t)
	_, err := execSimple(c, "CREATE LOG TABLE pgwall(id INTEGER, v TIMESTAMP(9) WITHOUT TIME ZONE, dt TIMESTAMP WITH TIME ZONE)")
	require.NoError(t, err)
	defer execSimple(c, "DROP TABLE pgwall")
	_, err = execSimple(c, "SET TIME ZONE 'UTC'")
	require.NoError(t, err)
	desc, err := c.Prepare(ctx, "wall", "INSERT INTO pgwall VALUES($1,$2,TO_DATE('2024-05-06T16:30:00Z'))", nil)
	require.NoError(t, err)
	require.Equal(t, []uint32{oidInt4, oidTimestamp}, desc.ParamOIDs)
	for i, v := range []string{"1999-12-31 23:59:59.999999", "2024-03-10 02:30:00.123456"} {
		r := c.ExecPrepared(ctx, "wall", [][]byte{[]byte{byte('1' + i)}, []byte(v)}, nil, nil).Read()
		require.NoError(t, r.Err)
	}
	_, err = execSimple(c, "INSERT INTO pgwall VALUES(3,'1999-12-31 23:59:59.999999999',NULL)")
	require.NoError(t, err)
	for _, zone := range []string{"UTC", "+09:00"} {
		_, err = execSimple(c, "SET TIME ZONE '"+zone+"'")
		require.NoError(t, err)
		r := c.ExecParams(ctx, "SELECT v,dt FROM pgwall ORDER BY id", nil, nil, nil, nil).Read()
		require.NoError(t, r.Err)
		require.Len(t, r.Rows, 3)
		require.Equal(t, oidTimestamp, r.FieldDescriptions[0].DataTypeOID)
		require.Equal(t, oidTimestamptz, r.FieldDescriptions[1].DataTypeOID)
		require.Equal(t, "1999-12-31 23:59:59.999999", string(r.Rows[0][0]))
		require.Equal(t, "2024-03-10 02:30:00.123456", string(r.Rows[1][0]))
		require.Equal(t, r.Rows[0][0], r.Rows[2][0])
		b := c.ExecParams(ctx, "SELECT v FROM pgwall WHERE id=3", nil, nil, nil, []int16{1}).Read()
		require.NoError(t, b.Err)
		require.Len(t, b.Rows, 1)
		require.Equal(t, []byte{255, 255, 255, 255, 255, 255, 255, 255}, b.Rows[0][0])
	}
}

func TestNativeZonedTextParams(t *testing.T) {
	ts := startMachServer(t)
	c := ts.pgxConnect(t, 0).PgConn()
	ctx := testCtx(t)
	_, err := execSimple(c, "CREATE TABLE pgztext(id INTEGER, s VARCHAR(40), d DATETIME)")
	require.NoError(t, err)
	defer execSimple(c, "DROP TABLE pgztext")
	exec := func(t *testing.T, q string, args ...string) *pgconn.Result {
		t.Helper()
		vals := make([][]byte, len(args))
		for i, a := range args {
			vals[i] = []byte(a)
		}
		r := c.ExecParams(ctx, q, vals, nil, nil, nil).Read()
		require.NoError(t, r.Err, q)
		return r
	}
	texts := []string{"2024-01-01T00:00:00Z", "2024-01-01 09:00:00+09", "2024-01-01T09:00:00+09:00"}
	for i, s := range texts {
		exec(t, "INSERT INTO pgztext VALUES($1,$2,$3)", string(rune('1'+i)), s, s)
	}
	r := exec(t, "SELECT s FROM pgztext ORDER BY id")
	require.Len(t, r.Rows, len(texts))
	for i, s := range texts {
		require.Equal(t, s, string(r.Rows[i][0]))
	}
	require.Equal(t, "2024-01-01 09:00:00+09", string(exec(t, "SELECT $1", texts[1]).Rows[0][0]))
	require.Equal(t, "1", string(exec(t, "SELECT COUNT(*) FROM pgztext WHERE s = $1", texts[0]).Rows[0][0]))
	require.Equal(t, "3", string(exec(t, "SELECT COUNT(*) FROM pgztext WHERE d = $1", texts[0]).Rows[0][0]))
	require.Equal(t, "3", string(exec(t, "SELECT COUNT(*) FROM pgztext WHERE d BETWEEN $1 AND $2",
		"2023-12-31T23:59:59Z", "2024-01-01T09:00:01+09:00").Rows[0][0]))
	require.Equal(t, "0", string(exec(t, "SELECT COUNT(*) FROM pgztext WHERE d > $1", texts[2]).Rows[0][0]))
	// Grafana $__timeFilter() expands to RFC 3339 literals.
	require.Equal(t, "3", string(exec(t,
		"SELECT COUNT(*) FROM pgztext WHERE d BETWEEN '2023-12-31T23:59:59Z' AND '2024-01-01T09:00:00+09:00'").Rows[0][0]))
}
