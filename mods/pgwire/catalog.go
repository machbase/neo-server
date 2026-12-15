package pgwire

import (
	"context"
	"strconv"
	"strings"

	"github.com/machbase/neo-client/v2/api"
)

// catalogQuery is a PostgreSQL catalog query that a driver or toolkit sends
// on its own (§7.5.2). The listener answers it without Machbase SQL
// compatibility of pg_catalog: the exact query shapes below are answered
// with Machbase metadata, and unrecognized shapes must not fabricate user data.
type catalogQuery struct {
	cols []Column
	run  func(s *session, params []any) (Result, *pgError)
	// paramOIDs, when set, are the parameter types reported to the client
	// instead of the defaults of catalogParamOIDs.
	paramOIDs []uint32
	// fallback marks the empty answer of an unrecognized system catalog
	// query (systemCatalogQuery).
	fallback bool
}

// joinTokens joins the normalized token values with single spaces.
func joinTokens(toks []token) string {
	parts := make([]string, len(toks))
	for i, t := range toks {
		parts[i] = t.Value
	}
	return strings.Join(parts, " ")
}

// matchCatalog recognizes the supported catalog queries.
func matchCatalog(toks []token) *catalogQuery {
	toks = trimSemicolon(toks)
	if inner, ok := unwrapParens(toks); ok {
		// "(SELECT ...)", e.g. the default privileges query of pgAdmin.
		return matchCatalog(inner)
	}
	if len(toks) >= 4 && toks[0].Kind == tokWord && toks[0].Value == "with" {
		q := joinTokens(toks)
		if cq := matchAsyncpgTypes(q); cq != nil {
			return cq
		}
		if cq := matchPgAdmin(toks, q); cq != nil {
			return cq
		}
		return systemCatalogQuery(toks)
	}
	if len(toks) < 4 || toks[0].Kind != tokWord || toks[0].Value != "select" {
		return nil
	}
	q := joinTokens(toks)
	switch {
	case strings.HasPrefix(q, "select typname as name , oid , typarray as array_oid ,") &&
		strings.Contains(q, " from pg_type "):
		// psycopg TypeInfo.fetch(), e.g. SQLAlchemy looks up "hstore".
		// No extension types exist, so the answer is always empty.
		return &catalogQuery{
			cols: []Column{
				{Name: "name", OID: oidName},
				{Name: "oid", OID: oidOID},
				{Name: "array_oid", OID: oidOID},
				{Name: "regtype", OID: oidText},
				{Name: "delimiter", OID: oidText},
			},
			run: func(s *session, params []any) (Result, *pgError) {
				return newStaticResult(nil), nil
			},
		}
	case strings.HasPrefix(q, "select pg_catalog . pg_class . relname from pg_catalog . pg_class "):
		// SQLAlchemy has_table(), get_table_names(), get_view_names() and
		// get_materialized_view_names().
		nameParam := -1
		const key = "pg_catalog . pg_class . relname = $ "
		if i := strings.Index(q, key); i >= 0 {
			rest := q[i+len(key):]
			if j := strings.IndexByte(rest, ' '); j >= 0 {
				rest = rest[:j]
			}
			n, err := strconv.Atoi(rest)
			if err != nil || n < 1 {
				return nil
			}
			nameParam = n - 1
		} else if strings.Contains(q, "relname =") {
			return nil
		}
		kinds, ok := relkindParams(q)
		if !ok {
			return nil
		}
		cols := []Column{{Name: "relname", OID: oidName}}
		return &catalogQuery{
			cols: cols,
			run: func(s *session, params []any) (Result, *pgError) {
				if !relkindHasTable(kinds, params, s) {
					return newStaticResult(cols), nil
				}
				filter := ""
				if nameParam >= 0 {
					if nameParam >= len(params) || params[nameParam] == nil {
						return newStaticResult(cols), nil
					}
					filter = valueString(params[nameParam], s.params.loc)
				}
				tables, perr := s.listTables()
				if perr != nil {
					return nil, perr
				}
				var rows [][]any
				for _, t := range tables {
					if nameParam >= 0 && !strings.EqualFold(t.name, filter) {
						continue
					}
					rows = append(rows, []any{pgColumnName(t.name)})
				}
				return newStaticResult(cols, rows...), nil
			},
		}
	case strings.HasPrefix(q, "select pg_catalog . pg_attribute . attname as name , pg_catalog . format_type ( pg_catalog . pg_attribute . atttypid , pg_catalog . pg_attribute . atttypmod ) as format_type ,") &&
		strings.Contains(q, " from pg_catalog . pg_class left outer join pg_catalog . pg_attribute "):
		// SQLAlchemy get_multi_columns(), used by MetaData.reflect() and
		// pandas.read_sql_table().
		return columnsQuery(q)
	case strings.HasPrefix(q, "select pg_catalog . pg_class . oid , pg_catalog . pg_class . relname from pg_catalog . pg_class "):
		// SQLAlchemy _get_table_oids(), the first step of the constraint,
		// index and comment reflection. The Machbase table id is the oid.
		return tableOidsQuery(q)
	case strings.HasPrefix(q, "select attr . conrelid , array_agg ( cast ( attr . attname as text ) order by attr . ord ) as cols , attr . conname ,"):
		// SQLAlchemy primary key and unique constraint reflection.
		return emptyCatalog("conrelid", "cols", "conname", "description", "indnkeyatts", "indnullsnotdistinct")
	case strings.HasPrefix(q, "select pg_catalog . pg_index . indrelid , pg_catalog . pg_class . relname , pg_catalog . pg_index . indisunique ,"):
		// SQLAlchemy index reflection.
		return emptyCatalog("indrelid", "relname", "indisunique", "has_constraint", "indoption", "reloptions", "amname",
			"filter_definition", "indnkeyatts", "indnullsnotdistinct", "elements", "elements_is_expr", "elements_opclass", "elements_opdefault")
	case strings.HasPrefix(q, "select pg_catalog . pg_class . relname , pg_catalog . pg_constraint . conname , case when ( pg_catalog . pg_constraint . oid is not null ) then pg_catalog . pg_get_constraintdef ("):
		// SQLAlchemy foreign key and check constraint reflection. Both are
		// LEFT OUTER JOINs from pg_class, so every table has one NULL row.
		if strings.Contains(q, " nsp_ref . nspname ,") {
			return perTableNulls(q, "relname", "conname", "anon_1", "nspname", "description")
		}
		return perTableNulls(q, "relname", "conname", "anon_1", "description")
	case strings.HasPrefix(q, "select pg_catalog . pg_class . relname , pg_catalog . pg_description . description from pg_catalog . pg_class left outer join pg_catalog . pg_description "):
		// SQLAlchemy table comment reflection.
		return perTableNulls(q, "relname", "description")
	case strings.HasPrefix(q, "select pg_catalog . pg_type . typname as name , pg_catalog . format_type ( pg_catalog . pg_type . typbasetype , pg_catalog . pg_type . typtypmod ) as attype ,"):
		// SQLAlchemy _load_domains(): Machbase has no domains.
		return emptyCatalog("name", "attype", "nullable", "default", "visible", "schema", "condefs", "connames", "collation")
	case strings.HasPrefix(q, "select pg_catalog . pg_type . typname as name , pg_catalog . pg_type_is_visible ( pg_catalog . pg_type . oid ) as visible ,"):
		// SQLAlchemy _load_enums(): Machbase has no enum types.
		return emptyCatalog("name", "visible", "schema", "labels")
	case len(toks) == 10 && strings.HasPrefix(q, "select 1 from pg_catalog . pg_cursors where name = ") &&
		toks[9].Kind == tokString:
		// psycopg checks whether a server cursor still exists.
		name := toks[9].Value
		cols := []Column{{Name: "?column?", OID: oidInt4}}
		return &catalogQuery{
			cols: cols,
			run: func(s *session, params []any) (Result, *pgError) {
				if p, ok := s.portals[name]; ok && p.cursor {
					return newStaticResult(cols, []any{int32(1)}), nil
				}
				return newStaticResult(cols), nil
			},
		}
	}
	if cq := matchPgAdmin(toks, q); cq != nil {
		return cq
	}
	if cq := matchBeekeeper(toks, q); cq != nil {
		return cq
	}
	if cq := matchDefinitionFunc(toks); cq != nil {
		return cq
	}
	if cq := matchMetadata(toks, q); cq != nil {
		return cq
	}
	if cq := matchInfoSchema(toks); cq != nil {
		return cq
	}
	if cq := matchVirtualCatalog(toks); cq != nil {
		return cq
	}
	return systemCatalogQuery(toks)
}

