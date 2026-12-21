package pgwire

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/machbase/neo-client/v2/api"
)

const (
	codeInvalidTextRepresentation   = "22P02"
	codeInvalidBinaryRepresentation = "22P03"
	codeDatatypeMismatch            = "42804"
)

// paramOIDOf returns the OID reported in ParameterDescription for a
// Machbase parameter. STRING and UNKNOWN are reported as unspecified
// (0) so that drivers send values of any type, usually as text.
func paramOIDOf(p Param) uint32 {
	switch p.Type {
	case api.SqlTypeBoolean:
		return oidBool
	case api.SqlTypeDate:
		return oidDate
	case api.SqlTypeLocalTimestamp:
		return oidTimestamp
	case api.SqlTypeTime:
		return oidTime
	case api.SqlTypeInt16:
		return oidInt2
	case api.SqlTypeUInt16, api.SqlTypeInt32:
		return oidInt4
	case api.SqlTypeUInt32, api.SqlTypeInt64:
		return oidInt8
	case api.SqlTypeUInt64, api.SqlTypeDecimal:
		return oidNumeric
	case api.SqlTypeFloat:
		return oidFloat4
	case api.SqlTypeDouble:
		return oidFloat8
	case api.SqlTypeDatetime:
		return oidTimestamptz
	case api.SqlTypeIPv4, api.SqlTypeIPv6:
		return oidInet
	case api.SqlTypeBinary:
		return oidBytea
	}
	return oidUnspecified
}

// isTextOID reports whether values of oid are plain strings in both formats.
func isTextOID(oid uint32) bool {
	switch oid {
	case oidUnspecified, oidUnknown, oidText, oidVarchar, oidBpchar, oidName, oidJSON:
		return true
	}
	return false
}

// decodeParam decodes a Bind parameter value sent with type oid and the
// given format code. Text-like values are returned as strings; other values
// are decoded with the pgx codecs.
func (s *session) decodeParam(idx int, oid uint32, format int16, src []byte) (any, *pgError) {
	if src == nil {
		return nil, nil
	}
	if isTextOID(oid) {
		return string(src), nil
	}
	if oid == oidJSONB {
		if format == pgtype.BinaryFormatCode {
			if len(src) == 0 || src[0] != 1 {
				return nil, newError(codeInvalidBinaryRepresentation, "unsupported jsonb version in parameter $%d", idx+1)
			}
			return string(src[1:]), nil
		}
		return string(src), nil
	}
	typ, ok := s.typeMap.TypeForOID(oid)
	if !ok {
		if format == pgtype.TextFormatCode {
			return string(src), nil
		}
		return nil, newError(codeFeatureNotSupported,
			"binary format of type OID %d is not supported for parameter $%d", oid, idx+1)
	}
	v, err := typ.Codec.DecodeValue(s.typeMap, oid, format, src)
	if err != nil {
		code := codeInvalidTextRepresentation
		if format == pgtype.BinaryFormatCode {
			code = codeInvalidBinaryRepresentation
		}
		return nil, newError(code, "invalid value for parameter $%d of type %s: %v", idx+1, typ.Name, err)
	}
	switch oid {
	case oidDate:
		// Keep timestamp fields unchanged until bindArg knows the destination.
		// A date can still use session midnight when that day exists.
		if t, ok := v.(time.Time); ok {
			local := wallClockIn(t, s.params.loc)
			// A civil date can be skipped entirely by a zone transition.
			if local.Format(time.DateOnly) == t.Format(time.DateOnly) {
				v = local
			}
		}
	}
	return v, nil
}

func wallClockIn(t time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), loc)
}

