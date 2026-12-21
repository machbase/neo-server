package pgwire

import (
	"context"
	"strconv"
	"strings"

	"github.com/machbase/neo-client/v2/api"
)

// Beekeeper Studio (PostgresClient of 6.x) catalog queries that join
// information_schema views with pg_catalog relations, use LATERAL joins or
// call functions on regclass literals. They are recognized by fingerprints
// and answered from Machbase metadata.

// matchBeekeeper recognizes the Beekeeper Studio catalog queries. q is the
// normalized text of toks (see joinTokens).
func matchBeekeeper(toks []token, q string) *catalogQuery {
	switch {
	case strings.HasPrefix(q, "select t . table_schema as schema , t . table_name as name ,") &&
		strings.Contains(q, " parent_pc . relkind as parenttype from information_schema . tables as t join pg_class as pc "):
		return beekeeperTables(toks)
	case strings.HasPrefix(q, "select table_schema , table_name , column_name , is_nullable , is_generated , ordinal_position , column_default , case ") &&
		strings.Contains(q, " as is_array ") && strings.Contains(q, " from information_schema . columns"):
		return beekeeperColumns(toks)
	case strings.HasPrefix(q, "select reltuples as total from pg_class where oid = ") && len(toks) == 12 &&
		toks[9].Kind == tokString && joinTokens(toks[10:]) == ":: regclass":
		return beekeeperRowCount(toks[9].Value)
	case strings.HasPrefix(q, "select pg_indexes_size ( ") && strings.Contains(q, " as index_size , pg_relation_size ( ") &&
		strings.Contains(q, " as table_size , obj_description ( "):
		// Table sizes are not known and tables have no comments.
		cols := []Column{{Name: "index_size", OID: oidInt8}, {Name: "table_size", OID: oidInt8}, textColumn("description")}
		return &catalogQuery{cols: cols, run: func(s *session, params []any) (Result, *pgError) {
			return newStaticResult(cols, []any{int64(0), int64(0), nil}), nil
		}}
	case strings.HasPrefix(q, "select ( select relname from pg_class c where c . oid = i . indexrelid ) as indexname , k . i as index_order ,") &&
		strings.Contains(q, " cross join lateral ( select unnest ( i . indkey ) , generate_subscripts ( i . indkey , 1 ) + 1 ) as k ( attnum , i ) "):
		return beekeeperIndexes(toks)
	case strings.HasPrefix(q, "select a . attname as column_name , format_type ( a . atttypid , a . atttypmod ) as data_type , a . attnum as position from pg_index i join pg_attribute a on a . attrelid = i . indrelid and a . attnum = any ( i . indkey ) where i . indrelid = "):
		return beekeeperPrimaryKeys(toks)
	case strings.Contains(q, " end as createtable from ( select c . relname as table_name , a . attname as column_name ,") &&
		strings.HasPrefix(q, "select CREATE TABLE  | | quote_ident ( tabdef . schema_name )"):
		return beekeeperCreateScript(toks)
	}
	return nil
}

// beekeeperTables answers listTables: the tables with their relkind and the
// relkind of the parent of a partition (always NULL).
func beekeeperTables(toks []token) *catalogQuery {
	where := topLevelWord(toks, 1, "where")
	if where < 0 {
		return nil
	}
	end := len(toks)
	if i := topLevelWord(toks, where, "order"); i >= 0 {
		end = i
	}
	var preds []infoSchemaPred
	for _, part := range splitTopLevel(toks[where+1:end], func(t token) bool { return t.Kind == tokWord && t.Value == "and" }) {
		if joinTokens(part) == "t . table_type not like %VIEW%" {
			continue
		}
		p, ok := infoSchemaPredicate(part, "t")
		if !ok || p.column != "table_schema" && p.column != "table_name" {
			return nil
		}
		preds = append(preds, p)
	}
	names := []string{"schema", "name", "tabletype", "parenttype"}
	types := map[string]uint32{"schema": oidName, "name": oidName, "tabletype": oidChar, "parenttype": oidChar}
	return namedQuery(names, types, func(s *session, params []any) ([]metaRow, *pgError) {
		rows, perr := s.infoSchemaRows("tables", func(r metaRow) bool { return infoSchemaMatch(s, params, preds, r) })
		if perr != nil {
			return nil, perr
		}
		ret := make([]metaRow, len(rows))
		for i, r := range rows {
			ret[i] = metaRow{"schema": r["table_schema"], "name": r["table_name"], "tabletype": "r"}
		}
		return ret, nil
	})
}

