package spi_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/machbase/neo-client/v2"
	client "github.com/machbase/neo-client/v2"
	"github.com/machbase/neo-client/v2/api"
	"github.com/machbase/neo-server/v8/spi"
	"github.com/stretchr/testify/require"
)

type sqlCompatFixture struct {
	db        *sql.DB
	tableName string
}

func newSQLCompatFixture(t *testing.T) *sqlCompatFixture {
	t.Helper()

	dsn := fmt.Sprintf("server=127.0.0.1:%d;user=sys;password=manager;fetch_rows=100", testServer.MachPort())
	db, err := sql.Open("machbase", dsn)
	require.NoError(t, err)
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})
	require.NoError(t, db.PingContext(t.Context()))

	tableName := fmt.Sprintf("SQL_COMPAT_%d", time.Now().UnixNano())
	_, err = db.ExecContext(t.Context(), fmt.Sprintf(`CREATE TABLE %s (ID LONG NOT NULL, NAME VARCHAR(100))`, tableName))
	require.NoError(t, err)

	t.Cleanup(func() {
		_, _ = db.ExecContext(t.Context(), fmt.Sprintf(`DROP TABLE %s`, tableName))
	})

	_, err = db.ExecContext(t.Context(), fmt.Sprintf(`INSERT INTO %s VALUES(?, ?)`, tableName), int64(1), "neo")
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), fmt.Sprintf(`INSERT INTO %s VALUES(?, ?)`, tableName), int64(2), "machbase")
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), fmt.Sprintf(`INSERT INTO %s VALUES(?, ?)`, tableName), int64(99), nil)
	require.NoError(t, err)

	return &sqlCompatFixture{db: db, tableName: tableName}
}

func TestMachbaseSQLCompatibilitySupported(t *testing.T) {
	fixture := newSQLCompatFixture(t)
	db := fixture.db
	tableName := fixture.tableName

	t.Run("db ping exec query row and prepare", func(t *testing.T) {
		require.NoError(t, db.PingContext(t.Context()))

		res, err := db.ExecContext(
			t.Context(),
			fmt.Sprintf("INSERT INTO %s VALUES(?, ?)", tableName),
			int64(3),
			"driver",
		)
		require.NoError(t, err)
		affected, err := res.RowsAffected()
		require.NoError(t, err)
		require.Equal(t, int64(1), affected)

		rows, err := db.QueryContext(t.Context(), fmt.Sprintf("SELECT ID, NAME FROM %s ORDER BY ID", tableName))
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, rows.Close())
		})

		require.True(t, rows.Next())
		var id int64
		var name string
		require.NoError(t, rows.Scan(&id, &name))
		require.Equal(t, int64(1), id)
		require.Equal(t, "neo", name)

		types, err := rows.ColumnTypes()
		require.NoError(t, err)
		require.Len(t, types, 2)
		require.Equal(t, "ID", strings.ToUpper(types[0].Name()))
		require.Equal(t, "LONG", strings.ToUpper(types[0].DatabaseTypeName()))

		require.NoError(t, rows.Close())

		var idByQueryRow int64
		var nameByQueryRow string
		require.NoError(
			t,
			db.QueryRowContext(
				t.Context(),
				fmt.Sprintf("SELECT ID, NAME FROM %s WHERE ID = ?", tableName),
				int64(2),
			).Scan(&idByQueryRow, &nameByQueryRow),
		)
		require.Equal(t, int64(2), idByQueryRow)
		require.Equal(t, "machbase", nameByQueryRow)

		stmt, err := db.PrepareContext(t.Context(), fmt.Sprintf("SELECT ID, NAME FROM %s WHERE ID = ?", tableName))
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, stmt.Close())
		})

		stmtRows, err := stmt.QueryContext(t.Context(), int64(3))
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, stmtRows.Close())
		})
		require.True(t, stmtRows.Next())
		var sid int64
		var sname string
		require.NoError(t, stmtRows.Scan(&sid, &sname))
		require.Equal(t, int64(3), sid)
		require.Equal(t, "driver", sname)

		stmtExec, err := db.PrepareContext(t.Context(), fmt.Sprintf("INSERT INTO %s VALUES(?, ?)", tableName))
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, stmtExec.Close())
		})
		execRes, err := stmtExec.ExecContext(t.Context(), int64(4), "prepared")
		require.NoError(t, err)
		execAffected, err := execRes.RowsAffected()
		require.NoError(t, err)
		require.Equal(t, int64(1), execAffected)
	})

	t.Run("last insert id is supported for auto increment primary key", func(t *testing.T) {
		autoIncTable := fmt.Sprintf("SQL_COMPAT_AUTOINC_%d", time.Now().UnixNano())
		_, err := db.ExecContext(t.Context(),
			fmt.Sprintf(`CREATE TABLE %s (ID LONG PRIMARY KEY AUTO_INCREMENT, NAME VARCHAR(100))`, autoIncTable))
		require.NoError(t, err)
		t.Cleanup(func() {
			_, _ = db.ExecContext(t.Context(), fmt.Sprintf(`DROP TABLE %s`, autoIncTable))
		})

		res, err := db.ExecContext(t.Context(),
			fmt.Sprintf("INSERT INTO %s (NAME) VALUES(?)", autoIncTable), "first")
		require.NoError(t, err)
		id, err := res.LastInsertId()
		require.NoError(t, err)
		require.Equal(t, int64(1), id)

		res, err = db.ExecContext(t.Context(),
			fmt.Sprintf("INSERT INTO %s (NAME) VALUES(?)", autoIncTable), "second")
		require.NoError(t, err)
		id, err = res.LastInsertId()
		require.NoError(t, err)
		require.Equal(t, int64(2), id)
	})

	t.Run("sql conn raw exposes optional driver interfaces", func(t *testing.T) {
		conn, err := db.Conn(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, conn.Close())
		})

		require.NoError(t, conn.PingContext(t.Context()))

		var support map[string]bool
		err = conn.Raw(func(dc any) error {
			support = map[string]bool{
				"driver.Conn":               false,
				"driver.ConnPrepareContext": false,
				"driver.ExecerContext":      false,
				"driver.QueryerContext":     false,
				"driver.Pinger":             false,
				"driver.NamedValueChecker":  false,
				"driver.Validator":          false,
				"driver.SessionResetter":    false,
				"driver.ConnBeginTx":        false,
			}
			if _, ok := dc.(driver.Conn); ok {
				support["driver.Conn"] = true
			}
			if _, ok := dc.(driver.ConnPrepareContext); ok {
				support["driver.ConnPrepareContext"] = true
			}
			if _, ok := dc.(driver.ExecerContext); ok {
				support["driver.ExecerContext"] = true
			}
			if _, ok := dc.(driver.QueryerContext); ok {
				support["driver.QueryerContext"] = true
			}
			if _, ok := dc.(driver.Pinger); ok {
				support["driver.Pinger"] = true
			}
			if _, ok := dc.(driver.NamedValueChecker); ok {
				support["driver.NamedValueChecker"] = true
			}
			if _, ok := dc.(driver.Validator); ok {
				support["driver.Validator"] = true
			}
			if _, ok := dc.(driver.SessionResetter); ok {
				support["driver.SessionResetter"] = true
			}
			if _, ok := dc.(driver.ConnBeginTx); ok {
				support["driver.ConnBeginTx"] = true
			}
			return nil
		})
		require.NoError(t, err)

		require.True(t, support["driver.Conn"])
		require.True(t, support["driver.ConnPrepareContext"])
		require.True(t, support["driver.ExecerContext"])
		require.True(t, support["driver.QueryerContext"])
		require.True(t, support["driver.Pinger"])
		require.True(t, support["driver.NamedValueChecker"])
		require.True(t, support["driver.Validator"])
		require.True(t, support["driver.SessionResetter"])
		require.True(t, support["driver.ConnBeginTx"])
	})
}

func TestMachbaseSQLCompatibilityGaps(t *testing.T) {
	fixture := newSQLCompatFixture(t)
	db := fixture.db
	tableName := fixture.tableName

	t.Run("transactions are supported", func(t *testing.T) {
		tx, err := db.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		require.NotNil(t, tx)
		require.NoError(t, tx.Rollback())
	})

	t.Run("named parameters are supported", func(t *testing.T) {
		_, err := db.ExecContext(
			t.Context(),
			fmt.Sprintf("UPDATE %s SET NAME = :name WHERE ID = 1", tableName),
			sql.Named("name", "neo"),
		)
		require.NoError(t, err)
	})

	t.Run("last insert id is not implemented without an auto increment primary key", func(t *testing.T) {
		res, err := db.ExecContext(
			t.Context(),
			fmt.Sprintf("INSERT INTO %s VALUES(?, ?)", tableName),
			int64(10),
			"gap",
		)
		require.NoError(t, err)
		_, err = res.LastInsertId()
		require.Error(t, err)
		require.Contains(t, strings.ToLower(err.Error()), "not implemented")
	})
}

func countRows(t *testing.T, db *sql.DB, tableName string) int {
	t.Helper()
	var n int
	require.NoError(t,
		db.QueryRowContext(t.Context(),
			fmt.Sprintf("SELECT COUNT(*) FROM %s", tableName)).Scan(&n))
	return n
}

func TestClientTxHelper(t *testing.T) {
	fixture := newSQLCompatFixture(t)
	db := fixture.db
	tableName := fixture.tableName
	// fixture seeds 3 rows: (1,'neo'), (2,'machbase'), (99,NULL)

	t.Run("commit on nil error", func(t *testing.T) {
		before := countRows(t, db, tableName)
		err := client.Tx(t.Context(), db, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(),
				fmt.Sprintf("INSERT INTO %s VALUES(?, ?)", tableName),
				int64(100), "tx-commit")
			return err
		})
		require.NoError(t, err)
		require.Equal(t, before+1, countRows(t, db, tableName))
	})

	t.Run("commit persists multiple inserts issued in a single closure", func(t *testing.T) {
		before := countRows(t, db, tableName)
		err := client.Tx(t.Context(), db, func(tx *sql.Tx) error {
			for i, name := range []string{"tx-multi-1", "tx-multi-2", "tx-multi-3"} {
				if _, err := tx.ExecContext(t.Context(),
					fmt.Sprintf("INSERT INTO %s VALUES(?, ?)", tableName),
					int64(110+i), name); err != nil {
					return err
				}
			}
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, before+3, countRows(t, db, tableName))
	})

	t.Run("rollback on error and errors.Is is preserved", func(t *testing.T) {
		sentinel := errors.New("intentional rollback")
		before := countRows(t, db, tableName)
		err := client.Tx(t.Context(), db, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(),
				fmt.Sprintf("INSERT INTO %s VALUES(?, ?)", tableName),
				int64(101), "tx-rollback")
			require.NoError(t, err)
			return sentinel
		})
		require.ErrorIs(t, err, sentinel)
		require.Equal(t, before, countRows(t, db, tableName))
	})

	t.Run("rollback on error inside tx", func(t *testing.T) {
		before := countRows(t, db, tableName)
		err := client.Tx(t.Context(), db, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(),
				fmt.Sprintf("INSERT INTO %s VALUES(?, ?)", tableName),
				int64(102), "tx-fail")
			require.NoError(t, err)
			// NAME column is VARCHAR(100); a type mismatch on ID forces an
			// engine-side error that must trigger rollback of the insert above.
			_, err = tx.ExecContext(t.Context(),
				fmt.Sprintf("INSERT INTO %s VALUES(?, ?)", tableName),
				"not-a-number", "bad")
			return err
		})
		require.Error(t, err)
		require.Equal(t, before, countRows(t, db, tableName))
	})

	t.Run("delete rollback restores rows", func(t *testing.T) {
		before := countRows(t, db, tableName)
		err := client.Tx(t.Context(), db, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(),
				fmt.Sprintf("DELETE FROM %s WHERE ID = ?", tableName), int64(1))
			require.NoError(t, err)
			return errors.New("abort delete")
		})
		require.Error(t, err)
		require.Equal(t, before, countRows(t, db, tableName))
	})

	t.Run("delete commit removes rows", func(t *testing.T) {
		before := countRows(t, db, tableName)
		err := client.Tx(t.Context(), db, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(),
				fmt.Sprintf("DELETE FROM %s WHERE ID = ?", tableName), int64(2))
			return err
		})
		require.NoError(t, err)
		require.Equal(t, before-1, countRows(t, db, tableName))
	})

	t.Run("panic rolls back and re-panics", func(t *testing.T) {
		before := countRows(t, db, tableName)
		require.PanicsWithValue(t, "boom", func() {
			_ = client.Tx(t.Context(), db, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(),
					fmt.Sprintf("INSERT INTO %s VALUES(?, ?)", tableName),
					int64(103), "tx-panic")
				require.NoError(t, err)
				panic("boom")
			})
		})
		require.Equal(t, before, countRows(t, db, tableName))
	})

	t.Run("tx conn commits on the same connection", func(t *testing.T) {
		conn, err := db.Conn(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, conn.Close())
		})

		before := countRows(t, db, tableName)
		err = client.TxConn(t.Context(), conn, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(),
				fmt.Sprintf("INSERT INTO %s VALUES(?, ?)", tableName),
				int64(104), "txconn-commit")
			return err
		})
		require.NoError(t, err)
		require.Equal(t, before+1, countRows(t, db, tableName))
	})

	t.Run("tx conn rolls back on error", func(t *testing.T) {
		conn, err := db.Conn(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, conn.Close())
		})

		sentinel := errors.New("txconn rollback")
		before := countRows(t, db, tableName)
		err = client.TxConn(t.Context(), conn, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(),
				fmt.Sprintf("INSERT INTO %s VALUES(?, ?)", tableName),
				int64(105), "txconn-rollback")
			require.NoError(t, err)
			return sentinel
		})
		require.ErrorIs(t, err, sentinel)
		require.Equal(t, before, countRows(t, db, tableName))
	})

	t.Run("tag table does not support transactions", func(t *testing.T) {
		tagTable := fmt.Sprintf("SQL_COMPAT_TAG_%d", time.Now().UnixNano())
		_, err := db.ExecContext(t.Context(), fmt.Sprintf(
			`CREATE TAG TABLE %s (NAME VARCHAR(100) PRIMARY KEY, TIME DATETIME BASETIME, VALUE DOUBLE)`, tagTable))
		require.NoError(t, err)
		t.Cleanup(func() {
			_, _ = db.ExecContext(t.Context(), fmt.Sprintf(`DROP TABLE %s`, tagTable))
		})

		err = client.Tx(t.Context(), db, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(),
				fmt.Sprintf("INSERT INTO %s VALUES(?, ?, ?)", tagTable),
				"tag", time.Now(), 1.0)
			return err
		})
		require.Error(t, err)
		// MACHCLI-ERR-2388, Writes to this table type are not supported in a transaction.
		require.Contains(t, err.Error(), "MACHCLI-ERR-2388, Writes to this table type are not supported in a transaction.")
	})
}