// pgSystemRelations are the unqualified PostgreSQL system catalogs and views
// that GUI tools query. PostgreSQL always resolves these names in pg_catalog
// first, so they are treated as catalog references.
var pgSystemRelations = map[string]bool{
	"pg_aggregate": true, "pg_am": true, "pg_attrdef": true, "pg_attribute": true,
	"pg_auth_members": true, "pg_authid": true, "pg_available_extensions": true,
	"pg_cast": true, "pg_class": true, "pg_collation": true, "pg_constraint": true,
	"pg_conversion": true, "pg_database": true, "pg_depend": true, "pg_description": true,
	"pg_enum": true, "pg_event_trigger": true, "pg_extension": true,
	"pg_foreign_data_wrapper": true, "pg_foreign_server": true, "pg_foreign_table": true,
	"pg_index": true, "pg_indexes": true, "pg_inherits": true, "pg_language": true,
	"pg_locks": true, "pg_matviews": true, "pg_namespace": true, "pg_opclass": true,
	"pg_operator": true, "pg_partitioned_table": true, "pg_policy": true, "pg_proc": true,
	"pg_publication": true, "pg_range": true, "pg_rewrite": true, "pg_roles": true,
	"pg_sequence": true, "pg_sequences": true, "pg_settings": true,
	"pg_shdescription": true, "pg_stat_activity": true, "pg_stat_user_tables": true,
	"pg_tables": true, "pg_tablespace": true, "pg_trigger": true, "pg_type": true,
	"pg_user": true, "pg_views": true,
}

