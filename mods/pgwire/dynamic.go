package pgwire

import (
	"context"
	"strings"

	"github.com/machbase/neo-client/v2/api"
)

// PG fixes parameter OIDs at Parse, while native UNKNOWN is resolved on each
// Execute. Describe typed expressions without running the user's statement.
type inputType struct {
	typ  api.SqlType
	cast string
}

var inputTypes = map[uint32]inputType{
	oidInt2: {api.SqlTypeInt16, "SHORT"}, oidInt4: {api.SqlTypeInt32, "INTEGER"}, oidInt8: {api.SqlTypeInt64, "LONG"},
	oidFloat4: {api.SqlTypeFloat, "FLOAT"}, oidFloat8: {api.SqlTypeDouble, "DOUBLE"}, oidNumeric: {api.SqlTypeDecimal, "DECIMAL(65,30)"},
	oidBool: {api.SqlTypeBoolean, "BOOLEAN"}, oidDate: {api.SqlTypeDate, "DATE"}, oidTime: {api.SqlTypeTime, "TIME"},
	oidTimestamp: {api.SqlTypeLocalTimestamp, "TIMESTAMP WITHOUT TIME ZONE"}, oidTimestamptz: {api.SqlTypeDatetime, "DATETIME"},
	oidBytea: {api.SqlTypeBinary, "BINARY"},
	oidText:  {api.SqlTypeString, "VARCHAR(32767)"}, oidVarchar: {api.SqlTypeString, "VARCHAR(32767)"},
}

func (s *session) describeDynamic(st *prepStmt, sql string) *pgError {
	cols := st.prep.Columns()
	for _, col := range cols {
		if col.Type == api.SqlTypeUnknown {
			st.dynamic = append([]Column(nil), cols...)
			break
		}
	}
	if st.dynamic == nil {
		return nil
	}
	params := st.prep.Params()
	var b strings.Builder
	last, j := 0, 0
	for _, t := range tokenize(sql) {
		if !isPunctTok(t, "?") {
			continue
		}
		if j >= len(params) {
			return newError(codeSyntaxError, "unexpected placeholder")
		}
		typ, ok := inputTypes[st.paramOIDs[st.positions[j]]]
		if params[j].Type == api.SqlTypeUnknown && ok {
			b.WriteString(sql[last:t.Pos])
			b.WriteString("CAST(? AS " + typ.cast + ")")
			last = t.Pos + 1
		}
		j++
	}
	if last == 0 {
		return nil
	}
	b.WriteString(sql[last:])
	typed, err := s.db.Prepare(context.Background(), b.String())
	if err != nil {
		return s.engineError(err)
	}
	defer typed.Close()
	resolved := typed.Columns()
	if len(resolved) != len(cols) {
		return newError(codeDatatypeMismatch, "inconsistent dynamic result shape")
	}
	for i, c := range cols {
		if c.Type == api.SqlTypeUnknown {
			st.dynamic[i] = resolved[i]
			st.dynamic[i].Name = c.Name
			if st.dynamic[i].Type == api.SqlTypeString {
				st.dynamic[i].Size = 0
			}
		}
	}
	return nil
}
