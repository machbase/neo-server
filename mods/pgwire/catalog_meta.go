package pgwire

import (
	"context"
	"regexp"
	"strconv"
	"strings"

	"github.com/machbase/neo-client/v2/api"
)

// This file answers the metadata queries of pgJDBC DatabaseMetaData and the
// psql meta-commands (\d, \dt, \dn, \l, \du) from Machbase metadata
// (§13.5.4, option A). Every query is recognized by a fingerprint of its
// normalized text. The output columns follow the select list of the query, and
// each column is filled by its name, so that minor differences between client
// versions keep working. Unknown columns are NULL.

// M$SYS_COLUMNS.FLAG bits.
const (
	colFlagPrimaryKey = 0x00400000
	colFlagNotNull    = 0x00800000
	colFlagBasetime   = 0x01000000
	colFlagSummarized = 0x02000000
	colFlagTagName    = 0x08000000
)

// columnInfo is a user column of a Machbase table.
type columnInfo struct {
	attrs     api.ColumnAttributes
	name      string
	id        int64 // M$SYS_COLUMNS.ID, referenced by M$SYS_INDEX_COLUMNS.COL_ID
	typ       api.ColumnType
	length    int64
	precision int64
	scale     int64
	flag      int64
	pos       int // 1-based position among the visible columns
}

func (c columnInfo) pgType() pgType {
	return machColumnType(c.typ, c.length, c.precision, c.scale)
}

func (c columnInfo) notNull() bool { return c.attrs.NotNull }

// PostgreSQL BY DEFAULT identity accepts explicit values.
func (c columnInfo) identity() string {
	if c.attrs.AutoIncrement {
		return "d"
	}
	return ""
}

// primaryKey reports whether the column is the PRIMARY KEY of a table. The
// tag name of a tag table is not: many rows share one tag name.
func (c columnInfo) primaryKey() bool {
	return c.attrs.PrimaryKey && c.flag&colFlagTagName == 0
}

// remark describes the Machbase role of a tag table column.
func (c columnInfo) remark() any {
	switch {
	case c.flag&colFlagTagName != 0:
		return "tag name"
	case c.flag&colFlagBasetime != 0:
		return "basetime"
	case c.flag&colFlagSummarized != 0:
		return "summarized"
	}
	return nil
}

// columnRows shares the projection and catalog scope between the single-table
// and bulk paths. The bulk path prefixes each row with its owning table ID.
func (s *session) columnRows(t tableInfo, bulk bool) ([][]any, *pgError) {
	fields := "NAME, TYPE, LENGTH, PRECISION, SCALE, FLAG, ID"
	order := " ORDER BY ID"
	filter := " WHERE TABLE_ID = " + strconv.FormatInt(t.id, 10)
	if bulk {
		fields = "TABLE_ID, " + fields
		filter = ""
		order = " ORDER BY TABLE_ID, ID"
	}
	if t.databaseID > 0 {
		if bulk {
			filter = " WHERE "
		} else {
			filter += " AND "
		}
		filter += "DATABASE_ID = " + strconv.FormatInt(t.databaseID, 10)
	}
	query := func(extra string) ([][]any, *pgError) {
		return s.queryRows(context.Background(), "SELECT "+fields+extra+" FROM M$SYS_COLUMNS"+filter+order)
	}
	if _, explicit := s.catalogCapabilities(); explicit {
		rows, err := query(", IS_PRIMARY_KEY, IS_NOT_NULL, IS_AUTO_INCREMENT")
		if err == nil || err.Code != codeUndefinedColumn {
			return rows, err
		}
	}
	return query("")
}

func (s *session) tableColumns(t tableInfo) ([]columnInfo, *pgError) {
	rows, perr := s.columnRows(t, false)
	if perr != nil {
		return nil, perr
	}
	return parseColumns(t, rows), nil
}