// unwrapParens returns the tokens inside the parentheses that enclose the
// whole statement.
func unwrapParens(toks []token) ([]token, bool) {
	if len(toks) < 2 || toks[0].Kind != tokPunct || toks[0].Value != "(" {
		return nil, false
	}
	depth := 0
	for i, t := range toks {
		if t.Kind != tokPunct {
			continue
		}
		switch t.Value {
		case "(":
			depth++
		case ")":
			depth--
			if depth == 0 {
				return toks[1:i], i == len(toks)-1
			}
		}
	}
	return nil, false
}

func systemCatalogQuery(toks []token) *catalogQuery {
	if !readsSystemCatalog(toks) {
		return nil
	}
	if cq := catalogCount(toks); cq != nil {
		return cq
	}
	if !emptyProbe(toks) {
		return &catalogQuery{cols: emptyCatalog(selectListNames(toks)...).cols, fallback: true, run: func(*session, []any) (Result, *pgError) {
			return nil, newError(codeFeatureNotSupported, "unsupported system catalog query")
		}}
	}
	if cq := aggregateCatalog(toks); cq != nil {
		return cq
	}
	cq := emptyCatalog(selectListNames(toks)...)
	cq.fallback = true
	return cq
}

// aggregateCatalog answers a system catalog SELECT whose list has only
// aggregate calls and no GROUP BY. Over the empty catalog PostgreSQL still
// returns one row: count() is 0 and the other aggregates are NULL. pgAdmin,
// for example, converts "SELECT COUNT(*) FROM pg_catalog.pg_extension ..."
// with int() and fails on a missing row.
func aggregateCatalog(toks []token) *catalogQuery {
	items, ok := selectListItems(toks)
	if !ok || len(items) == 0 || hasTopLevelGroupBy(toks) {
		return nil
	}
	cols := make([]Column, len(items))
	row := make([]any, len(items))
	for i, item := range items {
		fn, ok := aggregateCall(item)
		if !ok {
			return nil
		}
		name := columnItemName(item)
		if fn == "count" {
			cols[i] = Column{Name: name, OID: oidInt8}
			row[i] = int64(0)
		} else {
			cols[i] = textColumn(name)
		}
	}
	return &catalogQuery{
		cols:     cols,
		fallback: true,
		run: func(s *session, params []any) (Result, *pgError) {
			return newStaticResult(cols, row), nil
		},
	}
}