// bindArg converts a decoded parameter value to the Machbase type that the
// statement expects. srcOID is the type the client sent (or the cast hint).
func (s *session) bindArg(idx int, v any, srcOID uint32, target Param) (BindArg, *pgError) {
	mismatch := func() (BindArg, *pgError) {
		return BindArg{}, newError(codeDatatypeMismatch,
			"parameter $%d of type %s cannot be bound to %s", idx+1, pgValueTypeName(v), target.Type.String())
	}
	if target.Type == api.SqlTypeUnknown {
		if t, ok := inputTypes[srcOID]; ok {
			target.Type = t.typ
		} else if v != nil {
			target.Type = api.SqlTypeString
		}
	}
	// Civil parameters are independent of the session zone. Retain the
	// client's type when the engine did not resolve the placeholder.
	if _, civil := s.catalogCapabilities(); civil && target.Type == api.SqlTypeString {
		switch srcOID {
		case oidBool:
			target.Type = api.SqlTypeBoolean
		case oidDate:
			target.Type = api.SqlTypeDate
		case oidTimestamp:
			target.Type = api.SqlTypeLocalTimestamp
		case oidTime:
			target.Type = api.SqlTypeTime
		}
	}
	if v == nil {
		return BindArg{Type: target.Type}, nil
	}
	switch target.Type {
	case api.SqlTypeBoolean:
		switch b := v.(type) {
		case bool:
			return BindArg{Type: target.Type, Value: b}, nil
		case int16, int32, int64:
			// Keep the source integer for native BOOLEAN range validation.
			return BindArg{Type: api.SqlTypeInt64, Value: b}, nil
		case string:
			return BindArg{Type: api.SqlTypeString, Value: b}, nil
		}
		return mismatch()
	case api.SqlTypeDate:
		switch d := v.(type) {
		case time.Time:
			return BindArg{Type: target.Type, Value: d.Format(time.DateOnly)}, nil
		case string:
			return BindArg{Type: target.Type, Value: d}, nil
		}
		return mismatch()
	case api.SqlTypeLocalTimestamp:
		switch t := v.(type) {
		case time.Time:
			if srcOID == oidTimestamptz {
				return mismatch()
			}
			return BindArg{Type: target.Type, Value: t.Format("2006-01-02 15:04:05.000000")}, nil
		case string:
			return BindArg{Type: api.SqlTypeString, Value: t}, nil
		}
		return mismatch()
	case api.SqlTypeTime:
		switch tm := v.(type) {
		case pgtype.Time:
			if tm.Microseconds < 0 || tm.Microseconds >= 86400000000 {
				return mismatch()
			}
			return BindArg{Type: target.Type, Value: time.UnixMicro(tm.Microseconds).UTC().Format("15:04:05.000000")}, nil
		case string:
			return BindArg{Type: target.Type, Value: tm}, nil
		}
		return mismatch()
	case api.SqlTypeInt16, api.SqlTypeInt32, api.SqlTypeInt64,
		api.SqlTypeUInt16, api.SqlTypeUInt32, api.SqlTypeUInt64:
		switch val := v.(type) {
		case int16, int32, int64:
			return BindArg{Type: target.Type, Value: val}, nil
		case bool:
			if val {
				return BindArg{Type: target.Type, Value: int64(1)}, nil
			}
			return BindArg{Type: target.Type, Value: int64(0)}, nil
		case float32, float64:
			f := toFloat64(val)
			if f != math.Trunc(f) || math.IsInf(f, 0) || math.IsNaN(f) {
				return BindArg{}, newError(codeInvalidTextRepresentation,
					"invalid integer value %v for parameter $%d", f, idx+1)
			}
			return BindArg{Type: target.Type, Value: int64(f)}, nil
		case pgtype.Numeric, string:
			str := strings.TrimSpace(valueString(val, s.params.loc))
			if target.Type == api.SqlTypeUInt64 {
				if _, err := strconv.ParseUint(str, 10, 64); err != nil {
					return BindArg{}, newError(codeInvalidTextRepresentation,
						"invalid integer value %q for parameter $%d", str, idx+1)
				}
			} else if _, err := strconv.ParseInt(str, 10, 64); err != nil {
				return BindArg{}, newError(codeInvalidTextRepresentation,
					"invalid integer value %q for parameter $%d", str, idx+1)
			}
			return BindArg{Type: target.Type, Value: str}, nil
		}
		return mismatch()
	case api.SqlTypeFloat, api.SqlTypeDouble:
		switch val := v.(type) {
		case int16, int32, int64, float32, float64:
			return BindArg{Type: target.Type, Value: toFloat64(val)}, nil
		case pgtype.Numeric:
			f, err := val.Float64Value()
			if err != nil || !f.Valid {
				return mismatch()
			}
			return BindArg{Type: target.Type, Value: f.Float64}, nil
		case string:
			str := strings.TrimSpace(val)
			f, err := parsePgFloat(str)
			if err != nil {
				return BindArg{}, newError(codeInvalidTextRepresentation,
					"invalid floating point value %q for parameter $%d", str, idx+1)
			}
			return BindArg{Type: target.Type, Value: f}, nil
		case bool:
			if val {
				return BindArg{Type: target.Type, Value: float64(1)}, nil
			}
			return BindArg{Type: target.Type, Value: float64(0)}, nil
		}
		return mismatch()
	case api.SqlTypeDatetime:
		switch val := v.(type) {
		case time.Time:
			if srcOID == oidTimestamp || srcOID == oidDate && val.Location() != s.params.loc {
				val = wallClockIn(val, s.params.loc)
			}
			return BindArg{Type: target.Type, Value: val}, nil
		case int64:
			return BindArg{Type: target.Type, Value: val}, nil
		case int32:
			return BindArg{Type: target.Type, Value: int64(val)}, nil
		case string:
			t, ok := parsePgTimestamp(val, s.params.loc)
			if !ok {
				return BindArg{}, newError(codeInvalidTextRepresentation,
					"invalid timestamp value %q for parameter $%d", val, idx+1)
			}
			return BindArg{Type: target.Type, Value: t}, nil
		}
		return mismatch()
	case api.SqlTypeIPv4, api.SqlTypeIPv6:
		switch val := v.(type) {
		case netip.Prefix:
			return BindArg{Type: target.Type, Value: net.IP(val.Addr().AsSlice())}, nil
		case string:
			ip := net.ParseIP(strings.TrimSpace(val))
			if ip == nil {
				return BindArg{}, newError(codeInvalidTextRepresentation,
					"invalid IP address %q for parameter $%d", val, idx+1)
			}
			return BindArg{Type: target.Type, Value: ip}, nil
		}
		return mismatch()
	case api.SqlTypeBinary:
		switch val := v.(type) {
		case []byte:
			return BindArg{Type: target.Type, Value: val}, nil
		case string:
			return BindArg{Type: target.Type, Value: []byte(val)}, nil
		}
		return mismatch()
	case api.SqlTypeDecimal:
		switch v.(type) {
		case time.Time, []byte, netip.Prefix, []any:
			return mismatch()
		}
		return BindArg{Type: target.Type, Value: strings.TrimSpace(valueString(v, s.params.loc))}, nil
	case api.SqlTypeVector:
		f, err := toFloatSlice(v)
		if err != nil {
			return BindArg{}, newError(codeInvalidTextRepresentation, "invalid vector value for parameter $%d: %v", idx+1, err)
		}
		return BindArg{Type: target.Type, Value: f}, nil
	}
	if target.Type.IsArray() {
		switch val := v.(type) {
		case []any:
			return BindArg{Type: target.Type, Value: valueString(val, s.params.loc)}, nil
		case string:
			str := strings.TrimSpace(val)
			if strings.HasPrefix(str, "{") && strings.HasSuffix(str, "}") {
				str = "[" + str[1:len(str)-1] + "]"
			}
			return BindArg{Type: target.Type, Value: str}, nil
		}
		return mismatch()
	}
	// STRING, JSON and the other text-like types.
	switch val := v.(type) {
	case time.Time:
		// Machbase accepts DATETIME values for parameters without column
		// context such as "time BETWEEN ? AND ?".
		return BindArg{Type: api.SqlTypeDatetime, Value: val}, nil
	case string:
		if srcOID == oidUnspecified || srcOID == oidUnknown {
			if t, ok := parsePgTimestampWithZone(val); ok {
				return BindArg{Type: api.SqlTypeDatetime, Value: t}, nil
			}
		}
		return BindArg{Type: api.SqlTypeString, Value: val}, nil
	case []byte:
		return BindArg{Type: api.SqlTypeString, Value: string(val)}, nil
	}
	return BindArg{Type: api.SqlTypeString, Value: valueString(v, s.params.loc)}, nil
}

