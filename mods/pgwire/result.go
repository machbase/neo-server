package pgwire

import (
	"context"
	"strconv"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
)

// staticResult is an in-memory result produced by the listener itself,
// e.g. SHOW or the catalog queries that drivers send.
type staticResult struct {
	cols []Column
	rows [][]any
	pos  int
}

var _ Result = (*staticResult)(nil)

func newStaticResult(cols []Column, rows ...[]any) *staticResult {
	return &staticResult{cols: cols, rows: rows}
}

// textColumn returns a column reported as PG text.
func textColumn(name string) Column {
	return Column{Name: name, OID: oidText}
}

func (r *staticResult) Columns() []Column   { return r.cols }
func (r *staticResult) RowsAffected() int64 { return 0 }
func (r *staticResult) IsSelect() bool      { return true }
func (r *staticResult) IsInsert() bool      { return false }
func (r *staticResult) IsUpdate() bool      { return false }
func (r *staticResult) IsDelete() bool      { return false }
func (r *staticResult) Close() error        { return nil }

func (r *staticResult) Next(ctx context.Context) ([]any, error) {
	if r.pos >= len(r.rows) {
		return nil, nil
	}
	r.pos++
	return r.rows[r.pos-1], nil
}

// expandFormats expands Bind format codes to n entries: zero codes mean
// text for all, one code applies to all, otherwise there must be n codes.
func expandFormats(codes []int16, n int, what string) ([]int16, *pgError) {
	ret := make([]int16, n)
	switch len(codes) {
	case 0:
		return ret, nil
	case 1:
		for i := range ret {
			ret[i] = codes[0]
		}
	case n:
		copy(ret, codes)
	default:
		return nil, newError(codeProtocolViolation, "bind message has %d %s formats but %d %s",
			len(codes), what, n, what+"s")
	}
	for _, c := range ret {
		if c != pgtype.TextFormatCode && c != pgtype.BinaryFormatCode {
			return nil, newError(codeProtocolViolation, "unsupported format code: %d", c)
		}
	}
	return ret, nil
}

// rowDescription builds a RowDescription for cols. formats may be nil for
// text format.
func rowDescription(cols []Column, formats []int16) *pgproto3.RowDescription {
	fields := make([]pgproto3.FieldDescription, len(cols))
	for i, c := range cols {
		t := pgTypeOf(c)
		name := c.Name
		if c.OID == 0 {
			// Only engine labels follow the Machbase case folding; the
			// listener's own columns already carry PG names.
			name = pgColumnName(name)
		}
		fields[i] = pgproto3.FieldDescription{
			Name:         []byte(name),
			DataTypeOID:  t.OID,
			DataTypeSize: t.Size,
			TypeModifier: t.TypeMod,
		}
		if formats != nil {
			fields[i].Format = formats[i]
		}
	}
	return &pgproto3.RowDescription{Fields: fields}
}

// rowWriter sends DataRow messages in the requested formats.
type rowWriter struct {
	s       *session
	cols    []Column
	oids    []uint32
	formats []int16
	text    textEncoder
	bin     binaryEncoder
	values  [][]byte
	pending int
}

func (s *session) newRowWriter(cols []Column, formats []int16) *rowWriter {
	w := &rowWriter{
		s:       s,
		cols:    cols,
		oids:    make([]uint32, len(cols)),
		formats: formats,
		text:    textEncoder{loc: s.params.loc},
		bin:     binaryEncoder{m: s.typeMap},
		values:  make([][]byte, len(cols)),
	}
	for i, c := range cols {
		w.oids[i] = pgTypeOf(c).OID
	}
	return w
}

func (w *rowWriter) send(row []any) *pgError {
	for i := range w.values {
		w.values[i] = nil
		if i >= len(row) {
			continue
		}
		var b []byte
		var err error
		if w.formats != nil && w.formats[i] == pgtype.BinaryFormatCode {
			b, err = w.bin.encode(row[i], w.oids[i])
		} else {
			b, err = w.text.encode(row[i])
			// Match the binary TIME microsecond precision without rolling into tomorrow.
			if w.oids[i] == oidTime && len(b) > 15 {
				b = b[:15]
			}
		}
		if err != nil {
			return newError(codeInternalError, "cannot encode column %q: %v", w.cols[i].Name, err)
		}
		w.values[i] = b
		w.pending += len(b)
	}
	w.s.be.Send(&pgproto3.DataRow{Values: w.values})
	w.s.srv.stats.rows.Add(1)
	w.pending += 4 * len(w.values)
	if w.pending >= rowFlushThreshold {
		w.pending = 0
		if err := w.s.be.Flush(); err != nil {
			return newFatal(codeConnectionFailure, "could not send data to client: %v", err)
		}
	}
	return nil
}

// sendRowsFrom sends up to max rows (all rows when max <= 0) from res.
// It returns the number of rows sent and whether the result is exhausted.
func (s *session) sendRowsFrom(res Result, w *rowWriter, max int64) (int64, bool, *pgError) {
	ctx := context.Background()
	var count int64
	for max <= 0 || count < max {
		if s.cancelRows.Load() {
			return count, false, newError(codeQueryCanceled, "canceling statement due to user request")
		}
		row, err := res.Next(ctx)
		if err != nil {
			return count, false, s.engineError(err)
		}
		if row == nil {
			return count, true, nil
		}
		if perr := w.send(row); perr != nil {
			return count, false, perr
		}
		count++
	}
	return count, false, nil
}

// sendResult sends a complete result in the simple query protocol:
// RowDescription, all rows and CommandComplete.
func (s *session) sendResult(res Result, formats []int16) *pgError {
	cols := res.Columns()
	s.be.Send(rowDescription(cols, formats))
	n, _, perr := s.sendRowsFrom(res, s.newRowWriter(cols, formats), 0)
	if perr != nil {
		return perr
	}
	s.commandComplete("SELECT " + strconv.FormatInt(n, 10))
	return nil
}
