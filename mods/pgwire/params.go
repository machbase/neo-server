package pgwire

import (
	"strconv"
	"strings"
)

// placeholders is the result of rewriting PG placeholders in a statement.
type placeholders struct {
	// sql is the statement passed to Machbase Prepare.
	sql string
	// numParams is the number of PG parameters ($1..$numParams). For
	// statements written with '?', it is zero and the Machbase parameter
	// count is used.
	numParams int
	// positions maps each Machbase parameter (in order) to a PG parameter
	// index (0-based). It is nil for statements written with '?'.
	positions []int
	// hints holds the type OID of a "$n::TYPE" cast removed from the
	// statement, by PG parameter index.
	hints map[int]uint32
}

// rewritePlaceholders converts PG "$n" placeholders to the Machbase '?' form
// (D18). Literals, comments and quoted identifiers are kept as they are.
//   - "$n" may be reused and reordered; positions records the mapping.
//   - A "::TYPE" cast right after "$n" is removed when TYPE is one of the
//     type names that drivers render (SQLAlchemy RENDER_CASTS); see §7.5.3.
//   - A statement written with '?' is passed through unchanged.
//   - Mixing "$n" and '?' is rejected with 42601, and Machbase named
//     parameters ":name" are rejected with 0A000.
func rewritePlaceholders(sql string) (placeholders, *pgError) {
	var ret placeholders
	var sb strings.Builder
	questions := 0
	i := 0
	for i < len(sql) {
		c := sql[i]
		switch {
		case c == '\'' || c == '"':
			j := skipQuoted(sql, i, c)
			sb.WriteString(sql[i:j])
			i = j
		case c == '-' || c == '/':
			if j := skipComment(sql, i); j != i {
				sb.WriteString(sql[i:j])
				i = j
			} else {
				sb.WriteByte(c)
				i++
			}
		case isWordStart(c):
			j := i + 1
			for j < len(sql) && isWordPart(sql[j]) {
				j++
			}
			sb.WriteString(sql[i:j])
			i = j
		case isDigit(c):
			j := i + 1
			for j < len(sql) && (isWordPart(sql[j]) || sql[j] == '.') {
				j++
			}
			sb.WriteString(sql[i:j])
			i = j
		case c == '$' && i+1 < len(sql) && isDigit(sql[i+1]):
			j := i + 1
			for j < len(sql) && isDigit(sql[j]) {
				j++
			}
			n, err := strconv.Atoi(sql[i+1 : j])
			if err != nil || n < 1 || n > 65535 {
				return ret, newError(codeSyntaxError, "invalid parameter reference %q", sql[i:j])
			}
			ret.positions = append(ret.positions, n-1)
			if n > ret.numParams {
				ret.numParams = n
			}
			sb.WriteByte('?')
			i = j
			if k, oid, ok := parseCast(sql, i); ok {
				if ret.hints == nil {
					ret.hints = map[int]uint32{}
				}
				if _, exists := ret.hints[n-1]; !exists {
					ret.hints[n-1] = oid
				}
				i = k
			}
		case c == '?':
			questions++
			sb.WriteByte(c)
			i++
		case c == ':':
			if i+1 < len(sql) && sql[i+1] == ':' {
				sb.WriteString("::")
				i += 2
				continue
			}
			if i+1 < len(sql) && isWordStart(sql[i+1]) {
				j := i + 2
				for j < len(sql) && isWordPart(sql[j]) {
					j++
				}
				perr := newError(codeFeatureNotSupported,
					"named parameter %q is not supported over the PostgreSQL protocol", sql[i:j])
				perr.Hint = "Use $1, $2, ... or ? placeholders."
				return ret, perr
			}
			sb.WriteByte(c)
			i++
		default:
			sb.WriteByte(c)
			i++
		}
	}
	if questions > 0 && len(ret.positions) > 0 {
		return ret, newError(codeSyntaxError, "cannot mix $n and ? placeholders in one statement")
	}
	if len(ret.positions) == 0 {
		return placeholders{sql: sql}, nil
	}
	for idx := 0; idx < ret.numParams; idx++ {
		found := false
		for _, p := range ret.positions {
			if p == idx {
				found = true
				break
			}
		}
		if !found {
			return ret, newError(codeSyntaxError, "could not determine data type of parameter $%d", idx+1)
		}
	}
	ret.sql = sb.String()
	return ret, nil
}