func toFloat64(v any) float64 {
	switch n := v.(type) {
	case int16:
		return float64(n)
	case int32:
		return float64(n)
	case int64:
		return float64(n)
	case float32:
		return float64(n)
	case float64:
		return n
	}
	return math.NaN()
}

func parsePgFloat(s string) (float64, error) {
	switch strings.ToLower(s) {
	case "nan":
		return math.NaN(), nil
	case "infinity", "+infinity", "inf", "+inf":
		return math.Inf(1), nil
	case "-infinity", "-inf":
		return math.Inf(-1), nil
	}
	return strconv.ParseFloat(s, 64)
}

func toFloatSlice(v any) ([]float64, error) {
	switch val := v.(type) {
	case []any:
		ret := make([]float64, len(val))
		for i, e := range val {
			if e == nil {
				return nil, fmt.Errorf("NULL element")
			}
			f := toFloat64(e)
			if n, ok := e.(pgtype.Numeric); ok {
				fv, err := n.Float64Value()
				if err != nil {
					return nil, err
				}
				f = fv.Float64
			}
			ret[i] = f
		}
		return ret, nil
	case string:
		str := strings.TrimSpace(val)
		str = strings.TrimPrefix(strings.TrimPrefix(str, "{"), "[")
		str = strings.TrimSuffix(strings.TrimSuffix(str, "}"), "]")
		if strings.TrimSpace(str) == "" {
			return []float64{}, nil
		}
		parts := strings.Split(str, ",")
		ret := make([]float64, len(parts))
		for i, p := range parts {
			f, err := parsePgFloat(strings.TrimSpace(p))
			if err != nil {
				return nil, err
			}
			ret[i] = f
		}
		return ret, nil
	}
	return nil, fmt.Errorf("unsupported value type %s", pgValueTypeName(v))
}

