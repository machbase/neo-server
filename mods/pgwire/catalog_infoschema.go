package pgwire

import (
	"strconv"
	"strings"
)

// This file answers simple SELECTs on information_schema.tables,
// information_schema.columns and information_schema.schemata, e.g. the table
// and column lists of the Grafana query builder. Only a single-relation
// SELECT whose select list items are
// columns (optionally in quote_ident()) and whose WHERE clause is an AND of
// simple comparisons is supported; any other shape falls back to the empty
// answer of systemCatalogQuery. A predicate on table_schema that cannot be
// evaluated, such as a search_path subquery, selects the current schema (the
// only schema in search_path); one on table_catalog is treated as true.
// "public" in a table_schema comparison stands for the current schema.

var infoSchemaColumns = map[string][]string{
	"tables": {"table_catalog", "table_schema", "table_name", "table_type",
		"self_referencing_column_name", "reference_generation", "user_defined_type_catalog",
		"user_defined_type_schema", "user_defined_type_name", "is_insertable_into", "is_typed", "commit_action"},
	"columns": {"table_catalog", "table_schema", "table_name", "column_name", "ordinal_position",
		"column_default", "is_nullable", "data_type", "character_maximum_length", "character_octet_length",
		"numeric_precision", "numeric_precision_radix", "numeric_scale", "datetime_precision",
		"udt_catalog", "udt_schema", "udt_name", "is_identity", "identity_generation", "is_generated", "is_updatable"},
	"schemata": {"catalog_name", "schema_name", "schema_owner", "default_character_set_catalog",
		"default_character_set_schema", "default_character_set_name", "sql_path"},
}

var infoSchemaIntColumns = map[string]bool{
	"ordinal_position": true, "character_maximum_length": true, "character_octet_length": true,
	"numeric_precision": true, "numeric_precision_radix": true, "numeric_scale": true, "datetime_precision": true,
}

// infoSchemaItem is one select list item: a view column, optionally wrapped
// in quote_ident().
type infoSchemaItem struct {
	name   string // output column name
	column string
	quote  bool
}

// infoSchemaPred is one WHERE predicate "column op value(s)".
type infoSchemaPred struct {
	column string
	quote  bool
	op     string // "=", "<>", "like", "not like", "in", "not in", "current"
	values []nameFilter
}

// matchInfoSchema recognizes a simple SELECT on information_schema.tables or
// information_schema.columns. toks has no trailing semicolon.
func matchInfoSchema(toks []token) *catalogQuery {
	from := topLevelWord(toks, 1, "from")
	if from < 0 || from+4 > len(toks) || toks[from+1].Value != "information_schema" || toks[from+2].Value != "." {
		return nil
	}
	view := toks[from+3].Value
	all, ok := infoSchemaColumns[view]
	if !ok {
		return nil
	}
	rest := from + 4
	alias := ""
	if rest < len(toks) && toks[rest].Kind == tokWord && toks[rest].Value == "as" {
		rest++
	}
	if rest < len(toks) && (toks[rest].Kind == tokIdent || toks[rest].Kind == tokWord && !selectListEnd[toks[rest].Value]) {
		alias = toks[rest].Value
		rest++
	}
	items, ok := infoSchemaSelectList(toks[1:from], alias, all)
	if !ok {
		return nil
	}
	var preds []infoSchemaPred
	limit := -1
	if rest < len(toks) && toks[rest].Value == "where" {
		end := len(toks)
		for _, kw := range []string{"order", "limit"} {
			if i := topLevelWord(toks, rest+1, kw); i >= 0 && i < end {
				end = i
			}
		}
		preds, ok = infoSchemaWhere(toks[rest+1:end], alias)
		if !ok {
			return nil
		}
		rest = end
	}
	if rest < len(toks) && toks[rest].Value == "order" {
		// Rows are already in table and ordinal position order.
		i := topLevelWord(toks, rest, "limit")
		if i < 0 {
			rest = len(toks)
		} else {
			rest = i
		}
	}
	if rest+1 < len(toks) && toks[rest].Value == "limit" && toks[rest+1].Kind == tokNumber {
		n, err := strconv.Atoi(toks[rest+1].Value)
		if err != nil {
			return nil
		}
		limit = n
		rest += 2
	}
	if rest != len(toks) {
		return nil
	}
	cols := make([]Column, len(items))
	for i, it := range items {
		oid := oidText
		if infoSchemaIntColumns[it.column] && !it.quote {
			oid = oidInt4
		}
		cols[i] = Column{Name: it.name, OID: oid}
	}
	return &catalogQuery{
		cols: cols,
		run: func(s *session, params []any) (Result, *pgError) {
			var tablePreds []infoSchemaPred
			for _, p := range preds {
				switch p.column {
				case "table_catalog", "table_schema", "table_name":
					tablePreds = append(tablePreds, p)
				}
			}
			rows, perr := s.infoSchemaRows(view, func(base metaRow) bool {
				return infoSchemaMatch(s, params, tablePreds, base)
			})
			if perr != nil {
				return nil, perr
			}
			var out [][]any
			for _, r := range rows {
				if !infoSchemaMatch(s, params, preds, r) {
					continue
				}
				if limit >= 0 && len(out) >= limit {
					break
				}
				row := make([]any, len(items))
				for i, it := range items {
					v := r[it.column]
					if it.quote && v != nil {
						v = quoteIdent(valueString(v, s.params.loc))
					}
					row[i] = v
				}
				out = append(out, row)
			}
			return newStaticResult(cols, out...), nil
		},
	}
}