// beekeeperColumns answers listTableColumns. data_type follows the CASE
// expression of the query, e.g. "varchar(100)" or "float8(53)".
func beekeeperColumns(toks []token) *catalogQuery {
	from := findTokens(toks, "from information_schema . columns")
	if from < 0 {
		return nil
	}
	end := len(toks)
	if i := topLevelWord(toks, from, "order"); i >= 0 {
		end = i
	}
	var preds []infoSchemaPred
	if from < end {
		if toks[from].Value != "where" {
			return nil
		}
		var ok bool
		if preds, ok = infoSchemaWhere(toks[from+1:end], ""); !ok {
			return nil
		}
	}
	names := []string{"table_schema", "table_name", "column_name", "is_nullable", "is_generated",
		"ordinal_position", "column_default", "data_type", "udt_schema", "is_array", "column_comment"}
	types := map[string]uint32{"ordinal_position": oidInt4}
	return namedQuery(names, types, func(s *session, params []any) ([]metaRow, *pgError) {
		var tablePreds []infoSchemaPred
		for _, p := range preds {
			if p.column == "table_schema" || p.column == "table_name" || p.column == "table_catalog" {
				tablePreds = append(tablePreds, p)
			}
		}
		rows, perr := s.infoSchemaRows("columns", func(r metaRow) bool { return infoSchemaMatch(s, params, tablePreds, r) })
		if perr != nil {
			return nil, perr
		}
		var ret []metaRow
		for _, r := range rows {
			if !infoSchemaMatch(s, params, preds, r) {
				continue
			}
			udt := valueString(r["udt_name"], nil)
			num := func(col string) string { return valueString(r[col], nil) }
			var dataType string
			switch {
			case r["character_maximum_length"] != nil && udt != "text":
				dataType = udt + "(" + num("character_maximum_length") + ")"
			case r["numeric_precision"] != nil && r["numeric_scale"] != nil:
				dataType = udt + "(" + num("numeric_precision") + "," + num("numeric_scale") + ")"
			case r["numeric_precision"] != nil:
				dataType = udt + "(" + num("numeric_precision") + ")"
			case r["datetime_precision"] != nil && udt != "date":
				dataType = udt + "(" + num("datetime_precision") + ")"
			default:
				dataType = udt
			}
			isArray := "NO"
			if r["data_type"] == "ARRAY" {
				isArray = "YES"
			}
			ret = append(ret, metaRow{
				"table_schema": r["table_schema"], "table_name": r["table_name"], "column_name": r["column_name"],
				"is_nullable": r["is_nullable"], "is_generated": r["is_generated"],
				"ordinal_position": r["ordinal_position"], "data_type": dataType,
				"udt_schema": r["udt_schema"], "is_array": isArray,
			})
		}
		return ret, nil
	})
}

// findRelation returns the visible table named by the text of a regclass
// literal, or an undefined_table error like PostgreSQL.
func (s *session) findRelation(text string) (tableInfo, *pgError) {
	snap, perr := s.snapshot()
	if perr != nil {
		return tableInfo{}, perr
	}
	t, ok := snap.findTable(s.currentSchema(), text)
	if !ok {
		return tableInfo{}, newError(codeUndefinedTable, "relation %q does not exist", text)
	}
	return t, nil
}

// beekeeperRowCount answers the row count estimate (pg_class.reltuples) of
// the data view with the exact row count of the table.
func beekeeperRowCount(rel string) *catalogQuery {
	cols := []Column{{Name: "total", OID: oidFloat4}}
	return &catalogQuery{cols: cols, run: func(s *session, params []any) (Result, *pgError) {
		t, perr := s.findRelation(rel)
		if perr != nil {
			return nil, perr
		}
		rows, perr := s.queryRows(context.Background(),
			"SELECT COUNT(*) FROM "+quoteMachIdent(t.schema)+"."+quoteMachIdent(t.name))
		if perr != nil || len(rows) == 0 || len(rows[0]) == 0 {
			// Without the count, e.g. for lack of privileges, the data view
			// shows no total.
			return newStaticResult(cols), nil
		}
		n, _ := catalogInt(rows[0][0])
		return newStaticResult(cols, []any{float32(n)}), nil
	}}
}

// quoteMachIdent quotes an identifier for Machbase SQL when needed.
func quoteMachIdent(name string) string {
	for i, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '_' || i > 0 && r >= '0' && r <= '9') {
			return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
		}
	}
	return name
}

// beekeeperIndexes answers listTableIndexes: one row per key column of the
// indexes of a table.
func beekeeperIndexes(toks []token) *catalogQuery {
	schema, ok1 := filterAfter(toks, "c . nspname =", matchEqual)
	table, ok2 := filterAfter(toks, "t . relname =", matchEqual)
	if !ok1 || !ok2 || !schema.set || !table.set {
		return nil
	}
	names := selectListNames(toks)
	types := map[string]uint32{"indexname": oidName, "index_order": oidInt4, "id": oidOID, "indisunique": oidBool,
		"indisprimary": oidBool, "indnullsnotdistinct": oidBool, "index_column": oidText, "ascending": oidBool}
	return namedQuery(names, types, func(s *session, params []any) ([]metaRow, *pgError) {
		tables, perr := s.tablesMatching(params, schema, table)
		if perr != nil || len(tables) == 0 {
			return nil, perr
		}
		cols, perr := s.columnsOf(tables)
		if perr != nil {
			return nil, perr
		}
		var ret []metaRow
		indexes, e := s.loadIndexes(tables)
		if e != nil {
			return nil, e
		}
		for _, ix := range indexes {
			for ti, t := range tables {
				if ix.tableID != t.id {
					continue
				}
				for k, colID := range ix.colIDs {
					var name any
					for _, c := range cols[ti] {
						if c.id == colID {
							name = pgColumnName(c.name)
						}
					}
					ret = append(ret, metaRow{
						"indexname": pgColumnName(ix.name), "index_order": int32(k + 1), "id": ix.oid(),
						"indisunique": ix.kind != "", "indisprimary": ix.kind == "p", "indnullsnotdistinct": false,
						"index_column": name, "ascending": true,
					})
				}
			}
		}
		return ret, nil
	})
}

