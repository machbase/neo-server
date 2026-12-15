package pgwire

import (
	"encoding/hex"
	"fmt"
	"math"
	"math/big"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/machbase/neo-client/v2/api"
)

// PostgreSQL type OIDs used in RowDescription.
const (
	oidUnspecified uint32 = 0
	oidBool        uint32 = 16
	oidBytea       uint32 = 17
	oidChar        uint32 = 18
	oidName        uint32 = 19
	oidInt8        uint32 = 20
	oidInt2        uint32 = 21
	oidInt4        uint32 = 23
	oidText        uint32 = 25
	oidOID         uint32 = 26
	oidJSON        uint32 = 114
	oidFloat4      uint32 = 700
	oidFloat8      uint32 = 701
	oidCidr        uint32 = 650
	oidUnknown     uint32 = 705
	oidInet        uint32 = 869
	oidBpchar      uint32 = 1042
	oidVarchar     uint32 = 1043
	oidDate        uint32 = 1082
	oidTime        uint32 = 1083
	oidTimestamp   uint32 = 1114
	oidTimestamptz uint32 = 1184
	oidUUID        uint32 = 2950
	oidJSONB       uint32 = 3802
	oidNumeric     uint32 = 1700
	oidInt2Array   uint32 = 1005
	oidInt4Array   uint32 = 1007
	oidInt8Array   uint32 = 1016
	oidFloat4Array uint32 = 1021
	oidFloat8Array uint32 = 1022
	oidNumericArr  uint32 = 1231
	oidTextArray   uint32 = 1009
	oidOIDArray    uint32 = 1028
)

// pgType describes how a Machbase column is exposed to PG clients.
type pgType struct {
	OID     uint32
	Size    int16
	TypeMod int32
}

// pgTypeOf maps a Machbase column to a PG type. See the type mapping table
// in the plan: unsigned integers are widened so that values are preserved.
func pgTypeOf(col Column) pgType {
	switch col.OID {
	case oidUnspecified:
	case oidBool:
		return pgType{OID: oidBool, Size: 1, TypeMod: -1}
	case oidInt2:
		return pgType{OID: oidInt2, Size: 2, TypeMod: -1}
	case oidInt4, oidOID:
		return pgType{OID: col.OID, Size: 4, TypeMod: -1}
	case oidInt8:
		return pgType{OID: oidInt8, Size: 8, TypeMod: -1}
	case oidName:
		return pgType{OID: oidName, Size: 64, TypeMod: -1}
	default:
		return pgType{OID: col.OID, Size: -1, TypeMod: -1}
	}
	switch col.Type {
	case api.SqlTypeBoolean:
		return pgType{OID: oidBool, Size: 1, TypeMod: -1}
	case api.SqlTypeDate:
		return pgType{OID: oidDate, Size: 4, TypeMod: -1}
	case api.SqlTypeLocalTimestamp:
		return pgType{OID: oidTimestamp, Size: 8, TypeMod: int32(min(6, max(0, col.Scale)))}
	case api.SqlTypeTime:
		return pgType{OID: oidTime, Size: 8, TypeMod: int32(min(6, max(0, col.Scale)))}
	case api.SqlTypeInt16:
		return pgType{OID: oidInt2, Size: 2, TypeMod: -1}
	case api.SqlTypeUInt16, api.SqlTypeInt32:
		return pgType{OID: oidInt4, Size: 4, TypeMod: -1}
	case api.SqlTypeUInt32, api.SqlTypeInt64:
		return pgType{OID: oidInt8, Size: 8, TypeMod: -1}
	case api.SqlTypeUInt64:
		return pgType{OID: oidNumeric, Size: -1, TypeMod: -1}
	case api.SqlTypeFloat:
		return pgType{OID: oidFloat4, Size: 4, TypeMod: -1}
	case api.SqlTypeDouble:
		return pgType{OID: oidFloat8, Size: 8, TypeMod: -1}
	case api.SqlTypeString:
		mod := int32(-1)
		if col.Size > 0 && col.Size < math.MaxInt32-4 {
			mod = int32(col.Size) + 4
		}
		return pgType{OID: oidVarchar, Size: -1, TypeMod: mod}
	case api.SqlTypeDatetime:
		return pgType{OID: oidTimestamptz, Size: 8, TypeMod: -1}
	case api.SqlTypeIPv4, api.SqlTypeIPv6:
		return pgType{OID: oidInet, Size: -1, TypeMod: -1}
	case api.SqlTypeBinary:
		return pgType{OID: oidBytea, Size: -1, TypeMod: -1}
	case api.SqlTypeJSON:
		return pgType{OID: oidJSON, Size: -1, TypeMod: -1}
	case api.SqlTypeDecimal:
		mod := int32(-1)
		if col.Size > 0 {
			mod = int32((col.Size<<16)|(col.Scale&0xffff)) + 4
		}
		return pgType{OID: oidNumeric, Size: -1, TypeMod: mod}
	case api.SqlTypeInt16Array:
		return pgType{OID: oidInt2Array, Size: -1, TypeMod: -1}
	case api.SqlTypeUInt16Array, api.SqlTypeInt32Array:
		return pgType{OID: oidInt4Array, Size: -1, TypeMod: -1}
	case api.SqlTypeUInt32Array, api.SqlTypeInt64Array:
		return pgType{OID: oidInt8Array, Size: -1, TypeMod: -1}
	case api.SqlTypeUInt64Array, api.SqlTypeDecimalArray:
		return pgType{OID: oidNumericArr, Size: -1, TypeMod: -1}
	case api.SqlTypeFloatArray, api.SqlTypeVector:
		return pgType{OID: oidFloat4Array, Size: -1, TypeMod: -1}
	case api.SqlTypeDoubleArray:
		return pgType{OID: oidFloat8Array, Size: -1, TypeMod: -1}
	default:
		return pgType{OID: oidText, Size: -1, TypeMod: -1}
	}
}

