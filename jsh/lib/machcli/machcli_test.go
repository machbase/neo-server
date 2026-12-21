package machcli_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dop251/goja"
	"github.com/machbase/neo-server/v8/jsh/engine"
	"github.com/machbase/neo-server/v8/jsh/lib"
	"github.com/machbase/neo-server/v8/jsh/lib/machcli"
	"github.com/machbase/neo-server/v8/jsh/root"
	"github.com/machbase/neo-server/v8/jsh/test_engine"
	"github.com/machbase/neo-server/v8/spi/machsvr"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

var machcliTestServer *machsvr.TestServer

func TestMain(m *testing.M) {
	machcliTestServer = &machsvr.TestServer{}
	machcliTestServer.StartServer("./testsuite_tmp")
	code := m.Run()
	machcliTestServer.StopServer()
	os.Exit(code)
}

func TestDatabase(t *testing.T) {
	tick, _ := time.ParseInLocation(time.DateTime, "2025-12-17 16:49:28", time.Local)
	vars := map[string]any{
		"conf": map[string]any{
			"host":     "127.0.0.1",
			"port":     machcliTestServer.MachPort(),
			"user":     "sys",
			"password": "manager",
		},
		"tick": tick,
	}

	test_engine.TestCase{
		Name: "mach_exec",
		Vars: vars,
		Script: `
			const {Client} = require('machcli');
			const conf = require("process").env.get("conf");
			const tick = require("process").env.get("tick");
			try {
				db = new Client(conf);
				conn = db.connect();
				result = conn.exec("CREATE TAG TABLE IF NOT EXISTS TAG (NAME VARCHAR(100) primary key, TIME DATETIME basetime, VALUE DOUBLE, JSON_VALUE JSON)");
				console.println("Created Table Message:", result.message);

				// null record max test, sql.Null[uint64]
				const rows = conn.query("select max(_id) as max_id from _tag_meta")
				const rec = rows.next()
				console.println("done:", rec.done);
				console.println("rows.max_id:", rec.max_id); // expect null
				rows.close();

				result = conn.exec("CREATE VIEW TAGVIEW as select * from TAG where name='jsh'");
				console.println("Created View Message:", result.message);

				result = conn.exec("INSERT INTO TAG values(?, ?, ?, ?)", 'jsh', tick, 123, '{"key": "value"}');
				console.println("Inserted rows:", result.rowsAffected, "Message:", result.message);
			} catch(err) {
				console.println("Error: ", err.message);
			} finally {
				conn && conn.close();
				db && db.close();
			}
		`,
		Output: []string{
			"Created Table Message: table created.",
			"done: false",
			"rows.max_id: null",
			"Created View Message: view created.",
			"Inserted rows: 1 Message: a row inserted.",
		},
	}.RunTest(t)
	test_engine.TestCase{
		Name: "mach_table_types",
		Vars: vars,
		Script: `
			const {Client, stringTableType} = require('machcli');
			const conf = require("process").env.get("conf");
			db = new Client(conf);
			conn = db.connect();
			rows = conn.query("SELECT NAME, TYPE from M$SYS_TABLES ORDER BY NAME");
			for (const row of rows) {
				if (row.NAME.startsWith("_")) continue;
				console.println("TABLE:", row.NAME, "TYPE:", stringTableType(row.TYPE));
			}
			rows.close();
			conn.close();
			db.close();
		`,
		Output: []string{
			"TABLE: TAG TYPE: Tag",
			"TABLE: TAGVIEW TYPE: View",
		},
	}.RunTest(t)
	test_engine.TestCase{
		Name: "mach_append",
		Vars: vars,
		Script: `
			const {Client} = require('machcli');
			const {now} = require("process");
			const conf = require("process").env.get("conf");
			try {
				db = new Client(conf);
				conn = db.connect();
				appender = conn.append("TAG");
				for (let i = 0; i < 99; i++) {
					appender.append('jsh', now(), 123 + i, '{"append":${i}}');
				}
				appender.flush();
				result = appender.close();
				console.println("Appended rows:", ...result);
			} catch(err) {
				console.println("Error: ", err.message);
			} finally {
				conn && conn.close();
				db && db.close();
			}
		`,
		Output: []string{
			"Appended rows: 99 0",
		},
	}.RunTest(t)
	test_engine.TestCase{
		Name: "mach_exec_flush",
		Vars: vars,
		Script: `
			const {Client} = require('machcli');
			const conf = require("process").env.get("conf");
			try {
				db = new Client(conf);
				conn = db.connect();
				result = conn.exec('exec table_flush(TAG)');
				console.println("result:", result.message);
			} catch(err) {
				console.println("Error: ", err.message);
			} finally {
				conn && conn.close();
				db && db.close();
			}
		`,
		Output: []string{
			"result: table flushed.",
		},
	}.RunTest(t)
	test_engine.TestCase{
		Name: "mach_query_row",
		Vars: vars,
		Script: `
			const {Client} = require('machcli');
			const conf = require("process").env.get("conf");
			try {
				db = new Client(conf);
				conn = db.connect();
				row = conn.queryRow("SELECT count(*) from TAG");
				console.println("ROWNUM:", row._ROWNUM, "Count:", row["count(*)"]);
			} catch(err) {
				console.println("Error: ", err.message);
			} finally {
				conn && conn.close();
				db && db.close();
			}
		`,
		Output: []string{
			"ROWNUM: 1 Count: 100",
		},
	}.RunTest(t)
	test_engine.TestCase{
		Name: "mach_query",
		Vars: vars,
		Script: `
			const {Client} = require('machcli');
			const conf = require("process").env.get("conf");
			try {
				db = new Client(conf);
				conn = db.connect();
				rows = conn.query("SELECT * from TAG order by time limit ?", 1);
				for (const row of rows) {
					console.println("NAME:", row.NAME, "TIME:", row.TIME, "VALUE:", row.VALUE, "JSON_VALUE:", typeof row.JSON_VALUE);
				}
				console.println(rows.message());
			} catch(err) {
				console.println("Error: ", err.message);
			} finally {
				rows && rows.close();
				conn && conn.close();
				db && db.close();
			}
		`,
		Output: []string{
			fmt.Sprintf("NAME: jsh TIME: %s VALUE: 123 JSON_VALUE: string", tick.Local().Format(time.DateTime)),
			"a row selected.",
		},
	}.RunTest(t)
	test_engine.TestCase{
		Name: "mach_query_named_params",
		Vars: vars,
		Script: `
			const {Client} = require('machcli');
			const conf = require("process").env.get("conf");
			var db, conn, rows;
			try {
				db = new Client(conf);
				conn = db.connect();
				rows = conn.query("SELECT * from TAG where name = :name order by time limit :one", {one: 1, name: "jsh"});
				for (const row of rows) {
					console.println("NAME:", row.NAME, "TIME:", row.TIME, "VALUE:", row.VALUE, "JSON_VALUE:", row.JSON_VALUE);
				}
				console.println(rows.message());
			} catch(err) {
				console.println("Error: ", err.message);
			} finally {
				rows && rows.close();
				conn && conn.close();
				db && db.close();
			}
		`,
		Output: []string{
			fmt.Sprintf("NAME: jsh TIME: %s VALUE: 123 JSON_VALUE: {\"key\": \"value\"}", tick.Local().Format(time.DateTime)),
			"a row selected.",
		},
	}.RunTest(t)
	test_engine.TestCase{
		Name: "mach_query_stat",
		Vars: vars,
		Script: `
			const {Client} = require('machcli');
			const conf = require("process").env.get("conf");
			var db, conn, rows;
			try {
				db = new Client(conf);
				conn = db.connect();
				rows = conn.query("SELECT * from v$TAG_STAT order by name");
				console.println("{\"rows\": [");
				for (const row of rows) {
					console.println(JSON.stringify(row), ",");
				}
				console.println("], \"reason\":", "\"" + rows.message() + "\"");
				console.println("}");
			} catch(err) {
				console.println("Error: ", err.message);
			} finally {
				rows && rows.close();
				conn && conn.close();
				db && db.close();
			}
		`,
		ExpectFunc: func(t *testing.T, result string) {
			require.Equal(t, "jsh", gjson.Get(result, "rows.0.NAME").String(), result)
			require.Equal(t, int64(100), gjson.Get(result, "rows.0.ROW_COUNT").Int(), result)
			require.Regexp(t, `\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}.*`, gjson.Get(result, "rows.0.MIN_TIME").String(), result)
			require.Regexp(t, `\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}.*`, gjson.Get(result, "rows.0.MAX_TIME").String(), result)
			require.Contains(t, result, "\"MIN_VALUE\":null", result)
			require.Contains(t, result, "\"MIN_VALUE_TIME\":null", result)
			require.Contains(t, result, "\"MAX_VALUE\":null", result)
			require.Contains(t, result, "\"MAX_VALUE_TIME\":null", result)
			require.Regexp(t, `\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}.*`, gjson.Get(result, "rows.0.RECENT_ROW_TIME").String(), result)
			require.Equal(t, "a row selected.", gjson.Get(result, "reason").String(), result)
		},
	}.RunTest(t)
	test_engine.TestCase{
		Name: "mach_explain",
		Vars: vars,
		Script: `
			const {Client} = require('machcli');
			const conf = require('process').env.get('conf');
			try {
				db = new Client(conf);
				conn = db.connect();
				result = conn.explain("SELECT * from TAG order by time limit 1");
				console.println(result);
			} catch(err) {
				console.println("Error: ", err.message);
			} finally {
				conn && conn.close();
				db && db.close();
			}
		`,
		Output: []string{
			" PROJECT",
			"  LIMIT SORT",
			"   TAG READ (RAW)",
			"    KEYVALUE FULL SCAN (_TAG_DATA_0)",
			"    VOLATILE FULL SCAN (_TAG_META)",
		},
	}.RunTest(t)
	test_engine.TestCase{
		Name: "mach_tx",
		Vars: vars,
		Script: `
			const {Client} = require('machcli');
			const conf = require("process").env.get("conf");
			var db, conn;
			try {
				db = new Client(conf);
				conn = db.connect();
				conn.exec("CREATE TABLE IF NOT EXISTS TX_TEST (ID LONG, NAME VARCHAR(100))");

				// conn.tx(): commit persists the insert.
				conn.tx(function(tx) {
					tx.exec("INSERT INTO TX_TEST VALUES(?, ?)", 1, "committed");
				});
				console.println("after commit:", conn.queryRow("SELECT count(*) from TX_TEST")["count(*)"]);

				// conn.tx(): a thrown error rolls back the insert and re-throws.
				try {
					conn.tx(function(tx) {
						tx.exec("INSERT INTO TX_TEST VALUES(?, ?)", 2, "rolledback");
						throw new Error("abort");
					});
				} catch (e) {
					console.println("rollback error:", e.message);
				}
				console.println("after rollback:", conn.queryRow("SELECT count(*) from TX_TEST")["count(*)"]);

				// db.tx(): runs on a connection acquired from the pool.
				db.tx(function(tx) {
					tx.exec("INSERT INTO TX_TEST VALUES(?, ?)", 3, "pool-committed");
				});
				console.println("after pool commit:", conn.queryRow("SELECT count(*) from TX_TEST")["count(*)"]);
			} catch(err) {
				console.println("Error: ", err.message);
			} finally {
				conn && conn.exec("DROP TABLE TX_TEST");
				conn && conn.close();
				db && db.close();
			}
		`,
		Output: []string{
			"after commit: 1",
			"rollback error: abort",
			"after rollback: 1",
			"after pool commit: 2",
		},
	}.RunTest(t)
}

