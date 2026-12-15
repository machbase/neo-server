package pgwire

import (
	"context"
	"strconv"
	"strings"
)

// Single-row INSERT with a transaction-protected read by primary key.
// The result must come from storage, including server casts and rounding.
type insertReturning struct {
	sql        string // the INSERT without RETURNING
	cols       []Column
	positional []retSource
	table      string
	inputs     map[string]retSource
	lookup     string
	keys       []retSource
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
	if len(toks) < 9 || !isWordTok(toks[0], "insert") || !isWordTok(toks[1], "into") {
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
	j := i
	var cols []string
	if j < ret && isPunctTok(toks[j], "(") {
		j++
		for j < ret && !isPunctTok(toks[j], ")") {
			j++
		}
		cols, ok = identList(toks[i+1 : j])
		if !ok {
			return nil
		}
		j++
	}
	if j+1 >= ret || !isWordTok(toks[j], "values") || !isPunctTok(toks[j+1], "(") {
		return nil
	}
	exprs, close := splitValues(toks, j+2, ret)
	if close != ret-1 || len(exprs) == 0 || cols != nil && len(exprs) != len(cols) {
		return nil
	}
	ir := &insertReturning{sql: strings.TrimSpace(sql[:toks[ret].Pos]), table: strings.TrimSpace(sql[toks[2].Pos:toks[i].Pos]), inputs: map[string]retSource{}}
	for k, e := range exprs {
		src, ok := valueSource(sql, e)
		if !ok {
			if cols == nil {
				return nil
			}
			continue
		}
		if cols == nil {
			ir.positional = append(ir.positional, src)
		} else {
			ir.inputs[strings.ToLower(cols[k])] = src
		}
	}
	for _, n := range names {
		if _, found := ir.inputs[strings.ToLower(n)]; !found && cols != nil {
			return nil
		}
		ir.cols = append(ir.cols, Column{Name: n})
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

func (ir *insertReturning) literal() bool {
	for _, src := range ir.inputs {
		if src.param >= 0 {
			return false
		}
	}
	for _, src := range ir.positional {
		if src.param >= 0 {
			return false
		}
	}
	return true
}

// execInsertReturning runs ir from the simple query protocol.
func (s *session) execInsertReturning(ir *insertReturning, toks []token) *pgError {
	if perr := s.planReturning(ir); perr != nil {
		return perr
	}
	out, tag, perr := s.insertAndRead(ir, toks, nil, func() (Result, error) { return s.execInput(ir.sql, tokenize(ir.sql)) })
	if perr != nil {
		return perr
	}
	s.be.Send(rowDescription(out.Columns(), nil))
	if _, _, perr := s.sendRowsFrom(out, s.newRowWriter(out.Columns(), nil), 0); perr != nil {
		return perr
	}
	s.commandComplete(tag)
	return nil
}

func (s *session) insertAndRead(ir *insertReturning, toks []token, params []any, insert func() (Result, error)) (*staticResult, string, *pgError) {
	owned := s.tx == txIdle
	if owned {
		if e := s.execEngineSilent("BEGIN"); e != nil {
			return nil, "", e
		}
		defer func() {
			if owned {
				_ = s.execEngineSilent("ROLLBACK")
			}
		}()
	}
	res, err := insert()
	if err != nil {
		if s.tx != txIdle {
			s.writes++
		}
		return nil, "", s.engineError(err)
	}
	tag := s.completionTag(res, toks)
	n := res.RowsAffected()
	res.Close()
	out := newStaticResult(ir.cols)
	if n > 0 {
		row, e := s.readInserted(ir, params)
		if e != nil {
			return nil, "", e
		}
		out.rows = [][]any{row}
	}
	if owned {
		if e := s.execEngineSilent("COMMIT"); e != nil {
			return nil, "", e
		}
		owned = false
	}
	return out, tag, nil
}

// Resolve identifiers from the visible catalog. Only a complete primary key
// can identify one stored row, and the read must share the INSERT transaction.
func (s *session) planReturning(ir *insertReturning) *pgError {
	schema, name, ok := parseRelationName(ir.table)
	if schema == "" {
		schema = s.currentSchema()
	}
	unsupported := newError(codeFeatureNotSupported, "RETURNING requires a transaction table and all primary key values")
	if !ok {
		return unsupported
	}
	tables, e := s.allTables()
	if e != nil {
		return e
	}
	for _, table := range tables {
		if !strings.EqualFold(table.schema, schema) || !strings.EqualFold(table.name, name) {
			continue
		}
		if table.typ != 8 {
			return unsupported
		}
		columns, e := s.tableColumns(table)
		if e != nil {
			return e
		}
		if len(ir.positional) > 0 {
			if len(ir.positional) != len(columns) {
				return unsupported
			}
			for i, c := range columns {
				ir.inputs[strings.ToLower(c.name)] = ir.positional[i]
			}
		}
		var terms, names []string
		for _, c := range columns {
			if !c.primaryKey() {
				continue
			}
			src, found := ir.inputs[strings.ToLower(c.name)]
			if !found {
				return unsupported
			}
			terms = append(terms, quoteIdent(c.name)+"=?")
			ir.keys = append(ir.keys, src)
		}
		if len(terms) == 0 {
			return unsupported
		}
		for _, c := range ir.cols {
			names = append(names, quoteIdent(c.Name))
		}
		ir.lookup = "SELECT " + strings.Join(names, ",") + " FROM " + ir.table + " WHERE " + strings.Join(terms, " AND ")
		stmt, err := s.db.Prepare(context.Background(), ir.lookup)
		if err != nil {
			return s.engineError(err)
		}
		defer stmt.Close()
		if len(stmt.Columns()) != len(ir.cols) || len(stmt.Params()) != len(terms) {
			return unsupported
		}
		ir.cols = append([]Column(nil), stmt.Columns()...)
		return nil
	}
	return unsupported
}

func (s *session) readInserted(ir *insertReturning, params []any) ([]any, *pgError) {
	ctx := context.Background()
	p, err := s.db.Prepare(ctx, ir.lookup)
	if err != nil {
		return nil, s.engineError(err)
	}
	defer p.Close()
	if len(p.Params()) != len(ir.keys) {
		return nil, newError(codeDatatypeMismatch, "RETURNING key shape changed")
	}
	args := make([]BindArg, len(ir.keys))
	for i, src := range ir.keys {
		v := src.val
		if src.param >= 0 {
			if src.param >= len(params) {
				return nil, newError(codeProtocolViolation, "missing RETURNING key parameter")
			}
			v = params[src.param]
		}
		a, e := s.bindArg(i, v, src.oid, p.Params()[i])
		if e != nil {
			return nil, e
		}
		args[i] = a
	}
	r, err := p.Execute(ctx, args)
	if err != nil {
		return nil, s.engineError(err)
	}
	defer r.Close()
	row, err := r.Next(ctx)
	if err != nil {
		return nil, s.engineError(err)
	}
	if row == nil {
		return nil, newError(codeDataException, "RETURNING could not identify the inserted row")
	}
	row = append([]any(nil), row...)
	next, err := r.Next(ctx)
	if err != nil {
		return nil, s.engineError(err)
	}
	if next != nil {
		return nil, newError(codeDataException, "RETURNING matched multiple rows")
	}
	return row, nil
}

func isWordTok(t token, w string) bool  { return t.Kind == tokWord && t.Value == w }
func isPunctTok(t token, p string) bool { return t.Kind == tokPunct && t.Value == p }
func isNameTok(t token) bool {
	return (t.Kind == tokWord && !vreserved[t.Value]) || t.Kind == tokIdent
}
