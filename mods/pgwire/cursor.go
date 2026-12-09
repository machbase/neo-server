package pgwire

import (
	"context"
	"strconv"
)

const codeInvalidCursorName = "34000"

// parseDeclare parses
//
//	DECLARE name [BINARY] [ASENSITIVE|INSENSITIVE] [NO SCROLL] CURSOR
//	        [{WITH|WITHOUT} HOLD] FOR query
//
// SCROLL cursors are rejected because results can only be read forward.
func parseDeclare(m *tokenMatcher) control {
	name, ok := m.name()
	if !ok {
		return control{}
	}
	ctl := control{kind: ctlDeclare, tag: "DECLARE CURSOR", name: name}
options:
	for {
		w, ok := m.word("binary", "asensitive", "insensitive", "no", "scroll", "cursor")
		if !ok {
			return control{}
		}
		switch w {
		case "binary":
			ctl.binary = true
		case "asensitive", "insensitive":
		case "no":
			if _, ok := m.word("scroll"); !ok {
				return control{}
			}
		case "scroll":
			ctl.err = newError(codeFeatureNotSupported, "SCROLL cursors are not supported")
		default: // "cursor"
			break options
		}
	}
	if w, ok := m.word("with", "without"); ok {
		if _, ok := m.word("hold"); !ok {
			return control{}
		}
		ctl.hold = w == "with"
	}
	if _, ok := m.word("for"); !ok || m.done() {
		return control{}
	}
	ctl.pos = m.toks[m.pos].Pos
	return ctl
}

// parseFetch parses FETCH and MOVE with the forward directions:
//
//	{FETCH|MOVE} [NEXT | FORWARD [count|ALL] | count | ALL] [FROM|IN] name
func parseFetch(m *tokenMatcher, verb string) control {
	ctl := control{kind: ctlFetch, tag: "FETCH", count: 1}
	if verb == "move" {
		ctl.kind, ctl.tag = ctlMove, "MOVE"
	}
	count := func() bool {
		if _, ok := m.word("all"); ok {
			ctl.count = -1
			return true
		}
		if m.done() || m.toks[m.pos].Kind != tokNumber {
			return false
		}
		n, err := strconv.ParseInt(m.toks[m.pos].Value, 10, 64)
		if err != nil || n < 0 {
			return false
		}
		ctl.count = n
		m.pos++
		return true
	}
	if w, ok := m.word("next", "forward", "prior", "first", "last", "absolute", "relative", "backward"); ok {
		switch w {
		case "next":
		case "forward":
			count()
		default:
			ctl.err = newError(codeFeatureNotSupported, "%s %s is not supported; cursors can only move forward",
				verb, w)
			return ctl
		}
	} else if !m.done() && m.toks[m.pos].Kind == tokPunct && m.toks[m.pos].Value == "-" {
		ctl.err = newError(codeFeatureNotSupported, "cursors can only move forward")
		return ctl
	} else {
		count()
	}
	m.word("from", "in")
	name, ok := m.name()
	if !ok || !m.done() {
		return control{}
	}
	ctl.name = name
	return ctl
}

// parseClose parses CLOSE name and CLOSE ALL.
func parseClose(m *tokenMatcher) control {
	if _, ok := m.word("all"); ok && m.done() {
		return control{kind: ctlClose, tag: "CLOSE CURSOR ALL"}
	}
	name, ok := m.name()
	if !ok || !m.done() {
		return control{}
	}
	return control{kind: ctlClose, tag: "CLOSE CURSOR", name: name}
}

// openCursor registers res as the cursor declared by ctl. Cursors are
// portals that can be read with FETCH. Unlike PostgreSQL, a cursor may be
// declared outside a transaction block; it then lives until CLOSE.
func (s *session) openCursor(ctl control, res Result) *pgError {
	if _, exists := s.portals[ctl.name]; exists || ctl.name == "" {
		res.Close()
		return newError(codeDuplicateCursor, "cursor %q already exists", ctl.name)
	}
	if perr := s.checkPortalLimit(); perr != nil {
		res.Close()
		return perr
	}
	if !res.IsSelect() {
		res.Close()
		return newError(codeInvalidCursorDefinition, "cursor can only scan a query that returns rows")
	}
	p := &portal{
		name:    ctl.name,
		cols:    res.Columns(),
		res:     res,
		started: true,
		cursor:  true,
		hold:    ctl.hold || s.tx == txIdle,
	}
	if ctl.binary {
		p.formats, _ = expandFormats([]int16{1}, len(p.cols), "result")
	}
	s.portals[ctl.name] = p
	return nil
}

func (s *session) lookupCursor(name string) (*portal, *pgError) {
	p, ok := s.portals[name]
	if !ok || !p.cursor {
		return nil, newError(codeInvalidCursorName, "cursor %q does not exist", name)
	}
	return p, nil
}

// fetchCursor returns a result that reads up to ctl.count rows from the
// cursor. For MOVE, the rows are skipped and the result is nil.
func (s *session) fetchCursor(ctl control) (Result, string, *pgError) {
	p, perr := s.lookupCursor(ctl.name)
	if perr != nil {
		return nil, "", perr
	}
	lr := &limitResult{p: p, remaining: ctl.count}
	if ctl.kind == ctlFetch {
		return lr, "FETCH", nil
	}
	var n int64
	for {
		row, err := lr.Next(context.Background())
		if err != nil {
			return nil, "", s.engineError(err)
		}
		if row == nil {
			break
		}
		n++
	}
	return nil, "MOVE " + strconv.FormatInt(n, 10), nil
}

// limitResult reads up to remaining rows (all rows when negative) from a
// cursor without closing it.
type limitResult struct {
	p         *portal
	remaining int64
}

var _ Result = (*limitResult)(nil)

func (r *limitResult) Columns() []Column   { return r.p.cols }
func (r *limitResult) RowsAffected() int64 { return 0 }
func (r *limitResult) IsSelect() bool      { return true }
func (r *limitResult) IsInsert() bool      { return false }
func (r *limitResult) IsUpdate() bool      { return false }
func (r *limitResult) IsDelete() bool      { return false }
func (r *limitResult) Close() error        { return nil }

func (r *limitResult) Next(ctx context.Context) ([]any, error) {
	if r.remaining == 0 || r.p.res == nil {
		return nil, nil
	}
	row, err := r.p.res.Next(ctx)
	if err != nil || row == nil {
		// Keep the cursor open but release the engine resources.
		r.p.res.Close()
		r.p.res = nil
		return nil, err
	}
	if r.remaining > 0 {
		r.remaining--
	}
	return row, nil
}

// closeCursor closes one cursor, or all cursors when name is empty.
func (s *session) closeCursor(ctl control) *pgError {
	if ctl.name == "" {
		for name, p := range s.portals {
			if p.cursor {
				p.close()
				delete(s.portals, name)
			}
		}
		return nil
	}
	p, perr := s.lookupCursor(ctl.name)
	if perr != nil {
		return perr
	}
	p.close()
	delete(s.portals, ctl.name)
	return nil
}