// topLevelWord returns the index of the first word w at parenthesis depth 0
// at or after start, or -1.
func topLevelWord(toks []token, start int, w string) int {
	depth := 0
	for i := start; i < len(toks); i++ {
		t := toks[i]
		if t.Kind == tokPunct {
			switch t.Value {
			case "(":
				depth++
			case ")":
				depth--
			}
		}
		if depth == 0 && t.Kind == tokWord && t.Value == w {
			return i
		}
	}
	return -1
}

// splitTopLevel splits toks at depth-0 separators matched by sep.
func splitTopLevel(toks []token, sep func(token) bool) [][]token {
	var parts [][]token
	depth, start := 0, 0
	for i, t := range toks {
		if t.Kind == tokPunct {
			switch t.Value {
			case "(":
				depth++
			case ")":
				depth--
			}
		}
		if depth == 0 && sep(t) {
			parts = append(parts, toks[start:i])
			start = i + 1
		}
	}
	return append(parts, toks[start:])
}

// infoSchemaColumnRef parses "[alias .] column" or "quote_ident ( ... )" at
// the start of toks and returns the number of tokens used.
func infoSchemaColumnRef(toks []token, alias string) (column string, quote bool, n int) {
	if len(toks) >= 4 && toks[0].Kind == tokWord && toks[0].Value == "quote_ident" && toks[1].Value == "(" {
		col, _, m := infoSchemaColumnRef(toks[2:], alias)
		if m == 0 || 2+m >= len(toks) || toks[2+m].Value != ")" {
			return "", false, 0
		}
		return col, true, m + 3
	}
	if len(toks) >= 3 && alias != "" && toks[0].Value == alias && toks[1].Value == "." {
		toks, n = toks[2:], 2
	}
	if len(toks) == 0 || toks[0].Kind != tokWord && toks[0].Kind != tokIdent {
		return "", false, 0
	}
	return toks[0].Value, false, n + 1
}

func infoSchemaSelectList(toks []token, alias string, all []string) ([]infoSchemaItem, bool) {
	var items []infoSchemaItem
	for _, part := range splitTopLevel(toks, func(t token) bool { return t.Kind == tokPunct && t.Value == "," }) {
		if len(part) == 1 && part[0].Value == "*" ||
			len(part) == 3 && part[0].Value == alias && part[1].Value == "." && part[2].Value == "*" {
			for _, c := range all {
				items = append(items, infoSchemaItem{name: c, column: c})
			}
			continue
		}
		col, quote, n := infoSchemaColumnRef(part, alias)
		if n == 0 || !containsString(all, col) {
			return nil, false
		}
		it := infoSchemaItem{name: col, column: col, quote: quote}
		if quote {
			it.name = "quote_ident"
		}
		rest := part[n:]
		if len(rest) > 0 && rest[0].Kind == tokWord && rest[0].Value == "as" {
			rest = rest[1:]
		}
		switch {
		case len(rest) == 1 && (rest[0].Kind == tokWord || rest[0].Kind == tokIdent):
			it.name = rest[0].Value
		case len(rest) != 0:
			return nil, false
		}
		items = append(items, it)
	}
	return items, len(items) > 0
}

func infoSchemaWhere(toks []token, alias string) ([]infoSchemaPred, bool) {
	var preds []infoSchemaPred
	for _, part := range splitTopLevel(toks, func(t token) bool { return t.Kind == tokWord && t.Value == "and" }) {
		p, ok := infoSchemaPredicate(part, alias)
		if !ok {
			switch p.column {
			case "table_schema":
				preds = append(preds, infoSchemaPred{column: "table_schema", op: "current"})
				continue
			case "table_catalog":
				continue
			}
			return nil, false
		}
		preds = append(preds, p)
	}
	return preds, true
}