func TestMachbaseSQLCompatibilityCoreTypes(t *testing.T) {
	fixture := newSQLCompatFixture(t)
	db := fixture.db
	tableName := fixture.tableName

	t.Run("sql.Result compatibility", func(t *testing.T) {
		res, err := db.ExecContext(
			t.Context(),
			fmt.Sprintf("INSERT INTO %s VALUES(?, ?)", tableName),
			int64(11),
			"result-check",
		)
		require.NoError(t, err)

		affected, err := res.RowsAffected()
		require.NoError(t, err)
		require.Equal(t, int64(1), affected)

		affectedAgain, err := res.RowsAffected()
		require.NoError(t, err)
		require.Equal(t, int64(1), affectedAgain)
	})

	t.Run("sql.Rows compatibility", func(t *testing.T) {
		rows, err := db.QueryContext(
			t.Context(),
			fmt.Sprintf("SELECT ID, NAME FROM %s WHERE ID >= ? AND NAME IS NOT NULL ORDER BY ID", tableName),
			int64(1),
		)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, rows.Close())
		})

		cols, err := rows.Columns()
		require.NoError(t, err)
		require.Equal(t, []string{"ID", "NAME"}, []string{strings.ToUpper(cols[0]), strings.ToUpper(cols[1])})

		count := 0
		for rows.Next() {
			var id int64
			var name string
			require.NoError(t, rows.Scan(&id, &name))
			require.NotEmpty(t, name)
			count++
		}
		require.GreaterOrEqual(t, count, 2)
		require.NoError(t, rows.Err())

		// EOF after exhaustion should keep returning false.
		require.False(t, rows.Next())
		require.NoError(t, rows.Err())

		require.NoError(t, rows.Close())
		require.NoError(t, rows.Close())
	})

	t.Run("sql.Row compatibility", func(t *testing.T) {
		t.Run("single row scan", func(t *testing.T) {
			var id int64
			var name string
			err := db.QueryRowContext(
				t.Context(),
				fmt.Sprintf("SELECT ID, NAME FROM %s WHERE ID = ?", tableName),
				int64(1),
			).Scan(&id, &name)
			require.NoError(t, err)
			require.Equal(t, int64(1), id)
			require.Equal(t, "neo", name)
		})

		t.Run("no rows returns sql.ErrNoRows", func(t *testing.T) {
			var id int64
			err := db.QueryRowContext(
				t.Context(),
				fmt.Sprintf("SELECT ID FROM %s WHERE ID = ?", tableName),
				int64(-1),
			).Scan(&id)
			require.ErrorIs(t, err, sql.ErrNoRows)
		})

		t.Run("scan type mismatch returns error", func(t *testing.T) {
			var invalidDest time.Time
			err := db.QueryRowContext(
				t.Context(),
				fmt.Sprintf("SELECT NAME FROM %s WHERE ID = ?", tableName),
				int64(1),
			).Scan(&invalidDest)
			require.Error(t, err)
		})
	})
}

func TestMachbaseSQLCompatibilityAdvanced(t *testing.T) {
	fixture := newSQLCompatFixture(t)
	db := fixture.db
	tableName := fixture.tableName

	t.Run("column types metadata", func(t *testing.T) {
		rows, err := db.QueryContext(
			t.Context(),
			fmt.Sprintf("SELECT ID, NAME FROM %s ORDER BY ID", tableName),
		)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, rows.Close())
		})

		types, err := rows.ColumnTypes()
		require.NoError(t, err)
		require.Len(t, types, 2)

		require.Equal(t, "ID", strings.ToUpper(types[0].Name()))
		require.Equal(t, "NAME", strings.ToUpper(types[1].Name()))
		require.Equal(t, "LONG", strings.ToUpper(types[0].DatabaseTypeName()))
		require.Equal(t, "VARCHAR", strings.ToUpper(types[1].DatabaseTypeName()))

		require.Equal(t, reflect.TypeOf(int64(0)), types[0].ScanType())
		require.Equal(t, reflect.TypeOf(""), types[1].ScanType())

		nullableID, okID := types[0].Nullable()
		require.True(t, okID)
		require.False(t, nullableID)

		nullableName, okName := types[1].Nullable()
		require.True(t, okName)
		require.True(t, nullableName)

		length, okLength := types[1].Length()
		require.True(t, okLength)
		require.Equal(t, int64(100), length)
	})

	t.Run("null scan compatibility", func(t *testing.T) {
		row := db.QueryRowContext(
			t.Context(),
			fmt.Sprintf("SELECT ID, NAME FROM %s WHERE ID = ?", tableName),
			int64(99),
		)

		var id int64
		var name sql.NullString
		err := row.Scan(&id, &name)
		require.NoError(t, err)
		require.Equal(t, int64(99), id)
		require.False(t, name.Valid)
	})

	t.Run("context cancellation and deadline propagation", func(t *testing.T) {
		cancelCtx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := db.QueryContext(
			cancelCtx,
			fmt.Sprintf("SELECT ID, NAME FROM %s WHERE ID = ?", tableName),
			int64(1),
		)
		require.Error(t, err)
		require.ErrorIs(t, err, context.Canceled)

		expiredCtx, cancelExpired := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancelExpired()

		_, err = db.QueryContext(
			expiredCtx,
			fmt.Sprintf("SELECT ID, NAME FROM %s WHERE ID = ?", tableName),
			int64(1),
		)
		require.Error(t, err)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("connection pool max open connections", func(t *testing.T) {
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)

		conn1, err := db.Conn(t.Context())
		require.NoError(t, err)

		acquireCtx, cancelAcquire := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancelAcquire()

		errCh := make(chan error, 1)
		go func() {
			_, acqErr := db.Conn(acquireCtx)
			errCh <- acqErr
		}()

		acqErr := <-errCh
		require.Error(t, acqErr)
		require.ErrorIs(t, acqErr, context.DeadlineExceeded)

		require.NoError(t, conn1.Close())
		require.Equal(t, 1, db.Stats().MaxOpenConnections)
	})
}

func TestMachbaseSQLCompatibilityEmptyVarchar(t *testing.T) {
	ctx := t.Context()
	fixture := newSQLCompatFixture(t)
	db := fixture.db
	rows, err := db.QueryContext(ctx, `SELECT '' AS EMPTY_VARCHAR`)
	require.NoError(t, err)
	defer rows.Close()

	columnTypes, err := rows.ColumnTypes()
	require.NoError(t, err)
	require.Len(t, columnTypes, 1)
	require.Equal(t, "EMPTY_VARCHAR", strings.ToUpper(columnTypes[0].Name()))
	require.Equal(t, "VARCHAR", strings.ToUpper(columnTypes[0].DatabaseTypeName()))
	require.Equal(t, reflect.TypeOf(""), columnTypes[0].ScanType())

	require.True(t, rows.Next())

	////////////////////////////////////////////////////
	// Issue machbase/neo#1408, fixed in v8.7.0
	// Column nullability is supported since v8.7.0, empty string is considered as NULL for VARCHAR columns,
	// so the scan type should be *sql.NullString
	nullable, supportNullable := columnTypes[0].Nullable()
	require.True(t, nullable)
	require.True(t, supportNullable)

	buff := spi.MakeBuffer(columnTypes)
	require.Equal(t, "*sql.NullString", reflect.TypeOf(buff[0]).String())
	// fixed.
	////////////////////////////////////////////////////

	err = rows.Scan(buff...)
	require.NoError(t, err)

	str := client.Unbox(buff[0])
	require.Nil(t, str)
}

func TestMachbaseSQLCompatibilityProxyUser(t *testing.T) {
	ctx := t.Context()

	key := spi.DefaultKey()
	require.NotNil(t, key, "failed to get default key")
	keyPair, err := api.AuthKeyPairFromPrivateKey(key)
	require.NoError(t, err)
	privKeyPEM := strings.TrimSpace(string(keyPair.PrivateKeyPEM))
	require.NotEmpty(t, privKeyPEM)
	require.Contains(t, privKeyPEM, "BEGIN")
	require.Contains(t, privKeyPEM, "PRIVATE KEY")

	sysDSN := fmt.Sprintf("server=127.0.0.1:%d;user=sys;auth_key_pem=\"%s\";fetch_rows=100", testServer.MachPort(), privKeyPEM)
	db, err := sql.Open("machbase", sysDSN)
	require.NoError(t, err, "connect fail")
	defer db.Close()

	sysConn, err := db.Conn(ctx)
	require.NoError(t, err, "connect fail")
	defer sysConn.Close()

	result, err := sysConn.ExecContext(ctx, "CREATE USER demo IDENTIFIED BY demo")
	require.NoError(t, err)
	defer func() {
		_, err := sysConn.ExecContext(ctx, "DROP table demo.TAG_DATA")
		require.NoError(t, err)
		_, err = sysConn.ExecContext(ctx, "DROP USER demo")
		require.NoError(t, err)
	}()
	_ = result

	// connect as proxy user
	userDSN := spi.DefaultDSN(map[string]string{
		"user":       "sys as demo",
		"fetch_rows": "100",
	})
	userDB, err := sql.Open("machbase", userDSN)
	require.NoError(t, err, "connect fail")
	defer userDB.Close()

	userConn, err := userDB.Conn(ctx)
	require.NoError(t, err, "connect fail")
	defer userConn.Close()

	// create table
	result, err = userConn.ExecContext(ctx, "CREATE TAG TABLE tag_data (name VARCHAR(100) primary key, time datetime basetime, value double, json_value json)")
	require.NoError(t, err)

	now, _ := time.ParseInLocation("2006-01-02 15:04:05", "2021-01-01 00:00:00", time.UTC)
	// insert tag_data
	result, err = userConn.ExecContext(ctx, `insert into tag_data values('demo-1', ?, 1.23, '{"key1": "value1"}')`, now)
	require.NoError(t, err, "insert fail")

	// insert demo.tag_data
	result, err = sysConn.ExecContext(ctx, `insert into demo.tag_data values('demo-1', ?, 1.23, '{"key1": "value1"}')`, now.Add(1))
	require.NoError(t, err, "insert fail")

	result, err = sysConn.ExecContext(ctx, "exec table_flush(demo.tag_data)")
	require.NoError(t, err, "table_flush fail")

	row := sysConn.QueryRowContext(ctx, "select count(*) from demo.tag_data where name = ?", "demo-1")
	require.NoError(t, row.Err())
	var count int
	row.Scan(&count)
	require.Equal(t, 2, count)

	result, err = userConn.ExecContext(ctx, `drop table tag_data`)
	require.NoError(t, err, "drop table fail")

	// connect as proxy user
	proxyDSN := fmt.Sprintf("server=127.0.0.1:%d;user=sys as demo;auth_key_pem=\"%s\"", testServer.MachPort(), privKeyPEM)
	proxyDB, err := sql.Open("machbase", proxyDSN) // This is to ensure the driver is registered for the proxy user connection.
	require.NoError(t, err, "connect fail")
	defer proxyDB.Close()

	proxyConn, err := proxyDB.Conn(ctx)
	require.NoError(t, err, "connect fail")
	defer proxyConn.Close()

	result, err = proxyConn.ExecContext(ctx, "CREATE TAG TABLE tag_data (name VARCHAR(100) primary key, time datetime basetime, value double, json_value json)")
	require.NoError(t, err, fmt.Sprintf("create table fail: %T", db))

	// insert tag_data
	result, err = proxyConn.ExecContext(ctx, `insert into tag_data values('demo-1', ?, 1.23, '{"key1": "value1"}')`, now)
	require.NoError(t, err, "insert fail")

	// insert demo.tag_data
	result, err = sysConn.ExecContext(ctx, `insert into demo.tag_data values('demo-1', ?, 1.23, '{"key1": "value1"}')`, now.Add(1))
	require.NoError(t, err, "insert fail")

	result, err = sysConn.ExecContext(ctx, "exec table_flush(demo.tag_data)")
	require.NoError(t, err, "table_flush fail")

	////////////////////////////////////////////////
	// Issue machbase/neo#1445 meta table accessibility for proxy user
	for _, metaTable := range []string{"_tag_data_meta", "demo._tag_data_meta", "machbasedb.demo._tag_data_meta"} {
		rows, err := proxyConn.QueryContext(ctx, fmt.Sprintf("select * from %s", metaTable))
		require.NoError(t, err)
		nrow := 0
		for rows.Next() {
			var id int64
			var name string
			err := rows.Scan(&id, &name)
			require.NoError(t, err)
			nrow++
		}
		rows.Close()
		require.Equal(t, 1, nrow)
	}
	// fixed.
	////////////////////////////////////////////////

	for _, table := range []string{"demo._tag_data_meta", "machbasedb.demo._tag_data_meta"} {
		rows, err := sysConn.QueryContext(ctx, fmt.Sprintf("select * from %s", table))
		require.NoError(t, err)
		nrow := 0
		for rows.Next() {
			var id int64
			var name string
			err := rows.Scan(&id, &name)
			require.NoError(t, err)
			nrow++
		}
		rows.Close()
		require.Equal(t, 1, nrow)
	}
	row = sysConn.QueryRowContext(ctx, "select count(*) from demo.tag_data where name = ?", "demo-1")
	require.NoError(t, row.Err())
	row.Scan(&count)
	require.Equal(t, 2, count)
}

// Issue machbase/neo#1395
func TestStatementCacheBehavior(t *testing.T) {
	conn, err := spi.Connect(t.Context(), "sys")
	if err != nil {
		panic(err)
	}
	defer conn.Close()

	sqlCreateTable := "create tag table if not exists stmtcache (name varchar(80) primary key, time datetime basetime, value double)"
	sqlInsert := "insert into stmtcache values (?, ?, ?)"

	// create table
	result, err := conn.ExecContext(t.Context(), sqlCreateTable)
	_ = result
	if err != nil {
		panic(err)
	}

	// insert data, statement cached
	result, err = conn.ExecContext(t.Context(), sqlInsert, "Alice", "2024-06-01 00:00:00", 123.45)
	if err != nil {
		panic(err)
	}

	// drop table
	result, err = conn.ExecContext(t.Context(), "drop table stmtcache")
	if err != nil {
		panic(err)
	}

	// re-create table
	result, err = conn.ExecContext(t.Context(), sqlCreateTable)
	if err != nil {
		panic(err)
	}
	// insert data again
	result, err = conn.ExecContext(t.Context(), sqlInsert, "Bob", "2024-06-02 00:00:00", 678.90)
	if err != nil {
		panic(err)
	}

	rows, err := conn.QueryContext(t.Context(), "select * from stmtcache")
	if err != nil {
		panic(err)
	}
	defer rows.Close()

	require.True(t, rows.Next())
	var name string
	var ts time.Time
	var value float64
	if err := rows.Scan(&name, &ts, &value); err != nil {
		panic(err)
	}
	require.Equal(t, "Bob", name)
	require.Equal(t, "2024-06-02 00:00:00", ts.In(time.Local).Format("2006-01-02 00:00:00"))
	require.Equal(t, 678.90, value)

	if err := rows.Err(); err != nil {
		panic(err)
	}
}

// Issue machbase/neo#1402
func TestMultiUserSessionTableBehavior(t *testing.T) {
	sysConn, err := spi.Connect(t.Context(), "sys")
	if err != nil {
		panic(err)
	}
	defer sysConn.Close()

	result, err := sysConn.ExecContext(t.Context(), "CREATE USER eve IDENTIFIED BY pass")
	_ = result
	if err != nil {
		panic(err)
	}
	defer func() {
		// drop user
		result, err = sysConn.ExecContext(t.Context(), "drop user eve")
		if err != nil {
			panic(err)
		}
	}()

	userConn, err := spi.Connect(t.Context(), "eve")
	if err != nil {
		panic(err)
	}
	defer userConn.Close()

	sqlCreateTable := "create tag table data (name varchar(80) primary key, time datetime basetime, value double)"

	// create table
	result, err = userConn.ExecContext(t.Context(), sqlCreateTable)
	if err != nil {
		panic(err)
	}

	// insert data, statement cached
	result, err = userConn.ExecContext(t.Context(), "insert into data values (?, ?, ?)", "Alice", "2024-06-01 00:00:00", 123.45)
	if err != nil {
		panic(err)
	}
	result, err = sysConn.ExecContext(t.Context(), "exec table_flush(eve.data)")
	if err != nil {
		panic(err)
	}

	row := userConn.QueryRowContext(t.Context(), "select count(*) from data")
	if err := row.Err(); err != nil {
		panic(err)
	}
	var count int
	if err := row.Scan(&count); err != nil {
		panic(err)
	}
	require.Equal(t, 1, count)

	rows, err := userConn.QueryContext(t.Context(), "select * from data where name = ?", "Alice")
	if err != nil {
		panic(err)
	}
	defer rows.Close()
	require.True(t, rows.Next())
	var name string
	var timeVal time.Time
	var value float64
	if err := rows.Scan(&name, &timeVal, &value); err != nil {
		panic(err)
	}
	require.Equal(t, "Alice", name)
	require.Equal(t, "2024-06-01 00:00:00", timeVal.In(time.Local).Format("2006-01-02 15:04:05"))
	require.Equal(t, 123.45, value)

	result, err = sysConn.ExecContext(t.Context(), "insert into eve.data values (?, ?, ?)", "Bob", "2024-06-02 00:00:00", 678.90)
	_ = result
	if err != nil {
		panic(err)
	}

	rows, err = sysConn.QueryContext(t.Context(), "select * from eve.data")
	if err != nil {
		panic(err)
	}
	defer rows.Close()
	expects := []struct {
		name    string
		timeVal time.Time
		value   float64
	}{
		{"Alice", time.Date(2024, 6, 1, 0, 0, 0, 0, time.Local), 123.45},
		{"Bob", time.Date(2024, 6, 2, 0, 0, 0, 0, time.Local), 678.90},
	}
	nrow := 0
	for rows.Next() {
		var name string
		var timeVal time.Time
		var value float64
		if err := rows.Scan(&name, &timeVal, &value); err != nil {
			panic(err)
		}
		require.Equal(t, expects[nrow].name, name)
		require.Equal(t, expects[nrow].timeVal, timeVal.In(time.Local))
		require.Equal(t, expects[nrow].value, value)
		nrow++
	}
	require.NoError(t, rows.Err())

	// drop table
	result, err = sysConn.ExecContext(t.Context(), "drop table eve.data")
	if err != nil {
		panic(err)
	}
}