func TestCivilAndBooleanTypes(t *testing.T) {
	vars := map[string]any{
		"conf": map[string]any{
			"host":     "127.0.0.1",
			"port":     machcliTestServer.MachPort(),
			"user":     "sys",
			"password": "manager",
		},
	}
	test_engine.TestCase{
		Name: "mach_civil_boolean_types",
		Vars: vars,
		Script: `
			const {Client, stringColumnType, columnWidth} = require('machcli');
			const conf = require("process").env.get("conf");
			const db = new Client(conf);
			const conn = db.connect();
			function show(label, fn) {
				try {
					console.println(label, JSON.stringify(fn()));
				} catch (err) {
					console.println(label, "ERR", err.message);
				}
			}
			function select(where, ...args) {
				const out = [];
				const rows = conn.query("SELECT id, b, d, t, t3 FROM civil_t " + where + " ORDER BY id", ...args);
				try {
					for (const r of rows) {
						out.push([r.id, r.b, r.d, r.t, r.t3]);
					}
				} finally {
					rows.close();
				}
				return out;
			}
			try {
				conn.exec("CREATE TABLE civil_t(id INTEGER, b BOOLEAN, d DATE, t TIME, t3 TIME(3))");

				const meta = conn.query("SELECT NAME, TYPE, LENGTH FROM M$SYS_COLUMNS WHERE TABLE_ID = (SELECT ID FROM M$SYS_TABLES WHERE NAME = 'CIVIL_T') AND NAME IN ('B', 'D', 'T') ORDER BY ID");
				for (const c of meta) {
					console.println("column", c.NAME, stringColumnType(c.TYPE), columnWidth(c.TYPE, c.LENGTH));
				}
				meta.close();

				conn.exec("INSERT INTO civil_t VALUES(1, TRUE, DATE '2024-02-29', TIME '12:34:56', TIME '01:02:03.456')");
				conn.exec("INSERT INTO civil_t VALUES(?, ?, ?, ?, ?)", 2, false, "2024-12-31", "23:59:59", "00:00:00.001");
				conn.exec("INSERT INTO civil_t VALUES(?, ?, ?, ?, ?)", 3, "true", "1970-01-01", "00:00:00", "00:00:00.5");
				conn.exec("INSERT INTO civil_t VALUES(?, ?, ?, ?, ?)", 4, null, null, null, null);
				// Noon keeps the date stable when the session and process time zones differ.
				conn.exec("INSERT INTO civil_t(id, d) VALUES(?, ?)", 5, new Date(2025, 5, 15, 12, 0, 0));

				const app = conn.append("civil_t");
				app.append(6, true, "2025-06-01", "10:11:12", "10:11:12.123");
				app.append(7, false, new Date(2025, 11, 31, 23, 58, 57), new Date(2025, 0, 1, 1, 2, 3, 456), new Date(2025, 0, 1, 1, 2, 3, 456));
				app.append(8, null, null, null, null);
				app.close();

				show("all", () => select(""));
				show("types", () => {
					const row = conn.queryRow("SELECT b, d, t FROM civil_t WHERE id = 1");
					return [typeof row.b, typeof row.d, typeof row.t];
				});
				show("where bool", () => select("WHERE b = ?", true));
				show("where date", () => select("WHERE d >= ?", "2025-01-01"));
				show("where time", () => select("WHERE t3 = ?", "00:00:00.500"));
				show("is null", () => select("WHERE b IS NULL AND d IS NULL"));
				show("bad date", () => conn.exec("INSERT INTO civil_t(id, d) VALUES(?, ?)", 9, "2024-02-30"));
				show("bad time", () => conn.exec("INSERT INTO civil_t(id, t) VALUES(?, ?)", 9, "24:00:00"));
				show("bad bool", () => conn.exec("INSERT INTO civil_t(id, b) VALUES(?, ?)", 9, 2));
				show("bad append", () => {
					const bad = conn.append("civil_t");
					try {
						bad.append(9, true, "2024-13-01", null, null);
					} finally {
						bad.close();
					}
				});
				show("count", () => conn.queryRow("SELECT COUNT(*) AS c FROM civil_t").c);
			} finally {
				conn.exec("DROP TABLE civil_t");
				conn.close();
				db.close();
			}
		`,
		Output: []string{
			"column B boolean 5",
			"column D date 10",
			"column T time 18",
			`all [[1,true,"2024-02-29","12:34:56.000000000","01:02:03.456"],` +
				`[2,false,"2024-12-31","23:59:59.000000000","00:00:00.001"],` +
				`[3,true,"1970-01-01","00:00:00.000000000","00:00:00.500"],` +
				`[4,null,null,null,null],` +
				`[5,null,"2025-06-15",null,null],` +
				`[6,true,"2025-06-01","10:11:12.000000000","10:11:12.123"],` +
				`[7,false,"2025-12-31","01:02:03.456000000","01:02:03.456"],` +
				`[8,null,null,null,null]]`,
			`types ["boolean","string","string"]`,
			`where bool [[1,true,"2024-02-29","12:34:56.000000000","01:02:03.456"],` +
				`[3,true,"1970-01-01","00:00:00.000000000","00:00:00.500"],` +
				`[6,true,"2025-06-01","10:11:12.000000000","10:11:12.123"]]`,
			`where date [[5,null,"2025-06-15",null,null],` +
				`[6,true,"2025-06-01","10:11:12.000000000","10:11:12.123"],` +
				`[7,false,"2025-12-31","01:02:03.456000000","01:02:03.456"]]`,
			`where time [[3,true,"1970-01-01","00:00:00.000000000","00:00:00.500"]]`,
			`is null [[4,null,null,null,null],[8,null,null,null,null]]`,
			"bad date ERR MACHCLI bind 1: invalid DATE value, bind 1: invalid DATE value",
			"bad time ERR MACHCLI bind 1: invalid TIME value, bind 1: invalid TIME value",
			"bad bool ERR MACHCLI-ERR-2233, Error occurred at column (1): (Type conversion error: error occurred while comparing the values of type (INT64) and type (BOOLEAN).)",
			"bad append ERR MACHCLI append column D: invalid DATE value, append column D: invalid DATE value",
			"count 8",
		},
	}.RunTest(t)
}

