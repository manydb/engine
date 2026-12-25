package clickhouse

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/shopspring/decimal"

	"manydb/internal/db"
)

var decimalScaleRe = regexp.MustCompile(`^(?:Nullable\()?Decimal\w*\(\s*(?:\d+\s*,\s*)?(\d+)\s*\)`)

var bareNumRe = regexp.MustCompile(`^-?\d+(\.\d+)?$`)

// normalize maps a scanned ClickHouse value to the types db.Result documents.
// typ is the ClickHouse type name, used to keep Decimal scale.
func normalize(v any, typ string) any {
	rv := reflect.ValueOf(v)
	for rv.IsValid() && (rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface) {
		if rv.IsNil() {
			return nil
		}
		if bi, ok := rv.Interface().(*big.Int); ok {
			return bi.String()
		}
		rv = rv.Elem()
	}
	if !rv.IsValid() {
		return nil
	}
	switch x := rv.Interface().(type) {
	case decimal.Decimal:
		if m := decimalScaleRe.FindStringSubmatch(typ); m != nil {
			scale, _ := strconv.Atoi(m[1])
			return x.StringFixed(int32(scale))
		}
		return x.String()
	case time.Time:
		if isDate(baseType(typ)) {
			return db.Day(x)
		}
		return unwrap(x, typ)
	case fmt.Stringer: // UUID, IPv4/IPv6
		return x.String()
	}
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return rv.Uint()
	case reflect.Float32: // shortest float32 repr, so 0.1 stays 0.1
		f, _ := strconv.ParseFloat(strconv.FormatFloat(rv.Float(), 'g', -1, 32), 64)
		return f
	case reflect.Float64:
		return rv.Float()
	case reflect.Bool:
		return rv.Bool()
	case reflect.String:
		return rv.String()
	case reflect.Slice, reflect.Array, reflect.Map, reflect.Struct:
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(jsonValue(rv, typ)); err == nil {
			return db.HeldJSON(strings.TrimSuffix(b.String(), "\n"))
		}
	}
	return fmt.Sprint(rv.Interface())
}

// unwrap gives a DateTime64 after 11 April 2262 its own time back: the client counts it in 64-bit nanoseconds, which start
// again in 1677 then. The type begins in 1900, so no other value is that early.
func unwrap(t time.Time, typ string) time.Time {
	if strings.Contains(typ, "DateTime64") && t.Year() < 1800 {
		return t.Add(math.MaxInt64).Add(math.MaxInt64).Add(2) // 2^64 ns
	}
	return t
}

// jsonValue is a container's value as encoding/json should write it: Array(UInt8) as numbers (Go sees bytes and would
// write base64), dates the way the grid shows them, whole numbers too big for JSON readers as text, and a text that is not
// UTF-8 held for db.HeldJSON.
func jsonValue(rv reflect.Value, typ string) any {
	for rv.IsValid() && (rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface) {
		if rv.IsNil() {
			return nil
		}
		if _, ok := rv.Interface().(*big.Int); ok && rv.Kind() == reflect.Pointer {
			break
		}
		rv = rv.Elem()
	}
	if !rv.IsValid() {
		return nil
	}
	switch x := rv.Interface().(type) {
	case *big.Int:
		if x.IsInt64() || x.IsUint64() {
			return x
		}
		return x.String()
	case big.Int: // a field of a tuple
		return jsonValue(reflect.ValueOf(&x), typ)
	case ch.JSON:
		return jsonValue(reflect.ValueOf(jsonPaths(x)), typ)
	case ch.Variant: // and Dynamic: the type is that of this one value
		if unread(x) != "" {
			return unread(x)
		}
		return jsonValue(reflect.ValueOf(x.Any()), x.Type())
	case time.Time:
		if strings.Contains(typ, "DateTime") {
			return unwrap(x, typ).Format("2006-01-02 15:04:05.999999999")
		}
		return x.Format(time.DateOnly)
	case json.Marshaler:
		return x
	case fmt.Stringer:
		return x.String()
	}
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		out := make([]any, rv.Len())
		for i := range out {
			out[i] = jsonValue(rv.Index(i), typ)
		}
		return out
	case reflect.Map:
		out := map[string]any{}
		for _, k := range rv.MapKeys() {
			out[fmt.Sprint(jsonValue(k, typ))] = jsonValue(rv.MapIndex(k), typ)
		}
		return out
	case reflect.Float32, reflect.Float64:
		if f := rv.Float(); math.IsNaN(f) || math.IsInf(f, 0) { // not JSON numbers
			return fmt.Sprint(f)
		}
	case reflect.String:
		return db.HoldText(rv.String())
	}
	return rv.Interface()
}