// Issue machbase/neo#1403
// Issue machbase/neo#1410
// Issue machbase/neo#1418
func TestMultiUserSessionIndexBehavior(t *testing.T) {
	sysConn, err := spi.Connect(t.Context(), "sys")
	if err != nil {
		panic(err)
	}
	defer sysConn.Close()

	result, err := sysConn.ExecContext(t.Context(), "CREATE USER david IDENTIFIED BY pass")
	_ = result
	if err != nil {
		panic(err)
	}
	defer func() {
		// drop user
		result, err = sysConn.ExecContext(t.Context(), "drop user david")
		if err != nil {
			panic(err)
		}
	}()

	userConn, err := spi.Connect(t.Context(), "david")
	if err != nil {
		panic(err)
	}
	defer userConn.Close()

	sqlCreateTable := "create tag table data (name varchar(80) primary key, time datetime basetime, value double)"

	// create table
	result, err = userConn.ExecContext(t.Context(), sqlCreateTable)
	if err != nil {
		panic(err)
	}

	defer func() {
		// drop table
		result, err = userConn.ExecContext(t.Context(), "drop table data cascade")
		if err != nil {
			panic(err)
		}
	}()

	// insert data, statement cached
	result, err = userConn.ExecContext(t.Context(), "insert into data values (?, ?, ?)", "Alice", "2024-06-01 00:00:00", 123.45)
	if err != nil {
		panic(err)
	}
	result, err = sysConn.ExecContext(t.Context(), "exec table_flush(david.data)")
	if err != nil {
		panic(err)
	}

	row := userConn.QueryRowContext(t.Context(), "select count(*) from data")
	if err := row.Err(); err != nil {
		panic(err)
	}
	var count int
	if err := row.Scan(&count); err != nil {
		panic(err)
	}
	require.Equal(t, 1, count)

	for _, indexName := range []string{"idx_data_value", "david.idx_data_value"} {
		result, err = sysConn.ExecContext(t.Context(), fmt.Sprintf("create index %s on david.data(value)", indexName))
		if err != nil {
			panic(err)
		}
		time.Sleep(3 * time.Second)

		rows, err := userConn.QueryContext(t.Context(), "select name, type from m$sys_indexes")
		if err != nil {
			panic(err)
		}

		expects := []struct {
			indexName string
			found     bool
		}{
			{"_DATA_META_NAME", false},
			{"_DATA_META__LAST_UPDATE_TIME", false},
			{"__PK_IDX__DATA_META", false},
			{"IDX_DATA_VALUE", false},
		}
		nrow := 0
		for rows.Next() {
			var foundIndexName string
			var indexType int
			if err := rows.Scan(&foundIndexName, &indexType); err != nil {
				panic(err)
			}
			found := false
			for i := range expects {
				if strings.Contains(foundIndexName, expects[i].indexName) {
					found = true
					expects[i].found = true
					break
				}
			}
			if !found {
				t.Logf("unexpected index: %s", foundIndexName)
				t.Fail()
			}
			nrow++
		}
		require.NoError(t, rows.Err())
		rows.Close()

		for _, expect := range expects {
			require.True(t, expect.found, fmt.Sprintf("%s not found in m$sys_indexes (created %s)", expect.indexName, indexName))
		}

		// Issue machbase/neo#1418
		result, err = sysConn.ExecContext(t.Context(), "drop index david.idx_data_value")
		if err != nil {
			panic(err)
		}
	}
}

func TestMachbaseSQLCompatibilityAffectedRows(t *testing.T) {
	dsn := fmt.Sprintf("server=127.0.0.1:%d;user=sys;password=manager;fetch_rows=100", testServer.MachPort())
	db, err := sql.Open("machbase", dsn)
	require.NoError(t, err)
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})
	require.NoError(t, db.PingContext(t.Context()))

	conn, err := db.Conn(t.Context())
	if err != nil {
		panic(err)
	}
	defer conn.Close()

	result, err := conn.ExecContext(t.Context(), "CREATE TAG TABLE IF NOT EXISTS affected_rows_test (name VARCHAR(100) primary key, time DATETIME base time, value DOUBLE)")
	if err != nil {
		panic(err)
	}
	defer func() {
		_, err := conn.ExecContext(t.Context(), "DROP TABLE affected_rows_test")
		if err != nil {
			panic(err)
		}
	}()

	result, err = conn.ExecContext(t.Context(), "INSERT INTO affected_rows_test VALUES (?, ?, ?)", "Alice", "2024-06-01 00:00:00", 123.45)
	if err != nil {
		panic(err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		panic(err)
	}
	require.Equal(t, int64(1), affected)
	_, err = conn.ExecContext(t.Context(), "exec table_flush(affected_rows_test)")
	if err != nil {
		panic(err)
	}

	obj := struct {
		Name  string    `db:"name"`
		Time  time.Time `db:"time"`
		Value float64   `db:"value"`
	}{}
	err = conn.QueryRowContext(t.Context(), "SELECT name, time, value FROM affected_rows_test WHERE name = ?", "Alice").Scan(&obj.Name, &obj.Time, &obj.Value)
	if err != nil {
		panic(err)
	}
	require.Equal(t, "Alice", obj.Name)
	require.Equal(t, "2024-06-01 00:00:00", obj.Time.Format("2006-01-02 15:04:05"))
	require.Equal(t, 123.45, obj.Value)

	// FIXME: Issue dbms-nfx#4127
	//
	// Update value is working only when name and time is specified with literal value,
	// but not working when using placeholders for name and time.
	result, err = conn.ExecContext(t.Context(), "UPDATE affected_rows_test SET value = ? WHERE name = 'Alice' AND time = '2024-06-01 00:00:00'", 456.78)
	if err != nil {
		panic(err)
	}

	affected, err = result.RowsAffected()
	if err != nil {
		panic(err)
	}
	require.Equal(t, int64(1), affected)

	err = conn.QueryRowContext(t.Context(), "SELECT name, time, value FROM affected_rows_test WHERE name = ?", "Alice").Scan(&obj.Name, &obj.Time, &obj.Value)
	if err != nil {
		panic(err)
	}
	require.Equal(t, "Alice", obj.Name)
	require.Equal(t, "2024-06-01 00:00:00", obj.Time.Format("2006-01-02 15:04:05"))
	require.Equal(t, 456.78, obj.Value)

	result, err = conn.ExecContext(t.Context(), "DELETE FROM affected_rows_test WHERE name = ?", "Alice")
	if err != nil {
		panic(err)
	}
	affected, err = result.RowsAffected()
	if err != nil {
		panic(err)
	}
	require.Equal(t, int64(1), affected)
}

func TestMachbaseSQLCompatibilityUpsertResultMessage(t *testing.T) {
	dsn := fmt.Sprintf("server=127.0.0.1:%d;user=sys;password=manager;fetch_rows=100", testServer.MachPort())
	db, err := sql.Open("machbase", dsn)
	require.NoError(t, err)
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})
	require.NoError(t, db.PingContext(t.Context()))

	tableName := fmt.Sprintf("UPSERT_RESULT_%d", time.Now().UnixNano())
	_, err = db.ExecContext(t.Context(), fmt.Sprintf("CREATE TABLE %s (ID LONG PRIMARY KEY, NAME VARCHAR(100), VALUE LONG)", tableName))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.ExecContext(t.Context(), fmt.Sprintf("DROP TABLE %s", tableName))
	})

	meta := &client.Meta{}
	ctx := context.WithValue(t.Context(), client.MetaKey, meta)
	upsertSQL := fmt.Sprintf("INSERT INTO %s VALUES(?, ?, ?) ON DUPLICATE KEY UPDATE SET VALUE = ?", tableName)

	insertResult, err := db.ExecContext(ctx, upsertSQL, int64(1), "normal", int64(10), int64(10))
	require.NoError(t, err)
	insertAffected, err := insertResult.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(1), insertAffected)
	require.Equal(t, "a row inserted.", meta.Message())

	upsertResult, err := db.ExecContext(ctx, upsertSQL, int64(1), "normal", int64(10), int64(20))
	require.NoError(t, err)
	upsertAffected, err := upsertResult.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(1), upsertAffected)

	// Issue machbase/dbms-nfx#4172: the engine should report an UPDATE statement type
	// when ON DUPLICATE KEY UPDATE modifies an existing row, so neo-client shows
	// "a row updated." instead of the old duplicated INSERT/INSERT result.
	// as expected, it is not fixed yet, so we comment out the assertion for now.
	// require.Equal(t, "a row updated.", meta.Message())
	require.Equal(t, "a row inserted.", meta.Message())

	var value int64
	require.NoError(t, db.QueryRowContext(ctx, fmt.Sprintf("SELECT VALUE FROM %s WHERE ID = ?", tableName), int64(1)).Scan(&value))
	require.Equal(t, int64(20), value)
}

func TestMachbaseSQLCompatibilityUseDatabaseReleasesStatementReferences(t *testing.T) {
	dsn := fmt.Sprintf("server=127.0.0.1:%d;user=sys;password=manager;fetch_rows=100", testServer.MachPort())
	dbName := fmt.Sprintf("USEDB_%d", time.Now().UnixNano())
	pool1, err := sql.Open("machbase", dsn)
	require.NoError(t, err)
	pool1.SetMaxOpenConns(1)
	pool1.SetMaxIdleConns(1)

	pool2, err := sql.Open("machbase", dsn)
	require.NoError(t, err)
	pool2.SetMaxOpenConns(1)
	pool2.SetMaxIdleConns(1)

	var conn1 *sql.Conn
	var conn2 *sql.Conn
	databaseDropped := false
	t.Cleanup(func() {
		if conn1 != nil {
			_ = conn1.Close()
		}
		if conn2 != nil {
			_ = conn2.Close()
		}
		_ = pool1.Close()
		_ = pool2.Close()
		if !databaseDropped {
			cleanupDatabase(t, dsn, dbName)
		}
	})

	conn1, err = pool1.Conn(t.Context())
	require.NoError(t, err)

	_, err = conn1.ExecContext(t.Context(), "CREATE DATABASE IF NOT EXISTS "+dbName)
	require.NoError(t, err)
	_, err = conn1.ExecContext(t.Context(), "USE "+dbName)
	require.NoError(t, err)
	_, err = conn1.ExecContext(t.Context(), "CREATE TABLE use_database_example_t (ID LONG PRIMARY KEY, NAME VARCHAR(40))")
	require.NoError(t, err)
	_, err = conn1.ExecContext(t.Context(), "INSERT INTO use_database_example_t VALUES(?, ?)", int64(1), "alpha")
	require.NoError(t, err)
	_, err = conn1.ExecContext(t.Context(), "INSERT INTO use_database_example_t VALUES(:id, :name)", sql.Named("id", int64(2)), sql.Named("name", "bravo"))
	require.NoError(t, err)
	requireNameByID(t, conn1, "SELECT NAME FROM use_database_example_t WHERE ID = ?", int64(1), "alpha")
	requireNameByID(t, conn1, "SELECT NAME FROM use_database_example_t WHERE ID = :id", sql.Named("id", int64(2)), "bravo")

	_, err = conn1.ExecContext(t.Context(), "USE MACHBASEDB")
	require.NoError(t, err)

	conn2, err = pool2.Conn(t.Context())
	require.NoError(t, err)

	// Issue machbase/dbms-nfx#4174: switching a session back from USE <db> to
	// MACHBASEDB should release statement references to the previous database,
	// allowing another live session to drop that database.
	_, err = conn2.ExecContext(t.Context(), "DROP DATABASE "+dbName+" CASCADE")
	require.NoError(t, err)
	databaseDropped = true
}

func TestMachbaseSQLCompatibilityCrossDatabaseTagStatView(t *testing.T) {
	dsn := fmt.Sprintf("server=127.0.0.1:%d;user=sys;password=manager;fetch_rows=100;statement_cache=off", testServer.MachPort())
	dbName := fmt.Sprintf("CROSSSTAT_%d", time.Now().UnixNano())
	tableName := fmt.Sprintf("ATABLE_%d", time.Now().UnixNano())
	db, err := sql.Open("machbase", dsn)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = conn.ExecContext(context.Background(), "USE MACHBASEDB")
		_, _ = conn.ExecContext(context.Background(), "DROP TABLE "+tableName+" CASCADE")
		_ = conn.Close()
		_ = db.Close()
		cleanupDatabase(t, dsn, dbName)
	})

	createTagTableSQL := fmt.Sprintf("CREATE TAG TABLE IF NOT EXISTS %s (NAME VARCHAR(40) PRIMARY KEY, TIME DATETIME BASETIME, VALUE DOUBLE SUMMARIZED)", tableName)
	_, err = conn.ExecContext(t.Context(), "CREATE DATABASE IF NOT EXISTS "+dbName)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "USE MACHBASEDB")
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), createTagTableSQL)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), fmt.Sprintf("INSERT INTO %s VALUES(?, ?, ?)", tableName), "default", time.Now(), 1.0)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "EXEC TABLE_FLUSH("+tableName+")")
	require.NoError(t, err)

	_, err = conn.ExecContext(t.Context(), "USE "+dbName)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), createTagTableSQL)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), fmt.Sprintf("INSERT INTO %s VALUES(?, ?, ?)", tableName), "other", time.Now(), 2.0)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "EXEC TABLE_FLUSH("+tableName+")")
	require.NoError(t, err)

	statView := "V$" + tableName + "_STAT"
	_, err = conn.ExecContext(t.Context(), "USE MACHBASEDB")
	require.NoError(t, err)

	// Issue machbase/dbms-nfx#4176: database-qualified V$<TAG_TABLE>_STAT should
	// be resolved against the SQL qualifier, not the current session database.
	requireRelationCount(t, conn, "MACHBASEDB.SYS."+statView, int64(1))
	requireRelationCount(t, conn, dbName+".SYS."+tableName, int64(1))
	requireRelationCount(t, conn, dbName+".SYS."+statView, int64(1))

	_, err = conn.ExecContext(t.Context(), "USE "+dbName)
	require.NoError(t, err)
	requireRelationCount(t, conn, statView, int64(1))
	requireRelationCount(t, conn, dbName+".SYS."+statView, int64(1))
	requireRelationCount(t, conn, "MACHBASEDB.SYS."+statView, int64(1))
}

func requireNameByID(t *testing.T, conn *sql.Conn, query string, id any, want string) {
	t.Helper()
	var name string
	require.NoError(t, conn.QueryRowContext(t.Context(), query, id).Scan(&name))
	require.Equal(t, want, name)
}

func requireRelationCount(t *testing.T, conn *sql.Conn, relation string, want int64) {
	t.Helper()
	var count int64
	require.NoError(t, conn.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+relation).Scan(&count))
	require.Equal(t, want, count)
}