// valueString formats a decoded parameter value as text.
func valueString(v any, loc *time.Location) string {
	switch val := v.(type) {
	case nil:
		return ""
	case string:
		return val
	case []byte:
		return string(val)
	case bool:
		if val {
			return "true"
		}
		return "false"
	case int16:
		return strconv.FormatInt(int64(val), 10)
	case int32:
		return strconv.FormatInt(int64(val), 10)
	case int64:
		return strconv.FormatInt(val, 10)
	case float32:
		return string(appendFloat(nil, float64(val), 32))
	case float64:
		return string(appendFloat(nil, val, 64))
	case pgtype.Numeric:
		return numericString(val)
	case time.Time:
		return string((&textEncoder{loc: loc}).appendTimestamptz(nil, val))
	case netip.Prefix:
		if val.Bits() == val.Addr().BitLen() {
			return val.Addr().String()
		}
		return val.String()
	case [16]byte:
		return fmt.Sprintf("%x-%x-%x-%x-%x", val[0:4], val[4:6], val[6:8], val[8:10], val[10:16])
	case []any:
		var sb strings.Builder
		sb.WriteByte('[')
		for i, e := range val {
			if i > 0 {
				sb.WriteByte(',')
			}
			if e == nil {
				sb.WriteString("NULL")
				continue
			}
			sb.WriteString(valueString(e, loc))
		}
		sb.WriteByte(']')
		return sb.String()
	}
	if b, err := json.Marshal(v); err == nil {
		return string(b)
	}
	return fmt.Sprint(v)
}