var aggregateFuncs = map[string]bool{
	"count": true, "sum": true, "min": true, "max": true, "avg": true,
	"array_agg": true, "string_agg": true, "json_agg": true, "jsonb_agg": true,
	"bool_and": true, "bool_or": true, "every": true,
}

// aggregateCall reports whether a select list item is a single aggregate
// call, optionally cast and aliased, and returns the function name.
func aggregateCall(item []token) (string, bool) {
	n := len(item)
	if n >= 2 && (item[n-1].Kind == tokWord || item[n-1].Kind == tokIdent) {
		if prev := item[n-2]; prev.Kind == tokWord && prev.Value == "as" {
			n -= 2
		} else if prev.Kind == tokPunct && prev.Value == ")" {
			n--
		}
	}
	for n >= 3 && item[n-2].Kind == tokPunct && item[n-2].Value == "::" {
		n -= 2
	}
	start := 0
	if n >= 3 && item[0].Kind == tokWord && item[0].Value == "pg_catalog" && item[1].Kind == tokPunct && item[1].Value == "." {
		start = 2
	}
	if n-start < 3 || item[start].Kind != tokWord || !aggregateFuncs[item[start].Value] ||
		item[start+1].Kind != tokPunct || item[start+1].Value != "(" {
		return "", false
	}
	depth := 0
	for i := start + 1; i < n; i++ {
		if item[i].Kind != tokPunct {
			continue
		}
		switch item[i].Value {
		case "(":
			depth++
		case ")":
			depth--
			if depth == 0 && i != n-1 {
				return "", false
			}
		}
	}
	return item[start].Value, depth == 0
}

func hasTopLevelGroupBy(toks []token) bool {
	depth := 0
	for i, t := range toks {
		if t.Kind == tokPunct {
			switch t.Value {
			case "(":
				depth++
			case ")":
				depth--
			}
			continue
		}
		if depth == 0 && t.Kind == tokWord && t.Value == "group" && i+1 < len(toks) && toks[i+1].Value == "by" {
			return true
		}
	}
	return false
}

func readsSystemCatalog(toks []token) bool {
	for i := 1; i < len(toks); i++ {
		t, prev := toks[i], toks[i-1]
		if t.Kind != tokWord || prev.Kind != tokWord || (prev.Value != "from" && prev.Value != "join") {
			continue
		}
		qualified := i+1 < len(toks) && toks[i+1].Kind == tokPunct && toks[i+1].Value == "."
		if qualified && (t.Value == "pg_catalog" || t.Value == "information_schema") {
			return true
		}
		if !qualified && pgSystemRelations[t.Value] {
			return true
		}
	}
	return false
}

// selectListNames returns the output column names of the first top-level
// SELECT list, following the PostgreSQL naming rules in a simplified form.
func selectListNames(toks []token) []string {
	items, ok := selectListItems(toks)
	if !ok {
		return []string{"?column?"}
	}
	names := make([]string, len(items))
	for i, item := range items {
		names[i] = columnItemName(item)
	}
	return names
}