// parseColumns converts M$SYS_COLUMNS rows (NAME, TYPE, LENGTH, PRECISION,
// SCALE, FLAG, ID) of one table, ordered by ID, to the visible columns.
func parseColumns(t tableInfo, rows [][]any) []columnInfo {
	var ret []columnInfo
	for _, r := range rows {
		if len(r) < 6 || r[0] == nil {
			continue
		}
		name := valueString(r[0], nil)
		if strings.HasPrefix(name, "_") {
			continue
		}
		c := columnInfo{name: name, pos: len(ret) + 1}
		typ, _ := catalogInt(r[1])
		c.typ = api.ColumnType(typ)
		c.length, _ = catalogInt(r[2])
		c.precision, _ = catalogInt(r[3])
		c.scale, _ = catalogInt(r[4])
		c.flag, _ = catalogInt(r[5])
		c.attrs = api.ColumnFlag(c.flag).Attributes()
		if len(r) >= 10 {
			pk, pok := catalogInt(r[7])
			nn, nok := catalogInt(r[8])
			ai, aok := catalogInt(r[9])
			if pok && nok && aok {
				c.attrs = api.ColumnAttributes{PrimaryKey: pk == 1, NotNull: nn == 1, AutoIncrement: ai == 1}
			}
		}
		// A logical primary key on a TAG table names a sensor.
		if t.typ == 6 && c.attrs.PrimaryKey {
			c.flag |= colFlagTagName
		}
		c.id = -1
		if len(r) > 6 {
			if id, ok := catalogInt(r[6]); ok {
				c.id = id
			}
		}
		ret = append(ret, c)
	}
	return ret
}

// tableRemark describes the Machbase table type.
func tableRemark(t tableInfo) any {
	switch t.typ {
	case 0:
		return "Machbase log table"
	case 1:
		return "Machbase fixed table"
	case 3:
		return "Machbase volatile table"
	case 4:
		return "Machbase lookup table"
	case 6:
		return "Machbase tag table"
	case 8:
		return "Machbase transaction table"
	}
	return nil
}

// typeLen returns pg_type.typlen of t.
func typeLen(t pgType) int16 {
	if t.Size > 0 {
		return t.Size
	}
	return -1
}

// pgTypeNames lists the types that Machbase columns map to, for the type
// lookups of the drivers.
var pgTypeNames = []struct {
	name string
	oid  uint32
}{
	{"bool", oidBool}, {"bytea", oidBytea}, {"int8", oidInt8}, {"int2", oidInt2},
	{"int4", oidInt4}, {"text", oidText}, {"oid", oidOID}, {"json", oidJSON},
	{"float4", oidFloat4}, {"float8", oidFloat8}, {"inet", oidInet},
	{"varchar", oidVarchar}, {"timestamp", oidTimestamp}, {"timestamptz", oidTimestamptz}, {"numeric", oidNumeric},
	{"_int2", oidInt2Array}, {"_int4", oidInt4Array}, {"_int8", oidInt8Array},
	{"_float4", oidFloat4Array}, {"_float8", oidFloat8Array}, {"_numeric", oidNumericArr},
}

// pgSettings are the pg_settings values that clients look up.
var pgSettings = map[string]string{
	"max_index_keys":                "32",
	"max_identifier_length":         "63",
	"server_version":                PgServerVersion,
	"server_version_num":            PgServerVersionNum,
	"server_encoding":               "UTF8",
	"client_encoding":               "UTF8",
	"standard_conforming_strings":   "on",
	"integer_datetimes":             "on",
	"block_size":                    "8192",
	"default_transaction_read_only": "off",
}

// matchMode is how a name filter compares.
type matchMode int

const (
	matchEqual matchMode = iota
	matchLike
	matchRegex
)

// nameFilter is a filter on a name in a metadata query: a $n parameter or a
// string literal compared with "=", LIKE, or the regular expression operator.
type nameFilter struct {
	set   bool
	param int // zero-based parameter index, -1 for a literal
	lit   string
	mode  matchMode
}

func (f nameFilter) value(s *session, params []any) (string, bool) {
	if f.param < 0 {
		return f.lit, true
	}
	if f.param >= len(params) || params[f.param] == nil {
		return "", false
	}
	return valueString(params[f.param], s.params.loc), true
}