func numericString(n pgtype.Numeric) string {
	if !n.Valid {
		return ""
	}
	if n.NaN {
		return "NaN"
	}
	if n.InfinityModifier == pgtype.Infinity {
		return "Infinity"
	}
	if n.InfinityModifier == pgtype.NegativeInfinity {
		return "-Infinity"
	}
	v, err := n.Value()
	if err != nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func pgValueTypeName(v any) string {
	switch v.(type) {
	case string:
		return "text"
	case int16:
		return "smallint"
	case int32:
		return "integer"
	case int64:
		return "bigint"
	case float32:
		return "real"
	case float64:
		return "double precision"
	case bool:
		return "boolean"
	case pgtype.Numeric:
		return "numeric"
	case time.Time:
		return "timestamp"
	case []byte:
		return "bytea"
	case netip.Prefix:
		return "inet"
	case [16]byte:
		return "uuid"
	case []any:
		return "array"
	}
	return fmt.Sprintf("%T", v)
}

var (
	timestampZoneLayouts = []string{
		"2006-01-02 15:04:05Z07:00:00",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05Z07",
		"2006-01-02T15:04:05Z07:00:00",
		"2006-01-02T15:04:05Z07:00",
		"2006-01-02T15:04:05Z07",
		"2006-01-02 15:04:05 Z07:00",
		"2006-01-02 15:04:05 Z07",
	}
	timestampLocalLayouts = []string{
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04",
		"2006-01-02T15:04",
		"2006-01-02",
	}
)

// parsePgTimestampWithZone parses a timestamp literal that has an explicit
// UTC offset, e.g. "2026-12-08 12:53:03.123+09" as sent by pgJDBC.
func parsePgTimestampWithZone(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if len(s) < 11 || !isDigit(s[0]) {
		return time.Time{}, false
	}
	for _, layout := range timestampZoneLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// parsePgTimestamp parses a timestamp literal for a DATETIME parameter.
// Literals without an offset are wall-clock times in loc (the session
// TimeZone), as in PostgreSQL. An integer is taken as nanoseconds since the
// Unix epoch, which is the Machbase convention.
func parsePgTimestamp(s string, loc *time.Location) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if t, ok := parsePgTimestampWithZone(s); ok {
		return t, true
	}
	if loc == nil {
		loc = time.UTC
	}
	for _, layout := range timestampLocalLayouts {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t, true
		}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.Unix(0, n), true
	}
	return time.Time{}, false
}

// binaryEncoder encodes Machbase values in the PG binary format.
type binaryEncoder struct {
	m *pgtype.Map
}

