package pgwire

import (
	"sort"
	"strconv"
	"strings"
)

// This file answers SELECTs on a small set of PostgreSQL system catalogs
// (pg_namespace, pg_class, pg_attribute, pg_type, pg_database, pg_settings)
// with rows built from Machbase metadata, for the navigators of GUI tools
// such as DBeaver. A query is supported when
//
//   - the FROM clause is one of these relations, optionally joined (INNER or
//     LEFT OUTER) with one another or with pg_description, pg_attrdef or
//     pg_depend, which have no rows;
//   - every select list item is "*", "alias.*", a column reference or one of
//     the expressions in vcatExprs;
//   - the WHERE clause uses AND, OR, NOT, comparisons, IS [NOT] NULL,
//     [NOT] LIKE, [NOT] IN and casts of column references, parameters and
//     literals;
//   - ORDER BY lists column references and LIMIT is a number.
//
// Any other query falls back to systemCatalogQuery.

// vcol is a column of a virtual catalog relation.
type vcol struct {
	name string
	oid  uint32
}

// PostgreSQL 17 layouts of the virtual relations. "char" columns are oidChar;
// regproc, xid, aclitem[] and pg_node_tree columns are reported as text.
var vcatRelations = map[string][]vcol{
	"pg_namespace": {{"oid", oidOID}, {"nspname", oidName}, {"nspowner", oidOID}, {"nspacl", oidText}},
	"pg_class": {{"oid", oidOID}, {"relname", oidName}, {"relnamespace", oidOID}, {"reltype", oidOID},
		{"reloftype", oidOID}, {"relowner", oidOID}, {"relam", oidOID}, {"relfilenode", oidOID},
		{"reltablespace", oidOID}, {"relpages", oidInt4}, {"reltuples", oidFloat4}, {"relallvisible", oidInt4},
		{"reltoastrelid", oidOID}, {"relhasindex", oidBool}, {"relisshared", oidBool}, {"relpersistence", oidChar},
		{"relkind", oidChar}, {"relnatts", oidInt2}, {"relchecks", oidInt2}, {"relhasrules", oidBool},
		{"relhastriggers", oidBool}, {"relhassubclass", oidBool}, {"relrowsecurity", oidBool},
		{"relforcerowsecurity", oidBool}, {"relispopulated", oidBool}, {"relreplident", oidChar},
		{"relispartition", oidBool}, {"relrewrite", oidOID}, {"relfrozenxid", oidText}, {"relminmxid", oidText},
		{"relacl", oidText}, {"reloptions", oidTextArray}, {"relpartbound", oidText}},
	"pg_attribute": {{"attrelid", oidOID}, {"attname", oidName}, {"atttypid", oidOID}, {"attlen", oidInt2},
		{"attnum", oidInt2}, {"attcacheoff", oidInt4}, {"atttypmod", oidInt4}, {"attndims", oidInt2},
		{"attbyval", oidBool}, {"attalign", oidChar}, {"attstorage", oidChar}, {"attcompression", oidChar},
		{"attnotnull", oidBool}, {"atthasdef", oidBool}, {"atthasmissing", oidBool}, {"attidentity", oidChar},
		{"attgenerated", oidChar}, {"attisdropped", oidBool}, {"attislocal", oidBool}, {"attinhcount", oidInt2},
		{"attcollation", oidOID}, {"attstattarget", oidInt2}, {"attacl", oidText}, {"attoptions", oidTextArray},
		{"attfdwoptions", oidTextArray}, {"attmissingval", oidText}},
	"pg_type": {{"oid", oidOID}, {"typname", oidName}, {"typnamespace", oidOID}, {"typowner", oidOID},
		{"typlen", oidInt2}, {"typbyval", oidBool}, {"typtype", oidChar}, {"typcategory", oidChar},
		{"typispreferred", oidBool}, {"typisdefined", oidBool}, {"typdelim", oidChar}, {"typrelid", oidOID},
		{"typsubscript", oidText}, {"typelem", oidOID}, {"typarray", oidOID}, {"typinput", oidText},
		{"typoutput", oidText}, {"typreceive", oidText}, {"typsend", oidText}, {"typmodin", oidText},
		{"typmodout", oidText}, {"typanalyze", oidText}, {"typalign", oidChar}, {"typstorage", oidChar},
		{"typnotnull", oidBool}, {"typbasetype", oidOID}, {"typtypmod", oidInt4}, {"typndims", oidInt4},
		{"typcollation", oidOID}, {"typdefaultbin", oidText}, {"typdefault", oidText}, {"typacl", oidText}},
	"pg_database": {{"oid", oidOID}, {"datname", oidName}, {"datdba", oidOID}, {"encoding", oidInt4},
		{"datlocprovider", oidChar}, {"datistemplate", oidBool}, {"datallowconn", oidBool},
		{"dathasloginevt", oidBool}, {"datconnlimit", oidInt4}, {"datfrozenxid", oidText},
		{"datminmxid", oidText}, {"dattablespace", oidOID}, {"datcollate", oidText}, {"datctype", oidText},
		{"datlocale", oidText}, {"daticurules", oidText}, {"datcollversion", oidText}, {"datacl", oidText}},
	"pg_settings": {{"name", oidText}, {"setting", oidText}, {"unit", oidText}, {"category", oidText},
		{"short_desc", oidText}, {"extra_desc", oidText}, {"context", oidText}, {"vartype", oidText},
		{"source", oidText}, {"min_val", oidText}, {"max_val", oidText}, {"enumvals", oidTextArray},
		{"boot_val", oidText}, {"reset_val", oidText}, {"sourcefile", oidText}, {"sourceline", oidInt4},
		{"pending_restart", oidBool}},
	"pg_index": {{"indexrelid", oidOID}, {"indrelid", oidOID}, {"indnatts", oidInt2}, {"indnkeyatts", oidInt2},
		{"indisunique", oidBool}, {"indnullsnotdistinct", oidBool}, {"indisprimary", oidBool},
		{"indisexclusion", oidBool}, {"indimmediate", oidBool}, {"indisclustered", oidBool},
		{"indisvalid", oidBool}, {"indcheckxmin", oidBool}, {"indisready", oidBool}, {"indislive", oidBool},
		{"indisreplident", oidBool}, {"indkey", oidText}, {"indcollation", oidText}, {"indclass", oidText},
		{"indoption", oidText}, {"indexprs", oidText}, {"indpred", oidText}},
	"pg_constraint": {{"oid", oidOID}, {"conname", oidName}, {"connamespace", oidOID}, {"contype", oidChar},
		{"condeferrable", oidBool}, {"condeferred", oidBool}, {"convalidated", oidBool}, {"conrelid", oidOID},
		{"contypid", oidOID}, {"conindid", oidOID}, {"conparentid", oidOID}, {"confrelid", oidOID},
		{"confupdtype", oidChar}, {"confdeltype", oidChar}, {"confmatchtype", oidChar}, {"conislocal", oidBool},
		{"coninhcount", oidInt2}, {"connoinherit", oidBool}, {"conkey", oidInt2Array}, {"confkey", oidInt2Array},
		{"conpfeqop", oidText}, {"conppeqop", oidText}, {"conffeqop", oidText}, {"confdelsetcols", oidInt2Array},
		{"conexclop", oidText}, {"conbin", oidText}},
	"pg_am": {{"oid", oidOID}, {"amname", oidName}, {"amhandler", oidText}, {"amtype", oidChar}},
	"pg_tables": {{"schemaname", oidName}, {"tablename", oidName}, {"tableowner", oidName},
		{"tablespace", oidName}, {"hasindexes", oidBool}, {"hasrules", oidBool}, {"hastriggers", oidBool},
		{"rowsecurity", oidBool}},
	// Relations without rows, for LEFT OUTER JOINs.
	"pg_description": {{"objoid", oidOID}, {"classoid", oidOID}, {"objsubid", oidInt4}, {"description", oidText}},
	"pg_attrdef":     {{"oid", oidOID}, {"adrelid", oidOID}, {"adnum", oidInt2}, {"adbin", oidText}},
	"pg_depend": {{"classid", oidOID}, {"objid", oidOID}, {"objsubid", oidInt4}, {"refclassid", oidOID},
		{"refobjid", oidOID}, {"refobjsubid", oidInt4}, {"deptype", oidChar}},
}

