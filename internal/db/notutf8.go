package db

import (
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"
)

// NotUTF8 begins a JSON string that stands for a text that is not UTF-8: hex digits of its bytes and the closing quote follow. Any other
// reader of JSON takes it for the text \x61ff62. A plain "\\x61ff62" is that text.
const NotUTF8 = `"\u005c\u0078`

// held stands in front of the hex digits of such a text while an encoder or a decoder of JSON handles it, which would put U+FFFD in the
// place of the bytes. It begins with the last code point, which is no character, so among the keys of an object these come last.
const held = "\U0010FFFFnot UTF-8:"

// HoldText is s for an encoder of JSON; HeldJSON goes over what the encoder wrote.
func HoldText(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return held + hex.EncodeToString([]byte(s))
}

// HeldJSON gives JSON with texts of HoldText in it the form of NotUTF8.
func HeldJSON(text string) string { return strings.ReplaceAll(text, `"`+held, NotUTF8) }

var (
	jsonStrings = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	notUTF8Rest = regexp.MustCompile(`^(?:[0-9a-fA-F]{2})+"$`)
)

// HasNotUTF8 reports whether the JSON text has a string of the form NotUTF8.
func HasNotUTF8(text string) bool { return strings.Contains(text, NotUTF8) && HoldJSON(text) != text }

// HoldJSON is JSON text for a decoder: TextOf gives the strings it reads their bytes back.
func HoldJSON(text string) string {
	if !strings.Contains(text, NotUTF8) { // nearly every value
		return text
	}
	return jsonStrings.ReplaceAllStringFunc(text, func(s string) string {
		if digits, ok := strings.CutPrefix(s, NotUTF8); ok && notUTF8Rest.MatchString(digits) {
			return `"` + held + digits
		}
		return s
	})
}

// TextOf is the text that HoldText, or HoldJSON, made s of.
func TextOf(s string) string {
	if digits, ok := strings.CutPrefix(s, held); ok {
		if b, err := hex.DecodeString(digits); err == nil {
			return string(b)
		}
	}
	return s
}

// ClickHouseNested is the expression for a value of type typ, an array, a map or a tuple, that its cell shows as the JSON text. It goes by
// the type, so it has the bytes of a text that is not UTF-8 and the fields of a named tuple in their order. ok is false for a type with a
// part that is not known here, for JSON that does not fit the type, and where the type is not needed: there is neither such a text nor an
// object that can be a tuple.
func ClickHouseNested(typ, text string) (Expr, bool) {
	tuples := strings.Contains(typ, "Tuple(") || strings.Contains(typ, "Nested(")
	if !HasNotUTF8(text) && !(tuples && strings.Contains(text, "{")) {
		return "", false
	}
	dec := json.NewDecoder(strings.NewReader(HoldJSON(text)))
	dec.UseNumber()
	var v any
	if !isNestedCH(typ) && !strings.HasPrefix(typ, "Nested(") || dec.Decode(&v) != nil || dec.More() {
		return "", false
	}
	e, ok := chValue(typ, v)
	return Expr("CAST(" + e + ", " + ClickHouse.Literal(typ) + ")"), ok
}

// chValue writes a value without parts as a text, which the CAST around it all reads: a bare number of 256 bits would lose digits.
func chValue(typ string, v any) (string, bool) {
	name, args := chType(typ)
	switch name {
	case "LowCardinality", "Nullable":
		return chValue(args[0], v)
	case "Array":
		list, ok := v.([]any)
		return "[" + chValues(list, func(int) string { return args[0] }, &ok) + "]", ok
	case "Nested":
		return chValue("Array(Tuple("+strings.Join(args, ", ")+"))", v)
	case "Map":
		m, ok := v.(map[string]any)
		var pairs []any
		for _, k := range sortedKeys(m) {
			pairs = append(pairs, k, m[k])
		}
		return "map(" + chValues(pairs, func(i int) string { return args[i%2] }, &ok) + ")", ok && len(args) == 2
	case "Tuple":
		types, list, ok := make([]string, len(args)), make([]any, len(args)), true
		m, named := v.(map[string]any)
		if !named {
			if list, ok = v.([]any); len(list) != len(args) {
				return "", false
			}
		} else if len(m) != len(args) {
			return "", false
		}
		for i, f := range args {
			field, t, _ := chField(f)
			if types[i] = t; named {
				var has bool
				list[i], has = m[field]
				ok = ok && has
			}
		}
		return "tuple(" + chValues(list, func(i int) string { return types[i] }, &ok) + ")", ok
	case "Variant", "Dynamic", "JSON", "Object", "AggregateFunction", "SimpleAggregateFunction", "Point", "Ring", "LineString", "MultiLineString", "Polygon", "MultiPolygon":
		return "", false
	}
	switch x := v.(type) {
	case nil:
		return "NULL", true
	case bool:
		if x {
			return "'true'", true
		}
		return "'false'", true
	case json.Number:
		return ClickHouse.Literal(x.String()), true
	case string:
		if x = TextOf(x); name == "Date" || name == "Date32" { // next to a DateTime the cell has a time for it
			x = strings.TrimSuffix(x, " 00:00:00")
		}
		return strings.ReplaceAll(ClickHouse.UnicodeLiteral(x), "{", `\x7B`), true // the client takes {a:b} for a parameter of its own
	}
	return "", false
}

func chValues(vs []any, typ func(i int) string, ok *bool) string {
	parts := make([]string, len(vs))
	for i, v := range vs {
		p, fits := chValue(typ(i), v)
		parts[i], *ok = p, *ok && fits
	}
	return strings.Join(parts, ", ")
}
