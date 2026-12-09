package pgwire

import (
	"context"
	"sort"
	"strconv"
	"strings"
)

// This file builds the pg_index, pg_constraint and pg_am rows and the index
// rows of pg_class from M$SYS_INDEXES and M$SYS_INDEX_COLUMNS, and answers
// pg_get_indexdef() and pg_get_constraintdef().
//
// Machbase index ids and table ids come from one sequence, so the index id is
// the oid of the index relation. A PRIMARY KEY or UNIQUE index is also a
// pg_constraint row with the oid constraintOidBase + index id. Tag tables
// have no index rows: their indexes belong to the hidden _<TABLE>_META table,
// and the tag name is not unique among the rows of the table.

const (
	// constraintOidBase + index id is the oid of a constraint.
	constraintOidBase uint32 = 1 << 29
	// Access methods of pg_am.
	amHeapOid  uint32 = 2
	amBtreeOid uint32 = 403

	// M$SYS_INDEXES.TYPE of a KEYWORD index.
	indexTypeKeyword = 9
)

// indexInfo is an index of a visible table.
type indexInfo struct {
	id      int64
	name    string
	tableID int64
	typ     int64
	kind    string  // "p" primary key, "u" unique, "" other
	colIDs  []int64 // M$SYS_COLUMNS.ID of the key columns, in key order
}

func (ix indexInfo) oid() uint32 { return uint32(ix.id) }

func (ix indexInfo) constraintOid() uint32 { return constraintOidBase + uint32(ix.id) }

// indexKind classifies an index: transaction tables report PRIMARY and
// UNIQUE in RDB_KIND, while the primary key index of a volatile or lookup
// table only has the __PK_IDX_ name prefix.
func indexKind(name, rdbKind string) string {
	switch {
	case strings.EqualFold(rdbKind, "PRIMARY"), strings.HasPrefix(strings.ToUpper(name), "__PK_IDX_"):
		return "p"
	case strings.EqualFold(rdbKind, "UNIQUE"):
		return "u"
	}
	return ""
}