// unread stands for a value whose type only the value names (a Dynamic), and is one the client cannot decode; else "".
func unread(v ch.Variant) string {
	if t := v.Type(); !strings.Contains(t, "Tuple(") && !strings.Contains(t, "Map(") || readable(t) == nil {
		return ""
	}
	return "(" + v.Type() + ": not shown)"
}

// jsonPaths is the object of a JSON value. The client leaves out what it could not decode.
func jsonPaths(j ch.JSON) map[string]any {
	out := ch.NewJSON()
	for path, v := range j.ValuesByPath() {
		if x, ok := v.(ch.Variant); ok && unread(x) != "" {
			v = unread(x)
		}
		out.SetValueAtPath(path, v)
	}
	return out.NestedMap()
}

// rowCol is a column that SELECT * returns.
type rowCol struct{ name, typ string }

// baseType strips Nullable( ) and LowCardinality( ).
func baseType(typ string) string {
	for {
		t := typ
		for _, p := range []string{"LowCardinality(", "Nullable("} {
			if strings.HasPrefix(t, p) {
				t = strings.TrimSuffix(t[len(p):], ")")
			}
		}
		if t == typ {
			return t
		}
		typ = t
	}
}

func isDate(t string) bool { return t == "Date" || t == "Date32" }

func isContainer(t string) bool {
	for _, p := range []string{"Array(", "Map(", "Tuple(", "Nested(", "Point", "Ring", "LineString", "MultiLineString", "Polygon", "MultiPolygon"} {
		if strings.HasPrefix(t, p) {
			return true
		}
	}
	return false
}

// keyValue makes the value a row was read with compare equal to the column it came from. Bound as it is, a time loses
// its fraction, a Float32 is compared as a Float64, NaN equals nothing, and the JSON a container is shown as is not
// ClickHouse's spelling of one.
func keyValue(col, typ string, v any) any {
	t, q := baseType(typ), dialect.Quote(col)
	if as := readAs(col, typ); v == nil {
		return nil
	} else if strings.HasPrefix(as, "toString(") {
		return db.Match{Pre: as + " = ", Val: v}
	} else if strings.HasPrefix(as, "if(") {
		return db.Match{Pre: "toString(" + q + ") = ", Val: v}
	}
	if s, ok := v.(string); ok && strings.HasPrefix(t, "JSON") { // = takes every JSON for the same; the server's text has \/ and some numbers in quotes
		return db.Match{Pre: "replaceAll(replaceAll(toString(" + q + `), '\\/', '/'), '"', '') = `, Val: strings.ReplaceAll(s, `"`, "")}
	}
	switch x := v.(type) {
	case time.Time:
		switch {
		case strings.HasPrefix(t, "DateTime64"):
			return x.Format("2006-01-02 15:04:05.999999999") // the wall clock of the column's zone, as the server reads it
		case isDate(t):
			return x.Format(time.DateOnly)
		}
	case float64:
		if math.IsNaN(x) {
			return db.Match{Pre: "isNaN(" + q + ")"}
		}
		if t == "Float32" {
			return strconv.FormatFloat(x, 'g', -1, 32)
		}
	case string:
		if !isContainer(t) {
			break
		}
		as, end := "", ""                                                                                          // of both sides
		if strings.Contains(t, "Nullable(") && (strings.Contains(t, "Tuple(") || strings.Contains(t, "Nested(")) { // a tuple with a NULL equals nothing
			as, end = "toString(", ")"
		}
		if db.HasNotUTF8(x) { // JSONExtract would read the hex digits
			if e, ok := db.ClickHouseNested(t, x); ok {
				if strings.HasPrefix(t, "Map(") {
					return db.Match{Pre: as + "mapSort(" + q + ")" + end + " = " + as + "mapSort(" + string(e) + ")" + end}
				}
				return db.Match{Pre: as + q + end + " = " + as + string(e) + end}
			}
		}
		get := ", " + dialect.Literal(t) + ")" + end
		if strings.HasPrefix(t, "Map(") { // the client reads a map without its order
			if m, ok := mapExpr(t, x); ok {
				return db.Match{Pre: "mapSort(" + q + ") = mapSort(" + m + ")"}
			}
			return db.Match{Pre: as + "mapSort(" + q + ")" + end + " = " + as + "mapSort(JSONExtract(", Val: x, Post: get + ")"}
		}
		var list []json.RawMessage
		if strings.HasPrefix(t, "Array(") && json.Unmarshal([]byte(x), &list) == nil {
			// JSONExtract answers [] for what it cannot read: the length keeps that from matching another row
			get += fmt.Sprintf(" AND length(%s) = %d", q, len(list))
		}
		return db.Match{Pre: as + q + end + " = " + as + "JSONExtract(", Val: x, Post: get}
	}
	return v
}