func infoSchemaPredicate(toks []token, alias string) (infoSchemaPred, bool) {
	col, quote, n := infoSchemaColumnRef(toks, alias)
	p := infoSchemaPred{column: col, quote: quote}
	if n == 0 {
		return p, false
	}
	rest := toks[n:]
	switch {
	case len(rest) >= 1 && rest[0].Value == "=":
		p.op, rest = "=", rest[1:]
	case len(rest) >= 2 && (rest[0].Value == "<" && rest[1].Value == ">" || rest[0].Value == "!" && rest[1].Value == "="):
		p.op, rest = "<>", rest[2:]
	case len(rest) >= 1 && rest[0].Value == "like":
		p.op, rest = "like", rest[1:]
	case len(rest) >= 2 && rest[0].Value == "not" && rest[1].Value == "like":
		p.op, rest = "not like", rest[2:]
	case len(rest) >= 1 && rest[0].Value == "in":
		p.op, rest = "in", rest[1:]
	case len(rest) >= 2 && rest[0].Value == "not" && rest[1].Value == "in":
		p.op, rest = "not in", rest[2:]
	default:
		return p, false
	}
	if p.op == "in" || p.op == "not in" {
		if len(rest) < 2 || rest[0].Value != "(" || rest[len(rest)-1].Value != ")" {
			return p, false
		}
		for _, v := range splitTopLevel(rest[1:len(rest)-1], func(t token) bool { return t.Kind == tokPunct && t.Value == "," }) {
			f, ok := infoSchemaValue(v)
			if !ok {
				return p, false
			}
			p.values = append(p.values, f)
		}
		return p, true
	}
	f, ok := infoSchemaValue(rest)
	if !ok {
		return p, false
	}
	p.values = []nameFilter{f}
	return p, true
}

// infoSchemaValue parses a string literal or a $n parameter.
func infoSchemaValue(toks []token) (nameFilter, bool) {
	switch {
	case len(toks) == 1 && toks[0].Kind == tokString:
		return nameFilter{set: true, param: -1, lit: toks[0].Value}, true
	case len(toks) == 2 && toks[0].Value == "$" && toks[1].Kind == tokNumber:
		n, err := strconv.Atoi(toks[1].Value)
		if err != nil || n < 1 {
			return nameFilter{}, false
		}
		return nameFilter{set: true, param: n - 1}, true
	}
	return nameFilter{}, false
}

func infoSchemaMatch(s *session, params []any, preds []infoSchemaPred, row metaRow) bool {
	for _, p := range preds {
		if row[p.column] == nil {
			return false
		}
		v := valueString(row[p.column], s.params.loc)
		if p.quote {
			v = quoteIdent(v)
		}
		var hit bool
		switch p.op {
		case "current":
			hit = v == s.currentSchema()
		case "=", "<>", "in", "not in":
			hasNull := false
			for _, f := range p.values {
				w, ok := f.value(s, params)
				if !ok {
					hasNull = true
				} else if w == v || p.column == "table_schema" && w == schemaPublic && v == s.currentSchema() {
					hit = true
					break
				}
			}
			if p.op == "<>" || p.op == "not in" {
				if hasNull && !hit {
					return false
				}
				hit = !hit
			}
		case "like", "not like":
			w, ok := p.values[0].value(s, params)
			if !ok {
				return false
			}
			hit = likeMatch(w, v)
			if p.op == "not like" {
				hit = !hit
			}
		}
		if !hit {
			return false
		}
	}
	return true
}