func cleanupDatabase(t *testing.T, dsn, dbName string) {
	t.Helper()
	db, err := sql.Open("machbase", dsn)
	if err != nil {
		return
	}
	defer db.Close()

	deadline := time.Now().Add(time.Second)
	for {
		_, _ = db.ExecContext(context.Background(), "USE MACHBASEDB")
		_, err = db.ExecContext(context.Background(), "DROP DATABASE "+dbName+" CASCADE")
		if err == nil || time.Now().After(deadline) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// dropDatabaseWhenIdle drops dbName on a dedicated session switched back to
// MACHBASEDB. Sessions closed just before (e.g. a pool opened with
// database=<dbName>) are released by the server asynchronously, so the drop is
// retried while the server still reports the database as in use.
func dropDatabaseWhenIdle(db *sql.DB, dbName string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "USE MACHBASEDB"); err != nil {
		return err
	}
	for {
		_, err = conn.ExecContext(ctx, "DROP DATABASE "+dbName+" CASCADE")
		if err == nil || !strings.Contains(err.Error(), "active sessions or statements") {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func TestMachbaseSQLCompatibilityDatabase(t *testing.T) {
	dsn := fmt.Sprintf("server=127.0.0.1:%d;user=sys;password=manager;fetch_rows=100", testServer.MachPort())
	db, err := sql.Open("machbase", dsn)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})
	require.NoError(t, db.PingContext(t.Context()))

	_, err = db.ExecContext(t.Context(), "CREATE DATABASE IF NOT EXISTS testdb")
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, dropDatabaseWhenIdle(db, "testdb", 10*time.Second))
	})

	dbConn, err := db.Conn(t.Context())
	require.NoError(t, err)
	defer func() {
		// Return the session to the pool without a reference to testdb.
		_, err := dbConn.ExecContext(context.Background(), "USE MACHBASEDB")
		require.NoError(t, err)
		require.NoError(t, dbConn.Close())
	}()

	_, err = dbConn.ExecContext(t.Context(), "USE testdb")
	require.NoError(t, err)
	_, err = dbConn.ExecContext(t.Context(), "CREATE TABLE test_table (id LONG PRIMARY KEY AUTO_INCREMENT, name VARCHAR(100))")
	require.NoError(t, err)

	dsn = fmt.Sprintf("%s;database=testdb", dsn)
	testdb, err := sql.Open("machbase", dsn)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, testdb.Close())
	})

	testConn, err := testdb.Conn(t.Context())
	require.NoError(t, err)
	defer testConn.Close()

	result, err := testdb.ExecContext(t.Context(), "INSERT INTO test_table (name) VALUES ('test1')")
	require.NoError(t, err)
	affected, err := result.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(1), affected)

	lastInsertID, err := result.LastInsertId()
	require.NoError(t, err)
	require.Equal(t, int64(1), lastInsertID)

	result, err = dbConn.ExecContext(t.Context(), "INSERT INTO test_table (name) VALUES ('test2')")
	require.NoError(t, err)
	affected, err = result.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(1), affected)

	lastInsertID, err = result.LastInsertId()
	require.NoError(t, err)
	require.Equal(t, int64(2), lastInsertID)

	rows, err := testConn.QueryContext(t.Context(), "SELECT * FROM test_table")
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name string
		err := rows.Scan(&id, &name)
		require.NoError(t, err)
		switch name {
		case "test1":
			require.Equal(t, int64(1), id)
		case "test2":
			require.Equal(t, int64(2), id)
		default:
			t.Fatalf("unexpected name: %s", name)
		}
	}
	require.NoError(t, rows.Err())
}

// TestPartialFetchStatementReuse is a regression test for MACHCLI-ERR-3008
// ("Protocol = Prepare, State = Fetch in progress"): a result set abandoned
// before the server sent its last chunk used to be returned to the statement
// cache with the server-side cursor still open, so every other reuse failed.
// Issue: machbase/neo#1459
func TestPartialFetchStatementReuse(t *testing.T) {
	dsn := fmt.Sprintf("server=127.0.0.1:%d;user=sys;password=manager;fetch_rows=10", testServer.MachPort())
	db, err := sql.Open("machbase", dsn)
	require.NoError(t, err)
	// a single connection forces the cached statement to be reused every time
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	tableName := fmt.Sprintf("PARTIAL_FETCH_%d", time.Now().UnixNano())
	_, err = db.ExecContext(t.Context(), fmt.Sprintf(`CREATE TAG TABLE %s ( NAME VARCHAR(100) PRIMARY KEY, TIME DATETIME BASE TIME, VALUE DOUBLE)`, tableName))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.ExecContext(t.Context(), fmt.Sprintf(`DROP TABLE %s`, tableName))
	})

	// more rows than fetch_rows, so reading a few rows leaves the cursor open
	for i := 0; i < 50; i++ {
		_, err = db.ExecContext(t.Context(),
			fmt.Sprintf(`INSERT INTO %s VALUES(?, ?, ?)`, tableName), fmt.Sprintf("name-%d", i), time.Now(), float64(i))
		require.NoError(t, err)
	}

	selectSql := fmt.Sprintf("SELECT NAME, TIME, VALUE FROM %s ORDER BY TIME", tableName)

	t.Run("query closed after partial fetch", func(t *testing.T) {
		for i := 0; i < 5; i++ {
			rows, err := db.QueryContext(t.Context(), selectSql)
			require.NoError(t, err, "iteration %d", i)
			require.True(t, rows.Next())
			var name string
			var timeVal time.Time
			var value float64
			require.NoError(t, rows.Scan(&name, &timeVal, &value))
			require.NoError(t, rows.Close(), "iteration %d", i)
		}
	})

	t.Run("query row on multi row result", func(t *testing.T) {
		for i := 0; i < 5; i++ {
			var name string
			var timeVal time.Time
			var value float64
			require.NoError(t, db.QueryRowContext(t.Context(), selectSql).Scan(&name, &timeVal, &value), "iteration %d", i)
		}
	})

	t.Run("prepared statement reused after partial fetch", func(t *testing.T) {
		stmt, err := db.PrepareContext(t.Context(), selectSql)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, stmt.Close())
		})
		for i := 0; i < 5; i++ {
			rows, err := stmt.QueryContext(t.Context())
			require.NoError(t, err, "iteration %d", i)
			require.True(t, rows.Next())
			var name string
			var timeVal time.Time
			var value float64
			require.NoError(t, rows.Scan(&name, &timeVal, &value))
			require.NoError(t, rows.Close(), "iteration %d", i)
		}
		// the statement must still be usable for a full scan
		rows, err := stmt.QueryContext(t.Context())
		require.NoError(t, err)
		defer rows.Close()
		count := 0
		for rows.Next() {
			count++
		}
		require.NoError(t, rows.Err())
		require.Equal(t, 50, count)
	})
}

type tagScanFixture struct {
	db        *sql.DB
	tableName string
}

func newTagScanFixture(t *testing.T) *tagScanFixture {
	t.Helper()

	dsn := fmt.Sprintf("server=127.0.0.1:%d;user=sys;password=manager", testServer.MachPort())
	db, err := sql.Open("machbase", dsn)
	require.NoError(t, err)
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	tableName := fmt.Sprintf("TAG_SCAN_%d", time.Now().UnixNano())
	_, err = db.ExecContext(t.Context(),
		fmt.Sprintf(`CREATE TABLE %s (ID LONG, NAME VARCHAR(100), VALUE DOUBLE, BINDATA BINARY, JSONDATA JSON)`, tableName))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), fmt.Sprintf(`DROP TABLE %s`, tableName))
	})

	insert := fmt.Sprintf(`INSERT INTO %s VALUES(?, ?, ?, ?, ?)`, tableName)
	_, err = db.ExecContext(t.Context(), insert, int64(1), "neo", 1.5, []byte{0x01, 0x02, 0xfe}, api.JSONString(`{"key":"value1"}`))
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), insert, int64(2), "machbase", 2.5, []byte("mach"), `{"key":"value2"}`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), insert, int64(3), nil, 3.5, nil, nil)
	require.NoError(t, err)

	return &tagScanFixture{db: db, tableName: tableName}
}

func (f *tagScanFixture) query(t *testing.T, sqlText string, args ...any) *sql.Rows {
	t.Helper()
	rows, err := f.db.QueryContext(t.Context(), fmt.Sprintf(sqlText, f.tableName), args...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rows.Close() })
	return rows
}

type tagScanRow struct {
	ID       int64           `db:"ID"`
	Name     *string         `db:"NAME"`
	Value    float64         `db:"VALUE"`
	JsonData *api.JSONString `db:"JSONDATA"`
}

type pointerReceiverValuer struct {
	Name string `db:"NAME"`
}

func (*pointerReceiverValuer) Value() (driver.Value, error) {
	return nil, nil
}

func TestScanByTag(t *testing.T) {
	fixture := newTagScanFixture(t)

	t.Run("scan all", func(t *testing.T) {
		rows := fixture.query(t, `SELECT ID, NAME, VALUE, JSONDATA FROM %s ORDER BY ID`)
		defer rows.Close()

		items, err := client.ScanAll[tagScanRow](rows)
		require.NoError(t, err)
		require.Len(t, items, 3)
		require.Equal(t, int64(1), items[0].ID)
		require.Equal(t, "neo", *items[0].Name)
		require.Equal(t, 1.5, items[0].Value)
		// a NULL VARCHAR arrives as a nil pointer
		require.Nil(t, items[2].Name)
		require.Equal(t, 3.5, items[2].Value)
		require.Equal(t, api.JSONString(`{"key":"value1"}`), *items[0].JsonData)
		require.Equal(t, api.JSONString(`{"key":"value2"}`), *items[1].JsonData)
		require.Nil(t, items[2].JsonData)
	})

	t.Run("scan all into pointer slice", func(t *testing.T) {
		rows := fixture.query(t, `SELECT ID, NAME, VALUE, JSONDATA FROM %s ORDER BY ID`)
		defer rows.Close()

		items, err := client.ScanAll[*tagScanRow](rows)
		require.NoError(t, err)
		require.Len(t, items, 3)
		require.Equal(t, "machbase", *items[1].Name)
	})

	t.Run("scan one", func(t *testing.T) {
		rows := fixture.query(t, `SELECT ID, NAME, VALUE, JSONDATA FROM %s WHERE ID = ?`, int64(2))
		defer rows.Close()

		item, err := client.ScanOne[tagScanRow](rows)
		require.NoError(t, err)
		require.Equal(t, int64(2), item.ID)
		require.Equal(t, "machbase", *item.Name)
	})

	t.Run("scan one returns ErrNoRows", func(t *testing.T) {
		rows := fixture.query(t, `SELECT ID, NAME, VALUE, JSONDATA FROM %s WHERE ID = ?`, int64(9999))
		defer rows.Close()

		_, err := client.ScanOne[tagScanRow](rows)
		require.ErrorIs(t, err, sql.ErrNoRows)
	})

	t.Run("scan struct on current row", func(t *testing.T) {
		rows := fixture.query(t, `SELECT ID, NAME, VALUE, JSONDATA FROM %s ORDER BY ID`)
		defer rows.Close()

		require.True(t, rows.Next())
		var item tagScanRow
		require.NoError(t, client.ScanStruct(rows, &item))
		require.Equal(t, int64(1), item.ID)
	})

	t.Run("scan row", func(t *testing.T) {
		rows := fixture.query(t, `SELECT ID, NAME, VALUE, JSONDATA FROM %s ORDER BY ID`)
		defer rows.Close()

		var item tagScanRow
		require.NoError(t, client.ScanRow(rows, &item))
		require.Equal(t, int64(1), item.ID)
	})

	t.Run("scan rows into slice", func(t *testing.T) {
		rows := fixture.query(t, `SELECT ID, NAME, VALUE, JSONDATA FROM %s ORDER BY ID`)
		defer rows.Close()

		var items []tagScanRow
		require.NoError(t, client.ScanRows(rows, &items))
		require.Len(t, items, 3)
		require.Equal(t, int64(3), items[2].ID)
	})

	t.Run("column name match is case insensitive", func(t *testing.T) {
		type lowerCased struct {
			ID   int64  `db:"id"`
			Name string `db:"name"`
		}
		rows := fixture.query(t, `SELECT ID, NAME FROM %s WHERE ID = ?`, int64(1))
		defer rows.Close()

		item, err := client.ScanOne[lowerCased](rows)
		require.NoError(t, err)
		require.Equal(t, "neo", item.Name)
	})

	t.Run("json tag is used as fallback", func(t *testing.T) {
		type jsonTagged struct {
			ID   int64  `json:"id"`
			Name string `json:"name,omitempty"`
		}
		rows := fixture.query(t, `SELECT ID, NAME FROM %s WHERE ID = ?`, int64(1))
		defer rows.Close()

		item, err := client.ScanOne[jsonTagged](rows)
		require.NoError(t, err)
		require.Equal(t, int64(1), item.ID)
		require.Equal(t, "neo", item.Name)
	})

	t.Run("empty db and json tag names use field names", func(t *testing.T) {
		type tagOptions struct {
			ID   int64  `json:",omitempty"`
			Name string `db:",omitempty"`
		}
		rows := fixture.query(t, `SELECT ID, NAME FROM %s WHERE ID = ?`, int64(1))
		defer rows.Close()

		item, err := client.ScanOne[tagOptions](rows)
		require.NoError(t, err)
		require.Equal(t, int64(1), item.ID)
		require.Equal(t, "neo", item.Name)
	})

	t.Run("scalar destination", func(t *testing.T) {
		rows := fixture.query(t, `SELECT NAME FROM %s WHERE ID = ?`, int64(1))
		defer rows.Close()

		name, err := client.ScanOne[string](rows)
		require.NoError(t, err)
		require.Equal(t, "neo", name)
	})

	t.Run("map destination", func(t *testing.T) {
		rows := fixture.query(t, `SELECT ID, NAME FROM %s WHERE ID = ?`, int64(1))
		defer rows.Close()

		item, err := client.ScanOne[map[string]any](rows)
		require.NoError(t, err)
		require.Equal(t, int64(1), item["ID"])
		require.Equal(t, "neo", item["NAME"])
	})

	t.Run("map destination rejects duplicate columns", func(t *testing.T) {
		rows := fixture.query(t, `SELECT ID, ID FROM %s WHERE ID = ?`, int64(1))
		defer rows.Close()

		_, err := client.ScanOne[map[string]any](rows)
		require.ErrorIs(t, err, client.ErrScanDuplicateColumn)
	})

	t.Run("pointer receiver Valuer is currently flattened", func(t *testing.T) {
		rows := fixture.query(t, `SELECT NAME FROM %s WHERE ID = ?`, int64(1))
		defer rows.Close()

		item, err := client.ScanOne[pointerReceiverValuer](rows)
		require.NoError(t, err)
		require.Equal(t, "neo", item.Name)
	})

	t.Run("sql.Null field", func(t *testing.T) {
		type nullable struct {
			ID   int64             `db:"ID"`
			Name sql.Null[string]  `db:"NAME"`
			Val  sql.Null[float64] `db:"VALUE"`
		}
		rows := fixture.query(t, `SELECT ID, NAME, VALUE FROM %s WHERE ID = ?`, int64(3))
		defer rows.Close()

		item, err := client.ScanOne[nullable](rows)
		require.NoError(t, err)
		require.False(t, item.Name.Valid)
		require.True(t, item.Val.Valid)
		require.Equal(t, 3.5, item.Val.V)
	})

	t.Run("binary column scans into byte string null and map destinations", func(t *testing.T) {
		t.Run("bytes", func(t *testing.T) {
			type binaryRow struct {
				ID   int64  `db:"ID"`
				Data []byte `db:"BINDATA"`
			}
			rows := fixture.query(t, `SELECT ID, BINDATA FROM %s WHERE ID = ?`, int64(1))
			defer rows.Close()

			item, err := client.ScanOne[binaryRow](rows)
			require.NoError(t, err)
			require.Equal(t, int64(1), item.ID)
			require.Equal(t, []byte{0x01, 0x02, 0xfe}, item.Data)
		})

		t.Run("string", func(t *testing.T) {
			type binaryRow struct {
				Data string `db:"BINDATA"`
			}
			rows := fixture.query(t, `SELECT BINDATA FROM %s WHERE ID = ?`, int64(2))
			defer rows.Close()

			item, err := client.ScanOne[binaryRow](rows)
			require.NoError(t, err)
			require.Equal(t, "mach", item.Data)
		})

		t.Run("nullable wrappers", func(t *testing.T) {
			type binaryRow struct {
				Bytes sql.Null[[]byte] `db:"BINDATA"`
				Text  sql.NullString   `db:"BINDATA_TEXT"`
				Text2 sql.Null[string] `db:"BINDATA_TEXT2"`
			}
			rows := fixture.query(t, `SELECT BINDATA, BINDATA AS BINDATA_TEXT, BINDATA AS BINDATA_TEXT2 FROM %s WHERE ID = ?`, int64(2))
			defer rows.Close()

			item, err := client.ScanOne[binaryRow](rows)
			require.NoError(t, err)
			require.True(t, item.Bytes.Valid)
			require.Equal(t, []byte("mach"), item.Bytes.V)
			require.True(t, item.Text.Valid)
			require.Equal(t, "mach", item.Text.String)
			require.True(t, item.Text2.Valid)
			require.Equal(t, "mach", item.Text2.V)

			rows = fixture.query(t, `SELECT BINDATA, BINDATA AS BINDATA_TEXT, BINDATA AS BINDATA_TEXT2 FROM %s WHERE ID = ?`, int64(3))
			defer rows.Close()

			item, err = client.ScanOne[binaryRow](rows)
			require.NoError(t, err)
			require.False(t, item.Bytes.Valid)
			require.False(t, item.Text.Valid)
			require.False(t, item.Text2.Valid)
		})

		t.Run("nullable pointer", func(t *testing.T) {
			type binaryRow struct {
				Data *[]byte `db:"BINDATA"`
			}
			rows := fixture.query(t, `SELECT BINDATA FROM %s WHERE ID = ?`, int64(3))
			defer rows.Close()

			item, err := client.ScanOne[binaryRow](rows)
			require.NoError(t, err)
			require.Nil(t, item.Data)
		})

		t.Run("map", func(t *testing.T) {
			rows := fixture.query(t, `SELECT BINDATA FROM %s WHERE ID = ?`, int64(1))
			defer rows.Close()

			item, err := client.ScanOne[map[string]any](rows)
			require.NoError(t, err)
			require.Equal(t, []byte{0x01, 0x02, 0xfe}, item["BINDATA"])
		})
	})

	t.Run("embedded struct is flattened", func(t *testing.T) {
		type identity struct {
			ID int64 `db:"ID"`
		}
		type embedded struct {
			identity
			Name *string `db:"NAME"`
		}
		rows := fixture.query(t, `SELECT ID, NAME FROM %s WHERE ID = ?`, int64(2))
		defer rows.Close()

		item, err := client.ScanOne[embedded](rows)
		require.NoError(t, err)
		require.Equal(t, int64(2), item.ID)
		require.Equal(t, "machbase", *item.Name)
	})
}

