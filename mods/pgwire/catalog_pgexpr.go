package pgwire

import (
	"math"
	"strconv"
	"strings"
)

// Boolean expressions of the virtual catalog queries (see catalog_pgcatalog.go).

type vkind int

const (
	vConst   vkind = iota // val
	vParam                // $idx+1
	vColumn               // alias.name
	vCast                 // kids[0]::name
	vCompare              // kids[0] op kids[1]
	vAnd
	vOr
	vNot
	vIsNull // kids[0] IS [NOT] NULL
	vLike   // kids[0] [NOT] LIKE kids[1] [ESCAPE kids[2]]
	vIn     // kids[0] [NOT] IN (kids[1:]...)
)

type vexpr struct {
	kind  vkind
	op    string
	not   bool
	val   any
	idx   int
	alias string
	name  string
	kids  []*vexpr
}

// vparser is a recursive descent parser over tokens.
type vparser struct {
	toks []token
	pos  int
}

func (p *vparser) done() bool { return p.pos == len(p.toks) }

func (p *vparser) peek(off int) token {
	if p.pos+off < len(p.toks) {
		return p.toks[p.pos+off]
	}
	return token{Kind: tokPunct}
}

// word consumes the keyword w.
func (p *vparser) word(w string) bool {
	if t := p.peek(0); t.Kind == tokWord && t.Value == w {
		p.pos++
		return true
	}
	return false
}

func (p *vparser) punct(c string) bool {
	if t := p.peek(0); t.Kind == tokPunct && t.Value == c {
		p.pos++
		return true
	}
	return false
}

func (p *vparser) parseOr() *vexpr {
	a := p.parseAnd()
	for a != nil && p.word("or") {
		b := p.parseAnd()
		if b == nil {
			return nil
		}
		a = &vexpr{kind: vOr, kids: []*vexpr{a, b}}
	}
	return a
}

func (p *vparser) parseAnd() *vexpr {
	a := p.parseNot()
	for a != nil && p.word("and") {
		b := p.parseNot()
		if b == nil {
			return nil
		}
		a = &vexpr{kind: vAnd, kids: []*vexpr{a, b}}
	}
	return a
}

func (p *vparser) parseNot() *vexpr {
	if p.word("not") {
		a := p.parseNot()
		if a == nil {
			return nil
		}
		return &vexpr{kind: vNot, kids: []*vexpr{a}}
	}
	return p.parsePredicate()
}

func (p *vparser) parsePredicate() *vexpr {
	a := p.parseOperand()
	if a == nil {
		return nil
	}
	if p.word("is") {
		not := p.word("not")
		if !p.word("null") {
			return nil
		}
		return &vexpr{kind: vIsNull, not: not, kids: []*vexpr{a}}
	}
	not := false
	if t := p.peek(0); t.Kind == tokWord && t.Value == "not" {
		if n := p.peek(1); n.Kind == tokWord && (n.Value == "like" || n.Value == "in") {
			p.pos++
			not = true
		}
	}
	switch {
	case p.word("like"):
		b := p.parseOperand()
		if b == nil {
			return nil
		}
		e := &vexpr{kind: vLike, not: not, kids: []*vexpr{a, b}}
		if p.word("escape") {
			c := p.parseOperand()
			if c == nil {
				return nil
			}
			e.kids = append(e.kids, c)
		}
		return e
	case p.word("in"):
		if !p.punct("(") {
			return nil
		}
		e := &vexpr{kind: vIn, not: not, kids: []*vexpr{a}}
		for {
			b := p.parseOperand()
			if b == nil {
				return nil
			}
			e.kids = append(e.kids, b)
			if p.punct(")") {
				return e
			}
			if !p.punct(",") {
				return nil
			}
		}
	case not:
		return nil
	}
	op := ""
	switch {
	case p.punct("="):
		op = "="
	case p.punct("!"):
		if !p.punct("=") {
			return nil
		}
		op = "<>"
	case p.punct("<"):
		op = "<"
		if p.punct(">") {
			op = "<>"
		} else if p.punct("=") {
			op = "<="
		}
	case p.punct(">"):
		op = ">"
		if p.punct("=") {
			op = ">="
		}
	default:
		return a
	}
	b := p.parseOperand()
	if b == nil {
		return nil
	}
	return &vexpr{kind: vCompare, op: op, kids: []*vexpr{a, b}}
}