// loadIndexes reads the indexes of the given tables. Machbase versions
// without M$SYS_INDEXES.RDB_KIND only report the primary keys of volatile
// and lookup tables. When the index metadata cannot be read, e.g. for lack
// of privileges, there are no indexes rather than a failing navigator.
func (s *session) loadIndexes(tables []tableInfo) []indexInfo {
	ctx := context.Background()
	visible := make(map[int64]bool, len(tables))
	for _, t := range tables {
		visible[t.id] = true
	}
	rows, perr := s.queryRows(ctx, "SELECT ID, NAME, TABLE_ID, TYPE, RDB_KIND FROM M$SYS_INDEXES")
	if perr != nil {
		if rows, perr = s.queryRows(ctx, "SELECT ID, NAME, TABLE_ID, TYPE FROM M$SYS_INDEXES"); perr != nil {
			return nil
		}
	}
	byID := map[int64]*indexInfo{}
	var ret []*indexInfo
	for _, r := range rows {
		if len(r) < 4 {
			continue
		}
		id, ok1 := catalogInt(r[0])
		tid, ok2 := catalogInt(r[2])
		if !ok1 || !ok2 || !visible[tid] {
			continue
		}
		ix := &indexInfo{id: id, name: valueString(r[1], nil), tableID: tid}
		ix.typ, _ = catalogInt(r[3])
		rdbKind := ""
		if len(r) > 4 && r[4] != nil {
			rdbKind = strings.TrimSpace(valueString(r[4], nil))
		}
		ix.kind = indexKind(ix.name, rdbKind)
		byID[id] = ix
		ret = append(ret, ix)
	}
	if len(ret) == 0 {
		return nil
	}
	rows, perr = s.queryRows(ctx, "SELECT INDEX_ID, COL_ID, ORDINAL_POSITION FROM M$SYS_INDEX_COLUMNS")
	if perr != nil {
		return nil
	}
	type keyCol struct{ col, ord int64 }
	keys := map[int64][]keyCol{}
	for _, r := range rows {
		if len(r) < 3 {
			continue
		}
		id, ok1 := catalogInt(r[0])
		col, ok2 := catalogInt(r[1])
		ord, _ := catalogInt(r[2])
		if ok1 && ok2 && byID[id] != nil {
			keys[id] = append(keys[id], keyCol{col, ord})
		}
	}
	out := make([]indexInfo, 0, len(ret))
	for _, ix := range ret {
		kc := keys[ix.id]
		if len(kc) == 0 {
			continue
		}
		sort.SliceStable(kc, func(i, j int) bool { return kc[i].ord < kc[j].ord })
		for _, k := range kc {
			ix.colIDs = append(ix.colIDs, k.col)
		}
		out = append(out, *ix)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out
}

// indexes returns the indexes of the visible tables, read once per run.
func (vc *vcatRun) indexes() ([]indexInfo, *pgError) {
	if vc.idx == nil {
		snap, perr := vc.snapshot()
		if perr != nil {
			return nil, perr
		}
		vc.idx = vc.s.loadIndexes(snap.tables)
		if vc.idx == nil {
			vc.idx = []indexInfo{}
		}
	}
	return vc.idx, nil
}

func (vc *vcatRun) tableByID(id int64) (tableInfo, bool) {
	for _, t := range vc.snap.tables {
		if t.id == id {
			return t, true
		}
	}
	return tableInfo{}, false
}

// hintIndexes returns the indexes that may pass the index oid / table oid
// hints.
func (vc *vcatRun) hintIndexes(oidCol, tableCol string, hint map[string]any) ([]indexInfo, *pgError) {
	all, perr := vc.indexes()
	if perr != nil {
		return nil, perr
	}
	var ret []indexInfo
	for _, ix := range all {
		if v, ok := hint[oidCol]; ok && oidCol != "" && compareValues(ix.oid(), v) != 0 {
			continue
		}
		if v, ok := hint[tableCol]; ok && tableCol != "" && compareValues(uint32(ix.tableID), v) != 0 {
			continue
		}
		ret = append(ret, ix)
	}
	return ret, nil
}

// keyColumns returns the attnums of the key columns of each index, 0 for a
// column that is not visible, and the columns of their tables.
func (vc *vcatRun) keyColumns(idx []indexInfo) ([][]int16, map[int64][]columnInfo, *pgError) {
	var tables []tableInfo
	seen := map[int64]bool{}
	for _, ix := range idx {
		if t, ok := vc.tableByID(ix.tableID); ok && !seen[t.id] {
			seen[t.id] = true
			tables = append(tables, t)
		}
	}
	cols, perr := vc.s.columnsOf(tables)
	if perr != nil {
		return nil, nil, perr
	}
	byTable := make(map[int64][]columnInfo, len(tables))
	for i, t := range tables {
		byTable[t.id] = cols[i]
	}
	ret := make([][]int16, len(idx))
	for i, ix := range idx {
		nums := make([]int16, len(ix.colIDs))
		for k, cid := range ix.colIDs {
			for _, c := range byTable[ix.tableID] {
				if c.id == cid {
					nums[k] = int16(c.pos)
					break
				}
			}
		}
		ret[i] = nums
	}
	return ret, byTable, nil
}

// int2vector formats an int2vector / oidvector in the text format, "1 2".
func int2vector(nums []int16) string {
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = strconv.Itoa(int(n))
	}
	return strings.Join(parts, " ")
}

func zeroVector(n int) string {
	return strings.TrimSpace(strings.Repeat("0 ", n))
}