func TestScanByTagStrictness(t *testing.T) {
	fixture := newTagScanFixture(t)

	t.Run("untagged field is excluded", func(t *testing.T) {
		type untagged struct {
			ID   int64 `db:"ID"`
			Name string
		}
		rows := fixture.query(t, `SELECT ID, NAME FROM %s WHERE ID = ?`, int64(1))
		defer rows.Close()

		_, err := client.ScanOne[untagged](rows)
		require.ErrorIs(t, err, client.ErrScanNoMatchedField)
	})

	t.Run("name mapper enables implicit mapping", func(t *testing.T) {
		type untagged struct {
			ID   int64
			Name string
		}
		rows := fixture.query(t, `SELECT ID, NAME FROM %s WHERE ID = ?`, int64(1))
		defer rows.Close()

		item, err := client.ScanOne[untagged](rows, client.WithNameMapper(client.NameMapperIdentity()))
		require.NoError(t, err)
		require.Equal(t, "neo", item.Name)
	})

	t.Run("name mapper closures do not share mappings", func(t *testing.T) {
		type untagged struct {
			ID int64
		}
		mapper := func(column string) func(string) string {
			return func(string) string { return column }
		}

		firstRows := fixture.query(t, `SELECT ID AS FIRST FROM %s WHERE ID = ?`, int64(1))
		first, err := client.ScanOne[untagged](firstRows, client.WithNameMapper(mapper("FIRST")))
		require.NoError(t, err)
		require.Equal(t, int64(1), first.ID)
		require.NoError(t, firstRows.Close())

		secondRows := fixture.query(t, `SELECT ID AS SECOND FROM %s WHERE ID = ?`, int64(2))
		second, err := client.ScanOne[untagged](secondRows, client.WithNameMapper(mapper("SECOND")))
		require.NoError(t, err)
		require.Equal(t, int64(2), second.ID)
	})

	t.Run("struct without any tag", func(t *testing.T) {
		type noTag struct {
			ID int64
		}
		rows := fixture.query(t, `SELECT ID FROM %s WHERE ID = ?`, int64(1))
		defer rows.Close()

		_, err := client.ScanOne[noTag](rows)
		require.ErrorIs(t, err, client.ErrScanNoMappedField)
		require.Contains(t, err.Error(), "WithNameMapper")
	})

	t.Run("unmatched column is rejected", func(t *testing.T) {
		type idOnly struct {
			ID int64 `db:"ID"`
		}
		rows := fixture.query(t, `SELECT ID, NAME FROM %s WHERE ID = ?`, int64(1))
		defer rows.Close()

		_, err := client.ScanOne[idOnly](rows)
		require.ErrorIs(t, err, client.ErrScanNoMatchedField)
		require.Contains(t, err.Error(), "NAME")
	})

	t.Run("unmatched column is allowed with WithLaxColumns", func(t *testing.T) {
		type idOnly struct {
			ID int64 `db:"ID"`
		}
		rows := fixture.query(t, `SELECT ID, NAME FROM %s WHERE ID = ?`, int64(1))
		defer rows.Close()

		item, err := client.ScanOne[idOnly](rows, client.WithLaxColumns())
		require.NoError(t, err)
		require.Equal(t, int64(1), item.ID)
	})

	t.Run("unmatched field is rejected", func(t *testing.T) {
		type extra struct {
			ID    int64  `db:"ID"`
			Extra string `db:"NOT_A_COLUMN"`
		}
		rows := fixture.query(t, `SELECT ID FROM %s WHERE ID = ?`, int64(1))
		defer rows.Close()

		_, err := client.ScanOne[extra](rows)
		require.ErrorIs(t, err, client.ErrScanNoMatchedColumn)
	})

	t.Run("unmatched field is allowed with WithLaxFields", func(t *testing.T) {
		type extra struct {
			ID    int64  `db:"ID"`
			Extra string `db:"NOT_A_COLUMN"`
		}
		rows := fixture.query(t, `SELECT ID FROM %s WHERE ID = ?`, int64(1))
		defer rows.Close()

		item, err := client.ScanOne[extra](rows, client.WithLaxFields())
		require.NoError(t, err)
		require.Equal(t, int64(1), item.ID)
		require.Empty(t, item.Extra)
	})

	t.Run("excluded field", func(t *testing.T) {
		type excluded struct {
			ID    int64  `db:"ID"`
			Cache string `db:"-"`
		}
		rows := fixture.query(t, `SELECT ID FROM %s WHERE ID = ?`, int64(1))
		defer rows.Close()

		item, err := client.ScanOne[excluded](rows)
		require.NoError(t, err)
		require.Equal(t, int64(1), item.ID)
	})

	t.Run("destination must be a pointer", func(t *testing.T) {
		rows := fixture.query(t, `SELECT ID FROM %s WHERE ID = ?`, int64(1))
		defer rows.Close()

		require.True(t, rows.Next())
		err := client.ScanStruct(rows, tagScanRow{})
		require.ErrorIs(t, err, client.ErrScanDestNotPointer)
	})
}

func TestScanByTagStreaming(t *testing.T) {
	fixture := newTagScanFixture(t)

	t.Run("scan each", func(t *testing.T) {
		rows := fixture.query(t, `SELECT ID, NAME, VALUE, JSONDATA FROM %s ORDER BY ID`)
		defer rows.Close()

		var ids []int64
		require.NoError(t, client.ScanEach(rows, func(r tagScanRow) error {
			ids = append(ids, r.ID)
			return nil
		}))
		require.Equal(t, []int64{1, 2, 3}, ids)
	})

	t.Run("scan each stops on error", func(t *testing.T) {
		rows := fixture.query(t, `SELECT ID, NAME, VALUE, JSONDATA FROM %s ORDER BY ID`)
		defer rows.Close()

		stop := errors.New("stop")
		count := 0
		err := client.ScanEach(rows, func(r tagScanRow) error {
			count++
			return stop
		})
		require.ErrorIs(t, err, stop)
		require.Equal(t, 1, count)
	})

	t.Run("cursor", func(t *testing.T) {
		rows := fixture.query(t, `SELECT ID, NAME, VALUE, JSONDATA FROM %s ORDER BY ID`)
		defer rows.Close()

		cursor, err := client.NewCursor[tagScanRow](rows)
		require.NoError(t, err)
		var ids []int64
		for cursor.Next() {
			ids = append(ids, cursor.Value().ID)
		}
		require.NoError(t, cursor.Err())
		require.Equal(t, []int64{1, 2, 3}, ids)
	})

	t.Run("max rows", func(t *testing.T) {
		rows := fixture.query(t, `SELECT ID, NAME, VALUE, JSONDATA FROM %s ORDER BY ID`)
		defer rows.Close()

		_, err := client.ScanAll[tagScanRow](rows, client.WithMaxRows(2))
		require.ErrorIs(t, err, client.ErrScanTooManyRows)
		require.Contains(t, err.Error(), "ScanEach")
	})

	t.Run("max rows disabled", func(t *testing.T) {
		rows := fixture.query(t, `SELECT ID, NAME, VALUE, JSONDATA FROM %s ORDER BY ID`)
		defer rows.Close()

		items, err := client.ScanAll[tagScanRow](rows, client.WithMaxRows(0))
		require.NoError(t, err)
		require.Len(t, items, 3)
	})

	t.Run("max rows on ScanRows", func(t *testing.T) {
		rows := fixture.query(t, `SELECT ID, NAME, VALUE, JSONDATA FROM %s ORDER BY ID`)
		defer rows.Close()

		var items []tagScanRow
		err := client.ScanRows(rows, &items, client.WithMaxRows(1))
		require.ErrorIs(t, err, client.ErrScanTooManyRows)
	})

	t.Run("rows stay open for the caller", func(t *testing.T) {
		rows := fixture.query(t, `SELECT ID, NAME, VALUE, JSONDATA FROM %s ORDER BY ID`)

		_, err := client.ScanAll[tagScanRow](rows)
		require.NoError(t, err)
		// the helper must not have closed rows; Close is the caller's responsibility
		require.NoError(t, rows.Close())
	})
}

func TestScanByTagQueryHelpers(t *testing.T) {
	fixture := newTagScanFixture(t)

	t.Run("select", func(t *testing.T) {
		items, err := client.Select[tagScanRow](t.Context(), fixture.db,
			fmt.Sprintf(`SELECT ID, NAME, VALUE, JSONDATA FROM %s ORDER BY ID`, fixture.tableName))
		require.NoError(t, err)
		require.Len(t, items, 3)
	})

	t.Run("get", func(t *testing.T) {
		item, err := client.Get[tagScanRow](t.Context(), fixture.db,
			fmt.Sprintf(`SELECT ID, NAME, VALUE, JSONDATA FROM %s WHERE ID = ?`, fixture.tableName), int64(2))
		require.NoError(t, err)
		require.Equal(t, int64(2), item.ID)
	})

	t.Run("get returns ErrNoRows", func(t *testing.T) {
		_, err := client.Get[tagScanRow](t.Context(), fixture.db,
			fmt.Sprintf(`SELECT ID, NAME, VALUE, JSONDATA FROM %s WHERE ID = ?`, fixture.tableName), int64(9999))
		require.ErrorIs(t, err, sql.ErrNoRows)
	})
}

func TestNamedArgs(t *testing.T) {
	fixture := newTagScanFixture(t)

	t.Run("from map", func(t *testing.T) {
		args, err := client.NamedArgs(map[string]any{"id": int64(1), "name": "neo"})
		require.NoError(t, err)
		require.Equal(t, []any{
			sql.Named("id", int64(1)),
			sql.Named("name", "neo"),
		}, args)
	})

	t.Run("from struct", func(t *testing.T) {
		type cond struct {
			ID    int64  `db:"id"`
			Name  string `db:"name"`
			Cache string `db:"-"`
		}
		args, err := client.NamedArgs(cond{ID: 1, Name: "neo"})
		require.NoError(t, err)
		require.Equal(t, []any{
			sql.Named("id", int64(1)),
			sql.Named("name", "neo"),
		}, args)
	})

	t.Run("from struct pointer", func(t *testing.T) {
		type cond struct {
			ID int64 `db:"id"`
		}
		args, err := client.NamedArgs(&cond{ID: 7})
		require.NoError(t, err)
		require.Equal(t, []any{sql.Named("id", int64(7))}, args)
	})

	t.Run("rejects unsupported source", func(t *testing.T) {
		_, err := client.NamedArgs(42)
		require.Error(t, err)
		_, err = client.NamedArgs(nil)
		require.Error(t, err)
	})

	t.Run("named query", func(t *testing.T) {
		supported, err := client.SupportsNamedParameters(t.Context(), fixture.db)
		require.NoError(t, err)
		t.Logf("named parameters supported: %v", supported)

		args, err := client.NamedArgs(map[string]any{"id": int64(2)})
		require.NoError(t, err)

		query := fmt.Sprintf(`SELECT ID, NAME, VALUE, JSONDATA FROM %s WHERE ID = :id`, fixture.tableName)
		rows, err := fixture.db.QueryContext(t.Context(), query, args...)
		if !supported {
			if err == nil {
				defer rows.Close()
			}
			require.Error(t, err)
			require.ErrorIs(t, err, client.ErrNamedParamsUnsupported)
			return
		}
		require.NoError(t, err)
		defer rows.Close()

		item, err := client.ScanOne[tagScanRow](rows)
		require.NoError(t, err)
		require.Equal(t, int64(2), item.ID)
		require.Equal(t, "machbase", *item.Name)
	})

	t.Run("named query matches parameter names case insensitively", func(t *testing.T) {
		supported, err := client.SupportsNamedParameters(t.Context(), fixture.db)
		require.NoError(t, err)
		if !supported {
			t.Skip("server does not expose parameter name metadata")
		}
		type cond struct {
			ID int64 `db:"ID"`
		}
		args, err := client.NamedArgs(cond{ID: 1})
		require.NoError(t, err)

		query := fmt.Sprintf(`SELECT ID, NAME, VALUE, JSONDATA FROM %s WHERE ID = :id`, fixture.tableName)
		rows, err := fixture.db.QueryContext(t.Context(), query, args...)
		require.NoError(t, err)
		defer rows.Close()

		item, err := client.ScanOne[tagScanRow](rows)
		require.NoError(t, err)
		require.Equal(t, int64(1), item.ID)
	})
}

type tagScanDateTimeFixture struct {
	db        *sql.DB
	tableName string
}

func newTagScanDateTimeFixture(t *testing.T) *tagScanDateTimeFixture {
	t.Helper()

	dsn := fmt.Sprintf("server=127.0.0.1:%d;user=sys;password=manager", testServer.MachPort())
	db, err := sql.Open("machbase", dsn)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	tableName := fmt.Sprintf("TAG_SCAN_DT_%d", time.Now().UnixNano())
	_, err = db.ExecContext(t.Context(),
		fmt.Sprintf(`CREATE TABLE %s (ID LONG, TIME DATETIME, NAME VARCHAR(100))`, tableName))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), fmt.Sprintf(`DROP TABLE %s`, tableName))
	})

	insert := fmt.Sprintf(`INSERT INTO %s VALUES(?, ?, ?)`, tableName)
	_, err = db.ExecContext(t.Context(), insert, int64(1), time.Date(2026, 8, 20, 12, 34, 56, 0, time.UTC), "neo")
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), insert, int64(2), nil, "machbase")
	require.NoError(t, err)

	return &tagScanDateTimeFixture{db: db, tableName: tableName}
}

func (f *tagScanDateTimeFixture) query(t *testing.T, sqlText string, args ...any) *sql.Rows {
	t.Helper()
	rows, err := f.db.QueryContext(t.Context(), fmt.Sprintf(sqlText, f.tableName), args...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rows.Close() })
	return rows
}