// regclassOids are the oids of 'name'::regclass for the system catalogs.
var regclassOids = map[string]uint32{
	"pg_type": 1247, "pg_attribute": 1249, "pg_proc": 1255, "pg_class": 1259,
	"pg_namespace": 2615, "pg_database": 1262, "pg_description": 2609,
	"pg_am": 2601, "pg_constraint": 2606, "pg_index": 2610,
}

// vcatExprs are the supported select list expressions, keyed by their
// normalized text. They are evaluated on a joined row.
var vcatExprs = map[string]struct {
	oid   uint32
	label string // output name when there is no alias, or "" for columnItemName
	eval  func(s *session, r vrow) any
}{
	// DBeaver: partitions, column defaults and domain base types do not exist.
	"pg_catalog . pg_get_expr ( c . relpartbound , c . oid )":        {oidText, "", func(*session, vrow) any { return nil }},
	"pg_catalog . pg_get_partkeydef ( c . oid )":                     {oidText, "", func(*session, vrow) any { return nil }},
	"pg_catalog . pg_get_expr ( ad . adbin , ad . adrelid , true )":  {oidText, "", func(*session, vrow) any { return nil }},
	"format_type ( nullif ( t . typbasetype , 0 ) , t . typtypmod )": {oidText, "", func(*session, vrow) any { return nil }},
	// DBeaver indexes and constraints: no partial or expression indexes,
	// no statistics and no CHECK constraints.
	"pg_catalog . pg_get_expr ( i . indpred , i . indrelid )":                                         {oidText, "", func(*session, vrow) any { return nil }},
	"pg_catalog . pg_get_expr ( i . indexprs , i . indrelid , true )":                                 {oidText, "", func(*session, vrow) any { return nil }},
	"pg_catalog . pg_relation_size ( i . indexrelid )":                                                {oidInt8, "", func(*session, vrow) any { return nil }},
	"pg_catalog . pg_stat_get_numscans ( i . indexrelid )":                                            {oidInt8, "", func(*session, vrow) any { return nil }},
	"case when c . contype = c then substring ( pg_get_constraintdef ( c . oid ) , 7 ) else null end": {oidText, "", func(*session, vrow) any { return nil }},
	// pgJDBC TypeInfoCache: search_path is the current schema and pg_catalog.
	"typinput = pg_catalog.array_in :: regproc": {oidBool, "", func(s *session, r vrow) any {
		return r["pg_type"]["typinput"] == "array_in"
	}},
	"n . nspname = any ( current_schemas ( true ) )": {oidBool, "?column?", func(s *session, r vrow) any {
		ns := r["n"]["nspname"]
		return ns == schemaPgCatalog || ns == s.currentSchema()
	}},
}