func TestLocalTimestampType(t *testing.T) {
	vars := map[string]any{
		"conf": map[string]any{
			"host":     "127.0.0.1",
			"port":     machcliTestServer.MachPort(),
			"user":     "sys",
			"password": "manager",
		},
	}
	test_engine.TestCase{
		Name: "mach_local_timestamp_type",
		Vars: vars,
		Script: `
			const {Client, stringColumnType, columnWidth} = require('machcli');
			const conf = require("process").env.get("conf");
			const db = new Client(conf);
			const conn = db.connect();
			function show(label, fn) {
				try {
					console.println(label, JSON.stringify(fn()));
				} catch (err) {
					console.println(label, "ERR", err.message);
				}
			}
			function select(where, ...args) {
				const out = [];
				const rows = conn.query("SELECT id, l, l3 FROM local_ts_t " + where + " ORDER BY id", ...args);
				try {
					for (const r of rows) {
						out.push([r.id, r.l, r.l3]);
					}
				} finally {
					rows.close();
				}
				return out;
			}
			try {
				conn.exec("CREATE TABLE local_ts_t(id INTEGER, l TIMESTAMP WITHOUT TIME ZONE, l3 TIMESTAMP(3) WITHOUT TIME ZONE)");

				const meta = conn.query("SELECT NAME, TYPE, LENGTH FROM M$SYS_COLUMNS WHERE TABLE_ID = (SELECT ID FROM M$SYS_TABLES WHERE NAME = 'LOCAL_TS_T') AND NAME IN ('L', 'L3') ORDER BY ID");
				for (const c of meta) {
					console.println("column", c.NAME, stringColumnType(c.TYPE), columnWidth(c.TYPE, c.LENGTH));
				}
				meta.close();

				conn.exec("INSERT INTO local_ts_t VALUES(1, '2024-02-29 12:34:56.123456789', '2024-02-29 12:34:56.4567')");
				conn.exec("INSERT INTO local_ts_t VALUES(?, ?, ?)", 2, "2024-02-29T01:02:03.5", "2024-02-29T01:02:03.5");
				conn.exec("INSERT INTO local_ts_t VALUES(?, ?, ?)", 3, null, null);

				const app = conn.append("local_ts_t");
				app.append(4, "9999-12-31 23:59:59.999999999", "2024-02-29 23:59:59.999");
				// A JS Date is appended with its local wall clock.
				app.append(5, new Date(2025, 0, 1, 1, 2, 3, 456), new Date(2025, 0, 1, 1, 2, 3, 456));
				app.append(6, null, null);
				app.close();

				show("all", () => select(""));
				show("types", () => {
					const row = conn.queryRow("SELECT l, l3 FROM local_ts_t WHERE id = 1");
					return [typeof row.l, typeof row.l3];
				});
				show("where", () => select("WHERE l >= ? AND l < ?", "2024-02-29 01:02:03.5", "2025-01-01 00:00:00"));
				show("is null", () => select("WHERE l IS NULL"));
				show("bad bind", () => conn.exec("INSERT INTO local_ts_t(id, l) VALUES(?, ?)", 9, "2024-02-30 00:00:00"));
				show("bad append", () => {
					const bad = conn.append("local_ts_t");
					try {
						bad.append(9, "2024-02-29 24:00:00", null);
					} finally {
						bad.close();
					}
				});
				show("count", () => conn.queryRow("SELECT COUNT(*) AS c FROM local_ts_t").c);
			} finally {
				conn.exec("DROP TABLE local_ts_t");
				conn.close();
				db.close();
			}
		`,
		Output: []string{
			"column L timestamp without time zone 29",
			"column L3 timestamp without time zone 29",
			`all [[1,"2024-02-29 12:34:56.123456789","2024-02-29 12:34:56.457"],` +
				`[2,"2024-02-29 01:02:03.500000000","2024-02-29 01:02:03.500"],` +
				`[3,null,null],` +
				`[4,"9999-12-31 23:59:59.999999999","2024-02-29 23:59:59.999"],` +
				`[5,"2025-01-01 01:02:03.456000000","2025-01-01 01:02:03.456"],` +
				`[6,null,null]]`,
			`types ["string","string"]`,
			`where [[1,"2024-02-29 12:34:56.123456789","2024-02-29 12:34:56.457"],` +
				`[2,"2024-02-29 01:02:03.500000000","2024-02-29 01:02:03.500"]]`,
			`is null [[3,null,null],[6,null,null]]`,
			"bad bind ERR MACHCLI bind 1: invalid TIMESTAMP WITHOUT TIME ZONE value, bind 1: invalid TIMESTAMP WITHOUT TIME ZONE value",
			"bad append ERR MACHCLI append column L: invalid TIMESTAMP WITHOUT TIME ZONE value, append column L: invalid TIMESTAMP WITHOUT TIME ZONE value",
			"count 6",
		},
	}.RunTest(t)
}

