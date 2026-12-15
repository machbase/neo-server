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

// indexKind uses the name convention only on legacy servers.
func indexKind(name, kind string, legacy bool) string {
	switch {
	case strings.EqualFold(kind, "PRIMARY"):
		return "p"
	case strings.EqualFold(kind, "UNIQUE"):
		return "u"
	case legacy && strings.HasPrefix(strings.ToUpper(name), "__PK_IDX_"):
		return "p"
	}
	return ""
}

type tagProjection struct {
	tableID int64
	columns map[int64]int64
}

// The META table is hidden. Only columns with an explicit user-facing
// mapping may occur in a projected index.
func (s *session) tagProjections(scope string, visible map[int64]tableInfo) (map[int64]*tagProjection, *pgError) {
	rows, err := s.queryRows(context.Background(), "SELECT TABLE_ID, META_TABLE_ID, COLUMN_ID, META_COLUMN_ID, COLUMN_ROLE FROM M$SYS_TAG_COLUMNS"+scope)
	if err != nil {
		return nil, err
	}
	ret := map[int64]*tagProjection{}
	for _, r := range rows {
		if len(r) < 5 {
			continue
		}
		tid, tableOK := catalogInt(r[0])
		mid, metaOK := catalogInt(r[1])
		cid, colOK := catalogInt(r[2])
		mcid, metaColOK := catalogInt(r[3])
		if !tableOK || !metaOK || !colOK || !metaColOK || visible[tid].typ != 6 {
			continue
		}
		switch valueString(r[4], nil) {
		case "TAG_NAME", "METADATA":
		default:
			continue
		}
		if ret[mid] == nil {
			ret[mid] = &tagProjection{tableID: tid, columns: map[int64]int64{}}
		}
		ret[mid].columns[mcid] = cid
	}
	return ret, nil
}

// Each snapshot is scoped to the current database. Even within it, Cluster
// can use index ID zero for the primary indexes of several different tables.
func (s *session) loadIndexes(tables []tableInfo) ([]indexInfo, *pgError) {
	if len(tables) == 0 {
		return nil, nil
	}
	ctx := context.Background()
	visible := make(map[int64]tableInfo, len(tables))
	hasTag := false
	for _, t := range tables {
		visible[t.id] = t
		hasTag = hasTag || t.typ == 6
	}
	scope := ""
	if tables[0].databaseID > 0 {
		scope = " WHERE DATABASE_ID = " + strconv.FormatInt(tables[0].databaseID, 10)
	}
	_, explicit := s.catalogCapabilities()
	var tags map[int64]*tagProjection
	if explicit && hasTag {
		var e *pgError
		tags, e = s.tagProjections(scope, visible)
		if e != nil {
			return nil, e
		}
	}
	rows, perr := s.queryRows(ctx, "SELECT ID, NAME, TABLE_ID, TYPE, RDB_KIND FROM M$SYS_INDEXES"+scope)
	if perr != nil {
		if explicit || perr.Code != codeUndefinedColumn {
			return nil, perr
		}
		rows, perr = s.queryRows(ctx, "SELECT ID, NAME, TABLE_ID, TYPE FROM M$SYS_INDEXES"+scope)
		if perr != nil {
			return nil, perr
		}
	}
	type indexKey struct{ table, id int64 }
	type keyCol struct{ col, ord int64 }
	keys := map[indexKey][]keyCol{}
	// Pre-4.0.3 catalogs lack database scoping and use global index IDs.
	fields := "INDEX_ID, COL_ID, ORDINAL_POSITION"
	if scope != "" {
		fields += ", TABLE_ID"
	}
	columns, perr := s.queryRows(ctx, "SELECT "+fields+" FROM M$SYS_INDEX_COLUMNS"+scope)
	if perr != nil {
		return nil, perr
	}
	for _, r := range columns {
		if len(r) < 3 {
			continue
		}
		id, idOK := catalogInt(r[0])
		col, colOK := catalogInt(r[1])
		ord, ordOK := catalogInt(r[2])
		if !idOK || !colOK || !ordOK {
			continue
		}
		k := indexKey{id: id}
		if scope != "" {
			if len(r) < 4 {
				continue
			}
			var ok bool
			if k.table, ok = catalogInt(r[3]); !ok {
				continue
			}
		}
		keys[k] = append(keys[k], keyCol{col, ord})
	}
	var out []indexInfo
	for _, r := range rows {
		if len(r) < 4 {
			continue
		}
		id, idOK := catalogInt(r[0])
		tid, tableOK := catalogInt(r[2])
		if !idOK || !tableOK {
			continue
		}
		tag := tags[tid]
		table, ok := visible[tid]
		if !ok && tag == nil {
			continue
		}
		ix := indexInfo{id: id, name: valueString(r[1], nil), tableID: tid}
		ix.typ, _ = catalogInt(r[3])
		kind := ""
		if len(r) > 4 && r[4] != nil {
			kind = strings.TrimSpace(valueString(r[4], nil))
		}
		if tag != nil {
			// META uniqueness applies only to sensor records, never measurements.
			ix.tableID = tag.tableID
		} else if table.typ != 6 {
			ix.kind = indexKind(ix.name, kind, !explicit)
		}
		k := indexKey{id: id}
		if scope != "" {
			k.table = tid
		}
		parts := keys[k]
		if len(parts) == 0 {
			continue
		}
		sort.SliceStable(parts, func(i, j int) bool { return parts[i].ord < parts[j].ord })
		for _, p := range parts {
			col := p.col
			if tag != nil {
				mapped, ok := tag.columns[col]
				if !ok {
					break
				}
				col = mapped
			}
			ix.colIDs = append(ix.colIDs, col)
		}
		if len(ix.colIDs) == len(parts) {
			out = append(out, ix)
		}
	}
	assignIndexOIDs(out, visible)
	return out, nil
}

// Preserve unique, nonzero native OIDs. Allocate replacements in a stable
// order for table-local IDs, avoiding relation and constraint collisions.
func assignIndexOIDs(idx []indexInfo, tables map[int64]tableInfo) {
	sort.Slice(idx, func(i, j int) bool {
		a, b := idx[i], idx[j]
		if a.id != b.id {
			return a.id < b.id
		}
		if a.tableID != b.tableID {
			return a.tableID < b.tableID
		}
		return a.name < b.name
	})
	used := make(map[int64]bool, len(tables)+len(idx))
	for id := range tables {
		used[id] = true
	}
	for _, ix := range idx {
		used[ix.id] = true
	}
	seen := map[int64]bool{}
	for i := range idx {
		ix := &idx[i]
		_, table := tables[ix.id]
		if ix.id <= 0 || ix.id >= int64(constraintOidBase) || table || seen[ix.id] {
			id := int64(1<<28) | (ix.tableID & ((1 << 28) - 1))
			for used[id] {
				id++
			}
			ix.id = id
			used[id] = true
		}
		seen[ix.id] = true
	}
}

// indexes returns the indexes of the visible tables, read once per run.
func (vc *vcatRun) indexes() ([]indexInfo, *pgError) {
	if vc.idx == nil {
		snap, perr := vc.snapshot()
		if perr != nil {
			return nil, perr
		}
		vc.idx, perr = vc.s.loadIndexes(snap.tables)
		if perr != nil {
			return nil, perr
		}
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