func (vc *vcatRun) indexClassRows(hint map[string]any) ([]metaRow, *pgError) {
	idx, perr := vc.hintIndexes("oid", "", hint)
	if perr != nil {
		return nil, perr
	}
	var rows []metaRow
	for _, ix := range idx {
		t, _ := vc.tableByID(ix.tableID)
		if v, ok := hint["relnamespace"]; ok && compareValues(userSchemaOid(t.uid), v) != 0 {
			continue
		}
		rows = append(rows, metaRow{
			"oid": ix.oid(), "relname": pgColumnName(ix.name), "relnamespace": userSchemaOid(t.uid),
			"reltype": uint32(0), "reloftype": uint32(0), "relowner": roleOid(t.uid), "relam": amBtreeOid,
			"relfilenode": ix.oid(), "reltablespace": uint32(0), "relpages": int32(0),
			"reltuples": float32(-1), "relallvisible": int32(0), "reltoastrelid": uint32(0),
			"relhasindex": false, "relisshared": false, "relpersistence": "p", "relkind": "i",
			"relnatts": int16(len(ix.colIDs)), "relchecks": int16(0), "relhasrules": false, "relhastriggers": false,
			"relhassubclass": false, "relrowsecurity": false, "relforcerowsecurity": false,
			"relispopulated": true, "relreplident": "n", "relispartition": false, "relrewrite": uint32(0),
			"relfrozenxid": "0", "relminmxid": "0",
		})
	}
	return rows, nil
}

func (vc *vcatRun) indexRows(hint map[string]any) ([]metaRow, *pgError) {
	idx, perr := vc.hintIndexes("indexrelid", "indrelid", hint)
	if perr != nil {
		return nil, perr
	}
	keys, _, perr := vc.keyColumns(idx)
	if perr != nil {
		return nil, perr
	}
	rows := make([]metaRow, len(idx))
	for i, ix := range idx {
		n := int16(len(ix.colIDs))
		rows[i] = metaRow{
			"indexrelid": ix.oid(), "indrelid": uint32(ix.tableID), "indnatts": n, "indnkeyatts": n,
			"indisunique": ix.kind != "", "indnullsnotdistinct": false, "indisprimary": ix.kind == "p",
			"indisexclusion": false, "indimmediate": true, "indisclustered": false, "indisvalid": true,
			"indcheckxmin": false, "indisready": true, "indislive": true, "indisreplident": false,
			"indkey": int2vector(keys[i]), "indcollation": zeroVector(len(ix.colIDs)),
			"indclass": zeroVector(len(ix.colIDs)), "indoption": zeroVector(len(ix.colIDs)),
		}
	}
	return rows, nil
}

func (vc *vcatRun) constraintRows(hint map[string]any) ([]metaRow, *pgError) {
	all, perr := vc.hintIndexes("", "conrelid", hint)
	if perr != nil {
		return nil, perr
	}
	var idx []indexInfo
	for _, ix := range all {
		if ix.kind == "" {
			continue
		}
		if v, ok := hint["oid"]; ok && compareValues(ix.constraintOid(), v) != 0 {
			continue
		}
		idx = append(idx, ix)
	}
	keys, _, perr := vc.keyColumns(idx)
	if perr != nil {
		return nil, perr
	}
	var rows []metaRow
	for i, ix := range idx {
		t, _ := vc.tableByID(ix.tableID)
		rows = append(rows, metaRow{
			"oid": ix.constraintOid(), "conname": pgColumnName(ix.name), "connamespace": userSchemaOid(t.uid),
			"contype": ix.kind, "condeferrable": false, "condeferred": false, "convalidated": true,
			"conrelid": uint32(ix.tableID), "contypid": uint32(0), "conindid": ix.oid(), "conparentid": uint32(0),
			"confrelid": uint32(0), "confupdtype": " ", "confdeltype": " ", "confmatchtype": " ",
			"conislocal": true, "coninhcount": int16(0), "connoinherit": true, "conkey": keys[i],
		})
	}
	return rows, nil
}

func amRows() []metaRow {
	return []metaRow{
		{"oid": amHeapOid, "amname": "heap", "amhandler": "heap_tableam_handler", "amtype": "t"},
		{"oid": amBtreeOid, "amname": "btree", "amhandler": "bthandler", "amtype": "i"},
	}
}