// stripTypeSearchPath removes from a pgJDBC TypeInfoCache query the join
// that ranks pg_type rows by their schema position in search_path:
//
//	LEFT JOIN (select ns.oid as nspoid, ... current_schemas(false) ...) as sp
//	ON sp.nspoid = typnamespace ... ORDER BY sp.r, pg_type.oid DESC
//
// All the virtual types are in pg_catalog, so the rank does not matter.
func stripTypeSearchPath(toks []token) []token {
	from := topLevelWord(toks, 1, "from")
	join := from + 4
	if from < 0 || join+2 >= len(toks) || joinTokens(toks[from+1:join]) != "pg_catalog . pg_type" ||
		toks[join].Value != "left" || toks[join+1].Value != "join" || toks[join+2].Value != "(" {
		return toks
	}
	depth, end := 0, -1
	for i := join + 2; i < len(toks) && end < 0; i++ {
		switch toks[i].Value {
		case "(":
			depth++
		case ")":
			if depth--; depth == 0 {
				end = i + 1
			}
		}
	}
	const on = "as sp on sp . nspoid = typnamespace"
	n := len(strings.Fields(on))
	if end < 0 || end+n > len(toks) || joinTokens(toks[end:end+n]) != on ||
		!strings.Contains(joinTokens(toks[join+3:end]), "current_schemas") {
		return toks
	}
	ret := append(append([]token(nil), toks[:join]...), toks[end+n:]...)
	if i := topLevelWord(ret, join, "order"); i >= 0 && i+5 < len(ret) && joinTokens(ret[i:i+6]) == "order by sp . r ," {
		ret = append(ret[:i+2], ret[i+6:]...)
	}
	return ret
}

// vrow is a joined row: alias -> column values. A nil metaRow is the NULL
// row of an outer join.
type vrow map[string]metaRow

// vfrom is one relation of the FROM clause.
type vfrom struct {
	rel   string
	alias string
	left  bool   // LEFT OUTER JOIN
	on    *vexpr // nil for the first relation
}

// vitem is one output column.
type vitem struct {
	col   Column
	alias string // source alias of a column reference
	name  string // source column of a column reference
	expr  string // key of vcatExprs
}

type vorder struct {
	ref  *vexpr
	desc bool
}

type vquery struct {
	from  []vfrom
	items []vitem
	where *vexpr
	order []vorder
	limit int
}

// matchVirtualCatalog parses a SELECT on the virtual catalog relations.
// toks has no trailing semicolon.
func matchVirtualCatalog(toks []token) *catalogQuery {
	if len(toks) < 4 || toks[0].Kind != tokWord || toks[0].Value != "select" {
		return nil
	}
	toks = stripTypeSearchPath(toks)
	from := topLevelWord(toks, 1, "from")
	if from < 0 {
		return nil
	}
	end := len(toks)
	clause := map[string]int{}
	for _, kw := range []string{"where", "order", "limit"} {
		if i := topLevelWord(toks, from+1, kw); i >= 0 {
			clause[kw] = i
			end = min(end, i)
		}
	}
	q := &vquery{limit: -1}
	var ok bool
	if q.from, ok = parseVFrom(toks[from+1 : end]); !ok {
		return nil
	}
	if q.items, ok = q.parseItems(toks[1:from]); !ok {
		return nil
	}
	// The clauses must appear in the order WHERE, ORDER BY, LIMIT.
	next := func(i int) int {
		n := len(toks)
		for _, j := range clause {
			if j > i && j < n {
				n = j
			}
		}
		return n
	}
	if i, has := clause["where"]; has {
		p := &vparser{toks: toks[i+1 : next(i)]}
		q.where = p.parseOr()
		if q.where == nil || !p.done() || !q.checkRefs(q.where) {
			return nil
		}
	}
	if i, has := clause["order"]; has {
		if i+1 >= len(toks) || toks[i+1].Value != "by" {
			return nil
		}
		for _, part := range splitTopLevel(toks[i+2:next(i)], func(t token) bool { return t.Kind == tokPunct && t.Value == "," }) {
			o := vorder{}
			if n := len(part); n > 1 && part[n-1].Kind == tokWord && (part[n-1].Value == "asc" || part[n-1].Value == "desc") {
				o.desc = part[n-1].Value == "desc"
				part = part[:n-1]
			}
			// A bare name is an output column first, as in PostgreSQL,
			// e.g. DBeaver's "tc.relname as tabrelname ... ORDER BY tabrelname".
			if len(part) == 1 && (part[0].Kind == tokWord || part[0].Kind == tokIdent) {
				if it := q.outputColumn(part[0].Value); it != nil {
					o.ref = &vexpr{kind: vColumn, alias: it.alias, name: it.name}
					q.order = append(q.order, o)
					continue
				}
			}
			p := &vparser{toks: part}
			o.ref = p.parseOperand()
			if o.ref == nil || o.ref.kind != vColumn || !p.done() || !q.checkRefs(o.ref) {
				return nil
			}
			q.order = append(q.order, o)
		}
	}
	if i, has := clause["limit"]; has {
		if next(i) != i+2 || toks[i+1].Kind != tokNumber {
			return nil
		}
		n, err := strconv.Atoi(toks[i+1].Value)
		if err != nil {
			return nil
		}
		q.limit = n
	}
	cols := make([]Column, len(q.items))
	for i, it := range q.items {
		cols[i] = it.col
	}
	return &catalogQuery{
		cols: cols,
		run: func(s *session, params []any) (Result, *pgError) {
			rows, perr := q.run(s, params)
			if perr != nil {
				return nil, perr
			}
			return newStaticResult(cols, rows...), nil
		},
	}
}