// A conversion failure during iteration must be thrown instead of ending the
// for-of loop as if the result set were exhausted.
func TestRowsIterationSurfacesError(t *testing.T) {
	vars := map[string]any{
		"conf": map[string]any{
			"host":     "127.0.0.1",
			"port":     machcliTestServer.MachPort(),
			"user":     "sys",
			"password": "manager",
		},
	}
	test_engine.TestCase{
		Name: "mach_rows_iteration_error",
		Vars: vars,
		Script: `
			const {Client} = require('machcli');
			const conf = require("process").env.get("conf");
			const db = new Client(conf);
			const conn = db.connect();
			let count = 0;
			try {
				conn.exec("CREATE TABLE iter_err(id INTEGER, v VARCHAR(10))");
				for (let i = 1; i <= 3000; i++) {
					conn.exec("INSERT INTO iter_err VALUES(?, ?)", i, i < 3000 ? String(i) : "x");
				}
				const rows = conn.query("SELECT TO_NUMBER(v) AS n FROM iter_err");
				try {
					for (const r of rows) {
						count++;
					}
					console.println("no error, rows:", count);
				} finally {
					rows.close();
				}
			} catch (err) {
				console.println("error thrown after rows:", count > 0, err.message.includes("2145"));
			} finally {
				conn.exec("DROP TABLE iter_err");
				conn.close();
				db.close();
			}
		`,
		Output: []string{
			"error thrown after rows: true true",
		},
	}.RunTest(t)
}