// matchDefinitionFunc recognizes "SELECT pg_get_indexdef(oid [, column,
// pretty])" and "SELECT pg_get_constraintdef(oid [, pretty])", which DBeaver
// sends for the DDL of indexes and constraints. The arguments are literals
// or parameters.
func matchDefinitionFunc(toks []token) *catalogQuery {
	rest, alias := splitColumnAlias(toks[1:])
	i := 0
	if len(rest) > 2 && rest[0].Value == "pg_catalog" && rest[1].Value == "." {
		i = 2
	}
	if i+3 > len(rest) || rest[i].Kind != tokWord || rest[i+1].Value != "(" || rest[len(rest)-1].Value != ")" {
		return nil
	}
	fn := rest[i].Value
	if fn != "pg_get_indexdef" && fn != "pg_get_constraintdef" {
		return nil
	}
	var args []*vexpr
	for _, part := range splitTopLevel(rest[i+2:len(rest)-1], func(t token) bool { return t.Kind == tokPunct && t.Value == "," }) {
		p := &vparser{toks: part}
		e := p.parseOperand()
		if e == nil || !p.done() || e.kind == vColumn {
			return nil
		}
		args = append(args, e)
	}
	if fn == "pg_get_indexdef" && len(args) != 1 && len(args) != 3 ||
		fn == "pg_get_constraintdef" && len(args) != 1 && len(args) != 2 {
		return nil
	}
	if alias == "" {
		alias = fn
	}
	cols := []Column{{Name: alias, OID: oidText}}
	return &catalogQuery{
		cols: cols,
		run: func(s *session, params []any) (Result, *pgError) {
			vc := &vcatRun{s: s, params: params}
			oid, ok := catalogInt(vc.eval(args[0], nil))
			if !ok {
				return newStaticResult(cols, []any{nil}), nil
			}
			col := int64(0)
			if fn == "pg_get_indexdef" && len(args) == 3 {
				col, _ = catalogInt(vc.eval(args[1], nil))
			}
			def, perr := vc.definition(fn, oid, col)
			if perr != nil {
				return nil, perr
			}
			return newStaticResult(cols, []any{def}), nil
		},
	}
}

// definition returns the DDL of an index or constraint, or nil (NULL) for
// an unknown oid like PostgreSQL. A column number > 0 of pg_get_indexdef
// selects the name of that key column.
func (vc *vcatRun) definition(fn string, oid, col int64) (any, *pgError) {
	all, perr := vc.indexes()
	if perr != nil {
		return nil, perr
	}
	var ix *indexInfo
	for i := range all {
		want := all[i].oid()
		if fn == "pg_get_constraintdef" {
			want = all[i].constraintOid()
			if all[i].kind == "" {
				continue
			}
		}
		if int64(want) == oid {
			ix = &all[i]
			break
		}
	}
	if ix == nil {
		return nil, nil
	}
	t, _ := vc.tableByID(ix.tableID)
	_, byTable, perr := vc.keyColumns([]indexInfo{*ix})
	if perr != nil {
		return nil, perr
	}
	names := make([]string, len(ix.colIDs))
	for k, cid := range ix.colIDs {
		names[k] = "?"
		for _, c := range byTable[ix.tableID] {
			if c.id == cid {
				names[k] = quoteIdent(pgColumnName(c.name))
				break
			}
		}
	}
	if col > 0 {
		if col > int64(len(names)) {
			return "", nil
		}
		return names[col-1], nil
	}
	keys := "(" + strings.Join(names, ", ") + ")"
	if fn == "pg_get_constraintdef" {
		if ix.kind == "p" {
			return "PRIMARY KEY " + keys, nil
		}
		return "UNIQUE " + keys, nil
	}
	kind := "INDEX"
	switch {
	case ix.typ == indexTypeKeyword:
		kind = "KEYWORD INDEX"
	case ix.kind != "":
		kind = "UNIQUE INDEX"
	}
	return "CREATE " + kind + " " + quoteIdent(pgColumnName(ix.name)) + " ON " +
		quoteIdent(t.schema) + "." + quoteIdent(pgColumnName(t.name)) + " " + keys, nil
}