// selectListItems splits the first top-level SELECT list into its items.
func selectListItems(toks []token) ([][]token, bool) {
	start := -1
	depth := 0
	for i, t := range toks {
		if t.Kind == tokPunct {
			switch t.Value {
			case "(":
				depth++
			case ")":
				depth--
			}
		}
		if depth == 0 && t.Kind == tokWord && t.Value == "select" {
			start = i + 1
			break
		}
	}
	if start < 0 {
		return nil, false
	}
	if start < len(toks) && toks[start].Kind == tokWord && (toks[start].Value == "distinct" || toks[start].Value == "all") {
		start++
	}
	var items [][]token
	item := start
	depth = 0
	for i := start; i <= len(toks); i++ {
		end := i == len(toks)
		if !end {
			t := toks[i]
			if t.Kind == tokPunct {
				switch t.Value {
				case "(", "[":
					depth++
				case ")", "]":
					depth--
				}
			}
			if depth > 0 {
				continue
			}
			end = t.Kind == tokWord && selectListEnd[t.Value]
			if !end && !(t.Kind == tokPunct && t.Value == ",") {
				continue
			}
		}
		items = append(items, toks[item:i])
		item = i + 1
		if i == len(toks) || toks[i].Kind == tokWord {
			break
		}
	}
	return items, true
}

var selectListEnd = map[string]bool{
	"from": true, "where": true, "union": true, "intersect": true, "except": true,
	"order": true, "group": true, "having": true, "limit": true, "offset": true,
	"into": true, "window": true, "fetch": true, "for": true,
}

// columnItemName names one select list item: an explicit or bare alias, the
// last part of a column reference (casts removed), a function name, "case",
// or "?column?".
func columnItemName(item []token) string {
	isName := func(t token) bool { return t.Kind == tokWord || t.Kind == tokIdent }
	n := len(item)
	if n >= 2 && isName(item[n-1]) {
		prev := item[n-2]
		if prev.Kind == tokWord && prev.Value == "as" {
			return item[n-1].Value
		}
		if prev.Kind != tokPunct || prev.Value == ")" || prev.Value == "]" {
			if !(item[n-1].Value == "end" && item[0].Value == "case") && prev.Value != "::" {
				return item[n-1].Value
			}
		}
	}
	for n >= 3 && item[n-2].Kind == tokPunct && item[n-2].Value == "::" {
		n -= 2
	}
	item = item[:n]
	switch {
	case n == 0:
		return "?column?"
	case item[0].Kind == tokWord && item[0].Value == "case":
		return "case"
	case isName(item[n-1]):
		return item[n-1].Value
	}
	for i := 0; i+1 < n; i++ {
		if item[i+1].Kind == tokPunct && item[i+1].Value == "(" && item[i].Kind == tokWord {
			return item[i].Value
		}
	}
	return "?column?"
}

// tableInfo is a user table visible through the catalog intercepts.
type tableInfo struct {
	databaseID int64 // 0 for engines without database-scoped metadata
	name       string
	id         int64
	typ        int64  // M$SYS_TABLES.TYPE
	uid        int64  // owner USER_ID
	schema     string // lower-case owner name
}

// queryRows runs an internal catalog query and returns all rows.
func (s *session) queryRows(ctx context.Context, sql string) ([][]any, *pgError) {
	res, err := s.db.Exec(ctx, sql)
	if err != nil {
		return nil, s.engineError(err)
	}
	defer res.Close()
	var rows [][]any
	for {
		row, err := res.Next(ctx)
		if err != nil {
			return nil, s.engineError(err)
		}
		if row == nil {
			return rows, nil
		}
		rows = append(rows, append([]any(nil), row...))
	}
}

func catalogInt(v any) (int64, bool) {
	if n, ok := toInt64(v); ok {
		return n, true
	}
	if v == nil {
		return 0, false
	}
	n, err := strconv.ParseInt(valueString(v, nil), 10, 64)
	return n, err == nil
}

// emptyCatalog answers a catalog query that never has rows for Machbase,
// e.g. constraints, domains and comments. Only the column names matter to
// the drivers, so every column is reported as text.
func emptyCatalog(names ...string) *catalogQuery {
	cols := make([]Column, len(names))
	for i, n := range names {
		cols[i] = textColumn(n)
	}
	return &catalogQuery{
		cols: cols,
		run: func(s *session, params []any) (Result, *pgError) {
			return newStaticResult(cols), nil
		},
	}
}