// beekeeperPrimaryKeys answers getPrimaryKeys for a regclass literal.
func beekeeperPrimaryKeys(toks []token) *catalogQuery {
	i := findTokens(toks, "where i . indrelid =")
	if i < 0 || i+7 > len(toks) || i+7 != len(toks) && !(i+10 <= len(toks) && joinTokens(toks[i+7:i+10]) == "order by a") ||
		toks[i].Kind != tokString || joinTokens(toks[i+1:i+7]) != ":: regclass and i . indisprimary" {
		return nil
	}
	rel := toks[i].Value
	names := []string{"column_name", "data_type", "position"}
	types := map[string]uint32{"column_name": oidName, "position": oidInt2}
	return namedQuery(names, types, func(s *session, params []any) ([]metaRow, *pgError) {
		t, perr := s.findRelation(rel)
		if perr != nil {
			return nil, perr
		}
		cols, perr := s.tableColumns(t)
		if perr != nil {
			return nil, perr
		}
		var ret []metaRow
		for _, c := range cols {
			if c.primaryKey() {
				ret = append(ret, metaRow{"column_name": pgColumnName(c.name), "data_type": formatPgType(c.pgType()), "position": int16(c.pos)})
			}
		}
		return ret, nil
	})
}

// beekeeperCreateScript answers getTableCreateScript with the Machbase DDL
// of a table and its secondary indexes.
func beekeeperCreateScript(toks []token) *catalogQuery {
	table, ok1 := filterAfter(toks, "where c . relname =", matchEqual)
	schema, ok2 := filterAfter(toks, "and n . nspname =", matchEqual)
	if !ok1 || !ok2 || !schema.set || !table.set {
		return nil
	}
	names := []string{"createtable"}
	return namedQuery(names, nil, func(s *session, params []any) ([]metaRow, *pgError) {
		tables, perr := s.tablesMatching(params, schema, table)
		if perr != nil || len(tables) == 0 {
			return nil, perr
		}
		ddl, perr := s.machbaseDDL(tables[0])
		if perr != nil {
			return nil, perr
		}
		return []metaRow{{"createtable": ddl}}, nil
	})
}

// machbaseDDL returns the Machbase CREATE TABLE and CREATE INDEX statements
// of t.
func (s *session) machbaseDDL(t tableInfo) (string, *pgError) {
	cols, perr := s.tableColumns(t)
	if perr != nil {
		return "", perr
	}
	kind := ""
	switch t.typ {
	case 0:
		kind = "LOG "
	case 3:
		kind = "VOLATILE "
	case 4:
		kind = "LOOKUP "
	case 6:
		kind = "TAG "
	}
	name := quoteIdent(t.schema) + "." + quoteIdent(pgColumnName(t.name))
	var sb strings.Builder
	sb.WriteString("CREATE " + kind + "TABLE " + name + " (\n")
	for i, c := range cols {
		if i > 0 {
			sb.WriteString(",\n")
		}
		sb.WriteString("  " + quoteIdent(pgColumnName(c.name)) + " " + machTypeName(c))
		switch {
		case c.attrs.PrimaryKey:
			sb.WriteString(" PRIMARY KEY")
		case c.flag&colFlagNotNull != 0:
			sb.WriteString(" NOT NULL")
		}
		if c.attrs.AutoIncrement {
			sb.WriteString(" AUTO_INCREMENT")
		}
		switch {
		case c.flag&colFlagBasetime != 0:
			sb.WriteString(" BASETIME")
		case c.flag&colFlagSummarized != 0:
			sb.WriteString(" SUMMARIZED")
		}
	}
	sb.WriteString("\n);\n")
	vc := &vcatRun{s: s}
	idx, perr := vc.indexes()
	if perr != nil {
		return "", perr
	}
	for _, ix := range idx {
		if ix.tableID != t.id || ix.kind == "p" {
			continue
		}
		def, perr := vc.definition("pg_get_indexdef", ix.id, 0)
		if perr != nil {
			return "", perr
		}
		if def, ok := def.(string); ok && def != "" {
			sb.WriteString(def + ";\n")
		}
	}
	return sb.String(), nil
}

// machTypeName returns the Machbase type of a column in DDL form.
func machTypeName(c columnInfo) string {
	switch c.typ {
	case api.ColumnTypeVarchar, api.ColumnTypeChar, api.ColumnTypeBinary:
		name := "VARCHAR"
		switch c.typ {
		case api.ColumnTypeChar:
			name = "CHAR"
		case api.ColumnTypeBinary:
			name = "BINARY"
		}
		return name + "(" + strconv.FormatInt(c.length, 10) + ")"
	}
	return strings.ToUpper(c.typ.String())
}