// parseVFrom parses "rel [alias] {[INNER | LEFT [OUTER]] JOIN rel [alias] ON expr}".
func parseVFrom(toks []token) ([]vfrom, bool) {
	var ret []vfrom
	i := 0
	for {
		f := vfrom{}
		if len(ret) > 0 {
			switch {
			case i+1 < len(toks) && toks[i].Value == "join":
				i++
			case i+2 < len(toks) && toks[i].Value == "inner" && toks[i+1].Value == "join":
				i += 2
			case i+2 < len(toks) && toks[i].Value == "left" && toks[i+1].Value == "join":
				f.left, i = true, i+2
			case i+3 < len(toks) && toks[i].Value == "left" && toks[i+1].Value == "outer" && toks[i+2].Value == "join":
				f.left, i = true, i+3
			default:
				return nil, false
			}
		}
		if i+2 < len(toks) && toks[i].Value == "pg_catalog" && toks[i+1].Value == "." {
			i += 2
		}
		if i >= len(toks) || toks[i].Kind != tokWord {
			return nil, false
		}
		f.rel, f.alias = toks[i].Value, toks[i].Value
		if _, ok := vcatRelations[f.rel]; !ok {
			return nil, false
		}
		i++
		if i < len(toks) && toks[i].Value == "as" {
			i++
		}
		if i < len(toks) && toks[i].Kind == tokWord && !vfromKeywords[toks[i].Value] {
			f.alias = toks[i].Value
			i++
		}
		for _, o := range ret {
			if o.alias == f.alias {
				return nil, false
			}
		}
		if len(ret) > 0 {
			if i >= len(toks) || toks[i].Value != "on" {
				return nil, false
			}
			// The ON condition ends at the next join.
			j := i + 1
			depth := 0
			for ; j < len(toks); j++ {
				switch toks[j].Value {
				case "(":
					depth++
				case ")":
					depth--
				}
				if depth == 0 && toks[j].Kind == tokWord && (toks[j].Value == "join" || toks[j].Value == "inner" || toks[j].Value == "left") {
					break
				}
			}
			p := &vparser{toks: toks[i+1 : j]}
			f.on = p.parseOr()
			if f.on == nil || !p.done() {
				return nil, false
			}
			i = j
		}
		ret = append(ret, f)
		if i == len(toks) {
			break
		}
	}
	// Every reference in ON must be to a relation joined so far.
	for k := 1; k < len(ret); k++ {
		q := &vquery{from: ret[:k+1]}
		if !q.checkRefs(ret[k].on) {
			return nil, false
		}
	}
	return ret, true
}

var vfromKeywords = map[string]bool{"join": true, "inner": true, "left": true, "on": true, "outer": true}

// outputColumn returns the column reference item labeled name, if any.
func (q *vquery) outputColumn(name string) *vitem {
	for i, it := range q.items {
		if it.col.Name == name && it.expr == "" {
			return &q.items[i]
		}
	}
	return nil
}

func (q *vquery) relOf(alias string) []vcol {
	for _, f := range q.from {
		if f.alias == alias {
			return vcatRelations[f.rel]
		}
	}
	return nil
}

// resolve finds the alias of a column reference; an unqualified name belongs
// to the first relation that has the column.
func (q *vquery) resolve(alias, name string) (string, uint32, bool) {
	for _, f := range q.from {
		if alias != "" && f.alias != alias {
			continue
		}
		for _, c := range vcatRelations[f.rel] {
			if c.name == name {
				return f.alias, c.oid, true
			}
		}
		if alias != "" {
			return "", 0, false
		}
	}
	return "", 0, false
}

// checkRefs resolves the column references of e in place.
func (q *vquery) checkRefs(e *vexpr) bool {
	if e == nil {
		return true
	}
	if e.kind == vColumn {
		alias, _, ok := q.resolve(e.alias, e.name)
		if !ok {
			return false
		}
		e.alias = alias
	}
	for _, k := range e.kids {
		if !q.checkRefs(k) {
			return false
		}
	}
	return true
}

func (q *vquery) parseItems(toks []token) ([]vitem, bool) {
	var items []vitem
	for _, part := range splitTopLevel(toks, func(t token) bool { return t.Kind == tokPunct && t.Value == "," }) {
		switch {
		case len(part) == 1 && part[0].Value == "*":
			for _, f := range q.from {
				for _, c := range vcatRelations[f.rel] {
					items = append(items, vitem{col: Column{Name: c.name, OID: c.oid}, alias: f.alias, name: c.name})
				}
			}
			continue
		case len(part) == 3 && part[1].Value == "." && part[2].Value == "*":
			cols := q.relOf(part[0].Value)
			if cols == nil {
				return nil, false
			}
			for _, c := range cols {
				items = append(items, vitem{col: Column{Name: c.name, OID: c.oid}, alias: part[0].Value, name: c.name})
			}
			continue
		}
		expr, label := part, ""
		if n := len(part); n >= 2 && (part[n-1].Kind == tokWord || part[n-1].Kind == tokIdent) {
			switch prev := part[n-2]; {
			case prev.Kind == tokWord && prev.Value == "as":
				expr, label = part[:n-2], part[n-1].Value
			case prev.Kind != tokPunct || prev.Value == ")":
				expr, label = part[:n-1], part[n-1].Value
			}
		}
		p := &vparser{toks: expr}
		if ref := p.parseOperand(); ref != nil && ref.kind == vColumn && p.done() {
			alias, oid, ok := q.resolve(ref.alias, ref.name)
			if !ok {
				return nil, false
			}
			if label == "" {
				label = ref.name
			}
			items = append(items, vitem{col: Column{Name: label, OID: oid}, alias: alias, name: ref.name})
			continue
		}
		key := joinTokens(expr)
		x, ok := vcatExprs[key]
		if !ok {
			return nil, false
		}
		if label == "" {
			label = x.label
		}
		if label == "" {
			label = columnItemName(expr)
		}
		items = append(items, vitem{col: Column{Name: label, OID: x.oid}, expr: key})
	}
	return items, len(items) > 0
}

