package util

import (
	"database/sql"
	"iter"
	"math"
	"strings"
)

type sqlPiece byte

const (
	symbol sqlPiece = iota
	word
	space
	comment
	literal
	number
	marker
)

func digit(b byte) bool { return b >= '0' && b <= '9' }
func sqlName(b byte) bool {
	return b == '_' || b == '$' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= 0x80
}

// Scan the statement without interpreting expressions. Quoted strings and
// comments must not contribute bind positions or leak into SQL history.
func sqlPieces(s string) iter.Seq2[sqlPiece, string] {
	return func(yield func(sqlPiece, string) bool) {
		for i := 0; i < len(s); {
			start, c := i, s[i]
			i++
			kind := symbol
			switch {
			case c <= ' ':
				kind = space
				for i < len(s) && s[i] <= ' ' {
					i++
				}
			case (c == '-' || c == '/') && i < len(s) && s[i] == c:
				kind = comment
				i = skipSqlLineComment(s, i+1)
			case c == '/' && i < len(s) && s[i] == '*':
				kind = comment
				i = skipSqlBlockComment(s, i+1)
			case c == '\'' || c == '"' || c == '`':
				kind = literal
				i = skipSqlQuotedString(s, start, c)
			case c == '?':
				kind = marker
			case c == ':' && (start == 0 || s[start-1] != ':') && i < len(s) && isNamedMarkerStart(s[i]):
				kind = marker
				for i < len(s) && isNamedMarkerPart(s[i]) {
					i++
				}
			case sqlName(c):
				kind = word
				for i < len(s) && (sqlName(s[i]) || digit(s[i])) {
					i++
				}
			case digit(c) || c == '.' && i < len(s) && digit(s[i]):
				kind = number
				for i < len(s) && (digit(s[i]) || s[i] == '.' || sqlName(s[i])) {
					i++
				}
			}
			if !yield(kind, s[start:i]) {
				return
			}
		}
	}
}

// Page counts require an integer in Machbase 9. TQL number literals arrive
// as float64. Leave other expressions, strings (e.g. tags named "007"),
// out-of-range numbers, and fractional values alone. Never round a count.
func NormalizeSQLPageBinds(statement string, args []any) []any {
	if len(args) == 0 {
		return args
	}
	var named map[string]int
	var positional []int
	result := args
	copied := false
	for i, a := range args {
		if n, ok := a.(sql.NamedArg); ok {
			if named == nil {
				named = make(map[string]int)
			}
			named[n.Name] = i
		} else {
			positional = append(positional, i)
		}
	}
	convert := func(i int) {
		value := args[i]
		n, isNamed := value.(sql.NamedArg)
		if isNamed {
			value = n.Value
		}
		f, ok := value.(float64)
		if !ok || f < 0 || f > 9007199254740991 || math.Trunc(f) != f {
			return
		}
		if !copied {
			result = append([]any(nil), args...)
			copied = true
		}
		if isNamed {
			n.Value = int64(f)
			result[i] = n
		} else {
			result[i] = int64(f)
		}
	}
	const (
		idle = iota
		limit
		afterLimit
		fetch
		count
	)
	state, p := idle, 0
	for kind, token := range sqlPieces(statement) {
		if kind == space || kind == comment {
			continue
		}
		if kind == marker {
			if state == limit || state == count {
				if token == "?" {
					if p < len(positional) {
						convert(positional[p])
					}
				} else if i, ok := named[token[1:]]; ok {
					convert(i)
				}
			}
			if token == "?" {
				p++
			}
		}
		if kind == word {
			token = strings.ToUpper(token)
		}
		switch {
		case token == "LIMIT":
			state = limit
		case token == "OFFSET" || state == fetch && (token == "FIRST" || token == "NEXT"):
			state = count
		case token == "FETCH":
			state = fetch
		case token == "(" && (state == limit || state == count) || token == ")" && state == afterLimit:
			continue
		case state == limit && (kind == number || kind == marker):
			state = afterLimit
		case state == afterLimit && token == ",":
			state = count
		default:
			state = idle
		}
	}
	return result
}

// SQLHistoryText is deliberately not a reversible encoding. No argument
// values, string/number literals, or comments should be written to disk.
func SQLHistoryText(statement string) (text string, masked bool) {
	var out strings.Builder
	for kind, token := range sqlPieces(statement) {
		switch kind {
		case comment:
			token = " "
			masked = true
		case literal, number:
			token = "?"
			masked = true
		case word:
			switch strings.ToUpper(token) {
			case "PASSWORD", "IDENTIFIED", "TOKEN", "SECRET", "SECRET_KEY", "API_KEY", "ACCESS_KEY", "AUTHORIZATION", "CREDENTIALS", "CONNECT":
				return "", true
			}
		}
		out.WriteString(token)
	}
	return strings.TrimSpace(out.String()), masked
}
