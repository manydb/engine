package db

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// TypeValues turns the text typed for a cell into the value its column needs, for the types where the server would
// store the text as something else without an error: MySQL reads '6' for a BIT column as the character code 54, and
// SQLite keeps 'true' in a BOOLEAN column as text, which counts as false. Oracle reads a date by the session's settings. types maps column names to their types. On
// ClickHouse nothing is converted: a value that the column cannot hold is an error (see ClickHouseHolds).
func TypeValues(dialect string, types map[string]string, kvs []KeyVal) ([]KeyVal, error) {
	if dialect == "clickhouse" {
		for _, kv := range kvs {
			if why := ClickHouseHolds(types[kv.Col], kv.Val, func() *time.Location { return time.UTC }); why != "" {
				return nil, fmt.Errorf("column %q: %s", kv.Col, why)
			}
		}
		return kvs, nil
	}
	if dialect == "oracle" {
		out := make([]KeyVal, len(kvs))
		for i, kv := range kvs {
			out[i] = KeyVal{Col: kv.Col, Val: OracleValue(types[kv.Col], kv.Val)}
		}
		return out, nil
	}
	conv := map[string]func(string, any) (any, bool){"mysql": mysqlBit, "sqlite": sqliteBool}[dialect]
	if conv == nil {
		return kvs, nil
	}
	out := make([]KeyVal, len(kvs))
	for i, kv := range kvs {
		v, ok := conv(strings.ToLower(types[kv.Col]), kv.Val)
		if !ok {
			return nil, fmt.Errorf("column %s (%s): %q is not a number: type 5, 0x5, b'101', true or false", kv.Col, types[kv.Col], kv.Val)
		}
		out[i] = KeyVal{Col: kv.Col, Val: v}
	}
	return out, nil
}

// ColumnTypes is the types argument of TypeValues.
func ColumnTypes(cols []Column) map[string]string {
	out := make(map[string]string, len(cols))
	for _, c := range cols {
		out[c.Name] = c.Type
	}
	return out
}

func mysqlBit(typ string, v any) (any, bool) {
	s, ok := v.(string)
	if !ok || typ != "bit" && !strings.HasPrefix(typ, "bit(") {
		return v, true
	}
	s = strings.ToLower(strings.TrimSpace(s))
	base := 10
	switch {
	case s == "true":
		return uint64(1), true
	case s == "false":
		return uint64(0), true
	case strings.HasPrefix(s, "b'") && strings.HasSuffix(s, "'") && len(s) > 3:
		s, base = s[2:len(s)-1], 2
	case strings.HasPrefix(s, "0b"):
		s, base = s[2:], 2
	case strings.HasPrefix(s, "0x"):
		s, base = s[2:], 16
	}
	n, err := strconv.ParseUint(s, base, 64)
	return n, err == nil
}

func sqliteBool(typ string, v any) (any, bool) {
	if s, ok := v.(string); ok && (typ == "bool" || typ == "boolean") {
		switch strings.ToLower(s) {
		case "true":
			return int64(1), true
		case "false":
			return int64(0), true
		}
	}
	return v, true
}