// run evaluates the query.
func (q *vquery) run(s *session, params []any) ([][]any, *pgError) {
	vc := &vcatRun{s: s, params: params}
	hints := q.hints(vc)
	rows := []vrow{{}}
	for i, f := range q.from {
		rel, perr := vc.relation(f.rel, hints[f.alias])
		if perr != nil {
			return nil, perr
		}
		var out []vrow
		for _, r := range rows {
			matched := false
			for _, jr := range rel {
				nr := make(vrow, len(r)+1)
				for k, v := range r {
					nr[k] = v
				}
				nr[f.alias] = jr
				if i == 0 || vc.eval(f.on, nr) == true {
					out = append(out, nr)
					matched = true
				}
			}
			if f.left && !matched {
				nr := make(vrow, len(r)+1)
				for k, v := range r {
					nr[k] = v
				}
				nr[f.alias] = nil
				out = append(out, nr)
			}
		}
		rows = out
	}
	var kept []vrow
	for _, r := range rows {
		if q.where == nil || vc.eval(q.where, r) == true {
			kept = append(kept, r)
		}
	}
	if len(q.order) > 0 {
		sort.SliceStable(kept, func(i, j int) bool {
			for _, o := range q.order {
				c := compareValues(vc.eval(o.ref, kept[i]), vc.eval(o.ref, kept[j]))
				if c != 0 {
					return (c < 0) != o.desc
				}
			}
			return false
		})
	}
	if q.limit >= 0 && len(kept) > q.limit {
		kept = kept[:q.limit]
	}
	out := make([][]any, len(kept))
	for i, r := range kept {
		row := make([]any, len(q.items))
		for j, it := range q.items {
			if it.expr != "" {
				row[j] = vcatExprs[it.expr].eval(s, r)
			} else {
				row[j] = r[it.alias][it.name]
			}
		}
		out[i] = row
	}
	return out, nil
}