// infoSchemaRows returns the rows of the view keyed by column name. Tables
// whose table-level columns do not pass keep are skipped, so that the
// columns of other tables are not read.
func (s *session) infoSchemaRows(view string, keep func(metaRow) bool) ([]metaRow, *pgError) {
	if view == "schemata" {
		snap, perr := s.snapshot()
		if perr != nil {
			return nil, perr
		}
		var rows []metaRow
		for _, sc := range snap.allSchemas(s.currentSchema()) {
			owner, ok := snap.users[sc.uid]
			if !ok {
				owner = sc.name
			}
			rows = append(rows, metaRow{"catalog_name": s.database, "schema_name": sc.name, "schema_owner": owner})
		}
		return rows, nil
	}
	tables, perr := s.allTables()
	if perr != nil {
		return nil, perr
	}
	var rows []metaRow
	for _, t := range tables {
		base := metaRow{"table_catalog": s.database, "table_schema": t.schema, "table_name": pgColumnName(t.name)}
		if !keep(base) {
			continue
		}
		if view == "tables" {
			base["table_type"] = "BASE TABLE"
			base["is_insertable_into"] = "YES"
			base["is_typed"] = "NO"
			rows = append(rows, base)
			continue
		}
		cols, perr := s.tableColumns(t)
		if perr != nil {
			return nil, perr
		}
		for _, c := range cols {
			r := metaRow{}
			for k, v := range base {
				r[k] = v
			}
			pt := c.pgType()
			r["column_name"] = pgColumnName(c.name)
			r["ordinal_position"] = int32(c.pos)
			r["is_nullable"] = "YES"
			if c.notNull() {
				r["is_nullable"] = "NO"
			}
			r["data_type"], r["udt_name"] = infoSchemaTypeNames(pt.OID)
			r["udt_catalog"] = s.database
			r["udt_schema"] = "pg_catalog"
			r["is_identity"] = "NO"
			if c.attrs.AutoIncrement {
				r["is_identity"] = "YES"
				r["identity_generation"] = "BY DEFAULT"
			}
			r["is_generated"] = "NEVER"
			r["is_updatable"] = "YES"
			switch pt.OID {
			case oidVarchar:
				if pt.TypeMod > 4 {
					r["character_maximum_length"] = pt.TypeMod - 4
					r["character_octet_length"] = (pt.TypeMod - 4) * 4
				}
			case oidInt2:
				r["numeric_precision"], r["numeric_precision_radix"], r["numeric_scale"] = int32(16), int32(2), int32(0)
			case oidInt4:
				r["numeric_precision"], r["numeric_precision_radix"], r["numeric_scale"] = int32(32), int32(2), int32(0)
			case oidInt8:
				r["numeric_precision"], r["numeric_precision_radix"], r["numeric_scale"] = int32(64), int32(2), int32(0)
			case oidFloat4:
				r["numeric_precision"], r["numeric_precision_radix"] = int32(24), int32(2)
			case oidFloat8:
				r["numeric_precision"], r["numeric_precision_radix"] = int32(53), int32(2)
			case oidNumeric:
				r["numeric_precision_radix"] = int32(10)
				if pt.TypeMod > 4 {
					r["numeric_precision"] = (pt.TypeMod - 4) >> 16
					r["numeric_scale"] = (pt.TypeMod - 4) & 0xffff
				}
			case oidTime, oidTimestamp:
				r["datetime_precision"] = pt.TypeMod
			case oidDate:
				r["datetime_precision"] = int32(0)
			case oidTimestamptz:
				r["datetime_precision"] = int32(6)
			}
			rows = append(rows, r)
		}
	}
	return rows, nil
}

// infoSchemaTypeNames returns information_schema.columns data_type and
// udt_name of a type.
func infoSchemaTypeNames(oid uint32) (string, string) {
	switch oid {
	case oidInt2:
		return "smallint", "int2"
	case oidInt4:
		return "integer", "int4"
	case oidInt8:
		return "bigint", "int8"
	case oidFloat4:
		return "real", "float4"
	case oidFloat8:
		return "double precision", "float8"
	case oidNumeric:
		return "numeric", "numeric"
	case oidVarchar:
		return "character varying", "varchar"
	case oidText:
		return "text", "text"
	case oidBool:
		return "boolean", "bool"
	case oidDate:
		return "date", "date"
	case oidTimestamp:
		return "timestamp without time zone", "timestamp"
	case oidTime:
		return "time without time zone", "time"
	case oidTimestamptz:
		return "timestamp with time zone", "timestamptz"
	case oidInet:
		return "inet", "inet"
	case oidBytea:
		return "bytea", "bytea"
	case oidJSON:
		return "json", "json"
	case oidInt2Array:
		return "ARRAY", "_int2"
	case oidInt4Array:
		return "ARRAY", "_int4"
	case oidInt8Array:
		return "ARRAY", "_int8"
	case oidFloat4Array:
		return "ARRAY", "_float4"
	case oidFloat8Array:
		return "ARRAY", "_float8"
	case oidNumericArr:
		return "ARRAY", "_numeric"
	}
	return "USER-DEFINED", "text"
}

// quoteIdent quotes an identifier like PostgreSQL quote_ident().
func quoteIdent(s string) string {
	plain := s != ""
	for i, r := range s {
		if !(r >= 'a' && r <= 'z' || r == '_' || i > 0 && (r >= '0' && r <= '9' || r == '$')) {
			plain = false
			break
		}
	}
	if plain {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