func TestQueryRowUnsupportedTarget(t *testing.T) {
	_, err := machcli.QueryRow(context.Background(), 42, "SELECT 1")
	require.Error(t, err)
	require.Contains(t, err.Error(), "unsupported query target")
}

func TestExplainUnsupportedTarget(t *testing.T) {
	_, err := machcli.Explain(context.Background(), 42, "SELECT 1")
	require.Error(t, err)
	require.Contains(t, err.Error(), "explain is not supported")
}

func TestBeginTxUnsupportedTarget(t *testing.T) {
	_, err := machcli.BeginTx(context.Background(), 42)
	require.Error(t, err)
	require.Contains(t, err.Error(), "unsupported target for BeginTx")
}

func TestNewDatabaseCoverage(t *testing.T) {
	t.Run("invalid json", func(t *testing.T) {
		db, err := machcli.NewDatabase("{invalid")
		require.Error(t, err)
		require.Nil(t, db)
	})

	t.Run("defaults and alternative config", func(t *testing.T) {
		cfg := fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"user":"sys","password":"manager","alternativeHost":"127.0.0.2","alternativePort":5657}`,
			machcliTestServer.MachPort(),
		)
		db, err := machcli.NewDatabase(cfg)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, db.Close())
		})

		require.Equal(t, "SYS", db.User())

		conn, err := db.Connect()
		require.NoError(t, err)
		require.NotNil(t, conn)
		require.NoError(t, conn.Close())
	})

	t.Run("connect with wrong password", func(t *testing.T) {
		cfg := fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"user":"sys","password":"wrong"}`,
			machcliTestServer.MachPort(),
		)
		db, err := machcli.NewDatabase(cfg)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, db.Close())
		})

		conn, err := db.Connect()
		require.Error(t, err)
		require.Nil(t, conn)
	})
}