// TestScanByTagDateTimeOptions covers the DATETIME field conversion options
// (timeformat=/tz=, WithDateTime) and the ColumnTypes()-based bind-time
// DATETIME confirmation, against a real server so *sql.Rows.ColumnTypes()
// reports genuine scan types.
func TestScanByTagDateTimeOptions(t *testing.T) {
	fixture := newTagScanDateTimeFixture(t)

	// canonical is the TIME value of row ID=1 as the server actually returns
	// it, used as the ground truth for every other subtest's expectations
	// instead of re-deriving it from the originally inserted time.Time.
	var canonical time.Time
	{
		type row struct {
			Time time.Time `db:"TIME"`
		}
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(1))
		item, err := client.ScanOne[row](rows)
		require.NoError(t, err)
		canonical = item.Time
	}

	// rawCanonical is the same value read through plain database/sql, with no
	// timeformat/tz customization applied. It's the value a tagged
	// sql.NullTime/sql.Null[time.Time] field's tz gets reapplied onto, since
	// their raw-pointer scan (native sql.Scanner) populates them with it first.
	var rawCanonical time.Time
	{
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(1))
		require.True(t, rows.Next())
		require.NoError(t, rows.Scan(&rawCanonical))
	}

	t.Run("timeformat and tz on string field", func(t *testing.T) {
		type row struct {
			Time string `db:"TIME,timeformat=2006-01-02,tz=UTC"`
		}
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(1))
		item, err := client.ScanOne[row](rows)
		require.NoError(t, err)
		require.Equal(t, canonical.In(time.UTC).Format("2006-01-02"), item.Time)
	})

	t.Run("timeformat=ms on int64 field", func(t *testing.T) {
		type row struct {
			Time int64 `db:"TIME,timeformat=ms"`
		}
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(1))
		item, err := client.ScanOne[row](rows)
		require.NoError(t, err)
		require.Equal(t, canonical.UnixMilli(), item.Time)
	})

	t.Run("default unit ns on int64 field without tag", func(t *testing.T) {
		type row struct {
			Time int64 `db:"TIME"`
		}
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(1))
		item, err := client.ScanOne[row](rows)
		require.NoError(t, err)
		require.Equal(t, canonical.UnixNano(), item.Time)
	})

	t.Run("default format and Local tz without tag or WithDateTime", func(t *testing.T) {
		type row struct {
			Time string `db:"TIME"`
		}
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(1))
		item, err := client.ScanOne[row](rows)
		require.NoError(t, err)
		require.Equal(t, canonical.In(time.Local).Format("2006-01-02 15:04:05.999"), item.Time)
	})

	t.Run("WithDateTime supplies the default for untagged fields", func(t *testing.T) {
		type row struct {
			Time string `db:"TIME"`
		}
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(1))
		item, err := client.ScanOne[row](rows, client.WithDateTime(time.RFC3339, "UTC"))
		require.NoError(t, err)
		require.Equal(t, canonical.In(time.UTC).Format(time.RFC3339), item.Time)
	})

	t.Run("per-field tag overrides WithDateTime default", func(t *testing.T) {
		type row struct {
			Time string `db:"TIME,timeformat=2006-01-02,tz=UTC"`
		}
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(1))
		item, err := client.ScanOne[row](rows, client.WithDateTime(time.RFC3339, "America/New_York"))
		require.NoError(t, err)
		require.Equal(t, canonical.In(time.UTC).Format("2006-01-02"), item.Time)
	})

	t.Run("pointer field resets to nil on NULL", func(t *testing.T) {
		type row struct {
			Time *int64 `db:"TIME,timeformat=us"`
		}
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(2))
		item, err := client.ScanOne[row](rows)
		require.NoError(t, err)
		require.Nil(t, item.Time)

		rows = fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(1))
		item, err = client.ScanOne[row](rows)
		require.NoError(t, err)
		require.NotNil(t, item.Time)
		require.Equal(t, canonical.UnixMicro(), *item.Time)
	})

	t.Run("pointer string field resets to nil on NULL", func(t *testing.T) {
		type row struct {
			Time *string `db:"TIME,timeformat=2006-01-02,tz=UTC"`
		}
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(2))
		item, err := client.ScanOne[row](rows)
		require.NoError(t, err)
		require.Nil(t, item.Time)

		rows = fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(1))
		item, err = client.ScanOne[row](rows)
		require.NoError(t, err)
		require.NotNil(t, item.Time)
		require.Equal(t, canonical.In(time.UTC).Format("2006-01-02"), *item.Time)
	})

	t.Run("pointer time.Time field resets to nil on NULL", func(t *testing.T) {
		type row struct {
			Time *time.Time `db:"TIME,tz=UTC"`
		}
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(2))
		item, err := client.ScanOne[row](rows)
		require.NoError(t, err)
		require.Nil(t, item.Time)

		rows = fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(1))
		item, err = client.ScanOne[row](rows)
		require.NoError(t, err)
		require.NotNil(t, item.Time)
		require.True(t, item.Time.Equal(canonical))
		require.Equal(t, time.UTC, item.Time.Location())
	})

	t.Run("non-pointer field errors on NULL", func(t *testing.T) {
		type row struct {
			Time int64 `db:"TIME,timeformat=ms"`
		}
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(2))
		_, err := client.ScanOne[row](rows)
		require.ErrorIs(t, err, client.ErrScanNullNotSupported)
	})

	t.Run("invalid option combination rejected", func(t *testing.T) {
		type row struct {
			Time int64 `db:"TIME,timeformat=2006-01-02"`
		}
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(1))
		_, err := client.ScanOne[row](rows)
		require.ErrorIs(t, err, client.ErrScanInvalidTagOption)
	})

	t.Run("timeformat=ms on string field renders numeric epoch", func(t *testing.T) {
		type row struct {
			Time string `db:"TIME,timeformat=ms"`
		}
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(1))
		item, err := client.ScanOne[row](rows)
		require.NoError(t, err)
		require.Equal(t, strconv.FormatInt(canonical.UnixMilli(), 10), item.Time)
	})

	t.Run("time.Time field applies default tz when untagged", func(t *testing.T) {
		type row struct {
			At time.Time `db:"TIME"`
		}
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(1))
		item, err := client.ScanOne[row](rows, client.WithDateTime("", "UTC"))
		require.NoError(t, err)
		require.True(t, item.At.Equal(canonical))
		require.Equal(t, time.UTC, item.At.Location())
	})

	t.Run("non-datetime columns still use the raw-pointer fast path", func(t *testing.T) {
		type row struct {
			ID   int64  `db:"ID"`
			Name string `db:"NAME"`
		}
		rows := fixture.query(t, `SELECT ID, NAME FROM %s WHERE ID = ?`, int64(1))
		item, err := client.ScanOne[row](rows)
		require.NoError(t, err)
		require.Equal(t, "neo", item.Name)
	})

	t.Run("explicit timeformat tag on a confirmed non-DATETIME column errors at bind time", func(t *testing.T) {
		type row struct {
			Name string `db:"NAME,timeformat=2006-01-02"`
		}
		rows := fixture.query(t, `SELECT NAME FROM %s WHERE ID = ?`, int64(1))
		_, err := client.ScanOne[row](rows)
		require.ErrorIs(t, err, client.ErrScanInvalidTagOption)
	})

	t.Run("invalid WithDateTime tz rejected", func(t *testing.T) {
		type row struct {
			Time string `db:"TIME"`
		}
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(1))
		_, err := client.ScanOne[row](rows, client.WithDateTime("", "Not/AZone"))
		require.ErrorIs(t, err, client.ErrScanInvalidTagOption)
	})

	// sql.Null[T]/sql.NullTime are structs, not string/int64/time.Time, but
	// ambiguity with a plain VARCHAR/INTEGER column is resolved the same way
	// as for plain fields: at scan time by checking whether the value is
	// actually a time.Time, with ColumnTypes() only as a bind-time fast path.
	// So sql.NullTime/sql.Null[time.Time]/sql.Null[int64]/sql.NullString/
	// sql.Null[string] all honor timeformat=/tz=, and a bare `db:"TIME"` (no
	// options) never fails eligibility for them: NULL support always works.

	t.Run("sql.Null[time.Time] applies tz on the scanned value", func(t *testing.T) {
		type row struct {
			Time sql.Null[time.Time] `db:"TIME,tz=UTC"`
		}
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(2))
		item, err := client.ScanOne[row](rows)
		require.NoError(t, err)
		require.False(t, item.Time.Valid)

		rows = fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(1))
		item, err = client.ScanOne[row](rows)
		require.NoError(t, err)
		require.True(t, item.Time.Valid)
		require.True(t, item.Time.V.Equal(rawCanonical))
		require.Equal(t, time.UTC, item.Time.V.Location())
	})

	t.Run("sql.Null[time.Time] applies the default tz when untagged", func(t *testing.T) {
		type row struct {
			Time sql.Null[time.Time] `db:"TIME"`
		}
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(1))
		item, err := client.ScanOne[row](rows, client.WithDateTime("", "UTC"))
		require.NoError(t, err)
		require.True(t, item.Time.Valid)
		require.True(t, item.Time.V.Equal(rawCanonical))
		require.Equal(t, time.UTC, item.Time.V.Location())
	})

	t.Run("sql.NullTime applies tz on the scanned value", func(t *testing.T) {
		type row struct {
			Time sql.NullTime `db:"TIME,tz=UTC"`
		}
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(2))
		item, err := client.ScanOne[row](rows)
		require.NoError(t, err)
		require.False(t, item.Time.Valid)

		rows = fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(1))
		item, err = client.ScanOne[row](rows)
		require.NoError(t, err)
		require.True(t, item.Time.Valid)
		require.True(t, item.Time.Time.Equal(rawCanonical))
		require.Equal(t, time.UTC, item.Time.Time.Location())
	})

	t.Run("sql.Null[string] applies timeformat and tz like a plain string field", func(t *testing.T) {
		type row struct {
			Time sql.Null[string] `db:"TIME,timeformat=2006-01-02,tz=UTC"`
		}
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(2))
		item, err := client.ScanOne[row](rows)
		require.NoError(t, err)
		require.False(t, item.Time.Valid)

		rows = fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(1))
		item, err = client.ScanOne[row](rows)
		require.NoError(t, err)
		require.True(t, item.Time.Valid)
		require.Equal(t, canonical.In(time.UTC).Format("2006-01-02"), item.Time.V)
	})

	t.Run("sql.NullString applies the default format and tz when untagged", func(t *testing.T) {
		type row struct {
			Time sql.NullString `db:"TIME"`
		}
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(1))
		item, err := client.ScanOne[row](rows, client.WithDateTime(time.RFC3339, "UTC"))
		require.NoError(t, err)
		require.True(t, item.Time.Valid)
		require.Equal(t, canonical.In(time.UTC).Format(time.RFC3339), item.Time.String)
	})

	t.Run("sql.Null[int64] applies timeformat like a plain int64 field", func(t *testing.T) {
		type row struct {
			Time sql.Null[int64] `db:"TIME,timeformat=ms"`
		}
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(2))
		item, err := client.ScanOne[row](rows)
		require.NoError(t, err)
		require.False(t, item.Time.Valid)

		rows = fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(1))
		item, err = client.ScanOne[row](rows)
		require.NoError(t, err)
		require.True(t, item.Time.Valid)
		require.Equal(t, canonical.UnixMilli(), item.Time.V)
	})

	t.Run("sql.Null[int64] defaults to ns unit when untagged", func(t *testing.T) {
		type row struct {
			Time sql.Null[int64] `db:"TIME"`
		}
		rows := fixture.query(t, `SELECT TIME FROM %s WHERE ID = ?`, int64(1))
		item, err := client.ScanOne[row](rows)
		require.NoError(t, err)
		require.True(t, item.Time.Valid)
		require.Equal(t, canonical.UnixNano(), item.Time.V)
	})
}

func exampleTagTable() (*sql.DB, string, func()) {
	dsn := fmt.Sprintf("server=127.0.0.1:%d;user=sys;password=manager", testServer.MachPort())
	db, err := sql.Open("machbase", dsn)
	if err != nil {
		panic(err)
	}
	ctx := context.Background()
	table := fmt.Sprintf("TAG_EXAMPLE_%d", time.Now().UnixNano())
	if _, err := db.ExecContext(ctx,
		fmt.Sprintf(`CREATE TABLE %s (ID LONG, NAME VARCHAR(100), VALUE DOUBLE)`, table)); err != nil {
		panic(err)
	}
	insert := fmt.Sprintf(`INSERT INTO %s VALUES(?, ?, ?)`, table)
	for _, row := range []struct {
		id    int64
		name  any
		value float64
	}{
		{1, "neo", 1.5},
		{2, "machbase", 2.5},
		{3, nil, 3.5},
	} {
		if _, err := db.ExecContext(ctx, insert, row.id, row.name, row.value); err != nil {
			panic(err)
		}
	}
	return db, table, func() {
		_, _ = db.ExecContext(ctx, fmt.Sprintf(`DROP TABLE %s`, table))
		_ = db.Close()
	}
}

type exampleRow struct {
	ID    int64   `db:"ID"`
	Name  *string `db:"NAME"`
	Value float64 `db:"VALUE"`
}

func (r exampleRow) name() string {
	if r.Name == nil {
		return "<null>"
	}
	return *r.Name
}

func Example_scanAll() {
	db, table, cleanup := exampleTagTable()
	defer cleanup()

	rows, err := db.QueryContext(context.Background(),
		fmt.Sprintf(`SELECT ID, NAME, VALUE FROM %s ORDER BY ID`, table))
	if err != nil {
		panic(err)
	}
	defer rows.Close()

	items, err := client.ScanAll[exampleRow](rows)
	if err != nil {
		panic(err)
	}
	for _, item := range items {
		fmt.Printf("%d %s %.1f\n", item.ID, item.name(), item.Value)
	}

	// Output:
	// 1 neo 1.5
	// 2 machbase 2.5
	// 3 <null> 3.5
}

func Example_scanEach() {
	db, table, cleanup := exampleTagTable()
	defer cleanup()

	rows, err := db.QueryContext(context.Background(),
		fmt.Sprintf(`SELECT ID, NAME, VALUE FROM %s ORDER BY ID`, table))
	if err != nil {
		panic(err)
	}
	defer rows.Close()

	// ScanEach keeps only one row alive at a time, so it is safe for large results.
	var total float64
	err = client.ScanEach(rows, func(item exampleRow) error {
		total += item.Value
		return nil
	})
	if err != nil {
		panic(err)
	}
	fmt.Printf("total %.1f\n", total)

	// Output:
	// total 7.5
}

func Example_cursor() {
	db, table, cleanup := exampleTagTable()
	defer cleanup()

	rows, err := db.QueryContext(context.Background(),
		fmt.Sprintf(`SELECT ID, NAME, VALUE FROM %s ORDER BY ID`, table))
	if err != nil {
		panic(err)
	}
	defer rows.Close()

	cursor, err := client.NewCursor[exampleRow](rows)
	if err != nil {
		panic(err)
	}
	for cursor.Next() {
		fmt.Println(cursor.Value().ID)
	}
	if err := cursor.Err(); err != nil {
		panic(err)
	}

	// Output:
	// 1
	// 2
	// 3
}

func Example_select() {
	db, table, cleanup := exampleTagTable()
	defer cleanup()

	ctx := context.Background()
	items, err := client.Select[exampleRow](ctx,
		db, fmt.Sprintf(`SELECT ID, NAME, VALUE FROM %s ORDER BY ID`, table))
	if err != nil {
		panic(err)
	}
	fmt.Println(len(items))

	item, err := client.Get[exampleRow](ctx,
		db, fmt.Sprintf(`SELECT ID, NAME, VALUE FROM %s WHERE ID = ?`, table), int64(2))
	if err != nil {
		panic(err)
	}
	fmt.Println(item.name())

	// Output:
	// 3
	// machbase
}

