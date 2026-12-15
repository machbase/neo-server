package pgwire

import (
	"context"
	"sort"
	"strconv"
	"strings"
)

// Schemas. Machbase qualifies a table name with the name of its owner, e.g.
// "sys.logt", so every Machbase user is exposed as a PostgreSQL schema whose
// name is the user name in lower case. The schema of the login user is the
// current schema; it is the only schema searched for unqualified names, as
// in Machbase. There is no "public" schema: "public" is accepted only as an
// alias of the current schema in schema name filters and in search_path.
//
// The listed schemas are the current schema, the schemas that own a table
// visible to the login user (Machbase filters M$SYS_TABLES by privilege) and
// the system schemas pg_catalog and information_schema, which own no tables.

const (
	oidPgCatalogNamespace  uint32 = 11
	oidInfoSchemaNamespace uint32 = 13283
	// userSchemaOidBase + USER_ID is the oid of a user schema. It is far
	// above the table oids (Machbase table ids) and the built-in type oids.
	userSchemaOidBase uint32 = 1 << 30
	// roleOidBase + USER_ID is the oid of a user role.
	roleOidBase uint32 = 16384
	// databaseOid is the oid of the only database. It is above 16383 so
	// that tools like pgAdmin treat it as a user database, and below the
	// user schema oids so that it does not collide with them.
	databaseOid uint32 = userSchemaOidBase - 1
	// sysUserID is the USER_ID of SYS, the owner of the system schemas.
	sysUserID int64 = 1
)

const (
	schemaPgCatalog  = "pg_catalog"
	schemaInfoSchema = "information_schema"
	schemaPublic     = "public"
)

// schemaInfo is a schema of the catalog intercepts.
type schemaInfo struct {
	name string
	oid  uint32
	uid  int64 // owner USER_ID
	user bool  // false for pg_catalog and information_schema
}

func userSchemaOid(uid int64) uint32 { return userSchemaOidBase + uint32(uid) }

func roleOid(uid int64) uint32 { return roleOidBase + uint32(uid) }

// catalogSnapshot is the Machbase metadata visible to the login user.
type catalogSnapshot struct {
	users    map[int64]string // USER_ID -> lower-case user name
	loginUID int64
	tables   []tableInfo // ordered by schema and name
}

// snapshot reads the users and the tables visible to the login user.
// Internal tables (names starting with '_') are excluded.
func (s *session) snapshot() (*catalogSnapshot, *pgError) {
	ctx := context.Background()
	rows, perr := s.queryRows(ctx, "SELECT USER_ID, NAME FROM M$SYS_USERS")
	if perr != nil {
		return nil, perr
	}
	snap := &catalogSnapshot{users: map[int64]string{}, loginUID: -1}
	login := s.currentSchema()
	for _, r := range rows {
		if len(r) < 2 || r[1] == nil {
			continue
		}
		uid, ok := catalogInt(r[0])
		if !ok {
			continue
		}
		name := strings.ToLower(valueString(r[1], nil))
		snap.users[uid] = name
		if name == login {
			snap.loginUID = uid
		}
	}
	// A PostgreSQL connection sees one database. Local table IDs may be
	// reused by mounted databases or other active catalogs.
	scoped, _ := s.catalogCapabilities()
	query := "SELECT NAME, ID, TYPE, USER_ID FROM M$SYS_TABLES"
	if scoped {
		query = "SELECT NAME, ID, TYPE, USER_ID, DATABASE_ID FROM M$SYS_TABLES WHERE DATABASE_NAME = CURRENT_DATABASE()"
	}
	rows, perr = s.queryRows(ctx, query)
	if perr != nil {
		return nil, perr
	}
	for _, row := range rows {
		if len(row) < 4 || row[0] == nil {
			continue
		}
		name := valueString(row[0], nil)
		if strings.HasPrefix(name, "_") {
			continue
		}
		id, ok1 := catalogInt(row[1])
		uid, ok2 := catalogInt(row[3])
		if !ok1 || !ok2 {
			continue
		}
		owner, ok := snap.users[uid]
		if !ok {
			owner = "user" + strconv.FormatInt(uid, 10)
		}
		t := tableInfo{name: name, id: id, uid: uid, schema: owner}
		t.typ, _ = catalogInt(row[2])
		if scoped {
			if len(row) < 5 {
				continue
			}
			dbid, ok := catalogInt(row[4])
			if !ok || dbid <= 0 {
				continue
			}
			t.databaseID = dbid
		}
		snap.tables = append(snap.tables, t)
	}
	sort.Slice(snap.tables, func(i, j int) bool {
		a, b := snap.tables[i], snap.tables[j]
		if a.schema != b.schema {
			return a.schema < b.schema
		}
		return a.name < b.name
	})
	return snap, nil
}

// userSchemas returns the current schema and the schemas that own a visible
// table, ordered by name.
func (c *catalogSnapshot) userSchemas(current string) []schemaInfo {
	seen := map[int64]bool{}
	var ret []schemaInfo
	add := func(uid int64, name string) {
		if seen[uid] {
			return
		}
		seen[uid] = true
		ret = append(ret, schemaInfo{name: name, oid: userSchemaOid(uid), uid: uid, user: true})
	}
	if c.loginUID >= 0 {
		add(c.loginUID, current)
	}
	for _, t := range c.tables {
		add(t.uid, t.schema)
	}
	sort.Slice(ret, func(i, j int) bool { return ret[i].name < ret[j].name })
	return ret
}