func TestNewDatabaseAppliesDatabaseDSNOption(t *testing.T) {
	tests := []struct {
		name string
		key  string
	}{
		{name: "database key", key: "database"},
		{name: "db alias", key: "db"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"user":"sys","password":"manager","%s":"MACHBASEDB"}`,
				machcliTestServer.MachPort(), tc.key,
			)
			db, err := machcli.NewDatabase(cfg)
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, db.Close())
			})

			conn, err := db.Connect()
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, conn.Close())
			})

			var currentDatabase string
			row := conn.QueryRowContext(context.Background(), "select current_database()")
			require.NoError(t, row.Scan(&currentDatabase))
			require.Equal(t, "MACHBASEDB", currentDatabase)
		})
	}
}

func TestClientLoadsSharedConfigAndMergesCallerConfig(t *testing.T) {
	sharedDir := t.TempDir()
	sharedConfig := fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"user":"demo","password":"demo"}`,
		machcliTestServer.MachPort(),
	)
	require.NoError(t, os.WriteFile(filepath.Join(sharedDir, "db.json"), []byte(sharedConfig), 0o644))

	writer := &bytes.Buffer{}
	jr, err := engine.New(engine.Config{
		Name: "machcli_shared_config",
		Code: `
			const { Client } = require('machcli');

			const dbFromShared = new Client();
			console.println("shared-user:", dbFromShared.user());
			dbFromShared.close();

			const dbFromMerged = new Client({ user: "sys", password: "manager" });
			console.println("merged-user:", dbFromMerged.user());
			const conn = dbFromMerged.connect();
			console.println("connected:", typeof conn.close === "function");
			conn.close();
			dbFromMerged.close();
		`,
		FSTabs: []engine.FSTab{
			root.RootFSTab(),
			{MountPoint: "/proc/share", Source: sharedDir},
			{MountPoint: "/lib", FS: lib.LibFS()},
		},
		Env: map[string]any{
			"LIBRARY_PATH": "/lib",
		},
		Writer: writer,
	})
	require.NoError(t, err)
	lib.Enable(jr)
	require.NoError(t, jr.Run())

	require.Equal(t, "shared-user: DEMO\nmerged-user: SYS\nconnected: true\n", writer.String())
}

