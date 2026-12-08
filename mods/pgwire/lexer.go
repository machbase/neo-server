package pgwire

import (
	"strings"
)

type tokenKind int

const (
	tokWord   tokenKind = iota // unquoted identifier or keyword, lower-cased in Value
	tokIdent                   // double-quoted identifier, Value is unescaped
	tokString                  // single-quoted string literal, Value is unescaped
	tokNumber                  // numeric literal
	tokPunct                   // any other single character (or "::")
)

type token struct {
	Kind  tokenKind
	Value string
	Raw   string
	Pos   int // byte offset of the token in the statement
}

// skipComment returns the index after the comment that starts at i, or i if
// there is no comment at i. Block comments nest like PostgreSQL.
func skipComment(sql string, i int) int {
	if i+1 >= len(sql) {
		return i
	}
	if sql[i] == '-' && sql[i+1] == '-' {
		j := strings.IndexByte(sql[i:], '\n')
		if j < 0 {
			return len(sql)
		}
		return i + j + 1
	}
	if sql[i] == '/' && sql[i+1] == '*' {
		depth := 0
		j := i
		for j < len(sql) {
			if j+1 < len(sql) && sql[j] == '/' && sql[j+1] == '*' {
				depth++
				j += 2
				continue
			}
			if j+1 < len(sql) && sql[j] == '*' && sql[j+1] == '/' {
				depth--
				j += 2
				if depth == 0 {
					return j
				}
				continue
			}
			j++
		}
		return len(sql)
	}
	return i
}

// skipQuoted returns the index after the quoted section that starts at i with
// the quote character q. A doubled quote is an escaped quote.
func skipQuoted(sql string, i int, q byte) int {
	j := i + 1
	for j < len(sql) {
		if sql[j] == q {
			if j+1 < len(sql) && sql[j+1] == q {
				j += 2
				continue
			}
			return j + 1
		}
		j++
	}
	return len(sql)
}

// splitStatements splits sql into top-level statements separated by
// semicolons. Statements that contain only whitespace and comments are
// dropped. The returned statements do not include the separator.
// Semicolons inside comments, string literals and quoted identifiers are not
// separators. String literals follow standard_conforming_strings=on: a
// backslash is an ordinary character and a quote is escaped by doubling it.
func splitStatements(sql string) []string {
	var ret []string
	start := 0
	i := 0
	for i < len(sql) {
		c := sql[i]
		switch {
		case c == '\'' || c == '"':
			i = skipQuoted(sql, i, c)
		case c == '-' || c == '/':
			if j := skipComment(sql, i); j != i {
				i = j
			} else {
				i++
			}
		case c == ';':
			if s := sql[start:i]; !isBlankSQL(s) {
				ret = append(ret, s)
			}
			i++
			start = i
		default:
			i++
		}
	}
	if s := sql[start:]; !isBlankSQL(s) {
		ret = append(ret, s)
	}
	return ret
}

// isBlankSQL reports whether sql contains only whitespace and comments.
func isBlankSQL(sql string) bool {
	i := 0
	for i < len(sql) {
		c := sql[i]
		if isSpace(c) {
			i++
			continue
		}
		if j := skipComment(sql, i); j != i {
			i = j
			continue
		}
		return false
	}
	return true
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

func isWordStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
}

func isWordPart(c byte) bool {
	return isWordStart(c) || (c >= '0' && c <= '9') || c == '$'
}

func isDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

// tokenize splits a single statement into tokens, dropping whitespace and
// comments. It is used only to recognize the control statements that the
// listener answers by itself.
func tokenize(sql string) []token {
	var ret []token
	i := 0
	for i < len(sql) {
		c := sql[i]
		if isSpace(c) {
			i++
			continue
		}
		if j := skipComment(sql, i); j != i {
			i = j
			continue
		}
		start := i
		switch {
		case c == '\'' || c == '"':
			j := skipQuoted(sql, i, c)
			raw := sql[i:j]
			body := raw[1:]
			if strings.HasSuffix(body, string(c)) {
				body = body[:len(body)-1]
			}
			body = strings.ReplaceAll(body, string([]byte{c, c}), string(c))
			kind := tokString
			if c == '"' {
				kind = tokIdent
			}
			ret = append(ret, token{Kind: kind, Value: body, Raw: raw})
			i = j
		case isWordStart(c):
			j := i + 1
			for j < len(sql) && isWordPart(sql[j]) {
				j++
			}
			raw := sql[i:j]
			ret = append(ret, token{Kind: tokWord, Value: strings.ToLower(raw), Raw: raw})
			i = j
		case isDigit(c) || (c == '.' && i+1 < len(sql) && isDigit(sql[i+1])):
			j := i + 1
			for j < len(sql) && (isDigit(sql[j]) || sql[j] == '.') {
				j++
			}
			raw := sql[i:j]
			ret = append(ret, token{Kind: tokNumber, Value: raw, Raw: raw})
			i = j
		case c == ':' && i+1 < len(sql) && sql[i+1] == ':':
			ret = append(ret, token{Kind: tokPunct, Value: "::", Raw: "::"})
			i += 2
		default:
			ret = append(ret, token{Kind: tokPunct, Value: string(c), Raw: string(c)})
			i++
		}
		ret[len(ret)-1].Pos = start
	}
	return ret
}
