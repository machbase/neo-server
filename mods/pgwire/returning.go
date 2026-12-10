package pgwire

import (
	"context"
	"strconv"
	"strings"
)

// insertReturning is a single-row "INSERT INTO t (cols) VALUES (...)
// RETURNING cols" whose returned columns are all given by a literal or a
// parameter in the VALUES list. Machbase has no RETURNING clause, so the
// listener runs the INSERT without it and returns the inserted values. Tools
// such as pgAdmin add "RETURNING <primary key>" to the rows they insert.
// Other RETURNING forms (expressions, defaults, several rows) are left to
// Machbase, which rejects them.
type insertReturning struct {
	sql  string // the INSERT without RETURNING
	cols []Column
	srcs []retSource
}

// retSource is a returned value: parameter param (0-based) or the literal
// val when param < 0. oid is the type of a literal or of a "$n::TYPE" cast.
type retSource struct {
	param int
	val   any
	oid   uint32
}

// parseInsertReturning recognizes the supported INSERT ... RETURNING form.
func parseInsertReturning(sql string, toks []token) *insertReturning {
	if len(toks) < 10 || !isWordTok(toks[0], "insert") || !isWordTok(toks[1], "into") {
		return nil
	}
	ret := -1
	depth := 0
	for i, t := range toks {
		if t.Kind == tokPunct {
			switch t.Value {
			case "(":
				depth++
			case ")":
				depth--
			}
		}
		if depth == 0 && isWordTok(t, "returning") {
			ret = i
			break
		}
	}
	if ret < 0 {
		return nil
	}
	end := len(toks)
	if isPunctTok(toks[end-1], ";") {
		end--
	}
	names, ok := identList(toks[ret+1 : end])
	if !ok {
		return nil
	}
	// Table name, possibly qualified.
	i := 2
	for {
		if i >= ret || !isNameTok(toks[i]) {
			return nil
		}
		i++
		if i < ret && isPunctTok(toks[i], ".") {
			i++
			continue
		}
		break
	}
	if i >= ret || !isPunctTok(toks[i], "(") {
		return nil
	}
	j := i + 1
	for j < ret && !isPunctTok(toks[j], ")") {
		j++
	}
	cols, ok := identList(toks[i+1 : j])
	if !ok || j+2 >= ret || !isWordTok(toks[j+1], "values") || !isPunctTok(toks[j+2], "(") {
		return nil
	}
	exprs, close := splitValues(toks, j+3, ret)
	if close != ret-1 || len(exprs) != len(cols) {
		return nil
	}
	srcByCol := map[string]retSource{}
	for k, e := range exprs {
		if src, ok := valueSource(sql, e); ok {
			srcByCol[cols[k]] = src
		}
	}
	ir := &insertReturning{sql: strings.TrimSpace(sql[:toks[ret].Pos])}
	for _, n := range names {
		src, ok := srcByCol[n]
		if !ok {
			return nil
		}
		ir.cols = append(ir.cols, Column{Name: n, OID: src.oid})
		ir.srcs = append(ir.srcs, src)
	}
	return ir
}

// identList parses "a , b , c".
func identList(toks []token) ([]string, bool) {
	var names []string
	for k, t := range toks {
		if k%2 == 1 {
			if !isPunctTok(t, ",") {
				return nil, false
			}
			continue
		}
		if !isNameTok(t) {
			return nil, false
		}
		names = append(names, t.Value)
	}
	return names, len(names) > 0 && len(toks)%2 == 1
}

// splitValues splits the VALUES list that starts at from into its
// expressions and returns the index of the closing parenthesis.
func splitValues(toks []token, from, limit int) ([][]token, int) {
	var exprs [][]token
	depth, start := 0, from
	for k := from; k < limit; k++ {
		t := toks[k]
		if t.Kind != tokPunct {
			continue
		}
		switch t.Value {
		case "(", "[":
			depth++
		case "]":
			depth--
		case ")":
			if depth == 0 {
				return append(exprs, toks[start:k]), k
			}
			depth--
		case ",":
			if depth == 0 {
				exprs = append(exprs, toks[start:k])
				start = k + 1
			}
		}
	}
	return nil, -1
}