func TestClientUsesNeoShellSessionConfig(t *testing.T) {
	sharedDir := t.TempDir()
	sharedConfig := fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"user":"sys","password":"manager"}`,
		machcliTestServer.MachPort(),
	)
	require.NoError(t, os.WriteFile(filepath.Join(sharedDir, "db.json"), []byte(sharedConfig), 0o644))

	writer := &bytes.Buffer{}
	jr, err := engine.New(engine.Config{
		Name: "machcli_session_config",
		Code: `
			const { Client } = require('machcli');
			const dbFromSession = new Client();
			console.println("session-user:", dbFromSession.user());
			dbFromSession.close();

			const dbWithOverride = new Client({ user: "sys", password: "manager" });
			console.println("override-user:", dbWithOverride.user());
			dbWithOverride.close();
		`,
		FSTabs: []engine.FSTab{
			root.RootFSTab(),
			{MountPoint: "/proc/share", Source: sharedDir},
			{MountPoint: "/lib", FS: lib.LibFS()},
		},
		Env: map[string]any{
			"LIBRARY_PATH":            "/lib",
			"NEOSHELL_SESSION_ACTIVE": true,
		},
		Writer: writer,
	})
	require.NoError(t, err)
	lib.Enable(jr)
	jr.RegisterNativeModule("@jsh/session", func(_ context.Context, rt *goja.Runtime, module *goja.Object) {
		exports := module.Get("exports").(*goja.Object)
		exports.Set("getMachCliConfig", func() map[string]any {
			return map[string]any{
				"host":     "127.0.0.1",
				"port":     machcliTestServer.MachPort(),
				"user":     "demo",
				"password": "demo",
			}
		})
	})
	require.NoError(t, jr.Run())

	require.Equal(t, "session-user: DEMO\noverride-user: SYS\n", writer.String())
}

func TestClientTimezoneOptions(t *testing.T) {
	writer := &bytes.Buffer{}
	jr, err := engine.New(engine.Config{
		Name: "machcli_timezone_options",
		Code: `
			const { Client } = require('machcli');
			for (const key of ["timezone", "tz"]) {
				const conf = { host: "127.0.0.1", port: 5656, user: "sys", password: "manager" };
				conf[key] = "Invalid/Timezone";
				try {
					const db = new Client(conf);
					console.println(key + ": ignored");
					db.close();
				} catch (err) {
					console.println(key + ": " + err.message.includes("invalid timezone"));
				}
			}
		`,
		FSTabs: []engine.FSTab{
			root.RootFSTab(),
			{MountPoint: "/lib", FS: lib.LibFS()},
		},
		Env: map[string]any{
			"LIBRARY_PATH": "/lib",
		},
		Writer: writer,
	})
	require.NoError(t, err)
	lib.Enable(jr)
	require.NoError(t, jr.Run())

	require.Equal(t, "timezone: true\ntz: true\n", writer.String())
}

func TestNormalizeTableNameCoverage(t *testing.T) {
	cfg := fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"user":"demo","password":"demo"}`,
		machcliTestServer.MachPort(),
	)
	db, err := machcli.NewDatabase(cfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	require.Equal(t, [3]string{"MACHBASEDB", "DEMO", "TAG_DATA"}, db.NormalizeTableName("tag_data"))
	require.Equal(t, [3]string{"MACHBASEDB", "SYS", "TAG_DATA"}, db.NormalizeTableName("sys.tag_data"))
	require.Equal(t, [3]string{"OTHERDB", "SYS", "TAG_DATA"}, db.NormalizeTableName("otherdb.sys.tag_data"))
	require.Equal(t, [3]string{"", "", "A.B.C.D"}, db.NormalizeTableName("a.b.c.d"))
}

