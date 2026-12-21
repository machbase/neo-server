package pgwire

import (
	"context"
	"strings"

	"github.com/machbase/neo-client/v2/api"
)

// In simple mode pgJDBC inlines a string parameter as ('...'). Machbase
// interprets the empty literal as NULL, whereas an empty native bind carries
// a distinct length marker. Preserve that marker on direct input values.
// Predicates, computed expressions, explicit NULL and SELECT are untouched.
func emptyInputs(toks []token) []token {
	toks = trimSemicolon(toks)
	if len(toks) == 0 {
		return nil
	}
	var exprs [][]token
	switch {
	case isWordTok(toks[0], "insert"):
		i := topLevelWord(toks, 1, "values")
		if i < 0 || i+1 >= len(toks) || !isPunctTok(toks[i+1], "(") {
			return nil
		}
		parts, end := splitValues(toks, i+2, len(toks))
		if end != len(toks)-1 {
			return nil
		}
		exprs = parts
	case isWordTok(toks[0], "update"):
		i := topLevelWord(toks, 1, "set")
		if i < 0 {
			return nil
		}
		if end := topLevelWord(toks, i+1, "where"); end >= 0 {
			toks = toks[:end]
		}
		for _, item := range splitTopLevel(toks[i+1:], func(t token) bool { return isPunctTok(t, ",") }) {
			if j := indexEqual(item); j >= 0 {
				exprs = append(exprs, item[j+1:])
			}
		}
	default:
		return nil
	}
	var out []token
	for _, part := range exprs {
		for len(part) >= 3 && isPunctTok(part[0], "(") && isPunctTok(part[len(part)-1], ")") {
			part = part[1 : len(part)-1]
		}
		if len(part) == 1 && part[0].Kind == tokString && part[0].Raw == "''" {
			out = append(out, part[0])
		}
	}
	return out
}

func indexEqual(toks []token) int {
	for i, t := range toks {
		if isPunctTok(t, "=") {
			return i
		}
	}
	return -1
}

func (s *session) execInput(sql string, toks []token) (Result, error) {
	ctx := context.Background()
	if !s.nativeSession() || !strings.Contains(sql, "''") {
		return s.db.Exec(ctx, sql)
	}
	empty := emptyInputs(toks)
	if len(empty) == 0 {
		return s.db.Exec(ctx, sql)
	}
	var b strings.Builder
	last := 0
	args := make([]BindArg, len(empty))
	for i, t := range empty {
		b.WriteString(sql[last:t.Pos])
		b.WriteByte('?')
		last = t.Pos + len(t.Raw)
		args[i] = BindArg{Type: api.SqlTypeString, Value: ""}
	}
	b.WriteString(sql[last:])
	prep, err := s.db.Prepare(ctx, b.String())
	if err != nil {
		return nil, err
	}
	defer prep.Close()
	if len(prep.Params()) != len(args) {
		return nil, newError(codeSyntaxError, "unexpected placeholder in simple statement")
	}
	return prep.Execute(ctx, args)
}