// castTypes maps the type names accepted in a removable "$n::TYPE" cast to
// a PG type OID used as a parameter type hint.
var castTypes = map[string]uint32{
	"smallint":                    oidInt2,
	"int2":                        oidInt2,
	"integer":                     oidInt4,
	"int":                         oidInt4,
	"int4":                        oidInt4,
	"bigint":                      oidInt8,
	"int8":                        oidInt8,
	"real":                        oidFloat4,
	"float4":                      oidFloat4,
	"float":                       oidFloat8,
	"float8":                      oidFloat8,
	"double precision":            oidFloat8,
	"numeric":                     oidNumeric,
	"decimal":                     oidNumeric,
	"varchar":                     oidVarchar,
	"character varying":           oidVarchar,
	"char":                        oidVarchar,
	"character":                   oidVarchar,
	"text":                        oidText,
	"boolean":                     oidBool,
	"bool":                        oidBool,
	"timestamp":                   oidTimestamp,
	"timestamp without time zone": oidTimestamp,
	"timestamp with time zone":    oidTimestamptz,
	"timestamptz":                 oidTimestamptz,
	"date":                        oidDate,
	"time":                        oidTime,
	"time without time zone":      oidTime,
	"bytea":                       oidBytea,
	"json":                        oidJSON,
	"jsonb":                       oidJSONB,
	"uuid":                        oidUUID,
	"inet":                        oidInet,
}

// parseCast parses "::TYPE" at sql[i:]. It returns the index after the cast
// and the hint OID when the type name is in castTypes. Array casts ("[]")
// are accepted and hint the element type's array as unknown (0).
func parseCast(sql string, i int) (int, uint32, bool) {
	if !strings.HasPrefix(sql[i:], "::") {
		return i, 0, false
	}
	j := i + 2
	var words []string
	end, oid, found := 0, uint32(0), false
	for {
		k := j
		for k < len(sql) && (sql[k] == ' ' || sql[k] == '\t') {
			k++
		}
		if len(words) > 0 && k == j {
			break
		}
		if k >= len(sql) || !isWordStart(sql[k]) {
			break
		}
		e := k + 1
		for e < len(sql) && (isWordStart(sql[e]) || isDigit(sql[e])) {
			e++
		}
		w := strings.ToLower(sql[k:e])
		words = append(words, w)
		name := strings.Join(words, " ")
		t, ok := castTypes[name]
		if !ok && !isCastPrefix(name) {
			break
		}
		j = e
		switch name {
		case "timestamp", "varchar", "char", "character", "character varying", "numeric", "decimal", "float":
			if k2, ok := skipTypeModifier(sql, j); ok {
				j = k2
			}
		}
		if ok {
			end, oid, found = j, t, true
		}
	}
	if !found {
		return i, 0, false
	}
	isArray := false
	for strings.HasPrefix(sql[end:], "[]") {
		end += 2
		isArray = true
	}
	if isArray {
		oid = 0
	}
	if end < len(sql) && isWordPart(sql[end]) {
		return i, 0, false
	}
	return end, oid, true
}

// isCastPrefix reports whether words is a prefix of a multi-word type name.
func isCastPrefix(words string) bool {
	for name := range castTypes {
		if strings.HasPrefix(name, words+" ") {
			return true
		}
	}
	return false
}

// skipTypeModifier skips "(n)" or "(n, m)" at sql[i:].
func skipTypeModifier(sql string, i int) (int, bool) {
	if i >= len(sql) || sql[i] != '(' {
		return i, false
	}
	j := strings.IndexByte(sql[i:], ')')
	if j < 0 {
		return i, false
	}
	for _, c := range sql[i+1 : i+j] {
		if !(c >= '0' && c <= '9') && c != ',' && c != ' ' {
			return i, false
		}
	}
	return i + j + 1, true
}
