package pgwire

import (
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// pgAdmin 4 (psycopg3 driver) catalog queries. pgAdmin renders its SQL
// templates with literal object ids and sends them with the simple query
// protocol. The queries use CASE, scalar subqueries, EXISTS and joins that
// the virtual catalog does not evaluate, so they are recognized by
// fingerprints of the templates and answered from Machbase metadata.

// matchPgAdmin recognizes the pgAdmin catalog queries. q is the normalized
// text of toks (see joinTokens).
func matchPgAdmin(toks []token, q string) *catalogQuery {
	switch {
	case pgAdminCurrentDatabase(q):
		// Connection and Query Tool: the current database.
		return fixedQuery([]string{"did", "datname", "datallowconn", "serverencoding", "cancreate", "datistemplate"},
			map[string]uint32{"did": oidOID, "datname": oidName, "datallowconn": oidBool, "cancreate": oidBool, "datistemplate": oidBool},
			func(s *session) []metaRow {
				return []metaRow{{"did": databaseOid, "datname": s.database, "datallowconn": true,
					"serverencoding": encodingUTF8, "cancreate": false, "datistemplate": false}}
			})
	case strings.HasPrefix(q, "select roles . oid as id , roles . rolname as name , roles . rolsuper as is_superuser ,") &&
		strings.HasSuffix(q, " as can_signal_backend from pg_catalog . pg_roles as roles where rolname = current_user"):
		// Connection: the privileges of the login user.
		return fixedQuery([]string{"id", "name", "is_superuser", "can_create_role", "can_create_db", "can_signal_backend"},
			map[string]uint32{"id": oidOID, "name": oidName, "is_superuser": oidBool, "can_create_role": oidBool,
				"can_create_db": oidBool, "can_signal_backend": oidBool},
			func(s *session) []metaRow {
				return []metaRow{s.pgAdminRole()}
			})
	case strings.HasPrefix(q, "select case when usesuper then pg_catalog . pg_is_in_recovery ( ) else false end as inrecovery ,") &&
		strings.HasSuffix(q, " as isreplaypaused from pg_catalog . pg_user where usename = current_user"):
		// Connection: Machbase is never a standby.
		return fixedQuery([]string{"inrecovery", "isreplaypaused"},
			map[string]uint32{"inrecovery": oidBool, "isreplaypaused": oidBool},
			func(s *session) []metaRow { return []metaRow{{"inrecovery": false, "isreplaypaused": false}} })
	case strings.HasPrefix(q, "select case when ( select count ( extname ) from pg_catalog . pg_extension where extname = bdr ) > 0 then pgd") &&
		strings.HasSuffix(q, " else null end as type"):
		// Connection: no logical or BDR replication.
		return fixedQuery([]string{"type"}, nil,
			func(s *session) []metaRow { return []metaRow{{"type": nil}} })
	case strings.HasPrefix(q, "select db . oid as did , db . datname as name , ta . spcname as spcname , db . datallowconn ,") &&
		strings.Contains(q, " from pg_catalog . pg_database db left outer join pg_catalog . pg_tablespace ta "):
		// Database nodes. The filter "db.oid > last_system_oid" of
		// pgAdmin is ignored: the only database is a user database.
		return pgAdminDatabases(toks, q)
	case strings.HasPrefix(q, "select r . oid , r . rolname , r . rolcanlogin , r . rolsuper , d . description from pg_catalog . pg_roles r "):
		// Login/Group Roles nodes: the Machbase users.
		return pgAdminRoles(q)
	case strings.HasPrefix(q, "select db . oid as did , db . oid , db . datname as name , db . dattablespace as spcoid ,") &&
		strings.Contains(q, " from pg_catalog . pg_database db "):
		// Database properties.
		return pgAdminDatabaseProps(q)
	case strings.HasPrefix(q, "select nsp . oid , nsp . nspname as name , pg_catalog . has_schema_privilege ( nsp . oid , CREATE ) as can_create ,"):
		// Schema nodes.
		return pgAdminSchemas(toks, q, []string{"oid", "name", "can_create", "has_usage", "description"})
	case strings.HasPrefix(q, `select case when ( nspname like e pg\\_temp\\_% ) then 1 when ( nspname like e pg\\_% ) then 0 else 3 end as nsptyp ,`):
		// Schema properties.
		return pgAdminSchemas(toks, q, []string{"nsptyp", "name", "oid", "acl", "namespaceowner", "description",
			"can_create", "tblacl", "seqacl", "funcacl", "typeacl", "seclabels"})
	case strings.HasPrefix(q, "select nsp . nspname as schema_name , ( nsp . nspname = pg_catalog and exists ("):
		// Whether a schema is a catalog: user schemas never are.
		return pgAdminSchemas(toks, q, []string{"schema_name", "is_catalog", "db_support"})
	case strings.HasPrefix(q, "select rel . oid , rel . relname as name , ( select count ( * ) from pg_catalog . pg_trigger where tgrelid = rel . oid and tgisinternal = false ) as triggercount ,"):
		// Table nodes.
		return pgAdminTables(toks, q)
	case strings.HasPrefix(q, "select rel . oid , rel . relname as name , rel . reltablespace as spcoid , rel . relacl as relacl_str ,"):
		// Table properties.
		return pgAdminTables(toks, q)
	case strings.HasPrefix(q, "with inh_tables as ( select at . attname as name , ph . inhparent as inheritedid ,") &&
		strings.Contains(q, " from pg_catalog . pg_attribute att join pg_catalog . pg_type ty on ty . oid = atttypid "),
		strings.HasPrefix(q, "select distinct att . attname as name , att . attnum as oid , pg_catalog . format_type ( ty . oid , null ) as datatype ,"):
		// Column properties (also used by the table SQL) and column nodes.
		return pgAdminColumns(toks, q)
	case strings.HasPrefix(q, "select at . attname , at . attnum , ty . typname from pg_catalog . pg_attribute at ") &&
		strings.Contains(q, " con . contype = p "):
		// Primary key columns of the table edited by View/Edit Data.
		return pgAdminPrimaryKeys(toks, q)
	case strings.Contains(q, " from pg_catalog . pg_index idx join pg_catalog . pg_class cls on cls . oid = ") &&
		(strings.HasPrefix(q, "select cls . oid , cls . relname as name ,") ||
			strings.HasPrefix(q, "select distinct on ( cls . relname ) cls . oid , cls . relname as name ,")):
		// Index and index constraint (primary key, unique, exclusion)
		// nodes and properties.
		return pgAdminIndexes(toks, q)
	case strings.HasPrefix(q, "select * from ( select pg_catalog . pg_get_indexdef (") && strings.HasSuffix(q, " ) tmp order by dummy"):
		// Key columns of an index or index constraint.
		return pgAdminIndexColumns(q)
	case q == "select oid , pg_catalog . format_type ( oid , null ) as typname from pg_catalog . pg_type where oid = any ( $ 1 ) order by oid":
		// Query Tool and View/Edit Data: the names of the result types.
		return namedQuery([]string{"oid", "typname"}, map[string]uint32{"oid": oidOID},
			func(s *session, params []any) ([]metaRow, *pgError) {
				return pgAdminTypeNames(params), nil
			})
	case strings.HasPrefix(q, "select i . indexrelid , case i . indoption [ i . attnum - 1 ] when 0 then array [ ASC , NULLS LAST ]"):
		// Key column details of an index.
		return pgAdminIndexKeys(toks, q)
	}
	return nil
}

var pgAdminIndexDefRe = regexp.MustCompile(`pg_get_indexdef \( (\d+) , (\d+) , true \) as column , (\d+) as dummy`)

// pgAdminIndexColumns answers the union of pg_get_indexdef(oid, k, true)
// calls that lists the key columns of an index.
func pgAdminIndexColumns(q string) *catalogQuery {
	calls := pgAdminIndexDefRe.FindAllStringSubmatch(q, -1)
	if len(calls) == 0 {
		return nil
	}
	return namedQuery([]string{"column", "dummy"}, map[string]uint32{"column": oidText, "dummy": oidInt4},
		func(s *session, params []any) ([]metaRow, *pgError) {
			vc := &vcatRun{s: s}
			rows := make([]metaRow, 0, len(calls))
			for _, m := range calls {
				oid, _ := strconv.ParseInt(m[1], 10, 64)
				col, _ := strconv.ParseInt(m[2], 10, 64)
				dummy, _ := strconv.ParseInt(m[3], 10, 32)
				name, perr := vc.definition("pg_get_indexdef", oid, col)
				if perr != nil {
					return nil, perr
				}
				rows = append(rows, metaRow{"column": name, "dummy": int32(dummy)})
			}
			sort.SliceStable(rows, func(i, j int) bool { return rows[i]["dummy"].(int32) < rows[j]["dummy"].(int32) })
			return rows, nil
		})
}

// pgAdminCurrentDatabase reports whether q reads the current database, by
// name or by oid.
func pgAdminCurrentDatabase(q string) bool {
	q = strings.ReplaceAll(q, "pg_catalog . ", "")
	rest, ok := strings.CutPrefix(q, "select db . oid as did , db . datname , db . datallowconn ,"+
		" pg_encoding_to_char ( db . encoding ) as serverencoding , has_database_privilege ( db . oid , CREATE ) as cancreate ,"+
		" datistemplate from pg_database db where ")
	return ok && (rest == "db . datname = current_database ( )" || rest == "db . oid = "+strconv.Itoa(int(databaseOid)))
}

// pgAdminTableByName returns the visible table named name in the schema
// nsp. Both names are compared case-insensitively.
func (s *session) pgAdminTableByName(nsp, name string) (*catalogSnapshot, *tableInfo, *pgError) {
	snap, perr := s.snapshot()
	if perr != nil {
		return nil, nil, perr
	}
	for i := range snap.tables {
		t := &snap.tables[i]
		if strings.EqualFold(t.name, name) && strings.EqualFold(snap.users[t.uid], nsp) {
			return snap, t, nil
		}
	}
	return snap, nil, nil
}

// pgAdminRelation resolves the table filter of where: an oid after
// oidKey (if not empty), or a relation name after nameKey and a schema name after
// nspKey.
func (s *session) pgAdminRelation(where, oidKey, nameKey, nspKey string) (*catalogSnapshot, *tableInfo, *pgError) {
	if oidKey != "" {
		if tid, ok := numberAfter(where, oidKey); ok {
			return s.pgAdminTable(tid)
		}
	}
	name, ok1 := wordAfter(where, nameKey)
	nsp, ok2 := wordAfter(where, nspKey)
	if !ok1 || !ok2 {
		return nil, nil, nil
	}
	return s.pgAdminTableByName(nsp, name)
}

// wordAfter returns the token that follows key in q.
func wordAfter(q, key string) (string, bool) {
	i := strings.Index(q, key)
	if i < 0 {
		return "", false
	}
	rest := q[i+len(key):]
	if j := strings.IndexByte(rest, ' '); j >= 0 {
		rest = rest[:j]
	}
	return rest, rest != ""
}

// pgAdminPrimaryKeys answers the primary key columns of a table named by
// relation and schema name.
func pgAdminPrimaryKeys(toks []token, q string) *catalogQuery {
	where := whereClause(q)
	if !strings.Contains(where, " rel . relname = ") {
		return nil
	}
	return pgAdminQuery(toks, func(s *session) ([]metaRow, *pgError) {
		_, t, perr := s.pgAdminRelation(where, "", "rel . relname = ", "nsp . nspname = ")
		if perr != nil || t == nil {
			return nil, perr
		}
		cols, perr := s.tableColumns(*t)
		if perr != nil {
			return nil, perr
		}
		var rows []metaRow
		for _, c := range cols {
			if c.primaryKey() {
				rows = append(rows, metaRow{"attname": pgColumnName(c.name), "attnum": int16(c.pos),
					"typname": pgTypeName(c.pgType().OID)})
			}
		}
		return rows, nil
	})
}

// pgAdminTable returns the visible table whose oid is tid.
func (s *session) pgAdminTable(tid int64) (*catalogSnapshot, *tableInfo, *pgError) {
	snap, perr := s.snapshot()
	if perr != nil {
		return nil, nil, perr
	}
	for i := range snap.tables {
		if snap.tables[i].id == tid {
			return snap, &snap.tables[i], nil
		}
	}
	return snap, nil, nil
}

// pgAdminColumns answers the column nodes and properties of a table.
func pgAdminColumns(toks []token, q string) *catalogQuery {
	where := whereClause(q)
	if !strings.Contains(where, "att . attrelid = ") && !strings.Contains(where, " cl . relname = ") {
		return nil
	}
	attnum, byNum := numberAfter(where, "att . attnum = ")
	return pgAdminQuery(toks, func(s *session) ([]metaRow, *pgError) {
		_, t, perr := s.pgAdminRelation(where, "att . attrelid = ", " cl . relname = ", " na . nspname = ")
		if perr != nil || t == nil {
			return nil, perr
		}
		cols, perr := s.tableColumns(*t)
		if perr != nil {
			return nil, perr
		}
		var pk []int16
		for _, c := range cols {
			if c.primaryKey() {
				pk = append(pk, int16(c.pos))
			}
		}
		var rows []metaRow
		for _, c := range cols {
			if byNum && int64(c.pos) != attnum {
				continue
			}
			typ := c.pgType()
			display := formatPgType(typ)
			base := formatPgType(pgType{OID: typ.OID, TypeMod: -1})
			rows = append(rows, metaRow{
				"name": pgColumnName(c.name), "oid": int16(c.pos), "attnum": int16(c.pos), "atttypid": typ.OID,
				"attlen": typeLen(typ), "attndims": int32(0), "atttypmod": typ.TypeMod, "attnotnull": c.notNull(),
				"not_null": c.notNull(), "attstattarget": int16(-1), "attstorage": "p", "attidentity": c.identity(),
				"datatype": base, "typname": base, "displaytypname": display, "cltype": display,
				"elemoid": typ.OID, "typnspname": schemaPgCatalog, "defaultstorage": "p", "description": c.remark(),
				"indkey": int2vector(pk), "isdup": false, "collspcname": "", "is_fk": false, "is_sys_column": false,
				"colconstype": "n", "relname": pgColumnName(t.name), "is_view_only": false,
				"has_default_val": false, "is_generated": false,
			})
		}
		return rows, nil
	})
}

// pgAdminIndexes answers the index nodes and properties and the primary
// key, unique and exclusion constraint nodes and properties of a table.
func pgAdminIndexes(toks []token, q string) *catalogQuery {
	where := whereClause(q)
	tid, ok := numberAfter(where, "indrelid = ")
	if !ok {
		return nil
	}
	idxOid, byOid := numberAfter(where, "cls . oid = ")
	kind := "*"
	switch {
	case strings.Contains(where, " contype = p"):
		kind = "p"
	case strings.Contains(where, " contype = u"):
		kind = "u"
	case strings.Contains(where, " contype = x"):
		kind = "x"
	case strings.Contains(where, " conname is null"):
		kind = ""
	}
	return pgAdminQuery(toks, func(s *session) ([]metaRow, *pgError) {
		snap, t, perr := s.pgAdminTable(tid)
		if perr != nil || t == nil {
			return nil, perr
		}
		var idx []indexInfo
		indexes, e := s.loadIndexes(snap.tables)
		if e != nil {
			return nil, e
		}
		for _, ix := range indexes {
			if ix.tableID != t.id {
				continue
			}
			if (kind == "*" || ix.kind == kind) && (!byOid || int64(ix.oid()) == idxOid) {
				idx = append(idx, ix)
			}
		}
		keys, _, perr := (&vcatRun{s: s, snap: snap}).keyColumns(idx)
		if perr != nil {
			return nil, perr
		}
		rows := make([]metaRow, 0, len(idx))
		for i, ix := range idx {
			row := metaRow{
				"oid": ix.oid(), "name": pgColumnName(ix.name), "col_count": int32(len(ix.colIDs)),
				"indrelid": uint32(t.id), "indkey": int2vector(keys[i]), "indclass": "", "indisclustered": false,
				"indisvalid": true, "indisunique": ix.kind != "", "indisprimary": ix.kind == "p",
				"nspname": pgColumnName(snap.users[t.uid]), "indnatts": int16(len(ix.colIDs)), "spcoid": uint32(0),
				"indnullsnotdistinct": false, "amname": "btree", "spcname": "pg_default", "tabname": pgColumnName(t.name),
				"is_inherited": int64(0), "is_sys_idx": false,
			}
			if ix.kind != "" {
				row["conname"], row["conoid"], row["contype"] = pgColumnName(ix.name), ix.constraintOid(), ix.kind
				row["condeferrable"], row["condeferred"], row["conislocal"] = false, false, true
			}
			rows = append(rows, row)
		}
		// The templates order the indexes by cls.relname.
		sort.SliceStable(rows, func(i, j int) bool { return rows[i]["name"].(string) < rows[j]["name"].(string) })
		return rows, nil
	})
}

// pgAdminIndexKeys answers the key column details of an index.
func pgAdminIndexKeys(toks []token, q string) *catalogQuery {
	oid, ok := numberAfter(whereClause(q), "i . indexrelid = ")
	if !ok {
		return nil
	}
	return pgAdminQuery(toks, func(s *session) ([]metaRow, *pgError) {
		vc := &vcatRun{s: s}
		all, perr := vc.indexes()
		if perr != nil {
			return nil, perr
		}
		var rows []metaRow
		for _, ix := range all {
			if int64(ix.oid()) != oid {
				continue
			}
			for k := range ix.colIDs {
				def, perr := vc.definition("pg_get_indexdef", oid, int64(k+1))
				if perr != nil {
					return nil, perr
				}
				rows = append(rows, metaRow{"indexrelid": ix.oid(), "options": "{ASC,\"NULLS LAST\"}",
					"attnum": int16(k + 1), "attdef": def, "is_exp": false, "collnspname": ""})
			}
		}
		return rows, nil
	})
}

// pgAdminTypes are the types of the boolean, oid and integer columns of the
// pgAdmin catalog queries. Other columns are text.
var pgAdminTypes = map[string]uint32{
	"oid": oidOID, "did": oidOID, "scid": oidOID, "tid": oidOID, "spcoid": oidOID, "typoid": oidOID, "reloftype": oidOID,
	"name": oidName, "schema_name": oidName, "relowner": oidName, "schema": oidName,
	"is_catalog": oidBool, "db_support": oidBool, "can_create": oidBool, "has_usage": oidBool,
	"is_partitioned": oidBool, "relhassubclass": oidBool, "isrepl": oidBool, "relpersistence": oidBool,
	"autovacuum_enabled": oidBool, "toast_autovacuum_enabled": oidBool, "rlspolicy": oidBool,
	"forcerlspolicy": oidBool, "hastoasttable": oidBool, "is_sys_table": oidBool,
	"triggercount": oidInt8, "has_enable_triggers": oidInt8, "is_inherits": oidInt8, "is_inherited": oidInt8,
	"inherited_tables_cnt": oidInt8, "reltuples": oidInt8, "nsptyp": oidInt4,
	"coll_inherits": oidTextArray, "conkey": oidInt2Array,
	"attnum": oidInt2, "atttypid": oidOID, "attlen": oidInt2, "attndims": oidInt4, "atttypmod": oidInt4,
	"attstattarget": oidInt2, "elemoid": oidOID, "col_count": oidInt4,
	"attnotnull": oidBool, "not_null": oidBool, "isdup": oidBool, "is_fk": oidBool, "is_sys_column": oidBool,
	"is_view_only": oidBool, "has_default_val": oidBool, "is_generated": oidBool, "indnullsnotdistinct": oidBool,
	"condeferrable": oidBool, "condeferred": oidBool, "conislocal": oidBool,
	"indrelid": oidOID, "indexrelid": oidOID, "conoid": oidOID, "indnatts": oidInt2,
	"indisclustered": oidBool, "indisvalid": oidBool, "indisunique": oidBool, "indisprimary": oidBool,
	"is_sys_idx": oidBool, "is_exp": oidBool, "options": oidTextArray,
}

// pgAdminQuery answers a pgAdmin query with the columns of its select list.
// Values missing from a row are NULL.
func pgAdminQuery(toks []token, rows func(s *session) ([]metaRow, *pgError)) *catalogQuery {
	return namedQuery(selectListNames(toks), pgAdminTypes, func(s *session, params []any) ([]metaRow, *pgError) {
		return rows(s)
	})
}

// pgAdminTables answers the table nodes and properties of a schema.
func pgAdminTables(toks []token, q string) *catalogQuery {
	where := whereClause(q)
	scid, ok := numberAfter(where, "rel . relnamespace = ")
	if !ok {
		return nil
	}
	tid, byOid := numberAfter(where, "rel . oid = ")
	return pgAdminQuery(toks, func(s *session) ([]metaRow, *pgError) {
		snap, perr := s.snapshot()
		if perr != nil {
			return nil, perr
		}
		var rows []metaRow
		for _, t := range snap.tables {
			if userSchemaOid(t.uid) != uint32(scid) || byOid && t.id != tid {
				continue
			}
			rows = append(rows, s.pgAdminTableRow(snap, t))
		}
		return rows, nil
	})
}

// pgAdminTableRow is the pg_class view of a table for pgAdmin.
func (s *session) pgAdminTableRow(snap *catalogSnapshot, t tableInfo) metaRow {
	return metaRow{
		"oid": uint32(t.id), "name": pgColumnName(t.name), "description": tableRemark(t),
		"spcoid": uint32(0), "spcname": "pg_default", "replica_identity": "default", "schema": t.schema,
		"relowner": snap.users[t.uid], "relkind": "r", "is_partitioned": false, "relhassubclass": false,
		"isrepl": false, "triggercount": int64(0), "has_enable_triggers": int64(0), "is_inherits": int64(0),
		"is_inherited": int64(0), "coll_inherits": "{}", "inherited_tables_cnt": int64(0), "relpersistence": false, "reltuples": int64(0),
		"default_amname": "heap", "amname": "heap", "rlspolicy": false, "forcerlspolicy": false,
		"hastoasttable": false, "is_sys_table": false, "partition_scheme": "",
	}
}

// pgAdminDatabaseProps answers the properties of the database.
func pgAdminDatabaseProps(q string) *catalogQuery {
	where := whereClause(q)
	did, byOid := numberAfter(where, "db . oid = ")
	name, byName := "", false
	if i := strings.Index(where, "db . datname = "); i >= 0 {
		name, byName = strings.Fields(where[i+len("db . datname = "):])[0], true
	}
	return fixedQuery([]string{"did", "oid", "name", "spcoid", "spcname", "datallowconn", "encoding", "datowner",
		"datcollate", "datctype", "datconnlimit", "daticulocale", "datbuiltinlocale", "daticurules", "datcollversion",
		"datlocaleprovider", "cancreate", "default_tablespace", "comments", "is_template",
		"tblacl", "seqacl", "funcacl", "typeacl", "acl"},
		map[string]uint32{"did": oidOID, "oid": oidOID, "name": oidName, "spcoid": oidOID, "spcname": oidName,
			"datallowconn": oidBool, "datowner": oidName, "datconnlimit": oidInt4, "cancreate": oidBool, "is_template": oidBool},
		func(s *session) []metaRow {
			if (byOid && uint32(did) != databaseOid) || (byName && name != s.database) {
				return nil
			}
			return []metaRow{{"did": databaseOid, "oid": databaseOid, "name": s.database, "spcoid": uint32(0),
				"spcname": "pg_default", "datallowconn": true, "encoding": encodingUTF8, "datowner": "sys",
				"datcollate": "C", "datctype": "C", "datconnlimit": int32(-1), "datlocaleprovider": "libc",
				"cancreate": false, "default_tablespace": "", "is_template": false}}
		})
}

// pgAdminSchemas answers the schema nodes and properties with the user
// schemas. The system schemas are hidden like the pgAdmin catalogs.
func pgAdminSchemas(toks []token, q string, names []string) *catalogQuery {
	scid, byOid := numberAfter(q, "nsp . oid = ")
	var restrict []string
	if i := findTokens(toks, "nsp . nspname in ("); i >= 0 {
		for ; i < len(toks) && toks[i].Value != ")"; i++ {
			if toks[i].Kind == tokString {
				restrict = append(restrict, toks[i].Value)
			}
		}
	}
	return namedQuery(names, pgAdminTypes,
		func(s *session, params []any) ([]metaRow, *pgError) {
			snap, perr := s.snapshot()
			if perr != nil {
				return nil, perr
			}
			var rows []metaRow
			for _, sc := range snap.userSchemas(s.currentSchema()) {
				if byOid && sc.oid != uint32(scid) {
					continue
				}
				if restrict != nil && !containsString(restrict, sc.name) {
					continue
				}
				owner := snap.users[sc.uid]
				rows = append(rows, metaRow{"oid": sc.oid, "name": sc.name, "schema_name": sc.name, "nsptyp": int32(3),
					"is_catalog": false, "db_support": true,
					"can_create": sc.uid == snap.loginUID, "has_usage": true, "namespaceowner": owner})
			}
			return rows, nil
		})
}

// pgAdminDatabases answers the database nodes and the database lookups by
// oid or by name restriction.
func pgAdminDatabases(toks []token, q string) *catalogQuery {
	did, byOid := numberAfter(q, "where db . oid = ")
	var names []string
	// "... OR db.datname IN ('postgres', 'edb')" is the default filter,
	// not a db_restrictions list.
	if i := findTokens(toks, "db . datname in ("); i >= 0 && (i < 6 || toks[i-6].Value != "or") {
		for ; i < len(toks) && toks[i].Value != ")"; i++ {
			if toks[i].Kind == tokString {
				names = append(names, toks[i].Value)
			}
		}
	}
	return fixedQuery([]string{"did", "name", "spcname", "datallowconn", "is_template", "cancreate", "owner", "description"},
		map[string]uint32{"did": oidOID, "name": oidName, "spcname": oidName, "datallowconn": oidBool,
			"is_template": oidBool, "cancreate": oidBool, "owner": oidOID},
		func(s *session) []metaRow {
			if byOid && uint32(did) != databaseOid {
				return nil
			}
			if names != nil && !containsString(names, s.database) {
				return nil
			}
			return []metaRow{{"did": databaseOid, "name": s.database, "spcname": "pg_default", "datallowconn": true,
				"is_template": false, "cancreate": false, "owner": roleOid(sysUserID)}}
		})
}

// pgAdminRoles answers the role nodes with the Machbase users.
func pgAdminRoles(q string) *catalogQuery {
	rid, byOid := numberAfter(q, "where r . oid = ")
	return namedQuery([]string{"oid", "rolname", "rolcanlogin", "rolsuper", "description"},
		map[string]uint32{"oid": oidOID, "rolname": oidName, "rolcanlogin": oidBool, "rolsuper": oidBool},
		func(s *session, params []any) ([]metaRow, *pgError) {
			snap, perr := s.snapshot()
			if perr != nil {
				return nil, perr
			}
			var rows []metaRow
			for _, uid := range snap.userIDs() {
				if byOid && roleOid(uid) != uint32(rid) {
					continue
				}
				name := snap.users[uid]
				rows = append(rows, metaRow{"oid": roleOid(uid), "rolname": name, "rolcanlogin": true, "rolsuper": name == "sys"})
			}
			return rows, nil
		})
}

// fixedQuery answers a query whose rows depend only on the session.
func fixedQuery(names []string, types map[string]uint32, rows func(s *session) []metaRow) *catalogQuery {
	return namedQuery(names, types, func(s *session, params []any) ([]metaRow, *pgError) {
		return rows(s), nil
	})
}

// pgAdminRole is the role row of the login user. Only SYS administers
// users; nobody creates databases.
func (s *session) pgAdminRole() metaRow {
	sys := s.dbUser == "SYS"
	var uid int64 = -1
	if snap, perr := s.snapshot(); perr == nil {
		uid = snap.loginUID
	}
	return metaRow{"id": roleOid(uid), "name": s.user, "is_superuser": sys, "can_create_role": sys,
		"can_create_db": false, "can_signal_backend": sys}
}

// numberAfter returns the first integer literal that follows key in q.
func numberAfter(q, key string) (int64, bool) {
	for {
		i := strings.Index(q, key)
		if i < 0 {
			return 0, false
		}
		q = q[i+len(key):]
		rest := q
		if j := strings.IndexByte(rest, ' '); j >= 0 {
			rest = rest[:j]
		}
		if n, err := strconv.ParseInt(rest, 10, 64); err == nil {
			return n, true
		}
	}
}

// whereClause returns the text after the last top-level-looking WHERE of q,
// the filter of the pgAdmin templates.
func whereClause(q string) string {
	if i := strings.LastIndex(q, " where "); i >= 0 {
		return q[i:]
	}
	return ""
}

// pgTypeName returns pg_type.typname of oid.
func pgTypeName(oid uint32) string {
	for _, t := range pgTypeNames {
		if t.oid == oid {
			return t.name
		}
	}
	return "text"
}

// pgAdminTypeNames returns the format_type() names of the known type oids
// of the array parameter, ordered by oid.
func pgAdminTypeNames(params []any) []metaRow {
	if len(params) == 0 {
		return nil
	}
	want := map[int64]bool{}
	switch v := params[0].(type) {
	case string:
		for _, f := range strings.Split(strings.Trim(v, "{}"), ",") {
			if n, err := strconv.ParseInt(strings.TrimSpace(f), 10, 64); err == nil {
				want[n] = true
			}
		}
	default:
		rv := reflect.ValueOf(v)
		if rv.Kind() != reflect.Slice {
			return nil
		}
		for i := 0; i < rv.Len(); i++ {
			if n, ok := vnum(rv.Index(i).Interface()); ok {
				want[int64(n)] = true
			}
		}
	}
	var rows []metaRow
	for _, t := range pgTypeNames {
		if !want[int64(t.oid)] {
			continue
		}
		name := formatPgType(pgType{OID: t.oid, TypeMod: -1})
		if name == "text" {
			name = t.name
		}
		rows = append(rows, metaRow{"oid": t.oid, "typname": name})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i]["oid"].(uint32) < rows[j]["oid"].(uint32) })
	return rows
}