func Example_select_WithDateTime() {
	db, _, cleanup := exampleTagTable()
	defer cleanup()

	// "2026-02-03 16:05:06",
	utc, _ := time.ParseInLocation("2006-01-02 15:04:05", "2026-02-03 16:05:06", time.UTC)
	local := utc.In(time.Local)
	localTimeStr := local.Format("2006-01-02 15:04:05")

	ctx := context.Background()
	items, err := client.Select[time.Time](ctx, db, `SELECT TO_DATE(?) TS`,
		localTimeStr,
		client.WithDateTime("2006/01/02 15:04:05", "UTC"))
	if err != nil {
		panic(err)
	}
	fmt.Println("time.Time:", items[0])

	items2, err := client.Select[string](ctx, db, `SELECT TO_DATE(?) TS`,
		localTimeStr,
		client.WithDateTime("2006/01/02 15:04:05", "UTC"))
	if err != nil {
		panic(err)
	}
	fmt.Println("string:", items2[0])

	item3, err := client.Select[sql.NullString](ctx, db, `SELECT TO_DATE(?) TS`,
		localTimeStr,
		client.WithDateTime("2006/01/02 15:04:05", "UTC"))
	if err != nil {
		panic(err)
	}
	fmt.Println("sql.NullString:", item3[0].String)

	// Output:
	// time.Time: 2026-02-03 16:05:06 +0000 UTC
	// string: 2026/02/03 16:05:06
	// sql.NullString: 2026/02/03 16:05:06
}

func Example_namedArgs() {
	db, table, cleanup := exampleTagTable()
	defer cleanup()

	type condition struct {
		MinValue float64 `db:"min_value"`
		MaxValue float64 `db:"max_value"`
	}
	args, err := client.NamedArgs(condition{MinValue: 2.0, MaxValue: 3.0})
	if err != nil {
		panic(err)
	}

	// The server resolves the :name placeholders; the SQL text is never rewritten.
	query := fmt.Sprintf(`SELECT ID, NAME, VALUE FROM %s WHERE VALUE BETWEEN :min_value AND :max_value`, table)
	items, err := client.Select[exampleRow](context.Background(), db, query, args...)
	if err != nil {
		panic(err)
	}
	for _, item := range items {
		fmt.Printf("%s %.1f\n", item.name(), item.Value)
	}

	// Output:
	// machbase 2.5
}

// newAbortPoolFixture opens a dedicated pool limited to a single connection so
// that connection reuse is directly observable through db.Stats().
func newAbortPoolFixture(t *testing.T) *sql.DB {
	t.Helper()
	dsn := fmt.Sprintf("server=127.0.0.1:%d;user=sys;password=manager", testServer.MachPort())
	db, err := sql.Open("machbase", dsn)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	require.NoError(t, db.PingContext(t.Context()))
	return db
}

// abortOnRawConn runs a statement on the raw driver connection with an expired
// context. Going through the raw connection is deliberate: database/sql refuses
// to hand out a connection for an already-expired context, so the abort would
// reach the driver otherwise. With native cancellation the driver rejects the
// expired context before sending anything, so the session stays synchronized.
// The callback returns nil so that the connection is released to the pool
// through the normal path; that is what puts the pool's validity check
// (Conn.IsValid) under test rather than the driver.ErrBadConn shortcut.
func abortOnRawConn(t *testing.T, conn *sql.Conn, query string) (abortErr error, validAfter bool) {
	t.Helper()
	expired, cancel := context.WithCancel(context.Background())
	cancel()
	err := conn.Raw(func(dc any) error {
		queryer, ok := dc.(driver.QueryerContext)
		require.True(t, ok, "driver connection must implement QueryerContext")
		rows, qerr := queryer.QueryContext(expired, query, nil)
		if rows != nil {
			_ = rows.Close()
		}
		abortErr = qerr
		validator, ok := dc.(driver.Validator)
		require.True(t, ok, "driver connection must implement Validator")
		validAfter = validator.IsValid()
		return nil
	})
	require.NoError(t, err)
	return abortErr, validAfter
}

func TestPooledConnSurvivesSuccessfulStatement(t *testing.T) {
	db := newAbortPoolFixture(t)

	var value int
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT 1 FROM v$version").Scan(&value))
	require.Equal(t, 1, value)
	require.Equal(t, 1, db.Stats().OpenConnections, "a healthy connection must stay in the pool")

	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	var valid bool
	require.NoError(t, conn.Raw(func(dc any) error {
		valid = dc.(driver.Validator).IsValid()
		return nil
	}))
	require.True(t, valid)
	require.NoError(t, conn.Close())
	require.Equal(t, 1, db.Stats().OpenConnections)
}

func TestContextAbortedConnStaysPooled(t *testing.T) {
	db := newAbortPoolFixture(t)
	require.Equal(t, 1, db.Stats().OpenConnections)

	conn, err := db.Conn(t.Context())
	require.NoError(t, err)

	abortErr, validAfter := abortOnRawConn(t, conn, "SELECT 1 FROM v$version")
	require.ErrorIs(t, abortErr, context.Canceled, "an expired context must abort the statement")
	require.True(t, validAfter, "a statement rejected before it reaches the wire must not break the connection")

	var value int
	require.NoError(t, conn.QueryRowContext(t.Context(), "SELECT 1 FROM v$version").Scan(&value))
	require.Equal(t, 1, value)
	require.NoError(t, conn.Close())
	require.Equal(t, 1, db.Stats().OpenConnections, "the still-synchronized connection must stay pooled")
}

func TestMachbaseJSONTypeOf(t *testing.T) {
	fixture := newSQLCompatFixture(t)
	db := fixture.db
	var jsonType0 string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT JSON_TYPEOF('{\"a\":1}', '$')").Scan(&jsonType0))
	require.Equal(t, "Object", jsonType0)

	var jsonTypeArray string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT JSON_TYPEOF('[1,2,3]', '$')").Scan(&jsonTypeArray))
	require.Equal(t, "Array", jsonTypeArray)

	var jsonTypeTrue string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT JSON_TYPEOF('true', '$')").Scan(&jsonTypeTrue))
	require.Equal(t, "True", jsonTypeTrue)

	var jsonTypeFalse string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT JSON_TYPEOF('false', '$')").Scan(&jsonTypeFalse))
	require.Equal(t, "False", jsonTypeFalse)

	var jsonTypeInteger string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT JSON_TYPEOF('42', '$')").Scan(&jsonTypeInteger))
	require.Equal(t, "Integer", jsonTypeInteger)

	var jsonTypeReal string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT JSON_TYPEOF('43.21', '$')").Scan(&jsonTypeReal))
	require.Equal(t, "Real", jsonTypeReal)

	var jsonTypeString string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT JSON_TYPEOF('\"hello\"', '$')").Scan(&jsonTypeString))
	require.Equal(t, "String", jsonTypeString)

	var jsonTypeNull string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT JSON_TYPEOF('null', '$')").Scan(&jsonTypeNull))
	require.Equal(t, "Null", jsonTypeNull)

	// Issue dbms-nfx#4214
	var jsonTypeOfErr string
	err := db.QueryRowContext(t.Context(), "SELECT JSON_TYPEOF('{\"a\":1}')").Scan(&jsonTypeOfErr)
	require.Error(t, err)
	require.Contains(t, err.Error(), "MACHCLI-ERR-2036")
	require.Contains(t, err.Error(), "Function [JSON_TYPEOF] has an invalid argument")
}

func TestPoolRecoversAfterContextAbort(t *testing.T) {
	db := newAbortPoolFixture(t)

	for i := 0; i < 3; i++ {
		conn, err := db.Conn(t.Context())
		require.NoError(t, err)
		abortErr, validAfter := abortOnRawConn(t, conn, "SELECT 1 FROM v$version")
		require.ErrorIs(t, abortErr, context.Canceled)
		require.True(t, validAfter)
		require.NoError(t, conn.Close())

		// The single pooled connection is reused; the next statement must
		// return correct results instead of reading a stale frame.
		var value int
		require.NoError(t, db.QueryRowContext(t.Context(), "SELECT 1 FROM v$version").Scan(&value))
		require.Equal(t, 1, value)

		var count int
		require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM v$version").Scan(&count))
		require.Equal(t, 1, count)
		require.Equal(t, 1, db.Stats().OpenConnections)
	}
}

func TestContextAbortDoesNotLeakToConcurrentConnections(t *testing.T) {
	dsn := fmt.Sprintf("server=127.0.0.1:%d;user=sys;password=manager", testServer.MachPort())
	db, err := sql.Open("machbase", dsn)
	require.NoError(t, err)
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	keep, err := db.Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = keep.Close() })

	victim, err := db.Conn(t.Context())
	require.NoError(t, err)
	abortErr, validAfter := abortOnRawConn(t, victim, "SELECT 1 FROM v$version")
	require.ErrorIs(t, abortErr, context.Canceled)
	require.True(t, validAfter)
	require.NoError(t, victim.Close())

	// Aborting one connection must not disturb another one that is already
	// checked out of the same pool.
	var value int
	require.NoError(t, keep.QueryRowContext(t.Context(), "SELECT 1 FROM v$version").Scan(&value))
	require.Equal(t, 1, value)
}

// TestCivilAndBooleanTypes covers the BOOLEAN, DATE and TIME column types
// through database/sql binds and scans, the native appender and the spi
// helpers that derive metadata from result columns or the table catalog.
func TestCivilAndBooleanTypes(t *testing.T) {
	ctx := t.Context()
	dsn := fmt.Sprintf("server=127.0.0.1:%d;user=sys;password=manager", testServer.MachPort())
	db, err := sql.Open("machbase", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	table := fmt.Sprintf("CIVIL_TYPES_%d", time.Now().UnixNano())
	_, err = db.ExecContext(ctx, "CREATE TABLE "+table+" (ID INTEGER, B BOOLEAN, D DATE, T TIME, T3 TIME(3))")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), "DROP TABLE "+table)
	})

	insert := "INSERT INTO " + table + " VALUES(?, ?, ?, ?, ?)"
	no := false
	_, err = db.ExecContext(ctx, "INSERT INTO "+table+" VALUES(1, TRUE, DATE '2024-02-29', TIME '12:34:56', TIME '01:02:03.456')")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, insert, 2, &no, "2024-12-31", "23:59:59", "00:00:00.001")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, insert, 3, "true", "1970-01-01", "00:00", "00:00:00.5")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, insert, 4, nil, nil, nil, nil)
	require.NoError(t, err)
	// Noon keeps the date stable even if the session time zone differs from the local one.
	_, err = db.ExecContext(ctx, insert, 5, (*bool)(nil), time.Date(2025, 6, 15, 12, 0, 0, 0, time.Local), nil, nil)
	require.NoError(t, err)

	t.Run("invalid binds", func(t *testing.T) {
		_, err := db.ExecContext(ctx, insert, 9, nil, "2024-02-30", nil, nil)
		require.ErrorContains(t, err, "invalid DATE value")
		_, err = db.ExecContext(ctx, insert, 9, nil, nil, "24:00:00", nil)
		require.ErrorContains(t, err, "invalid TIME value")
		_, err = db.ExecContext(ctx, insert, 9, 2, nil, nil, nil)
		require.Error(t, err)
	})

	app := &client.Appender{}
	require.NoError(t, app.Connect(ctx, dsn, table))
	require.NoError(t, app.Append(6, true, "2025-06-01", "10:11:12", "10:11:12.123"))
	clock := time.Date(2025, 1, 1, 1, 2, 3, 456_000_000, time.UTC)
	require.NoError(t, app.Append(7, false, time.Date(2025, 12, 31, 23, 58, 57, 0, time.UTC), clock, &clock))
	require.NoError(t, app.Append(8, nil, nil, nil, nil))
	require.Error(t, app.Append(9, true, "2024-13-01", nil, nil))
	_, _, err = app.Close()
	require.NoError(t, err)

	t.Run("result metadata and values", func(t *testing.T) {
		rows, err := db.QueryContext(ctx, "SELECT ID, B, D, T, T3 FROM "+table+" ORDER BY ID")
		require.NoError(t, err)
		defer rows.Close()
		cols, err := rows.ColumnTypes()
		require.NoError(t, err)
		names, scans := []string{}, []string{}
		for _, c := range cols {
			names = append(names, c.DatabaseTypeName())
			scans = append(scans, c.ScanType().String())
		}
		require.Equal(t, []string{"INTEGER", "BOOLEAN", "DATE", "TIME", "TIME"}, names)
		require.Equal(t, []string{"int32", "bool", "string", "string", "string"}, scans)
		require.Equal(t, []api.DataType{api.DataTypeInt32, api.DataTypeBoolean, api.DataTypeString, api.DataTypeString, api.DataTypeString},
			spi.ColumnTypesToDataTypes(cols))

		var got [][]any
		for rows.Next() {
			buffer := spi.MakeBuffer(cols)
			require.NoError(t, rows.Scan(buffer...))
			row := make([]any, len(buffer))
			for i, v := range buffer {
				row[i] = client.Unbox(v)
			}
			got = append(got, row)
		}
		require.NoError(t, rows.Err())
		require.Equal(t, [][]any{
			{int32(1), true, "2024-02-29", "12:34:56.000000000", "01:02:03.456"},
			{int32(2), false, "2024-12-31", "23:59:59.000000000", "00:00:00.001"},
			{int32(3), true, "1970-01-01", "00:00:00.000000000", "00:00:00.500"},
			{int32(4), nil, nil, nil, nil},
			{int32(5), nil, "2025-06-15", nil, nil},
			{int32(6), true, "2025-06-01", "10:11:12.000000000", "10:11:12.123"},
			{int32(7), false, "2025-12-31", "01:02:03.456000000", "01:02:03.456"},
			{int32(8), nil, nil, nil, nil},
		}, got)
	})

	t.Run("typed scans", func(t *testing.T) {
		var b bool
		var d, tm string
		require.NoError(t, db.QueryRowContext(ctx, "SELECT B, D, T FROM "+table+" WHERE ID = 1").Scan(&b, &d, &tm))
		require.Equal(t, []any{true, "2024-02-29", "12:34:56.000000000"}, []any{b, d, tm})

		var nb sql.NullBool
		var nd, nt sql.NullString
		require.NoError(t, db.QueryRowContext(ctx, "SELECT B, D, T FROM "+table+" WHERE ID = 4").Scan(&nb, &nd, &nt))
		require.False(t, nb.Valid)
		require.False(t, nd.Valid)
		require.False(t, nt.Valid)
	})

	t.Run("where binds", func(t *testing.T) {
		ids := func(where string, args ...any) []int {
			rows, err := db.QueryContext(ctx, "SELECT ID FROM "+table+" WHERE "+where+" ORDER BY ID", args...)
			require.NoError(t, err)
			defer rows.Close()
			var out []int
			for rows.Next() {
				var id int
				require.NoError(t, rows.Scan(&id))
				out = append(out, id)
			}
			require.NoError(t, rows.Err())
			return out
		}
		require.Equal(t, []int{1, 3, 6}, ids("B = ?", true))
		require.Equal(t, []int{2, 7}, ids("B = ?", false))
		require.Equal(t, []int{5, 6, 7}, ids("D >= ?", "2025-01-01"))
		require.Equal(t, []int{3}, ids("T3 = ?", "00:00:00.500"))
		require.Equal(t, []int{1}, ids("T = ?", "12:34:56"))
		require.Equal(t, []int{4, 8}, ids("B IS NULL AND D IS NULL"))
	})

	t.Run("describe table", func(t *testing.T) {
		conn, err := db.Conn(ctx)
		require.NoError(t, err)
		defer conn.Close()
		desc, err := spi.DescribeTable(ctx, conn, table, false)
		require.NoError(t, err)
		require.Len(t, desc.Columns, 5)
		type colInfo struct {
			Type     string
			DataType api.DataType
			Width    int
		}
		var got []colInfo
		for _, c := range desc.Columns[1:] {
			got = append(got, colInfo{c.Type.String(), c.DataType, c.Width()})
		}
		require.Equal(t, []colInfo{
			{"boolean", api.DataTypeBoolean, 5},
			{"date", api.DataTypeString, 10},
			{"time", api.DataTypeString, 18},
			{"time", api.DataTypeString, 18},
		}, got)
	})

	t.Run("nanosecond precision", func(t *testing.T) {
		// Plain TIME keeps nanoseconds, which is the engine default precision.
		// A bound time.Time is sent as DATETIME and converted with the session
		// time zone, so use local wall-clock time to keep the result stable.
		nanoClock := time.Date(2025, 1, 1, 23, 59, 59, 987_654_321, time.Local)
		_, err := db.ExecContext(ctx, insert, 10, nil, nil, "12:34:56.123456789", "12:34:56.123456789")
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, insert, 11, nil, nil, nanoClock, nil)
		require.NoError(t, err)
		// TIME(p) rounds to its scale; rounding past midnight is rejected.
		_, err = db.ExecContext(ctx, insert, 14, nil, nil, nil, "12:34:56.4567")
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, insert, 15, nil, nil, nil, "23:59:59.9995")
		require.ErrorContains(t, err, "Invalid time range")
		app := &client.Appender{}
		require.NoError(t, app.Connect(ctx, dsn, table))
		require.NoError(t, app.Append(12, nil, nil, time.Date(2025, 1, 1, 0, 0, 0, 1, time.UTC), nil))
		require.NoError(t, app.Append(13, nil, nil, "00:00:00.000000999", nil))
		_, _, err = app.Close()
		require.NoError(t, err)

		rows, err := db.QueryContext(ctx, "SELECT ID, T, T3 FROM "+table+" WHERE ID >= 10 ORDER BY ID")
		require.NoError(t, err)
		defer rows.Close()
		var got [][]any
		for rows.Next() {
			var id int
			var tm, t3 sql.NullString
			require.NoError(t, rows.Scan(&id, &tm, &t3))
			got = append(got, []any{id, client.Unbox(&tm), client.Unbox(&t3)})
		}
		require.NoError(t, rows.Err())
		require.Equal(t, [][]any{
			{10, "12:34:56.123456789", "12:34:56.123"},
			{11, "23:59:59.987654321", nil},
			{12, "00:00:00.000000001", nil},
			{13, "00:00:00.000000999", nil},
			{14, nil, "12:34:56.457"},
		}, got)

		var id int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT ID FROM "+table+" WHERE T = ?", "12:34:56.123456789").Scan(&id))
		require.Equal(t, 10, id)
		require.NoError(t, db.QueryRowContext(ctx, "SELECT ID FROM "+table+" WHERE T = ?", "00:00:00.000000001").Scan(&id))
		require.Equal(t, 12, id)
	})
}