// pgColumnName converts a Machbase column label to the PG convention.
// Machbase folds unquoted identifiers to upper case while PostgreSQL folds
// them to lower case, so an all-upper-case label is lower-cased. Labels that
// contain lower-case letters (quoted aliases) are kept as they are.
func pgColumnName(name string) string {
	if strings.ToUpper(name) == name {
		return strings.ToLower(name)
	}
	return name
}

// textEncoder encodes Machbase values in the PG text format.
type textEncoder struct {
	loc *time.Location
}

// Native civil values are ISO strings. Truncate sub-microsecond digits
// before emitting text or COPY, including timestamps before the PG epoch.
func (te *textEncoder) encodeColumn(v any, oid uint32) ([]byte, error) {
	b, err := te.encode(v)
	if oid == oidTimestamp && len(b) > 26 {
		b = b[:26]
	}
	if oid == oidTime && len(b) > 15 {
		b = b[:15]
	}
	return b, err
}

// encode returns the text representation of v, or nil for NULL.
func (te *textEncoder) encode(v any) ([]byte, error) {
	switch val := v.(type) {
	case nil:
		return nil, nil
	case string:
		return []byte(val), nil
	case bool:
		if val {
			return []byte{'t'}, nil
		}
		return []byte{'f'}, nil
	case []byte:
		buf := make([]byte, 2+hex.EncodedLen(len(val)))
		buf[0], buf[1] = '\\', 'x'
		hex.Encode(buf[2:], val)
		return buf, nil
	case int16:
		return strconv.AppendInt(nil, int64(val), 10), nil
	case []int16:
		// int2[] of the virtual catalogs, e.g. pg_constraint.conkey.
		buf := []byte{'{'}
		for i, n := range val {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = strconv.AppendInt(buf, int64(n), 10)
		}
		return append(buf, '}'), nil
	case int32:
		return strconv.AppendInt(nil, int64(val), 10), nil
	case int64:
		return strconv.AppendInt(nil, val, 10), nil
	case int:
		return strconv.AppendInt(nil, int64(val), 10), nil
	case uint16:
		return strconv.AppendUint(nil, uint64(val), 10), nil
	case uint32:
		return strconv.AppendUint(nil, uint64(val), 10), nil
	case uint64:
		return strconv.AppendUint(nil, val, 10), nil
	case float32:
		return appendFloat(nil, float64(val), 32), nil
	case float64:
		return appendFloat(nil, val, 64), nil
	case time.Time:
		return te.appendTimestamptz(nil, val), nil
	case *time.Time:
		if val == nil {
			return nil, nil
		}
		return te.appendTimestamptz(nil, *val), nil
	case net.IP:
		if val == nil {
			return nil, nil
		}
		return []byte(val.String()), nil
	case api.Decimal:
		return []byte(val.String()), nil
	case *api.Decimal:
		if val == nil {
			return nil, nil
		}
		return []byte(val.String()), nil
	case *big.Int:
		if val == nil {
			return nil, nil
		}
		return []byte(val.String()), nil
	case *api.Array:
		if val == nil {
			return nil, nil
		}
		return te.appendArray(nil, val.Values())
	case api.Vector:
		if val == nil {
			return nil, nil
		}
		buf := []byte{'{'}
		for i, f := range val {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = appendFloat(buf, float64(f), 32)
		}
		return append(buf, '}'), nil
	case fmt.Stringer:
		return []byte(val.String()), nil
	default:
		return nil, fmt.Errorf("unsupported value type %T", v)
	}
}