var zoneRe = regexp.MustCompile(`^DateTime.*'([^']+)'\)$`)

// timeText is d as the server reads it for a column of the type t: the client would send toDateTime('...'), which has no
// fraction and ends in 2106.
func timeText(t string, d time.Time, serverZone func() *time.Location) string {
	switch {
	case isDate(t):
		return d.Format(time.DateOnly)
	case !strings.HasPrefix(t, "DateTime") || db.IsDay(d):
		return db.FormatValue(d)
	}
	if m := zoneRe.FindStringSubmatch(t); m == nil {
		d = d.In(serverZone())
	} else if zone, err := time.LoadLocation(m[1]); err == nil {
		d = d.In(zone)
	}
	if !strings.HasPrefix(t, "DateTime64") {
		return d.Format(time.DateTime)
	}
	return d.Format("2006-01-02 15:04:05.999999999")
}

// cellValue turns JSON typed into an array, map or unnamed tuple cell, which is how the grid shows it, into ClickHouse's
// spelling; the server reads '...' strings only. Anything else is left for the server to judge.
func cellValue(typ string, v any, serverZone func() *time.Location) any {
	if d, ok := v.(time.Time); ok {
		return timeText(baseType(typ), d, serverZone)
	}
	s, ok := v.(string)
	if e, typed := db.ClickHouseNested(baseType(typ), s); typed {
		return e
	}
	if t := baseType(typ); !ok || !isContainer(t) || !json.Valid([]byte(s)) || strings.HasPrefix(t, "Tuple(") && strings.HasPrefix(strings.TrimSpace(s), "{") {
		return v
	} else if m, ok := mapExpr(t, s); ok {
		return db.Expr(m)
	} else if s = strings.TrimSpace(s); (strings.HasPrefix(t, "Tuple(") || t == "Point") && strings.HasPrefix(s, "[") {
		s = "(" + s[1:len(s)-1] + ")"
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] != '"' {
			b.WriteByte(s[i])
			i++
			continue
		}
		j := i + 1
		for s[j] != '"' {
			if s[j] == '\\' {
				j++
			}
			j++
		}
		var text string
		json.Unmarshal([]byte(s[i:j+1]), &text)
		if bareNumRe.MatchString(text) && !strings.Contains(typ, "String") { // a Decimal or an Int256: shown as text, read bare
			b.WriteString(text)
		} else {
			b.WriteString(dialect.Literal(text))
		}
		i = j + 1
	}
	return b.String()
}

// mapExpr writes a JSON object as an expression of the map type t: ClickHouse casts no text to a Map. It does not know
// the order of a named tuple's fields, so maps of tuples are left out.
func mapExpr(t, object string) (string, bool) {
	dec := json.NewDecoder(strings.NewReader(object))
	dec.UseNumber()
	var m map[string]any
	if !strings.HasPrefix(t, "Map(") || strings.Contains(t, "Tuple(") || dec.Decode(&m) != nil || m == nil {
		return "", false
	}
	expr := "CAST(" + db.ClickHouseExpr(m) + ", " + dialect.Literal(t) + ")"
	return strings.ReplaceAll(expr, "{", `\x7B`), true // only strings have a brace, and the client takes {a:b} for a parameter of its own
}

func str(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}
