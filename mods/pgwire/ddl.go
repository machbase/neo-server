package pgwire

import (
	"strconv"
	"strings"
)

// isDDL identifies DDL for routing and notices. The engine parses and
// validates the entire statement before deciding its commit boundary.
func isDDL(toks []token) bool {
	if len(toks) < 2 || toks[0].Kind != tokWord {
		return false
	}
	switch toks[0].Value {
	case "alter":
		return toks[1].Value != "session" && toks[1].Value != "system"
	case "create", "drop", "grant", "revoke", "truncate":
		return true
	}
	return false
}

// isCreateTable reports whether toks start "CREATE [type] TABLE".
func isCreateTable(toks []token) bool {
	if len(toks) < 3 || toks[0].Kind != tokWord || toks[0].Value != "create" {
		return false
	}
	for i := 1; i < len(toks) && i <= 2; i++ {
		if toks[i].Kind != tokWord {
			return false
		}
		if toks[i].Value == "table" {
			return true
		}
	}
	return false
}

// rewriteCreateTable replaces the PostgreSQL column types that SQLAlchemy
// (pandas to_sql) emits with their Machbase equivalents, for example BIGINT
// with LONG. Native types such as BOOLEAN and DATE pass through unchanged.
func rewriteCreateTable(sql string, toks []token) string {
	if !isCreateTable(toks) {
		return sql
	}
	var b strings.Builder
	last := 0
	depth := 0
	elemStart := true // the next token starts a column definition
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if t.Kind == tokPunct {
			switch t.Value {
			case "(":
				depth++
				if depth == 1 {
					elemStart = true
				}
			case ")":
				depth--
			case ",":
				if depth == 1 {
					elemStart = true
				}
			}
			continue
		}
		if depth != 1 || !elemStart {
			continue
		}
		elemStart = false
		// toks[i] is the column name; the type follows it.
		if i+1 >= len(toks) {
			break
		}
		repl, next := machbaseType(toks, i+1)
		if repl == "" {
			continue
		}
		end := toks[next-1].Pos + len(toks[next-1].Raw)
		b.WriteString(sql[last:toks[i+1].Pos])
		b.WriteString(repl)
		last = end
		i = next - 1
	}
	if last == 0 {
		return sql
	}
	b.WriteString(sql[last:])
	return b.String()
}

// machbaseType maps the PostgreSQL type that starts at toks[i]. It returns
// the Machbase type and the index of the first token after the type, or ""
// when the type needs no change.
func machbaseType(toks []token, i int) (string, int) {
	t := toks[i]
	if t.Kind != tokWord {
		return "", i
	}
	word := func(k int, v string) bool {
		return k < len(toks) && toks[k].Kind == tokWord && toks[k].Value == v
	}
	punct := func(k int, v string) bool {
		return k < len(toks) && toks[k].Kind == tokPunct && toks[k].Value == v
	}
	switch t.Value {
	case "bigint":
		return "LONG", i + 1
	case "smallint":
		return "SHORT", i + 1
	case "real":
		return "FLOAT", i + 1
	case "double":
		if word(i+1, "precision") {
			return "DOUBLE", i + 2
		}
	case "float":
		// FLOAT(p): p <= 24 is single precision in PostgreSQL.
		if punct(i+1, "(") && i+3 < len(toks) && toks[i+2].Kind == tokNumber && punct(i+3, ")") {
			p, err := strconv.Atoi(toks[i+2].Value)
			if err != nil {
				return "", i
			}
			if p <= 24 {
				return "FLOAT", i + 4
			}
			return "DOUBLE", i + 4
		}
	case "timestamp":
		k := i + 1
		if punct(k, "(") && k+2 < len(toks) && toks[k+1].Kind == tokNumber && punct(k+2, ")") {
			k += 3
		}
		if word(k, "without") && word(k+1, "time") && word(k+2, "zone") {
			return "", i
		}
		if word(k, "with") && word(k+1, "time") && word(k+2, "zone") {
			k += 3
		}
		return "DATETIME", k
	case "timestamptz":
		k := i + 1
		if punct(k, "(") && k+2 < len(toks) && toks[k+1].Kind == tokNumber && punct(k+2, ")") {
			k += 3
		}
		return "DATETIME", k
	}
	return "", i
}

// The original 4.0.5 client also exposes the same version boundary through
// SupportsCatalogAttributes. Older servers still require the legacy workaround.
func (c *machnetConn) supportsImplicitDDL() bool {
	if v, ok := any(c.conn).(interface{ SupportsImplicitDDL() bool }); ok {
		return v.SupportsImplicitDDL()
	}
	return c.conn.SupportsCatalogAttributes()
}

func (s *session) engineCommitsDDL() bool {
	c, ok := s.db.(interface{ supportsImplicitDDL() bool })
	return ok && c.supportsImplicitDDL()
}

// Never roll back a client transaction on a server that owns the DDL boundary.
// Keep the guard for legacy savepoints and suspended portals.
func (s *session) runDDLInTx(toks []token, run func() *pgError) *pgError {
	if s.tx != txActive {
		return run()
	}
	if len(s.savepoints) > 0 {
		return newError(codeActiveSQLTransaction, "Cannot execute DDL while a savepoint is active.")
	}
	if s.hasOpenCursors() {
		return newError(codeActiveSQLTransaction, "Cannot execute DDL while a cursor is open.")
	}
	if s.engineCommitsDDL() {
		perr := run()
		if perr != nil && !perr.Fatal && perr.Code != codeSyntaxError && perr.Code != codeActiveSQLTransaction {
			perr.Hint = "Changes before DDL may already be committed. Check the database before retrying."
		}
		return perr
	}
	// TRUNCATE and privileges used the normal execution path on legacy engines.
	if toks[0].Value == "truncate" || toks[0].Value == "grant" || toks[0].Value == "revoke" {
		return run()
	}
	if s.writes > s.ddlWrites {
		return run()
	}
	if perr := s.execEngineSilent("ROLLBACK"); perr != nil {
		return perr
	}
	s.sendNotice(codeWarning, "Machbase DDL is not transactional; the statement is executed outside the transaction block and is not rolled back")
	perr := run()
	if berr := s.execEngineSilent("BEGIN"); berr != nil {
		// The client still believes it is in a transaction block.
		return newFatal(codeConnectionFailure, "cannot restart the transaction after DDL: %s", berr.Message)
	}
	s.ddlWrites = s.writes
	return perr
}

func (s *session) hasOpenCursors() bool {
	for _, p := range s.portals {
		if p.res != nil {
			return true
		}
	}
	return false
}