// vreserved are the keywords that cannot be column names.
var vreserved = map[string]bool{
	"and": true, "or": true, "not": true, "is": true, "like": true, "in": true, "escape": true,
	"select": true, "from": true, "where": true, "order": true, "limit": true, "on": true,
	"join": true, "left": true, "inner": true, "outer": true, "as": true, "by": true,
}

// parseOperand parses a column reference, parameter, literal or
// parenthesized expression, optionally followed by casts.
func (p *vparser) parseOperand() *vexpr {
	var e *vexpr
	t := p.peek(0)
	switch {
	case t.Kind == tokPunct && t.Value == "$":
		n := p.peek(1)
		idx, err := strconv.Atoi(n.Value)
		if n.Kind != tokNumber || err != nil || idx < 1 {
			return nil
		}
		p.pos += 2
		e = &vexpr{kind: vParam, idx: idx - 1}
	case t.Kind == tokString:
		p.pos++
		e = &vexpr{kind: vConst, val: t.Value}
	case t.Kind == tokNumber:
		p.pos++
		e = &vexpr{kind: vConst, val: vnumber(t.Value)}
	case t.Kind == tokPunct && t.Value == "-" && p.peek(1).Kind == tokNumber:
		p.pos += 2
		e = &vexpr{kind: vConst, val: vnumber("-" + p.toks[p.pos-1].Value)}
	case t.Kind == tokPunct && t.Value == "(":
		p.pos++
		e = p.parseOr()
		if e == nil || !p.punct(")") {
			return nil
		}
	case t.Kind == tokWord && (t.Value == "true" || t.Value == "false"):
		p.pos++
		e = &vexpr{kind: vConst, val: t.Value == "true"}
	case t.Kind == tokWord && t.Value == "null":
		p.pos++
		e = &vexpr{kind: vConst}
	case (t.Kind == tokWord && !vreserved[t.Value]) || t.Kind == tokIdent:
		p.pos++
		e = &vexpr{kind: vColumn, name: t.Value}
		if p.peek(0).Kind == tokPunct && p.peek(0).Value == "." {
			n := p.peek(1)
			if n.Kind != tokWord && n.Kind != tokIdent {
				return nil
			}
			p.pos += 2
			e.alias, e.name = e.name, n.Value
		}
	default:
		return nil
	}
	for p.punct("::") {
		t := p.peek(0)
		if t.Kind != tokWord {
			return nil
		}
		p.pos++
		e = &vexpr{kind: vCast, name: t.Value, kids: []*vexpr{e}}
	}
	return e
}

func vnumber(s string) any {
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n
	}
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

// vnum converts numbers and numeric strings to float64.
func vnum(v any) (float64, bool) {
	switch n := v.(type) {
	case uint32:
		return float64(n), true
	case int16, int32, int64, float32, float64:
		return toFloat64(n), true
	case int:
		return float64(n), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return f, err == nil && !math.IsNaN(f)
	case []byte:
		return vnum(string(n))
	}
	return 0, false
}

// compareValues orders two values: numerically when both are numbers,
// otherwise by their text. NULL sorts after any other value.
func compareValues(a, b any) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	}
	// A boolean compares with a boolean literal or parameter text, e.g.
	// "datistemplate = $1" bound to the text "false".
	if _, ok := a.(bool); ok {
		if v := vbool(b); v != nil {
			b = v
		}
	} else if _, ok := b.(bool); ok {
		if v := vbool(a); v != nil {
			a = v
		}
	}
	if x, ok := vnum(a); ok {
		if y, ok := vnum(b); ok {
			switch {
			case x < y:
				return -1
			case x > y:
				return 1
			}
			return 0
		}
	}
	return strings.Compare(vtext(a), vtext(b))
}

// vtext is the text form of a catalog value; booleans are "t" / "f" so that
// they compare equal to the PostgreSQL literals.
func vtext(v any) string {
	if b, ok := v.(bool); ok {
		if b {
			return "t"
		}
		return "f"
	}
	return valueString(v, nil)
}