// paramRefs returns the zero-based parameter indexes that appear in q right
// after key, up to the closing parenthesis or bracket. ok is false when key
// is present but a reference cannot be parsed.
func paramRefs(q, key string) (refs []int, found bool, ok bool) {
	i := strings.Index(q, key)
	if i < 0 {
		return nil, false, true
	}
	rest := q[i+len(key):]
	if j := strings.IndexAny(rest, ")]"); j >= 0 {
		rest = rest[:j]
	}
	f := strings.Fields(rest)
	for k := 0; k < len(f); k++ {
		if f[k] != "$" {
			continue
		}
		if k+1 >= len(f) {
			return nil, true, false
		}
		n, err := strconv.Atoi(f[k+1])
		if err != nil || n < 1 {
			return nil, true, false
		}
		refs = append(refs, n-1)
	}
	return refs, true, len(refs) > 0
}

// relkindParams returns the parameters of a
// "pg_class.relkind = ANY (ARRAY[...])" filter, nil if there is no filter.
func relkindParams(q string) ([]int, bool) {
	refs, _, ok := paramRefs(q, "pg_catalog . pg_class . relkind = any ( array [")
	return refs, ok
}

// relkindHasTable reports whether the relkind filter selects ordinary or
// partitioned tables. Machbase has no views or materialized views.
func relkindHasTable(refs []int, params []any, s *session) bool {
	if refs == nil {
		return true
	}
	for _, r := range refs {
		if r < len(params) && params[r] != nil {
			switch valueString(params[r], s.params.loc) {
			case "r", "p":
				return true
			}
		}
	}
	return false
}

// filterTables returns the tables selected by the relkind filter and the
// optional "relname IN (...)" filter of a SQLAlchemy reflection query.
func (s *session) filterTables(params []any, kinds, names []int, hasNames bool) ([]tableInfo, *pgError) {
	if !relkindHasTable(kinds, params, s) {
		return nil, nil
	}
	tables, perr := s.listTables()
	if perr != nil || !hasNames {
		return tables, perr
	}
	filter := map[string]bool{}
	for _, r := range names {
		if r < len(params) && params[r] != nil {
			filter[strings.ToUpper(valueString(params[r], s.params.loc))] = true
		}
	}
	var ret []tableInfo
	for _, t := range tables {
		if filter[strings.ToUpper(t.name)] {
			ret = append(ret, t)
		}
	}
	return ret, nil
}

// perTableNulls answers a reflection query that yields one row per selected
// table with the table name followed by NULLs.
func perTableNulls(q string, names ...string) *catalogQuery {
	kinds, ok := relkindParams(q)
	if !ok {
		return nil
	}
	refs, hasNames, ok := paramRefs(q, "pg_catalog . pg_class . relname in (")
	if !ok {
		return nil
	}
	cols := make([]Column, len(names))
	cols[0] = Column{Name: names[0], OID: oidName}
	for i := 1; i < len(names); i++ {
		cols[i] = textColumn(names[i])
	}
	return &catalogQuery{
		cols: cols,
		run: func(s *session, params []any) (Result, *pgError) {
			tables, perr := s.filterTables(params, kinds, refs, hasNames)
			if perr != nil {
				return nil, perr
			}
			rows := make([][]any, 0, len(tables))
			for _, t := range tables {
				row := make([]any, len(cols))
				row[0] = pgColumnName(t.name)
				rows = append(rows, row)
			}
			return newStaticResult(cols, rows...), nil
		},
	}
}

// tableOidsQuery answers the SQLAlchemy table oid lookup.
func tableOidsQuery(q string) *catalogQuery {
	kinds, ok := relkindParams(q)
	if !ok {
		return nil
	}
	names, hasNames, ok := paramRefs(q, "pg_catalog . pg_class . relname in (")
	if !ok {
		return nil
	}
	cols := []Column{{Name: "oid", OID: oidOID}, {Name: "relname", OID: oidName}}
	return &catalogQuery{
		cols: cols,
		run: func(s *session, params []any) (Result, *pgError) {
			tables, perr := s.filterTables(params, kinds, names, hasNames)
			if perr != nil {
				return nil, perr
			}
			rows := make([][]any, 0, len(tables))
			for _, t := range tables {
				rows = append(rows, []any{uint32(t.id), pgColumnName(t.name)})
			}
			return newStaticResult(cols, rows...), nil
		},
	}
}