func (f nameFilter) match(s *session, params []any, name string) bool {
	if !f.set {
		return true
	}
	v, ok := f.value(s, params)
	if !ok {
		return false
	}
	switch f.mode {
	case matchLike:
		return likeMatch(v, name)
	case matchRegex:
		re, err := regexp.Compile(v)
		return err == nil && re.MatchString(name)
	}
	return v == name
}

// findTokens returns the index after the first occurrence of the space
// separated token values of key, or -1.
func findTokens(toks []token, key string) int {
	f := strings.Fields(key)
next:
	for i := 0; i+len(f) <= len(toks); i++ {
		for j, w := range f {
			if toks[i+j].Value != w {
				continue next
			}
		}
		return i + len(f)
	}
	return -1
}

// filterAfter returns the filter whose argument follows key. ok is false
// when key is present but its argument is neither a parameter nor a string.
func filterAfter(toks []token, key string, mode matchMode) (f nameFilter, ok bool) {
	i := findTokens(toks, key)
	if i < 0 {
		return nameFilter{}, true
	}
	if i < len(toks) && toks[i].Kind == tokString {
		return nameFilter{set: true, param: -1, lit: toks[i].Value, mode: mode}, true
	}
	if i+1 < len(toks) && toks[i].Kind == tokPunct && toks[i].Value == "$" && toks[i+1].Kind == tokNumber {
		if n, err := strconv.Atoi(toks[i+1].Value); err == nil && n >= 1 {
			return nameFilter{set: true, param: n - 1, mode: mode}, true
		}
	}
	return nameFilter{}, false
}

// stringList returns the string literals of the list that follows key, e.g.
// "c . relkind in (" ... ")".
func stringList(toks []token, key string) (map[string]bool, bool) {
	i := findTokens(toks, key)
	if i < 0 {
		return nil, false
	}
	ret := map[string]bool{}
	for ; i < len(toks); i++ {
		switch {
		case toks[i].Kind == tokString:
			ret[toks[i].Value] = true
		case toks[i].Kind == tokPunct && toks[i].Value == ",":
		default:
			return ret, toks[i].Value == ")"
		}
	}
	return nil, false
}