// userIDs returns the USER_IDs of all users ordered by name.
func (c *catalogSnapshot) userIDs() []int64 {
	ids := make([]int64, 0, len(c.users))
	for uid := range c.users {
		ids = append(ids, uid)
	}
	sort.Slice(ids, func(i, j int) bool { return c.users[ids[i]] < c.users[ids[j]] })
	return ids
}

// allSchemas returns the user schemas and the system schemas, ordered by name.
func (c *catalogSnapshot) allSchemas(current string) []schemaInfo {
	ret := append(c.userSchemas(current),
		schemaInfo{name: schemaPgCatalog, oid: oidPgCatalogNamespace, uid: sysUserID},
		schemaInfo{name: schemaInfoSchema, oid: oidInfoSchemaNamespace, uid: sysUserID})
	sort.Slice(ret, func(i, j int) bool { return ret[i].name < ret[j].name })
	return ret
}

// currentSchema is the schema of the login user.
func (s *session) currentSchema() string {
	return strings.ToLower(s.dbUser)
}

// allTables returns the tables visible to the login user in all schemas.
func (s *session) allTables() ([]tableInfo, *pgError) {
	snap, perr := s.snapshot()
	if perr != nil {
		return nil, perr
	}
	return snap.tables, nil
}

// listTables returns the tables of the current schema, i.e. the tables that
// unqualified names resolve to.
func (s *session) listTables() ([]tableInfo, *pgError) {
	snap, perr := s.snapshot()
	if perr != nil {
		return nil, perr
	}
	var ret []tableInfo
	for _, t := range snap.tables {
		if t.uid == snap.loginUID {
			ret = append(ret, t)
		}
	}
	return ret, nil
}

// matchSchema reports whether the schema name filter f accepts schema. A
// filter for exactly "public" accepts the current schema.
func (s *session) matchSchema(f nameFilter, params []any, schema string) bool {
	if f.match(s, params, schema) {
		return true
	}
	if !f.set || schema != s.currentSchema() {
		return false
	}
	v, ok := f.value(s, params)
	return ok && (v == schemaPublic || v == "^("+schemaPublic+")$")
}

// setSearchPath applies "SET search_path". Unqualified names always resolve
// in the current schema, so the first schema (pg_catalog aside) must be the
// current schema, "$user" or its alias "public".
func (s *session) setSearchPath(value string) *pgError {
	var items []string
	first := ""
	for _, it := range strings.Split(value, ",") {
		it = strings.TrimSpace(it)
		if n := len(it); n >= 2 && (it[0] == '"' || it[0] == '\'') && it[n-1] == it[0] {
			// The startup parameter is not tokenized.
			it = it[1 : n-1]
		}
		if it == "" {
			continue
		}
		items = append(items, quoteIdent(it))
		if first == "" && !strings.EqualFold(it, schemaPgCatalog) {
			first = strings.ToLower(it)
		}
	}
	switch first {
	case "$user", schemaPublic, s.currentSchema():
	default:
		perr := newError(codeFeatureNotSupported,
			"search_path must start with the schema of the login user %q", s.currentSchema())
		perr.Hint = "Machbase resolves unqualified names in the schema of the login user; use schema-qualified names such as sys.table_name for other schemas."
		return perr
	}
	s.params.searchPath = strings.Join(items, ", ")
	return nil
}

// parseRelationName splits a relation name in the text form of regclass,
// e.g. `"sys"."example"`, `sys.example` or `example`. Unquoted parts are
// folded to lower case.
func parseRelationName(text string) (schema, name string, ok bool) {
	var parts []string
	for i := 0; i < len(text); {
		var part string
		if text[i] == '"' {
			var sb strings.Builder
			j := i + 1
			for ; j < len(text); j++ {
				if text[j] == '"' {
					if j+1 < len(text) && text[j+1] == '"' {
						sb.WriteByte('"')
						j++
						continue
					}
					break
				}
				sb.WriteByte(text[j])
			}
			if j >= len(text) {
				return "", "", false
			}
			part, i = sb.String(), j+1
		} else {
			j := strings.IndexByte(text[i:], '.')
			if j < 0 {
				j = len(text) - i
			}
			part, i = strings.ToLower(strings.TrimSpace(text[i:i+j])), i+j
		}
		if part == "" {
			return "", "", false
		}
		parts = append(parts, part)
		if i < len(text) {
			if text[i] != '.' || i+1 == len(text) {
				return "", "", false
			}
			i++
		}
	}
	switch len(parts) {
	case 1:
		return "", parts[0], true
	case 2:
		return parts[0], parts[1], true
	}
	return "", "", false
}

// findTable returns the visible table that a relation name refers to. An
// unqualified name and the "public" schema resolve in the current schema.
func (c *catalogSnapshot) findTable(current, text string) (tableInfo, bool) {
	schema, name, ok := parseRelationName(text)
	if !ok {
		return tableInfo{}, false
	}
	if schema == "" || schema == schemaPublic {
		schema = current
	}
	for _, t := range c.tables {
		if t.schema == schema && pgColumnName(t.name) == name {
			return t, true
		}
	}
	return tableInfo{}, false
}