// columnsQuery answers the SQLAlchemy column reflection query from
// M$SYS_COLUMNS.
func columnsQuery(q string) *catalogQuery {
	kinds, ok := relkindParams(q)
	if !ok {
		return nil
	}
	names, hasNames, ok := paramRefs(q, "pg_catalog . pg_class . relname in (")
	if !ok {
		return nil
	}
	cols := []Column{
		{Name: "name", OID: oidName},
		{Name: "format_type", OID: oidText},
		{Name: "default", OID: oidText},
		{Name: "not_null", OID: oidBool},
		{Name: "table_name", OID: oidName},
		{Name: "comment", OID: oidText},
		{Name: "generated", OID: oidText},
		{Name: "identity_options", OID: oidJSON},
		{Name: "collation", OID: oidName},
	}
	return &catalogQuery{
		cols: cols,
		run: func(s *session, params []any) (Result, *pgError) {
			tables, perr := s.filterTables(params, kinds, names, hasNames)
			if perr != nil {
				return nil, perr
			}
			var rows [][]any
			for _, t := range tables {
				tcols, perr := s.tableColumns(t)
				if perr != nil {
					return nil, perr
				}
				tname := pgColumnName(t.name)
				for _, c := range tcols {
					rows = append(rows, []any{
						pgColumnName(c.name),
						formatType(c.typ, c.length, c.precision, c.scale),
						nil, c.notNull(), tname, nil, "", nil, nil,
					})
				}
			}
			return newStaticResult(cols, rows...), nil
		},
	}
}

// formatType returns the PostgreSQL format_type() name of a Machbase column
// type, consistent with the OIDs used in RowDescription (§6).
func formatType(typ api.ColumnType, length, precision, scale int64) string {
	return formatPgType(machColumnType(typ, length, precision, scale))
}

// machColumnType returns the PG type of a Machbase column described by
// M$SYS_COLUMNS.
func machColumnType(typ api.ColumnType, length, precision, scale int64) pgType {
	size := length
	switch typ {
	case api.ColumnTypeText, api.ColumnTypeClob:
		return pgType{OID: oidText, Size: -1, TypeMod: -1}
	case api.ColumnTypeBlob, api.ColumnTypeBinary:
		return pgType{OID: oidBytea, Size: -1, TypeMod: -1}
	case api.ColumnTypeJSON:
		return pgType{OID: oidJSON, Size: -1, TypeMod: -1}
	case api.ColumnTypeDecimal:
		size = precision
	}
	return pgTypeOf(Column{Type: typ.ToSqlType(), Size: int(size), Scale: int(scale)})
}

// formatPgType returns the format_type() name of t.
func formatPgType(t pgType) string {
	switch t.OID {
	case oidBool:
		return "boolean"
	case oidInt2:
		return "smallint"
	case oidInt4:
		return "integer"
	case oidInt8:
		return "bigint"
	case oidFloat4:
		return "real"
	case oidFloat8:
		return "double precision"
	case oidVarchar:
		if t.TypeMod > 4 {
			return "character varying(" + strconv.Itoa(int(t.TypeMod-4)) + ")"
		}
		return "character varying"
	case oidTimestamp:
		return "timestamp without time zone"
	case oidTime:
		return "time without time zone"
	case oidDate:
		return "date"
	case oidTimestamptz:
		return "timestamp with time zone"
	case oidInet:
		return "inet"
	case oidBytea:
		return "bytea"
	case oidJSON:
		return "json"
	case oidNumeric:
		if t.TypeMod > 4 {
			m := t.TypeMod - 4
			return "numeric(" + strconv.Itoa(int(m>>16)) + "," + strconv.Itoa(int(m&0xffff)) + ")"
		}
		return "numeric"
	case oidInt2Array:
		return "smallint[]"
	case oidInt4Array:
		return "integer[]"
	case oidInt8Array:
		return "bigint[]"
	case oidFloat4Array:
		return "real[]"
	case oidFloat8Array:
		return "double precision[]"
	case oidNumericArr:
		return "numeric[]"
	default:
		return "text"
	}
}