// likeMatch reports whether s matches the SQL LIKE pattern with the default
// escape character '\'.
func likeMatch(pattern, s string) bool {
	var sb strings.Builder
	sb.WriteString("(?s)^")
	escaped := false
	for _, r := range pattern {
		switch {
		case escaped:
			sb.WriteString(regexp.QuoteMeta(string(r)))
			escaped = false
		case r == '\\':
			escaped = true
		case r == '%':
			sb.WriteString(".*")
		case r == '_':
			sb.WriteString(".")
		default:
			sb.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	sb.WriteString("$")
	re, err := regexp.Compile(sb.String())
	return err == nil && re.MatchString(s)
}

// metaRow is one result row keyed by the lower-case output column name.
type metaRow map[string]any

// namedQuery answers a query with the columns of its select list. The type of
// a column is taken from types by its lower-case name (text by default), and
// the values of each row are looked up by the same name.
func namedQuery(names []string, types map[string]uint32, rows func(s *session, params []any) ([]metaRow, *pgError)) *catalogQuery {
	cols := make([]Column, len(names))
	for i, n := range names {
		oid, ok := types[strings.ToLower(n)]
		if !ok {
			oid = oidText
		}
		cols[i] = Column{Name: n, OID: oid}
	}
	return &catalogQuery{
		cols: cols,
		run: func(s *session, params []any) (Result, *pgError) {
			mrows, perr := rows(s, params)
			if perr != nil {
				return nil, perr
			}
			out := make([][]any, len(mrows))
			for i, m := range mrows {
				row := make([]any, len(cols))
				for j, n := range names {
					row[j] = m[strings.ToLower(n)]
				}
				out[i] = row
			}
			return newStaticResult(cols, out...), nil
		},
	}
}

// tablesMatching returns the tables of all schemas that pass the schema and
// table name filters.
func (s *session) tablesMatching(params []any, schema, table nameFilter) ([]tableInfo, *pgError) {
	tables, perr := s.allTables()
	if perr != nil {
		return nil, perr
	}
	var ret []tableInfo
	for _, t := range tables {
		if s.matchSchema(schema, params, t.schema) && table.match(s, params, pgColumnName(t.name)) {
			ret = append(ret, t)
		}
	}
	return ret, nil
}

// tableByOid finds a table by the oid literal of a psql query.
func (s *session) tableByOid(f nameFilter, params []any) (*tableInfo, *pgError) {
	v, ok := f.value(s, params)
	if !ok {
		return nil, nil
	}
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return nil, nil
	}
	tables, perr := s.allTables()
	if perr != nil {
		return nil, perr
	}
	for _, t := range tables {
		if t.id == id {
			return &t, nil
		}
	}
	return nil, nil
}

// matchMetadata recognizes the metadata queries of pgJDBC and psql. q is the
// normalized query text (joinTokens).
func matchMetadata(toks []token, q string) *catalogQuery {
	if cq := matchAsyncpgJit(q); cq != nil {
		return cq
	}
	if cq := matchAsyncpgMogrify(toks); cq != nil {
		return cq
	}
	switch {
	case strings.HasPrefix(q, "select datname as TABLE_CAT from pg_catalog . pg_database "):
		// pgJDBC getCatalogs()
		return namedQuery(selectListNames(toks), nil, func(s *session, params []any) ([]metaRow, *pgError) {
			return []metaRow{{"table_cat": s.database}}, nil
		})
	case strings.HasPrefix(q, "select nspname as TABLE_SCHEM , current_database ( ) as TABLE_CATALOG from pg_catalog . pg_namespace "):
		// pgJDBC getSchemas()
		schema, ok := filterAfter(toks, "and nspname like", matchLike)
		if !ok {
			return nil
		}
		return namedQuery(selectListNames(toks), nil, func(s *session, params []any) ([]metaRow, *pgError) {
			snap, perr := s.snapshot()
			if perr != nil {
				return nil, perr
			}
			var rows []metaRow
			for _, sc := range snap.allSchemas(s.currentSchema()) {
				if s.matchSchema(schema, params, sc.name) {
					rows = append(rows, metaRow{"table_schem": sc.name, "table_catalog": s.database})
				}
			}
			return rows, nil
		})
	case strings.HasPrefix(q, "select current_database ( ) as TABLE_CAT , n . nspname as TABLE_SCHEM , c . relname as TABLE_NAME ,") &&
		strings.Contains(q, " from pg_catalog . pg_namespace n , pg_catalog . pg_class c "):
		return jdbcTables(toks, q)
	case strings.HasPrefix(q, "select * from ( select current_database ( ) as current_database , n . nspname , c . relname , a . attname , a . atttypid ,"):
		return jdbcColumns(toks)
	case strings.HasPrefix(q, "select tmp . table_cat as TABLE_CAT , tmp . table_schem as TABLE_SCHEM ,") && strings.Contains(q, "join pg_catalog . pg_index i on") && strings.Contains(q, "tmp . ordinal_position as ORDINAL_POSITION"):
		return jdbcIndexInfo(toks, q)
	case strings.HasPrefix(q, "select result . table_cat as TABLE_CAT , result . table_schem as TABLE_SCHEM , result . table_name as TABLE_NAME , result . column_name as COLUMN_NAME , result . key_seq as KEY_SEQ , result . pk_name as PK_NAME ") &&
		(strings.Contains(q, " i . indisprimary ") || strings.Contains(q, " where con . contype = p ")):
		// pgJDBC getPrimaryKeys()
		return primaryKeyQuery(toks, map[string]uint32{"key_seq": oidInt2})
	case strings.HasPrefix(q, "select a . attname , a . atttypid , atttypmod from pg_catalog . pg_class ct join pg_catalog . pg_attribute a ") &&
		strings.Contains(q, " i . indisprimary "):
		// pgJDBC getBestRowIdentifier()
		return primaryKeyQuery(toks, map[string]uint32{"atttypid": oidOID, "atttypmod": oidInt4})
	case strings.HasPrefix(q, "select setting from pg_catalog . pg_settings where name = "):
		name, ok := filterAfter(toks, "where name =", matchEqual)
		if !ok || !name.set {
			return nil
		}
		return namedQuery(selectListNames(toks), nil, func(s *session, params []any) ([]metaRow, *pgError) {
			v, _ := name.value(s, params)
			if setting, ok := pgSettings[v]; ok {
				return []metaRow{{"setting": setting}}, nil
			}
			return nil, nil
		})
	case strings.HasPrefix(q, "select t . typname , t . oid from pg_catalog . pg_type t join pg_catalog . pg_namespace n on ( t . typnamespace = n . oid ) "):
		// pgJDBC getTypeInfo()
		return namedQuery(selectListNames(toks), map[string]uint32{"typname": oidName, "oid": oidOID}, func(s *session, params []any) ([]metaRow, *pgError) {
			rows := make([]metaRow, len(pgTypeNames))
			for i, t := range pgTypeNames {
				rows[i] = metaRow{"typname": t.name, "oid": t.oid}
			}
			return rows, nil
		})
	case strings.Contains(q, " from pg_catalog . pg_class c left join pg_catalog . pg_namespace n on n . oid = c . relnamespace "):
		return psqlRelations(toks, q)
	case strings.Contains(q, " left join pg_catalog . pg_class tc on ( c . reltoastrelid = tc . oid ) ") &&
		strings.Contains(q, " where c . oid = ") && strings.HasPrefix(q, "select c . relchecks , c . relkind ,"):
		return psqlTableInfo(toks)
	case strings.Contains(q, " from pg_catalog . pg_attribute a where a . attrelid = ") && strings.Contains(q, " a . attnum > 0 "):
		return psqlColumns(toks)
	case strings.HasPrefix(q, "select n . nspname as Name ,") && strings.Contains(q, " from pg_catalog . pg_namespace n "):
		// psql \dn
		schema, ok := filterAfter(toks, "n . nspname operator ( pg_catalog . ~ )", matchRegex)
		if !ok {
			return nil
		}
		return namedQuery(selectListNames(toks), nil, func(s *session, params []any) ([]metaRow, *pgError) {
			snap, perr := s.snapshot()
			if perr != nil {
				return nil, perr
			}
			var rows []metaRow
			for _, sc := range snap.userSchemas(s.currentSchema()) {
				if s.matchSchema(schema, params, sc.name) {
					rows = append(rows, metaRow{"name": sc.name, "owner": sc.name})
				}
			}
			return rows, nil
		})
	case strings.HasPrefix(q, "select d . datname as Name ,") && strings.Contains(q, " from pg_catalog . pg_database d "):
		// psql \l
		return namedQuery(selectListNames(toks), nil, func(s *session, params []any) ([]metaRow, *pgError) {
			return []metaRow{{"name": s.database, "owner": "sys", "encoding": "UTF8", "collate": "C", "ctype": "C",
				"locale provider": "libc"}}, nil
		})
	case strings.HasPrefix(q, "select r . rolname ,") && strings.Contains(q, " from pg_catalog . pg_roles r "):
		return psqlRoles(toks)
	}
	return nil
}

// jdbcTables answers pgJDBC getTables().
func jdbcTables(toks []token, q string) *catalogQuery {
	schema, ok1 := filterAfter(toks, "and n . nspname like", matchLike)
	table, ok2 := filterAfter(toks, "and c . relname like", matchLike)
	if !ok1 || !ok2 {
		return nil
	}
	// A table type filter is "AND (false OR (<type condition>) ...)"; the
	// condition of TABLE is "c.relkind = 'r' AND n.nspname !~ '^pg_' ...".
	wantTables := !strings.Contains(q, " and ( false ") ||
		strings.Contains(q, " ( c . relkind = r and n . nspname ! ~ ^pg_ ")
	return namedQuery(selectListNames(toks), nil, func(s *session, params []any) ([]metaRow, *pgError) {
		if !wantTables {
			return nil, nil
		}
		tables, perr := s.tablesMatching(params, schema, table)
		if perr != nil {
			return nil, perr
		}
		rows := make([]metaRow, len(tables))
		for i, t := range tables {
			rows[i] = metaRow{
				"table_cat": s.database, "table_schem": t.schema, "table_name": pgColumnName(t.name),
				"table_type": "TABLE", "remarks": tableRemark(t),
				"type_cat": "", "type_schem": "", "type_name": "", "self_referencing_col_name": "", "ref_generation": "",
			}
		}
		return rows, nil
	})
}

// jdbcColumns answers pgJDBC getColumns(). The driver post-processes the
// rows by column name.
func jdbcColumns(toks []token) *catalogQuery {
	schema, ok1 := filterAfter(toks, "and n . nspname like", matchLike)
	table, ok2 := filterAfter(toks, "and c . relname like", matchLike)
	column, ok3 := filterAfter(toks, "and attname like", matchLike)
	if !ok1 || !ok2 || !ok3 {
		return nil
	}
	// The outer query is "SELECT * FROM (<columns query>) c ...".
	names := selectListNames(toks[4:])
	types := map[string]uint32{
		"nspname": oidName, "relname": oidName, "attname": oidName, "atttypid": oidOID,
		"attnotnull": oidBool, "atttypmod": oidInt4, "attlen": oidInt2, "typtypmod": oidInt4,
		"attnum": oidInt8, "typbasetype": oidOID,
	}
	return namedQuery(names, types, func(s *session, params []any) ([]metaRow, *pgError) {
		tables, perr := s.tablesMatching(params, schema, table)
		if perr != nil {
			return nil, perr
		}
		var rows []metaRow
		for _, t := range tables {
			cols, perr := s.tableColumns(t)
			if perr != nil {
				return nil, perr
			}
			for _, c := range cols {
				name := pgColumnName(c.name)
				if !column.match(s, params, name) {
					continue
				}
				pt := c.pgType()
				var identity any
				if c.attrs.AutoIncrement {
					identity = c.identity()
				}
				rows = append(rows, metaRow{
					"current_database": s.database, "nspname": t.schema, "relname": pgColumnName(t.name),
					"attname": name, "atttypid": pt.OID, "attnotnull": c.notNull(), "atttypmod": pt.TypeMod,
					"attlen": typeLen(pt), "typtypmod": int32(-1), "attnum": int64(c.pos),
					"attidentity": identity, "description": c.remark(), "typbasetype": uint32(0), "typtype": "b",
				})
			}
		}
		return rows, nil
	})
}

// primaryKeyQuery reports row identifiers to pgJDBC, excluding TAG names.
func primaryKeyQuery(toks []token, types map[string]uint32) *catalogQuery {
	schema, ok1 := filterAfter(toks, "and n . nspname =", matchEqual)
	table, ok2 := filterAfter(toks, "and ct . relname =", matchEqual)
	if !ok1 || !ok2 {
		return nil
	}
	return namedQuery(selectListNames(toks), types, func(s *session, params []any) ([]metaRow, *pgError) {
		tables, perr := s.tablesMatching(params, schema, table)
		if perr != nil {
			return nil, perr
		}
		// A composite key can use a different order from the table definition.
		keys := map[int64]indexInfo{}
		if _, explicit := s.catalogCapabilities(); explicit {
			indexes, e := s.loadIndexes(tables)
			if e != nil {
				return nil, e
			}
			for _, ix := range indexes {
				if ix.kind == "p" {
					keys[ix.tableID] = ix
				}
			}
		}
		var rows []metaRow
		for _, t := range tables {
			cols, perr := s.tableColumns(t)
			if perr != nil {
				return nil, perr
			}
			tname := pgColumnName(t.name)
			pkName := tname + "_pkey"
			if key, ok := keys[t.id]; ok {
				pkName = pgColumnName(key.name)
				byID := make(map[int64]columnInfo, len(cols))
				for _, c := range cols {
					byID[c.id] = c
				}
				cols = nil
				for _, id := range key.colIDs {
					col, ok := byID[id]
					if !ok || !col.primaryKey() {
						cols = nil
						break
					}
					cols = append(cols, col)
				}
			}
			seq := int16(0)
			for _, c := range cols {
				if !c.primaryKey() {
					continue
				}
				seq++
				pt := c.pgType()
				rows = append(rows, metaRow{
					"table_cat": s.database, "table_schem": t.schema, "table_name": tname,
					"column_name": pgColumnName(c.name), "key_seq": seq, "pk_name": pkName,
					"attname": pgColumnName(c.name), "atttypid": pt.OID, "atttypmod": pt.TypeMod,
				})
			}
		}
		return rows, nil
	})
}

// psqlRelations answers the relation lists of psql: \d, \dt (with an
// optional pattern) and the first step of "\d name".
func psqlRelations(toks []token, q string) *catalogQuery {
	schema, ok1 := filterAfter(toks, "n . nspname operator ( pg_catalog . ~ )", matchRegex)
	table, ok2 := filterAfter(toks, "c . relname operator ( pg_catalog . ~ )", matchRegex)
	if !ok1 || !ok2 {
		return nil
	}
	wantTables := true
	if kinds, ok := stringList(toks, "c . relkind in ("); ok {
		wantTables = kinds["r"]
	} else if !strings.HasPrefix(q, "select c . oid , n . nspname , c . relname from ") {
		return nil
	}
	types := map[string]uint32{"oid": oidOID, "nspname": oidName, "relname": oidName, "schema": oidName, "name": oidName}
	return namedQuery(selectListNames(toks), types, func(s *session, params []any) ([]metaRow, *pgError) {
		if !wantTables {
			return nil, nil
		}
		// Without a schema pattern psql lists the tables visible through
		// search_path, i.e. the tables of the current schema.
		var tables []tableInfo
		var perr *pgError
		if schema.set {
			tables, perr = s.tablesMatching(params, schema, table)
		} else {
			tables, perr = s.listTables()
		}
		if perr != nil {
			return nil, perr
		}
		var rows []metaRow
		for _, t := range tables {
			name := pgColumnName(t.name)
			if !table.match(s, params, name) {
				continue
			}
			rows = append(rows, metaRow{
				"oid": uint32(t.id), "nspname": t.schema, "relname": name,
				"schema": t.schema, "name": name, "type": "table", "owner": t.schema,
				"persistence": "permanent", "access method": "heap", "description": tableRemark(t),
			})
		}
		return rows, nil
	})
}

// psqlTableInfo answers the second step of "\d name": the pg_class row of
// the table.
func psqlTableInfo(toks []token) *catalogQuery {
	oid, ok := filterAfter(toks, "where c . oid =", matchEqual)
	if !ok || !oid.set {
		return nil
	}
	types := map[string]uint32{
		"relchecks": oidInt2, "relhasindex": oidBool, "relhasrules": oidBool, "relhastriggers": oidBool,
		"relrowsecurity": oidBool, "relforcerowsecurity": oidBool, "relhasoids": oidBool,
		"relispartition": oidBool, "reltablespace": oidOID,
	}
	return namedQuery(selectListNames(toks), types, func(s *session, params []any) ([]metaRow, *pgError) {
		t, perr := s.tableByOid(oid, params)
		if perr != nil || t == nil {
			return nil, perr
		}
		indexes, e := s.loadIndexes([]tableInfo{*t})
		if e != nil {
			return nil, e
		}
		hasIndex := len(indexes) > 0
		return []metaRow{{
			"relchecks": int16(0), "relkind": "r", "relhasindex": hasIndex, "relhasrules": false,
			"relhastriggers": false, "relrowsecurity": false, "relforcerowsecurity": false,
			"relhasoids": false, "relispartition": false, "reltablespace": uint32(0),
			"reloftype": "", "relpersistence": "p", "relreplident": "d", "amname": "heap",
		}}, nil
	})
}

// psqlColumns answers the column list of "\d name".
func psqlColumns(toks []token) *catalogQuery {
	oid, ok := filterAfter(toks, "where a . attrelid =", matchEqual)
	if !ok || !oid.set {
		return nil
	}
	types := map[string]uint32{"attname": oidName, "attnotnull": oidBool, "attstattarget": oidInt4}
	return namedQuery(selectListNames(toks), types, func(s *session, params []any) ([]metaRow, *pgError) {
		t, perr := s.tableByOid(oid, params)
		if perr != nil || t == nil {
			return nil, perr
		}
		cols, perr := s.tableColumns(*t)
		if perr != nil {
			return nil, perr
		}
		rows := make([]metaRow, len(cols))
		for i, c := range cols {
			rows[i] = metaRow{
				"attname": pgColumnName(c.name), "format_type": formatPgType(c.pgType()),
				"attnotnull": c.notNull(), "attidentity": c.identity(), "attgenerated": "",
				"attstorage": "p", "col_description": c.remark(),
			}
		}
		return rows, nil
	})
}

// psqlRoles answers psql \du with the Machbase users.
func psqlRoles(toks []token) *catalogQuery {
	role, ok := filterAfter(toks, "r . rolname operator ( pg_catalog . ~ )", matchRegex)
	if !ok {
		return nil
	}
	types := map[string]uint32{
		"rolname": oidName, "rolsuper": oidBool, "rolinherit": oidBool, "rolcreaterole": oidBool,
		"rolcreatedb": oidBool, "rolcanlogin": oidBool, "rolconnlimit": oidInt4,
		"rolreplication": oidBool, "rolbypassrls": oidBool,
	}
	return namedQuery(selectListNames(toks), types, func(s *session, params []any) ([]metaRow, *pgError) {
		users, perr := s.queryRows(context.Background(), "SELECT NAME FROM M$SYS_USERS ORDER BY NAME")
		if perr != nil {
			return nil, perr
		}
		var rows []metaRow
		for _, u := range users {
			if len(u) == 0 || u[0] == nil {
				continue
			}
			name := strings.ToLower(valueString(u[0], nil))
			if !role.match(s, params, name) {
				continue
			}
			rows = append(rows, metaRow{
				"rolname": name, "rolsuper": name == "sys", "rolinherit": true, "rolcreaterole": false,
				"rolcreatedb": false, "rolcanlogin": true, "rolconnlimit": int32(-1), "memberof": "{}",
				"rolreplication": false, "rolbypassrls": false,
			})
		}
		return rows, nil
	})
}

// pgJDBC 42.7 getIndexInfo, with optional schema and uniqueness filters.
func jdbcIndexInfo(toks []token, q string) *catalogQuery {
	schema, ok1 := filterAfter(toks, "and n . nspname =", matchEqual)
	table, ok2 := filterAfter(toks, "and ct . relname =", matchEqual)
	if !ok1 || !ok2 || !table.set {
		return nil
	}
	unique := strings.Contains(q, "and i . indisunique")
	types := map[string]uint32{"non_unique": oidBool, "ordinal_position": oidInt2, "type": oidInt2, "cardinality": oidInt8, "pages": oidInt8}
	return namedQuery(selectListNames(toks), types, func(s *session, params []any) ([]metaRow, *pgError) {
		tables, e := s.tablesMatching(params, schema, table)
		if e != nil || len(tables) == 0 {
			return nil, e
		}
		indexes, e := s.loadIndexes(tables)
		if e != nil {
			return nil, e
		}
		var rows []metaRow
		for _, t := range tables {
			cols, e := s.tableColumns(t)
			if e != nil {
				return nil, e
			}
			for _, ix := range indexes {
				if ix.tableID != t.id || unique && ix.kind == "" {
					continue
				}
				for i, id := range ix.colIDs {
					for _, col := range cols {
						if col.id == id {
							rows = append(rows, metaRow{"table_cat": s.database, "table_schem": t.schema, "table_name": pgColumnName(t.name), "non_unique": ix.kind == "", "index_name": pgColumnName(ix.name), "type": int16(3), "ordinal_position": int16(i + 1), "column_name": pgColumnName(col.name)})
							break
						}
					}
				}
			}
		}
		return rows, nil
	})
}