// valueSource returns the source of a VALUES expression that is a literal or
// a parameter, optionally followed by casts.
func valueSource(sql string, e []token) (retSource, bool) {
	src := retSource{param: -1, oid: oidText}
	if len(e) == 0 {
		return src, false
	}
	n := 1
	switch t := e[0]; {
	case isPunctTok(t, "$") && len(e) > 1 && e[1].Kind == tokNumber:
		idx, err := strconv.Atoi(e[1].Value)
		if err != nil || idx < 1 {
			return src, false
		}
		src.param, src.oid, n = idx-1, oidUnspecified, 2
	case isPunctTok(t, "-") && len(e) > 1 && e[1].Kind == tokNumber:
		src.val, n = vnumber("-"+e[1].Value), 2
	case t.Kind == tokNumber:
		src.val = vnumber(t.Value)
	case t.Kind == tokString:
		src.val = t.Value
	case isWordTok(t, "true"), isWordTok(t, "false"):
		src.val, src.oid = t.Value == "true", oidBool
	case isWordTok(t, "null"):
	default:
		return src, false
	}
	switch src.val.(type) {
	case int64:
		src.oid = oidInt8
	case float64:
		src.oid = oidFloat8
	}
	rest := e[n:]
	if len(rest) == 0 {
		return src, true
	}
	if !isPunctTok(rest[0], "::") {
		return src, false
	}
	for _, t := range rest {
		if t.Kind == tokPunct {
			switch t.Value {
			case "::", "(", ")", ",", "[", "]":
			default:
				return src, false
			}
		}
	}
	if _, oid, ok := parseCast(sql, rest[0].Pos); ok && oid != 0 {
		src.oid = oid
	}
	return src, true
}

// resolve sets the types of the parameter columns from the statement
// parameter types.
func (ir *insertReturning) resolve(paramOIDs []uint32) {
	for k, src := range ir.srcs {
		if src.param >= 0 && ir.cols[k].OID == oidUnspecified {
			ir.cols[k].OID = oidText
			if src.param < len(paramOIDs) && paramOIDs[src.param] != 0 {
				ir.cols[k].OID = paramOIDs[src.param]
			}
		}
	}
}

// result returns the RETURNING rows of an INSERT that inserted n rows.
func (ir *insertReturning) result(params []any, n int64) *staticResult {
	if n < 1 {
		return newStaticResult(ir.cols)
	}
	row := make([]any, len(ir.srcs))
	for k, src := range ir.srcs {
		row[k] = src.val
		if src.param >= 0 && src.param < len(params) {
			row[k] = params[src.param]
		}
	}
	return newStaticResult(ir.cols, row)
}

// literal reports whether all returned values are literals, as required in
// the simple query protocol.
func (ir *insertReturning) literal() bool {
	for _, src := range ir.srcs {
		if src.param >= 0 {
			return false
		}
	}
	return true
}

// execInsertReturning runs ir from the simple query protocol.
func (s *session) execInsertReturning(ir *insertReturning, toks []token) *pgError {
	res, err := s.db.Exec(context.Background(), ir.sql)
	if err != nil {
		if s.tx != txIdle {
			s.writes++
		}
		return s.engineError(err)
	}
	tag := s.completionTag(res, toks)
	n := res.RowsAffected()
	res.Close()
	ir.resolve(nil)
	out := ir.result(nil, n)
	s.be.Send(rowDescription(out.Columns(), nil))
	if _, _, perr := s.sendRowsFrom(out, s.newRowWriter(out.Columns(), nil), 0); perr != nil {
		return perr
	}
	s.commandComplete(tag)
	return nil
}

func isWordTok(t token, w string) bool  { return t.Kind == tokWord && t.Value == w }
func isPunctTok(t token, p string) bool { return t.Kind == tokPunct && t.Value == p }
func isNameTok(t token) bool {
	return (t.Kind == tokWord && !vreserved[t.Value]) || t.Kind == tokIdent
}