func (te *textEncoder) appendArray(buf []byte, values []any) ([]byte, error) {
	buf = append(buf, '{')
	for i, elm := range values {
		if i > 0 {
			buf = append(buf, ',')
		}
		if elm == nil {
			buf = append(buf, "NULL"...)
			continue
		}
		b, err := te.encode(elm)
		if err != nil {
			return nil, err
		}
		if b == nil {
			buf = append(buf, "NULL"...)
			continue
		}
		buf = append(buf, b...)
	}
	return append(buf, '}'), nil
}

// appendFloat formats floats like PostgreSQL 12+ (shortest exact form).
func appendFloat(buf []byte, v float64, bitSize int) []byte {
	switch {
	case math.IsNaN(v):
		return append(buf, "NaN"...)
	case math.IsInf(v, 1):
		return append(buf, "Infinity"...)
	case math.IsInf(v, -1):
		return append(buf, "-Infinity"...)
	}
	return strconv.AppendFloat(buf, v, 'g', -1, bitSize)
}

// appendTimestamptz formats t like PostgreSQL with DateStyle=ISO in the
// session time zone. Sub-microsecond digits are truncated toward the past.
func (te *textEncoder) appendTimestamptz(buf []byte, t time.Time) []byte {
	loc := te.loc
	if loc == nil {
		loc = time.UTC
	}
	t = truncateMicros(t).In(loc)
	buf = t.AppendFormat(buf, "2006-01-02 15:04:05")
	if us := t.Nanosecond() / 1000; us != 0 {
		frac := strconv.AppendInt(nil, int64(us)+1000000, 10)[1:]
		frac = []byte(strings.TrimRight(string(frac), "0"))
		buf = append(buf, '.')
		buf = append(buf, frac...)
	}
	_, offset := t.Zone()
	sign := byte('+')
	if offset < 0 {
		sign = '-'
		offset = -offset
	}
	buf = append(buf, sign)
	buf = appendTwoDigits(buf, offset/3600)
	if m := (offset % 3600) / 60; m != 0 || offset%60 != 0 {
		buf = append(buf, ':')
		buf = appendTwoDigits(buf, m)
		if s := offset % 60; s != 0 {
			buf = append(buf, ':')
			buf = appendTwoDigits(buf, s)
		}
	}
	return buf
}

func appendTwoDigits(buf []byte, v int) []byte {
	if v < 10 {
		buf = append(buf, '0')
	}
	return strconv.AppendInt(buf, int64(v), 10)
}

// truncateMicros truncates t to microsecond precision toward the past,
// including times before the Unix epoch.
func truncateMicros(t time.Time) time.Time {
	ns := t.Nanosecond() % 1000
	if ns == 0 {
		return t
	}
	return t.Add(-time.Duration(ns))
}