// TestLocalTimestampType covers TIMESTAMP WITHOUT TIME ZONE (LOCAL TIMESTAMP)
// through database/sql binds and scans, the native appender and the spi
// helpers that derive metadata from result columns or the table catalog.
func TestLocalTimestampType(t *testing.T) {
	ctx := t.Context()
	dsn := fmt.Sprintf("server=127.0.0.1:%d;user=sys;password=manager", testServer.MachPort())
	db, err := sql.Open("machbase", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	table := fmt.Sprintf("LOCAL_TS_%d", time.Now().UnixNano())
	_, err = db.ExecContext(ctx, "CREATE TABLE "+table+
		" (ID INTEGER, L TIMESTAMP WITHOUT TIME ZONE, L3 TIMESTAMP(3) WITHOUT TIME ZONE, L0 TIMESTAMP(0) WITHOUT TIME ZONE)")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), "DROP TABLE "+table)
	})

	insert := "INSERT INTO " + table + " VALUES(?, ?, ?, ?)"
	_, err = db.ExecContext(ctx, "INSERT INTO "+table+" VALUES(1, '2024-02-29 12:34:56.123456789', '2024-02-29 12:34:56.123456789', '2024-02-29 12:34:56.987')")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, insert, 2, "0001-01-01 00:00:00.000000001", "2024-02-29T01:02:03.5", "9999-12-31T23:59:59")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, insert, 3, nil, nil, nil)
	require.NoError(t, err)
	// A date-only value means midnight of that day, as in PostgreSQL.
	_, err = db.ExecContext(ctx, insert, 7, "2024-03-01", "2024-03-01", "2024-03-01")
	require.NoError(t, err)

	t.Run("invalid binds", func(t *testing.T) {
		for _, bad := range []any{"2024-02-30", "2024-02-30 00:00:00", "2024-02-29 24:00:00", "2024-02-29 00:00:00+09:00", "2024-02-29 00:00:00.1234567890"} {
			_, err := db.ExecContext(ctx, insert, 9, bad, nil, nil)
			require.ErrorContains(t, err, "invalid TIMESTAMP WITHOUT TIME ZONE value", "value %v", bad)
		}
		// Rounding to the column scale must not overflow the maximum timestamp.
		_, err := db.ExecContext(ctx, insert, 9, nil, nil, "9999-12-31 23:59:59.5")
		require.ErrorContains(t, err, "Invalid time range")
	})

	app := &client.Appender{}
	require.NoError(t, app.Connect(ctx, dsn, table))
	require.NoError(t, app.Append(4, "9999-12-31 23:59:59.999999999", "2024-02-29 23:59:59.999", "2024-02-29 23:59:59"))
	// A time.Time keeps the wall clock of its own location; no zone conversion happens.
	wall := time.Date(2025, 1, 1, 1, 2, 3, 456_789_012, time.FixedZone("x", -5*3600))
	require.NoError(t, app.Append(5, wall, &wall, wall))
	require.NoError(t, app.Append(6, nil, nil, nil))
	require.NoError(t, app.Append(8, "2024-12-31", "2024-12-31", "2024-12-31"))
	require.ErrorContains(t, app.Append(9, "2024-13-01 00:00:00", nil, nil), "invalid TIMESTAMP WITHOUT TIME ZONE value")
	_, _, err = app.Close()
	require.NoError(t, err)

	t.Run("result metadata and values", func(t *testing.T) {
		rows, err := db.QueryContext(ctx, "SELECT ID, L, L3, L0 FROM "+table+" ORDER BY ID")
		require.NoError(t, err)
		defer rows.Close()
		cols, err := rows.ColumnTypes()
		require.NoError(t, err)
		names, scans := []string{}, []string{}
		for _, c := range cols {
			names = append(names, c.DatabaseTypeName())
			scans = append(scans, c.ScanType().String())
		}
		require.Equal(t, []string{"INTEGER", "TIMESTAMP WITHOUT TIME ZONE", "TIMESTAMP WITHOUT TIME ZONE", "TIMESTAMP WITHOUT TIME ZONE"}, names)
		require.Equal(t, []string{"int32", "string", "string", "string"}, scans)
		require.Equal(t, []api.DataType{api.DataTypeInt32, api.DataTypeString, api.DataTypeString, api.DataTypeString},
			spi.ColumnTypesToDataTypes(cols))

		var got [][]any
		for rows.Next() {
			buffer := spi.MakeBuffer(cols)
			require.NoError(t, rows.Scan(buffer...))
			row := make([]any, len(buffer))
			for i, v := range buffer {
				row[i] = client.Unbox(v)
			}
			got = append(got, row)
		}
		require.NoError(t, rows.Err())
		// The engine rounds to the column scale and formats with exactly that many digits.
		require.Equal(t, [][]any{
			{int32(1), "2024-02-29 12:34:56.123456789", "2024-02-29 12:34:56.123", "2024-02-29 12:34:57"},
			{int32(2), "0001-01-01 00:00:00.000000001", "2024-02-29 01:02:03.500", "9999-12-31 23:59:59"},
			{int32(3), nil, nil, nil},
			{int32(4), "9999-12-31 23:59:59.999999999", "2024-02-29 23:59:59.999", "2024-02-29 23:59:59"},
			{int32(5), "2025-01-01 01:02:03.456789012", "2025-01-01 01:02:03.457", "2025-01-01 01:02:03"},
			{int32(6), nil, nil, nil},
			{int32(7), "2024-03-01 00:00:00.000000000", "2024-03-01 00:00:00.000", "2024-03-01 00:00:00"},
			{int32(8), "2024-12-31 00:00:00.000000000", "2024-12-31 00:00:00.000", "2024-12-31 00:00:00"},
		}, got)
	})

	t.Run("where binds", func(t *testing.T) {
		ids := func(where string, args ...any) []int {
			rows, err := db.QueryContext(ctx, "SELECT ID FROM "+table+" WHERE "+where+" ORDER BY ID", args...)
			require.NoError(t, err)
			defer rows.Close()
			var out []int
			for rows.Next() {
				var id int
				require.NoError(t, rows.Scan(&id))
				out = append(out, id)
			}
			require.NoError(t, rows.Err())
			return out
		}
		require.Equal(t, []int{1}, ids("L = ?", "2024-02-29 12:34:56.123456789"))
		require.Equal(t, []int{5}, ids("L = ?", "2025-01-01T01:02:03.456789012"))
		require.Equal(t, []int{1, 4, 5, 7, 8}, ids("L >= ?", "2024-01-01 00:00:00"))
		require.Equal(t, []int{7}, ids("L = ?", "2024-03-01"))
		require.Equal(t, []int{1, 7}, ids("L >= ? AND L < ?", "2024-02-29", "2024-12-31"))
		require.Equal(t, []int{1, 2, 4}, ids("L3 BETWEEN ? AND ?", "2024-02-29 01:00:00", "2024-02-29 23:59:59.999"))
		require.Equal(t, []int{3, 6}, ids("L IS NULL"))
	})

	t.Run("describe table", func(t *testing.T) {
		conn, err := db.Conn(ctx)
		require.NoError(t, err)
		defer conn.Close()
		desc, err := spi.DescribeTable(ctx, conn, table, false)
		require.NoError(t, err)
		require.Len(t, desc.Columns, 4)
		for _, c := range desc.Columns[1:] {
			require.Equal(t, api.ColumnTypeLocalTimestamp, c.Type, c.Name)
			require.Equal(t, "timestamp without time zone", c.Type.String(), c.Name)
			require.Equal(t, api.DataTypeString, c.DataType, c.Name)
			require.Equal(t, 29, c.Width(), c.Name)
		}
	})
}

// TestCivilAndBooleanAppendWorkerAndWatcher covers the BOOLEAN, DATE and TIME
// types and LOCAL TIMESTAMP through the shared AppendWorker (used by HTTP/MQTT writes) and the
// table Watcher for both TAG and LOG tables.
func TestCivilAndBooleanAppendWorkerAndWatcher(t *testing.T) {
	ctx := t.Context()
	pool, err := spi.DefaultPool()
	require.NoError(t, err)
	conn, err := pool.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()

	suffix := time.Now().UnixNano()
	tagTable := fmt.Sprintf("CIVIL_TAG_%d", suffix)
	logTable := fmt.Sprintf("CIVIL_LOG_%d", suffix)
	_, err = conn.ExecContext(ctx, "CREATE TAG TABLE "+tagTable+
		" (NAME VARCHAR(40) PRIMARY KEY, TIME DATETIME BASETIME, VALUE DOUBLE, B BOOLEAN, D DATE, T TIME(3), TN TIME, LT TIMESTAMP WITHOUT TIME ZONE)")
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, "CREATE LOG TABLE "+logTable+" (ID INTEGER, B BOOLEAN, D DATE, T TIME, LT TIMESTAMP(3) WITHOUT TIME ZONE)")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = conn.ExecContext(context.Background(), "DROP TABLE "+tagTable)
		_, _ = conn.ExecContext(context.Background(), "DROP TABLE "+logTable)
	})

	ts := time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC)
	clock := time.Date(2025, 1, 1, 7, 8, 9, 123_000_000, time.UTC)

	t.Run("append worker", func(t *testing.T) {
		spi.StartAppendWorkers()
		defer spi.StopAppendWorkers()
		aw, err := spi.GetAppendWorker(ctx, "", "", tagTable)
		require.NoError(t, err)
		require.Equal(t, []string{"NAME", "TIME", "VALUE", "B", "D", "T", "TN", "LT"}, aw.Columns().Names())
		require.NoError(t, aw.Append("t1", ts, 1.0, true, "2024-02-29", "01:02:03.456", "01:02:03.123456789", "2024-02-29 01:02:03.123456789"))
		require.NoError(t, aw.Append("t2", ts, 2.0, false, time.Date(2025, 12, 31, 12, 0, 0, 0, time.UTC), clock, clock.Add(456_789), clock))
		require.NoError(t, aw.Append("t3", ts, 3.0, nil, nil, nil, nil, nil))
		_, _, err = aw.Close()
		require.NoError(t, err)
		// Stopping the worker closes its appender, which flushes the rows.
		spi.FlushAppendWorkers("", "", tagTable)

		rows, err := conn.QueryContext(ctx, "SELECT NAME, B, D, T, TN, LT FROM "+tagTable+" WHERE NAME IN ('t1','t2','t3') ORDER BY NAME")
		require.NoError(t, err)
		defer rows.Close()
		var got [][]any
		for rows.Next() {
			var name string
			var b sql.NullBool
			var d, tm, tn, lt sql.NullString
			require.NoError(t, rows.Scan(&name, &b, &d, &tm, &tn, &lt))
			got = append(got, []any{name, client.Unbox(&b), client.Unbox(&d), client.Unbox(&tm), client.Unbox(&tn), client.Unbox(&lt)})
		}
		require.NoError(t, rows.Err())
		require.Equal(t, [][]any{
			{"t1", true, "2024-02-29", "01:02:03.456", "01:02:03.123456789", "2024-02-29 01:02:03.123456789"},
			{"t2", false, "2025-12-31", "07:08:09.123", "07:08:09.123456789", "2025-01-01 07:08:09.123000000"},
			{"t3", nil, nil, nil, nil, nil},
		}, got)
	})

	collect := func(t *testing.T, w *spi.Watcher, n int) []spi.WatchData {
		var out []spi.WatchData
		deadline := time.After(10 * time.Second)
		for len(out) < n {
			w.Execute()
			select {
			case v := <-w.C:
				data, ok := v.(spi.WatchData)
				require.True(t, ok, "unexpected watcher output %T: %v", v, v)
				out = append(out, data)
			case <-time.After(200 * time.Millisecond):
			case <-deadline:
				require.FailNow(t, "watcher timeout", "got %d of %d", len(out), n)
			}
		}
		return out
	}
	connProvider := func() (*sql.Conn, error) { return pool.Conn(ctx) }

	t.Run("tag watcher", func(t *testing.T) {
		w, err := spi.NewWatcher(ctx, spi.WatcherConfig{
			ConnProvider: connProvider,
			Timeformat:   "ns",
			Timezone:     time.UTC,
			TableName:    tagTable,
			TagNames:     []string{"t1", "t3"},
			Parallelism:  1,
		})
		require.NoError(t, err)
		defer w.Close()
		got := map[string][]any{}
		for _, d := range collect(t, w, 2) {
			got[d["NAME"].(string)] = []any{d["B"], d["D"], d["T"], d["TN"], d["LT"]}
		}
		require.Equal(t, map[string][]any{
			"t1": {true, "2024-02-29", "01:02:03.456", "01:02:03.123456789", "2024-02-29 01:02:03.123456789"},
			"t3": {nil, nil, nil, nil, nil},
		}, got)
	})

	t.Run("log watcher", func(t *testing.T) {
		_, err := conn.ExecContext(ctx, "INSERT INTO "+logTable+" VALUES(0, NULL, NULL, NULL, NULL)")
		require.NoError(t, err)
		w, err := spi.NewWatcher(ctx, spi.WatcherConfig{
			ConnProvider: connProvider,
			Timeformat:   "ns",
			Timezone:     time.UTC,
			TableName:    logTable,
			MaxRowNum:    10,
		})
		require.NoError(t, err)
		defer w.Close()
		// The first execution only records the latest arrival time.
		w.Execute()
		time.Sleep(300 * time.Millisecond)
		_, err = conn.ExecContext(ctx, "INSERT INTO "+logTable+" VALUES(?, ?, ?, ?, ?)", 1, true, "2024-02-29", "23:59:59.123456789", "2024-02-29 23:59:59.123456789")
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx, "INSERT INTO "+logTable+" VALUES(?, ?, ?, ?, ?)", 2, nil, nil, nil, nil)
		require.NoError(t, err)
		got := collect(t, w, 2)
		require.Equal(t, []spi.WatchData{
			{"ID": int32(1), "B": true, "D": "2024-02-29", "T": "23:59:59.123456789", "LT": "2024-02-29 23:59:59.123"},
			{"ID": int32(2), "B": nil, "D": nil, "T": nil, "LT": nil},
		}, got)
	})
}