func TestRowsScanCoverage(t *testing.T) {
	ctx := context.Background()
	tableName := "JSH_MACHCLI_COVER"
	tick := time.Date(2026, time.March, 30, 12, 0, 0, 0, time.UTC)

	cfg := fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"user":"sys","password":"manager"}`,
		machcliTestServer.MachPort(),
	)
	db, err := machcli.NewDatabase(cfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	conn, err := db.Connect()
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, conn.Close())
	})

	_, err = conn.ExecContext(ctx, fmt.Sprintf("CREATE TAG TABLE IF NOT EXISTS %s (NAME VARCHAR(100) PRIMARY KEY, TIME DATETIME BASETIME, VALUE DOUBLE)", tableName))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = conn.ExecContext(ctx, "DROP TABLE "+tableName)
	})

	_, err = conn.ExecContext(ctx, fmt.Sprintf("INSERT INTO %s VALUES(?, ?, ?)", tableName), "row-1", tick, 123.45)
	require.NoError(t, err)

	rows, err := conn.QueryContext(ctx, fmt.Sprintf("SELECT NAME, VALUE FROM %s ORDER BY TIME LIMIT 1", tableName))
	require.NoError(t, err)
	require.NoError(t, rows.Close())

	rows, err = conn.QueryContext(ctx, fmt.Sprintf("SELECT NAME, VALUE FROM %s ORDER BY TIME LIMIT 1", tableName))
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = rows.Close()
	})

	require.True(t, rows.Next())
	buffer, err := machcli.RowsScan(rows)
	require.NoError(t, err)
	require.Len(t, buffer, 2)
	require.Equal(t, "row-1", machcli.Unbox(buffer[0]))
	require.Equal(t, 123.45, machcli.Unbox(buffer[1]))
}