func vbool(v any) any {
	switch b := v.(type) {
	case nil, bool:
		return b
	case string:
		switch strings.ToLower(b) {
		case "t", "true", "y", "yes", "on", "1":
			return true
		case "f", "false", "n", "no", "off", "0":
			return false
		}
	}
	return nil
}

// eval evaluates e on row with SQL three-valued logic: a predicate returns
// true, false or nil (unknown). A nil row has only NULL columns.
func (vc *vcatRun) eval(e *vexpr, row vrow) any {
	if e == nil {
		return true
	}
	switch e.kind {
	case vConst:
		return e.val
	case vParam:
		if e.idx < len(vc.params) {
			if b, ok := vc.params[e.idx].([]byte); ok {
				return string(b)
			}
			return vc.params[e.idx]
		}
		return nil
	case vColumn:
		return row[e.alias][e.name]
	case vCast:
		v := vc.eval(e.kids[0], row)
		s, ok := v.(string)
		if !ok {
			return v
		}
		switch e.name {
		case "regclass":
			if oid, ok := regclassOids[strings.TrimPrefix(s, "pg_catalog.")]; ok {
				return oid
			}
			if snap, perr := vc.snapshot(); perr == nil {
				if t, ok := snap.findTable(vc.s.currentSchema(), s); ok {
					return uint32(t.id)
				}
			}
		case "regproc":
			return strings.TrimPrefix(s, "pg_catalog.")
		case "bool", "boolean":
			return vbool(s)
		}
		return v
	case vCompare:
		a, b := vc.eval(e.kids[0], row), vc.eval(e.kids[1], row)
		if a == nil || b == nil {
			return nil
		}
		c := compareValues(a, b)
		switch e.op {
		case "=":
			return c == 0
		case "<>":
			return c != 0
		case "<":
			return c < 0
		case "<=":
			return c <= 0
		case ">":
			return c > 0
		}
		return c >= 0
	case vAnd, vOr:
		a, b := vbool(vc.eval(e.kids[0], row)), vbool(vc.eval(e.kids[1], row))
		stop := e.kind == vOr // the value that decides the result
		if a == stop || b == stop {
			return stop
		}
		if a == nil || b == nil {
			return nil
		}
		return !stop
	case vNot:
		if b, ok := vbool(vc.eval(e.kids[0], row)).(bool); ok {
			return !b
		}
		return nil
	case vIsNull:
		return (vc.eval(e.kids[0], row) == nil) != e.not
	case vLike:
		a, b := vc.eval(e.kids[0], row), vc.eval(e.kids[1], row)
		if a == nil || b == nil {
			return nil
		}
		pattern := vtext(b)
		if len(e.kids) > 2 {
			esc := vc.eval(e.kids[2], row)
			if esc == nil {
				return nil
			}
			pattern = likeEscape(pattern, vtext(esc))
		}
		return likeMatch(pattern, vtext(a)) != e.not
	case vIn:
		a := vc.eval(e.kids[0], row)
		if a == nil {
			return nil
		}
		var ret any = false
		for _, k := range e.kids[1:] {
			b := vc.eval(k, row)
			if b == nil {
				ret = nil
			} else if compareValues(a, b) == 0 {
				return !e.not
			}
		}
		if ret == nil {
			return nil
		}
		return e.not
	}
	return nil
}

// likeEscape rewrites a LIKE pattern with the escape character esc into one
// with the default escape character '\'. An empty esc disables escaping.
func likeEscape(pattern, esc string) string {
	if esc == `\` {
		return pattern
	}
	var sb strings.Builder
	escaped := false
	for _, r := range pattern {
		switch {
		case escaped:
			if r == '\\' {
				sb.WriteString(`\\`)
			} else {
				sb.WriteRune('\\')
				sb.WriteRune(r)
			}
			escaped = false
		case esc != "" && string(r) == esc:
			escaped = true
		case r == '\\':
			sb.WriteString(`\\`)
		default:
			sb.WriteRune(r)
		}
	}
	return sb.String()
}