func (be *binaryEncoder) encode(v any, oid uint32) ([]byte, error) {
	if v == nil {
		return nil, nil
	}
	switch oid {
	case oidInt2, oidInt4, oidInt8:
		n, ok := toInt64(v)
		if !ok {
			break
		}
		switch oid {
		case oidInt2:
			return binary.BigEndian.AppendUint16(nil, uint16(int16(n))), nil
		case oidInt4:
			return binary.BigEndian.AppendUint32(nil, uint32(int32(n))), nil
		default:
			return binary.BigEndian.AppendUint64(nil, uint64(n)), nil
		}
	case oidFloat4:
		if f, ok := v.(float32); ok {
			return binary.BigEndian.AppendUint32(nil, math.Float32bits(f)), nil
		}
	case oidFloat8:
		switch f := v.(type) {
		case float64:
			return binary.BigEndian.AppendUint64(nil, math.Float64bits(f)), nil
		case float32:
			return binary.BigEndian.AppendUint64(nil, math.Float64bits(float64(f))), nil
		}
	case oidOID:
		if n, ok := toInt64(v); ok {
			return binary.BigEndian.AppendUint32(nil, uint32(n)), nil
		}
	case oidBool:
		if b, ok := v.(bool); ok {
			if b {
				return []byte{1}, nil
			}
			return []byte{0}, nil
		}
	case oidText, oidVarchar, oidJSON, oidName, oidBpchar, oidChar:
		switch s := v.(type) {
		case string:
			return []byte(s), nil
		case []byte:
			return s, nil
		}
		return []byte(fmt.Sprint(v)), nil
	case oidBytea:
		switch b := v.(type) {
		case []byte:
			return b, nil
		case string:
			return []byte(b), nil
		}
	case oidDate:
		if s, ok := v.(string); ok {
			d, err := time.Parse(time.DateOnly, s)
			if err != nil {
				return nil, err
			}
			return be.m.Encode(oid, pgtype.BinaryFormatCode, d, nil)
		}
	case oidTime:
		if s, ok := v.(string); ok {
			tm, err := time.Parse(time.TimeOnly, s)
			if err != nil {
				return nil, err
			}
			us := int64(tm.Hour()*3600+tm.Minute()*60+tm.Second())*1000000 + int64(tm.Nanosecond()/1000)
			return binary.BigEndian.AppendUint64(nil, uint64(us)), nil
		}
	case oidTimestamp:
		if text, ok := v.(string); ok {
			t, err := time.Parse(time.DateTime, text)
			if err != nil {
				return nil, err
			}
			return be.m.Encode(oid, pgtype.BinaryFormatCode, truncateMicros(t), nil)
		}
	case oidTimestamptz:
		switch t := v.(type) {
		case time.Time:
			return be.m.Encode(oid, pgtype.BinaryFormatCode, truncateMicros(t), nil)
		case *time.Time:
			if t == nil {
				return nil, nil
			}
			return be.m.Encode(oid, pgtype.BinaryFormatCode, truncateMicros(*t), nil)
		}
	}
	pv, err := pgValue(v)
	if err != nil {
		return nil, err
	}
	if pv == nil {
		return nil, nil
	}
	return be.m.Encode(oid, pgtype.BinaryFormatCode, pv, nil)
}

func toInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int16:
		return int64(n), true
	case int32:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	case uint16:
		return int64(n), true
	case uint32:
		return int64(n), true
	}
	return 0, false
}

// pgValue converts a Machbase value to a value that the pgx codecs encode.
func pgValue(v any) (any, error) {
	switch val := v.(type) {
	case nil:
		return nil, nil
	case uint64:
		return numericFromString(strconv.FormatUint(val, 10))
	case *big.Int:
		if val == nil {
			return nil, nil
		}
		return numericFromString(val.String())
	case api.Decimal:
		return numericFromString(val.String())
	case *api.Decimal:
		if val == nil {
			return nil, nil
		}
		return numericFromString(val.String())
	case net.IP:
		if val == nil {
			return nil, nil
		}
		addr, ok := netip.AddrFromSlice(val)
		if !ok {
			return nil, fmt.Errorf("invalid IP address %v", val)
		}
		// Matches the text form: net.IP.String() prints mapped IPv4 as IPv4.
		addr = addr.Unmap()
		return netip.PrefixFrom(addr, addr.BitLen()), nil
	case *api.Array:
		if val == nil {
			return nil, nil
		}
		values := val.Values()
		ret := make([]any, len(values))
		for i, e := range values {
			pe, err := pgValue(e)
			if err != nil {
				return nil, err
			}
			ret[i] = pe
		}
		return ret, nil
	case api.Vector:
		if val == nil {
			return nil, nil
		}
		return []float32(val), nil
	case uint16:
		return int64(val), nil
	case uint32:
		return int64(val), nil
	case time.Time:
		return truncateMicros(val), nil
	case *time.Time:
		if val == nil {
			return nil, nil
		}
		return truncateMicros(*val), nil
	}
	return v, nil
}

func numericFromString(s string) (pgtype.Numeric, error) {
	var n pgtype.Numeric
	if err := n.Scan(s); err != nil {
		return n, err
	}
	return n, nil
}
