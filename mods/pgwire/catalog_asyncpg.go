package pgwire

import (
	"fmt"
	"strings"
)

// asyncpg looks up the parameter and result types that it has no codec for.
// The only such type of the listener is the unspecified parameter type (0)
// that STRING parameters are reported with, so the lookup answers it as a
// domain over text: asyncpg then binds those parameters as str.

// asyncpgTypeColumns are the output columns of asyncpg's
// INTRO_LOOKUP_TYPES query ("SELECT DISTINCT *, ... FROM typeinfo_tree").
var asyncpgTypeColumns = []Column{
	{Name: "oid", OID: oidOID},
	{Name: "ns", OID: oidName},
	{Name: "name", OID: oidName},
	{Name: "kind", OID: oidChar},
	{Name: "basetype", OID: oidOID},
	{Name: "elemtype", OID: oidOID},
	{Name: "elemdelim", OID: oidChar},
	{Name: "range_subtype", OID: oidOID},
	{Name: "attrtypoids", OID: oidOIDArray},
	{Name: "attrnames", OID: oidTextArray},
	{Name: "depth", OID: oidInt4},
	{Name: "basetype_name", OID: oidText},
	{Name: "elemtype_name", OID: oidText},
	{Name: "range_subtype_name", OID: oidText},
}

// matchAsyncpgTypes recognizes asyncpg's type introspection query. q is the
// normalized query text.
func matchAsyncpgTypes(q string) *catalogQuery {
	if !strings.HasPrefix(q, "with recursive typeinfo_tree ( oid , ns , name , kind , basetype ,") ||
		!strings.Contains(q, " = any ( $ 1 :: oid [ ] ) ") {
		return nil
	}
	return &catalogQuery{
		cols:      asyncpgTypeColumns,
		paramOIDs: []uint32{oidOIDArray},
		run: func(s *session, params []any) (Result, *pgError) {
			var rows [][]any
			if len(params) > 0 {
				if oids, ok := params[0].([]any); ok {
					for _, o := range oids {
						if n, ok := toInt64(o); ok && n == int64(oidUnspecified) {
							rows = append(rows, []any{uint32(oidUnspecified), "pg_catalog", "unspecified", "d",
								oidText, nil, nil, nil, nil, nil, int32(0), "text", nil, nil})
							break
						}
					}
				}
			}
			return newStaticResult(asyncpgTypeColumns, rows...), nil
		},
	}
}

// matchAsyncpgJit recognizes the jit query that asyncpg sends before the
// type introspection. JIT does not exist, so it is reported as "off". An
// error would abort the transaction block that the introspection runs in.
func matchAsyncpgJit(q string) *catalogQuery {
	if !strings.HasPrefix(q, "select current_setting ( jit ) as cur , set_config ( jit , off , false ) as new") {
		return nil
	}
	cols := []Column{textColumn("cur"), textColumn("new")}
	return &catalogQuery{
		cols: cols,
		run: func(s *session, params []any) (Result, *pgError) {
			return newStaticResult(cols, []any{"off", "off"}), nil
		},
	}
}

// matchAsyncpgMogrify recognizes the query that asyncpg uses to inline the
// arguments of copy_from_query():
//
//	SELECT quote_literal($1::"pg_catalog"."int4"::text), ...
//
// Each argument is returned as a quoted literal of its text form.
func matchAsyncpgMogrify(toks []token) *catalogQuery {
	toks = trimSemicolon(toks)
	if len(toks) < 2 || toks[0].Kind != tokWord || toks[0].Value != "select" {
		return nil
	}
	var oids []uint32
	pattern := []string{"quote_literal", "(", "$", "#", "::", "\"", ".", "\"", "::", "text", ")"}
	for i := 1; i < len(toks); {
		if len(oids) > 0 {
			if toks[i].Kind != tokPunct || toks[i].Value != "," {
				return nil
			}
			i++
		}
		if i+len(pattern) > len(toks) {
			return nil
		}
		var typeName string
		for k, p := range pattern {
			t := toks[i+k]
			switch p {
			case "#":
				if t.Kind != tokNumber || t.Value != fmt.Sprint(len(oids)+1) {
					return nil
				}
			case "\"":
				if t.Kind != tokIdent {
					return nil
				}
				typeName = t.Value
			default:
				if t.Value != p || t.Kind == tokString || t.Kind == tokIdent {
					return nil
				}
			}
		}
		oid, ok := castTypes[typeName]
		if !ok {
			oid = oidText
		}
		oids = append(oids, oid)
		i += len(pattern)
	}
	cols := make([]Column, len(oids))
	for i := range cols {
		cols[i] = textColumn("quote_literal")
	}
	return &catalogQuery{
		cols:      cols,
		paramOIDs: oids,
		run: func(s *session, params []any) (Result, *pgError) {
			te := textEncoder{loc: s.params.loc}
			row := make([]any, len(cols))
			for i := range row {
				if i >= len(params) || params[i] == nil {
					continue
				}
				b, err := te.encode(params[i])
				if err != nil {
					return nil, newError(codeInvalidParameterValue, "cannot format parameter $%d: %v", i+1, err)
				}
				row[i] = "'" + strings.ReplaceAll(string(b), "'", "''") + "'"
			}
			return newStaticResult(cols, row), nil
		},
	}
}