// Count rows through the same visibility and predicate checks as the
// corresponding SELECT. A LIMIT on the aggregate is not a limit on its input.
func catalogCount(toks []token) *catalogQuery {
	if len(toks) < 7 || !isWordTok(toks[0], "select") || !isWordTok(toks[1], "count") ||
		!isPunctTok(toks[2], "(") || !isPunctTok(toks[3], "*") || !isPunctTok(toks[4], ")") {
		return nil
	}
	from := topLevelWord(toks, 5, "from")
	if from < 5 || from > 7 || from == 7 && !isWordTok(toks[5], "as") || from > 5 && !isNameTok(toks[from-1]) {
		return nil
	}
	for _, word := range []string{"group", "having", "limit", "offset", "order", "union"} {
		if topLevelWord(toks, from+1, word) >= 0 {
			return nil
		}
	}
	input := append([]token{toks[0], toks[3]}, toks[from:]...)
	base := matchInfoSchema(input)
	if base == nil {
		base = matchVirtualCatalog(input)
	}
	if base == nil {
		return nil
	}
	name := "count"
	if from > 5 {
		name = toks[from-1].Value
	}
	cols := []Column{{Name: name, OID: oidInt8}}
	return &catalogQuery{cols: cols, run: func(s *session, params []any) (Result, *pgError) {
		res, e := base.run(s, params)
		if e != nil {
			return nil, e
		}
		defer res.Close()
		var n int64
		for {
			row, err := res.Next(context.Background())
			if err != nil {
				return nil, s.engineError(err)
			}
			if row == nil {
				break
			}
			n++
		}
		return newStaticResult(cols, []any{n}), nil
	}}
}

// Only known introspection probes may use placeholder rows. Check every
// relation, including comma joins and nested SELECTs, before using a stub.
func emptyProbe(toks []token) bool {
	if len(toks) < 4 || !isWordTok(toks[0], "select") {
		return false
	}
	var first string
	from := map[int]bool{}
	depth := 0
	for i, t := range toks {
		if isPunctTok(t, "(") {
			depth++
			continue
		}
		if isPunctTok(t, ")") {
			delete(from, depth)
			depth--
			continue
		}
		if isWordTok(t, "where") || isWordTok(t, "order") || isWordTok(t, "group") || isWordTok(t, "limit") {
			delete(from, depth)
		}
		if isWordTok(t, "union") || isWordTok(t, "intersect") || isWordTok(t, "except") {
			return false
		}
		if !isWordTok(t, "from") && !isWordTok(t, "join") && !(from[depth] && isPunctTok(t, ",")) {
			continue
		}
		from[depth] = true
		j := i + 1
		if j+1 < len(toks) && isPunctTok(toks[j+1], ".") {
			if !isWordTok(toks[j], "pg_catalog") {
				return false
			}
			j += 2
		}
		if j >= len(toks) || !isNameTok(toks[j]) {
			return false
		}
		rel := toks[j].Value
		if !pgSystemRelations[rel] && rel != "pg_get_keywords" {
			return false
		}
		if first == "" {
			if depth != 0 {
				return false
			}
			first = rel
		}
	}
	switch first {
	case "pg_extension", "pg_available_extensions", "pg_get_keywords", "pg_enum", "pg_inherits", "pg_collation", "pg_tablespace", "pg_roles", "pg_stat_activity", "pg_stat_user_tables", "pg_locks", "pg_trigger", "pg_policy", "pg_matviews", "pg_foreign_table", "pg_publication", "pg_language":
		return true
	case "pg_class":
		return strings.HasPrefix(joinTokens(toks), "select c . oid , pg_catalog . pg_total_relation_size ( c . oid )")
	case "pg_type":
		return strings.HasPrefix(joinTokens(toks), "select n . nspname as schema , t . typname as typename , t . oid :: integer as typeid ")
	}
	return false
}