// hints returns, per alias, the column values that a row must have: the
// "col = value" terms of the WHERE clause, propagated through the
// "a.x = b.y" terms of inner join conditions. They only limit the rows that
// are built; the full conditions are still evaluated.
func (q *vquery) hints(vc *vcatRun) map[string]map[string]any {
	hints := map[string]map[string]any{}
	set := func(alias, col string, v any) bool {
		if hints[alias] == nil {
			hints[alias] = map[string]any{}
		}
		if _, ok := hints[alias][col]; ok {
			return false
		}
		hints[alias][col] = v
		return true
	}
	var pairs [][2]*vexpr
	for _, t := range conjuncts(q.where) {
		if t.kind != vCompare || t.op != "=" {
			continue
		}
		a, b := t.kids[0], t.kids[1]
		if a.kind != vColumn {
			a, b = b, a
		}
		if a.kind != vColumn {
			continue
		}
		if b.kind == vColumn {
			pairs = append(pairs, [2]*vexpr{a, b})
			continue
		}
		if v := vc.eval(b, nil); v != nil {
			set(a.alias, a.name, v)
		}
	}
	for _, f := range q.from[1:] {
		if f.left {
			continue
		}
		for _, t := range conjuncts(f.on) {
			if t.kind == vCompare && t.op == "=" && t.kids[0].kind == vColumn && t.kids[1].kind == vColumn {
				pairs = append(pairs, [2]*vexpr{t.kids[0], t.kids[1]})
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for _, p := range pairs {
			for k := 0; k < 2; k++ {
				a, b := p[k], p[1-k]
				if v, ok := hints[a.alias][a.name]; ok && set(b.alias, b.name, v) {
					changed = true
				}
			}
		}
	}
	return hints
}

// conjuncts returns the terms of the top-level AND of e.
func conjuncts(e *vexpr) []*vexpr {
	if e == nil {
		return nil
	}
	if e.kind == vAnd {
		return append(conjuncts(e.kids[0]), conjuncts(e.kids[1])...)
	}
	return []*vexpr{e}
}

// vcatRun holds the state of one evaluation.
type vcatRun struct {
	s      *session
	params []any
	snap   *catalogSnapshot
	idx    []indexInfo // nil until loaded
}

func (vc *vcatRun) snapshot() (*catalogSnapshot, *pgError) {
	if vc.snap == nil {
		snap, perr := vc.s.snapshot()
		if perr != nil {
			return nil, perr
		}
		vc.snap = snap
	}
	return vc.snap, nil
}

// relation returns the rows of a virtual relation that may pass hint.
func (vc *vcatRun) relation(rel string, hint map[string]any) ([]metaRow, *pgError) {
	keep := func(r metaRow) bool {
		for col, v := range hint {
			if r[col] == nil || compareValues(r[col], v) != 0 {
				return false
			}
		}
		return true
	}
	var rows []metaRow
	var perr *pgError
	switch rel {
	case "pg_namespace":
		rows, perr = vc.namespaceRows()
	case "pg_class":
		rows, perr = vc.classRows(hint)
	case "pg_attribute":
		rows, perr = vc.attributeRows(hint)
	case "pg_type":
		rows = typeRows()
	case "pg_database":
		rows = []metaRow{vc.s.databaseRow()}
	case "pg_settings":
		rows = vc.s.settingRows()
	case "pg_index":
		rows, perr = vc.indexRows(hint)
	case "pg_constraint":
		rows, perr = vc.constraintRows(hint)
	case "pg_am":
		rows = amRows()
	case "pg_tables":
		rows, perr = vc.tablesViewRows()
	}
	if perr != nil {
		return nil, perr
	}
	var ret []metaRow
	for _, r := range rows {
		if keep(r) {
			ret = append(ret, r)
		}
	}
	return ret, nil
}

func (vc *vcatRun) namespaceRows() ([]metaRow, *pgError) {
	snap, perr := vc.snapshot()
	if perr != nil {
		return nil, perr
	}
	var rows []metaRow
	for _, sc := range snap.allSchemas(vc.s.currentSchema()) {
		rows = append(rows, metaRow{"oid": sc.oid, "nspname": sc.name, "nspowner": roleOid(sc.uid)})
	}
	return rows, nil
}

// tablesViewRows are the rows of the pg_tables view. The owner of a table
// is the user that its schema is named after.
func (vc *vcatRun) tablesViewRows() ([]metaRow, *pgError) {
	snap, perr := vc.snapshot()
	if perr != nil {
		return nil, perr
	}
	idx, perr := vc.indexes()
	if perr != nil {
		return nil, perr
	}
	rows := make([]metaRow, len(snap.tables))
	for i, t := range snap.tables {
		hasIndex := false
		for _, ix := range idx {
			if ix.tableID == t.id {
				hasIndex = true
				break
			}
		}
		rows[i] = metaRow{
			"schemaname": t.schema, "tablename": pgColumnName(t.name), "tableowner": t.schema,
			"hasindexes": hasIndex, "hasrules": false, "hastriggers": false, "rowsecurity": false,
		}
	}
	return rows, nil
}

// hintTables returns the tables that may pass the oid / namespace hints.
func (vc *vcatRun) hintTables(oidCol, nsCol string, hint map[string]any) ([]tableInfo, *pgError) {
	snap, perr := vc.snapshot()
	if perr != nil {
		return nil, perr
	}
	var ret []tableInfo
	for _, t := range snap.tables {
		if v, ok := hint[oidCol]; ok && compareValues(uint32(t.id), v) != 0 {
			continue
		}
		if v, ok := hint[nsCol]; ok && compareValues(userSchemaOid(t.uid), v) != 0 {
			continue
		}
		ret = append(ret, t)
	}
	return ret, nil
}

func (vc *vcatRun) classRows(hint map[string]any) ([]metaRow, *pgError) {
	tables, perr := vc.hintTables("oid", "relnamespace", hint)
	if perr != nil {
		return nil, perr
	}
	rows := make([]metaRow, len(tables))
	for i, t := range tables {
		rows[i] = metaRow{
			"oid": uint32(t.id), "relname": pgColumnName(t.name), "relnamespace": userSchemaOid(t.uid),
			"reltype": uint32(0), "reloftype": uint32(0), "relowner": roleOid(t.uid), "relam": uint32(2),
			"relfilenode": uint32(t.id), "reltablespace": uint32(0), "relpages": int32(0),
			"reltuples": float32(-1), "relallvisible": int32(0), "reltoastrelid": uint32(0),
			"relhasindex": false, "relisshared": false, "relpersistence": "p", "relkind": "r",
			"relnatts": int16(0), "relchecks": int16(0), "relhasrules": false, "relhastriggers": false,
			"relhassubclass": false, "relrowsecurity": false, "relforcerowsecurity": false,
			"relispopulated": true, "relreplident": "d", "relispartition": false, "relrewrite": uint32(0),
			"relfrozenxid": "0", "relminmxid": "1",
		}
	}
	idx, perr := vc.indexes()
	if perr != nil {
		return nil, perr
	}
	for _, r := range rows {
		for _, ix := range idx {
			if r["oid"] == uint32(ix.tableID) {
				r["relhasindex"] = true
				break
			}
		}
	}
	if v, ok := hint["relkind"]; ok && compareValues("i", v) != 0 {
		return rows, nil
	}
	irows, perr := vc.indexClassRows(hint)
	if perr != nil {
		return nil, perr
	}
	return append(rows, irows...), nil
}

func (vc *vcatRun) attributeRows(hint map[string]any) ([]metaRow, *pgError) {
	tables, perr := vc.hintTables("attrelid", "", hint)
	if perr != nil {
		return nil, perr
	}
	cols, perr := vc.s.columnsOf(tables)
	if perr != nil {
		return nil, perr
	}
	var rows []metaRow
	for i, t := range tables {
		for _, c := range cols[i] {
			pt := c.pgType()
			typ := typeByOid(pt.OID)
			ndims := int16(0)
			if typ != nil && typ.category == "A" {
				ndims = 1
			}
			r := metaRow{
				"attrelid": uint32(t.id), "attname": pgColumnName(c.name), "atttypid": pt.OID,
				"attlen": typeLen(pt), "attnum": int16(c.pos), "attcacheoff": int32(-1),
				"atttypmod": pt.TypeMod, "attndims": ndims, "attcompression": "",
				"attnotnull": c.notNull(), "atthasdef": false, "atthasmissing": false,
				"attidentity": c.identity(), "attgenerated": "", "attisdropped": false, "attislocal": true,
				"attinhcount": int16(0), "attcollation": uint32(0),
			}
			if typ != nil {
				r["attbyval"], r["attalign"], r["attstorage"], r["attcollation"] = typ.byval, typ.align, typ.storage, typ.collation
			}
			rows = append(rows, r)
		}
	}
	return rows, nil
}

// columnsOf returns the columns of each table, reading M$SYS_COLUMNS once
// when there are several tables.
func (s *session) columnsOf(tables []tableInfo) ([][]columnInfo, *pgError) {
	ret := make([][]columnInfo, len(tables))
	if len(tables) == 1 {
		cols, perr := s.tableColumns(tables[0])
		ret[0] = cols
		return ret, perr
	}
	if len(tables) == 0 {
		return ret, nil
	}
	rows, perr := s.columnRows(tables[0], true)
	if perr != nil {
		return nil, perr
	}
	byID := map[int64][][]any{}
	for _, r := range rows {
		if len(r) < 8 {
			continue
		}
		if id, ok := catalogInt(r[0]); ok {
			byID[id] = append(byID[id], r[1:])
		}
	}
	for i, t := range tables {
		ret[i] = parseColumns(t, byID[t.id])
	}
	return ret, nil
}

// databaseRow is the pg_database row of the database.
func (s *session) databaseRow() metaRow {
	return metaRow{
		"oid": databaseOid, "datname": s.database, "datdba": roleOid(sysUserID), "encoding": int32(6),
		"datlocprovider": "c", "datistemplate": false, "datallowconn": true, "dathasloginevt": false,
		"datconnlimit": int32(-1), "datfrozenxid": "0", "datminmxid": "1", "dattablespace": uint32(1663),
		"datcollate": "C", "datctype": "C",
	}
}

// settingNames are the rows of pg_settings.
var settingNames = []string{
	"application_name", "block_size", "client_encoding", "DateStyle", "default_transaction_isolation",
	"default_transaction_read_only", "extra_float_digits", "idle_in_transaction_session_timeout",
	"integer_datetimes", "IntervalStyle", "is_superuser", "lock_timeout", "max_identifier_length",
	"max_index_keys", "search_path", "server_encoding", "server_version", "server_version_num",
	"standard_conforming_strings", "statement_timeout", "TimeZone", "transaction_isolation",
}

func (s *session) settingRows() []metaRow {
	rows := make([]metaRow, 0, len(settingNames))
	for _, name := range settingNames {
		v, ok := s.paramValue(name)
		if !ok {
			v = pgSettings[name]
		}
		reset := v
		if name == "search_path" {
			reset = defaultSearchPath
		}
		rows = append(rows, metaRow{
			"name": name, "setting": v, "category": "Client Connection Defaults", "context": "user",
			"vartype": "string", "source": "default", "boot_val": reset, "reset_val": reset,
			"pending_restart": false,
		})
	}
	return rows
}

// pgTypeRow is a row of pg_type.
type pgTypeRow struct {
	oid       uint32
	name      string
	len       int16
	byval     bool
	category  string
	preferred bool
	elem      uint32
	array     uint32
	io        string // prefix of the input/output/receive/send functions, e.g. "bool", "json_", "array_"
	modio     string // prefix of the typmod functions, or ""
	align     string
	storage   string
	collation uint32
	desc      string
}

// pgBaseTypes are the built-in types that Machbase values and the catalog
// intercepts use. Their array types are added by typeRows.
var pgBaseTypes = []pgTypeRow{
	{oid: oidBool, name: "bool", len: 1, byval: true, category: "B", preferred: true, array: 1000, io: "bool", align: "c", storage: "p", desc: "boolean, format 't'/'f'"},
	{oid: oidBytea, name: "bytea", len: -1, category: "U", array: 1001, io: "bytea", align: "i", storage: "x", desc: "variable-length string, binary values escaped"},
	{oid: oidChar, name: "char", len: 1, byval: true, category: "Z", array: 1002, io: "char", align: "c", storage: "p", desc: "single character"},
	{oid: oidName, name: "name", len: 64, category: "S", elem: oidChar, array: 1003, io: "name", align: "c", storage: "p", collation: 950, desc: "63-byte type for storing system identifiers"},
	{oid: oidInt8, name: "int8", len: 8, byval: true, category: "N", array: oidInt8Array, io: "int8", align: "d", storage: "p", desc: "~18 digit integer, 8-byte storage"},
	{oid: oidInt2, name: "int2", len: 2, byval: true, category: "N", array: oidInt2Array, io: "int2", align: "s", storage: "p", desc: "-32 thousand to 32 thousand, 2-byte storage"},
	{oid: oidInt4, name: "int4", len: 4, byval: true, category: "N", array: oidInt4Array, io: "int4", align: "i", storage: "p", desc: "-2 billion to 2 billion integer, 4-byte storage"},
	{oid: oidText, name: "text", len: -1, category: "S", preferred: true, array: oidTextArray, io: "text", align: "i", storage: "x", collation: 100, desc: "variable-length string, no limit specified"},
	{oid: oidOID, name: "oid", len: 4, byval: true, category: "N", preferred: true, array: oidOIDArray, io: "oid", align: "i", storage: "p", desc: "object identifier(oid), maximum 4 billion"},
	{oid: oidJSON, name: "json", len: -1, category: "U", array: 199, io: "json_", align: "i", storage: "x", desc: "JSON stored as text"},
	{oid: oidCidr, name: "cidr", len: -1, category: "I", array: 651, io: "cidr_", align: "i", storage: "m", desc: "network IP address/netmask, network address"},
	{oid: oidFloat4, name: "float4", len: 4, byval: true, category: "N", array: oidFloat4Array, io: "float4", align: "i", storage: "p", desc: "single-precision floating point number, 4-byte storage"},
	{oid: oidFloat8, name: "float8", len: 8, byval: true, category: "N", preferred: true, array: oidFloat8Array, io: "float8", align: "d", storage: "p", desc: "double-precision floating point number, 8-byte storage"},
	{oid: oidInet, name: "inet", len: -1, category: "I", preferred: true, array: 1041, io: "inet_", align: "i", storage: "m", desc: "IP address/netmask, host address, netmask optional"},
	{oid: oidBpchar, name: "bpchar", len: -1, category: "S", array: 1014, io: "bpchar", modio: "bpchar", align: "i", storage: "x", collation: 100, desc: "'char(length)' blank-padded string, fixed storage length"},
	{oid: oidVarchar, name: "varchar", len: -1, category: "S", array: 1015, io: "varchar", modio: "varchar", align: "i", storage: "x", collation: 100, desc: "'varchar(length)' non-blank-padded string, variable storage length"},
	{oid: oidDate, name: "date", len: 4, byval: true, category: "D", array: 1182, io: "date_", align: "i", storage: "p", desc: "date"},
	{oid: oidTime, name: "time", len: 8, byval: true, category: "D", array: 1183, io: "time_", modio: "time", align: "d", storage: "p", desc: "time of day"},
	{oid: oidTimestamp, name: "timestamp", len: 8, byval: true, category: "D", array: 1115, io: "timestamp_", modio: "timestamp", align: "d", storage: "p", desc: "date and time"},
	{oid: oidTimestamptz, name: "timestamptz", len: 8, byval: true, category: "D", preferred: true, array: 1185, io: "timestamptz_", modio: "timestamptz", align: "d", storage: "p", desc: "date and time with time zone"},
	{oid: oidNumeric, name: "numeric", len: -1, category: "N", array: oidNumericArr, io: "numeric_", modio: "numeric", align: "i", storage: "m", desc: "'numeric(precision, scale)' arbitrary precision number"},
	{oid: oidUUID, name: "uuid", len: 16, category: "U", array: 2951, io: "uuid_", align: "c", storage: "p", desc: "UUID"},
	{oid: oidJSONB, name: "jsonb", len: -1, category: "U", array: 3807, io: "jsonb_", align: "i", storage: "x", desc: "Binary JSON"},
}

// pgTypes are the base types and their array types.
var pgTypes = func() []pgTypeRow {
	ret := append([]pgTypeRow(nil), pgBaseTypes...)
	for _, b := range pgBaseTypes {
		align := "i"
		if b.align == "d" {
			align = "d"
		}
		ret = append(ret, pgTypeRow{oid: b.array, name: "_" + b.name, len: -1, category: "A", elem: b.oid,
			io: "array_", modio: b.modio, align: align, storage: "x", collation: b.collation})
	}
	sort.Slice(ret, func(i, j int) bool { return ret[i].oid < ret[j].oid })
	return ret
}()

func typeByOid(oid uint32) *pgTypeRow {
	for i := range pgTypes {
		if pgTypes[i].oid == oid {
			return &pgTypes[i]
		}
	}
	return nil
}

func typeRows() []metaRow {
	rows := make([]metaRow, len(pgTypes))
	for i, t := range pgTypes {
		r := metaRow{
			"oid": t.oid, "typname": t.name, "typnamespace": oidPgCatalogNamespace, "typowner": roleOid(sysUserID),
			"typlen": t.len, "typbyval": t.byval, "typtype": "b", "typcategory": t.category,
			"typispreferred": t.preferred, "typisdefined": true, "typdelim": ",", "typrelid": uint32(0),
			"typsubscript": "-", "typelem": t.elem, "typarray": t.array,
			"typinput": t.io + "in", "typoutput": t.io + "out", "typreceive": t.io + "recv", "typsend": t.io + "send",
			"typmodin": "-", "typmodout": "-", "typanalyze": "-", "typalign": t.align, "typstorage": t.storage,
			"typnotnull": false, "typbasetype": uint32(0), "typtypmod": int32(-1), "typndims": int32(0),
			"typcollation": t.collation,
		}
		if t.modio != "" {
			r["typmodin"], r["typmodout"] = t.modio+"typmodin", t.modio+"typmodout"
		}
		if t.category == "A" {
			r["typanalyze"], r["typsubscript"] = "array_typanalyze", "array_subscript_handler"
		} else if t.oid == oidName {
			r["typsubscript"] = "raw_array_subscript_handler"
		} else if t.oid == oidJSONB {
			r["typsubscript"] = "jsonb_subscript_handler"
		}
		rows[i] = r
	}
	return rows
}
