package db

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// shownCH writes ClickHouse expressions for the text that the grid shows of an array, a map or a tuple: the driver gives
// those as JSON (see jsonValue in the clickhouse package). toJSONString spells some of it differently (a 64-bit integer in
// quotes, the fraction of a DateTime64, the order of a map), and toString writes no JSON at all.
type shownCH struct {
	stamps bool // a DateTime is in the type: then the driver's text of a Date has a time as well
	depth  int
}

// clickHouseShown is that expression for the column expression col of type typ. ok is false for a type with a part in it
// whose text is not known.
func clickHouseShown(typ, col string) (expr string, ok bool) {
	if expr, ok = (&shownCH{stamps: strings.Contains(typ, "DateTime")}).value(typ, col); !ok {
		return "", false
	}
	return expr, true
}

// The client takes a { with a : and a } behind it for a parameter of its own, in a string too.
const chOpen, chColon, chClose = "char(123)", "char(58)", "char(125)"

func chJSON(e string) string { return `replaceAll(toJSONString(` + e + `), '\\/', '/')` } // the server escapes a slash

// chText is chJSON for a text, which need not be UTF-8 (see NotUTF8).
func chText(typ, e string) string {
	if !isTextCH(typ) {
		return chJSON(e)
	}
	return "if(isValidUTF8(" + e + "), " + chJSON(e) + ", concat(" + ClickHouse.Literal(NotUTF8) + ", lower(hex(" + e + `)), '"'))`
}

func (w *shownCH) value(typ, e string) (string, bool) {
	name, args := chType(typ)
	switch name {
	case "LowCardinality":
		return w.value(args[0], e)
	case "Nullable":
		s, ok := w.value(args[0], "assumeNotNull("+e+")")
		return "if(isNull(" + e + "), 'null', " + s + ")", ok
	case "Array":
		s, ok := w.each(e, func(x string) (string, bool) { return w.value(args[0], x) })
		return "concat('[', " + s + ", ']')", ok
	case "Map":
		pairs := "arraySort(p -> (NOT isValidUTF8(p.1), p.1), arrayMap((k, v) -> tuple(" + w.leaf(args[0], "k") + ", v), mapKeys(" + e + "), mapValues(" + e + ")))"
		s, ok := w.each(pairs, func(x string) (string, bool) {
			v, ok := w.value(args[1], x+".2")
			return "concat(" + chText(args[0], x+".1") + ", " + chColon + ", " + v + ")", ok
		})
		return "concat(" + chOpen + ", " + s + ", " + chClose + ")", ok && w.leaf(args[0], "k") != ""
	case "Tuple":
		return w.tuple(args, e)
	case "Point":
		return w.tuple([]string{"Float64", "Float64"}, e)
	case "Ring", "LineString":
		return w.value("Array(Point)", e)
	case "Polygon", "MultiLineString":
		return w.value("Array(Ring)", e)
	case "MultiPolygon":
		return w.value("Array(Polygon)", e)
	case "Int8", "Int16", "Int32", "Int64", "UInt8", "UInt16", "UInt32", "UInt64", "Bool":
		return "toString(" + e + ")", true
	case "Int128", "Int256", "UInt128", "UInt256": // in quotes where JSON readers would round it
		n := "toString(" + e + ")"
		fits := e + " <= toUInt256('18446744073709551615')"
		if name[0] == 'I' {
			fits = e + " BETWEEN toInt256('-9223372036854775808') AND toInt256('18446744073709551615')"
		}
		return "if(" + fits + ", " + n + `, concat('"', ` + n + `, '"'))`, true
	case "Float32", "Float64":
		return "multiIf(isNaN(" + e + `), '"NaN"', isInfinite(` + e + "), if(" + e + ` > 0, '"+Inf"', '"-Inf"'), replaceOne(toString(` + e + "), 'e', if(position(toString(" + e + "), 'e-') > 0, 'e', 'e+')))", true
	}
	s := w.leaf(typ, e)
	return chText(typ, s), s != ""
}

// each joins what f makes of every element of the array e.
func (w *shownCH) each(e string, f func(x string) (string, bool)) (string, bool) {
	w.depth++
	x := "x" + strconv.Itoa(w.depth)
	s, ok := f(x)
	w.depth--
	return "arrayStringConcat(arrayMap(" + x + " -> " + s + ", " + e + "), ',')", ok
}

// tuple: a list, or an object in the order of its names when the fields have some.
func (w *shownCH) tuple(fields []string, e string) (string, bool) {
	type part struct{ name, expr string }
	parts, named := make([]part, len(fields)), false
	for i, f := range fields {
		name, typ, ok := chField(f)
		named = named || ok
		s, ok := w.value(typ, "tupleElement("+e+", "+strconv.Itoa(i+1)+")")
		if !ok {
			return "", false
		}
		parts[i] = part{name, s}
	}
	open, end := "'['", "']'"
	if named {
		open, end = chOpen, chClose
		slices.SortFunc(parts, func(a, b part) int { return strings.Compare(a.name, b.name) })
	}
	out := []string{}
	for i, p := range parts {
		before := open
		if i > 0 {
			before = "','"
		}
		out = append(out, before)
		if named {
			out = append(out, ClickHouse.Literal(jsonText(p.name)), chColon)
		}
		out = append(out, p.expr)
	}
	if len(out) == 0 {
		out = []string{open}
	}
	return "concat(" + strings.Join(append(out, end), ", ") + ")", true
}

// leaf is the text of a value that has no parts, before it is put in quotes; "" when it is not known.
func (w *shownCH) leaf(typ, e string) string {
	name, args := chType(typ)
	switch name {
	case "LowCardinality":
		return w.leaf(args[0], e)
	case "FixedString": // toString drops the NULs at its end
		return e
	case "String", "UUID", "IPv4", "IPv6", "Enum8", "Enum16", "DateTime", "Bool",
		"Int8", "Int16", "Int32", "Int64", "UInt8", "UInt16", "UInt32", "UInt64", "Int128", "Int256", "UInt128", "UInt256":
		return "toString(" + e + ")"
	case "Date", "Date32":
		if w.stamps {
			return "concat(toString(" + e + "), ' 00:00:00')"
		}
		return "toString(" + e + ")"
	case "DateTime64":
		if args[0] != "0" {
			return "replaceRegexpOne(toString(" + e + `), '\\.?0*$', '')`
		}
		return "toString(" + e + ")"
	case "Decimal":
		return "toString(" + e + ")"
	}
	return ""
}

// chType splits a ClickHouse type into its name and its arguments: Map(String, Int8) into Map and String, Int8.
func chType(typ string) (name string, args []string) {
	typ = strings.TrimSpace(typ)
	name, rest, ok := strings.Cut(typ, "(")
	if !ok || !strings.HasSuffix(rest, ")") {
		return typ, nil
	}
	rest = rest[:len(rest)-1]
	start, depth := 0, 0
	for i := 0; i < len(rest); i++ {
		switch c := rest[i]; c {
		case '\'', '`', '"':
			for i++; i < len(rest) && rest[i] != c; i++ {
				if rest[i] == '\\' {
					i++
				}
			}
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				args, start = append(args, strings.TrimSpace(rest[start:i])), i+1
			}
		}
	}
	return name, append(args, strings.TrimSpace(rest[start:]))
}

// chField splits a field of a named tuple into its name and its type. named is false when it is a type alone.
func chField(f string) (name, typ string, named bool) {
	if strings.HasPrefix(f, "`") {
		var b strings.Builder
		for i := 1; i < len(f); i++ {
			switch {
			case f[i] == '\\' && i+1 < len(f):
				i++
				b.WriteByte(f[i])
			case f[i] == '`':
				return b.String(), strings.TrimSpace(f[i+1:]), true
			default:
				b.WriteByte(f[i])
			}
		}
	}
	if i := strings.IndexAny(f, " ("); i > 0 && f[i] == ' ' {
		return f[:i], strings.TrimSpace(f[i:]), true
	}
	return "", f, false
}

// jsonText is s as a JSON string, spelled as the cells of the grid have it.
func jsonText(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
	return strings.TrimSuffix(b.String(), "\n")
}

// canonicalJSON is the JSON list or object s as the grid shows it: without blanks, the keys in order. ok is false for any
// other text.
func canonicalJSON(s string) (string, bool) {
	if s = strings.TrimSpace(s); s == "" || s[0] != '[' && s[0] != '{' || !json.Valid([]byte(s)) {
		return "", false
	}
	dec := json.NewDecoder(strings.NewReader(HoldJSON(s)))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return "", false
	}
	return HeldJSON(jsonText(v)), true
}

// serverText stands for the type of a ClickHouse column whose cells show the server's text of the value (Column.ServerText).
const serverText = "text"

func isNestedCH(typ string) bool {
	name, _ := chType(typ)
	return slices.Contains([]string{"Array", "Map", "Tuple", "Point", "Ring", "LineString", "MultiLineString", "Polygon", "MultiPolygon"}, name)
}

// isTextCH: a ClickHouse column of this type holds a text.
func isTextCH(typ string) bool {
	name, _ := chType(chBase(typ))
	return name == "String" || name == "FixedString"
}

// decimalText is a ClickHouse Decimal with all its digits, as cells show it. "" for any other type.
func decimalText(typ, col string) string {
	name, args := chType(typ)
	for name == "Nullable" || name == "LowCardinality" {
		name, args = chType(args[0])
	}
	if name != "Decimal" || len(args) != 2 {
		return ""
	}
	return "toDecimalString(" + col + ", " + args[1] + ")"
}

func isNestedDuck(typ string) bool {
	t := strings.ToUpper(typ)
	return strings.HasSuffix(t, "]") || strings.HasPrefix(t, "STRUCT(") || strings.HasPrefix(t, "MAP(") || strings.HasPrefix(t, "UNION(")
}

// nestedCondition compares a column whose type typ has parts, or no comparison of its own, with values as its cells show them.
func nestedCondition(d Dialect, col, typ string, f Filter, next func(any) string) (string, error) {
	noOrder := fmt.Errorf("%s: values of type %s have no order. Use =, <>, IN, NOT IN, Contains or IS NULL", f.Column, typ)
	switch d.Name {
	case "postgres":
		if equalityOp(f.Op) {
			return oneCondition(d, d.CastText(col), f, next)
		}
		switch base := strings.ToLower(typ); base {
		case "box", "path", "circle", "lseg", "cid", "xid": // the server has one, by size
			return oneCondition(d, col, f, next)
		}
		return "", noOrder
	case "duckdb":
		if duckBit.MatchString(strings.ToUpper(typ)) && equalityOp(f.Op) { // a BIT cannot be read from JSON
			return oneCondition(d, "CAST(to_json("+col+") AS VARCHAR)", f, next)
		}
		return oneCondition(d, col, f, func(v any) string {
			if s, ok := v.(string); ok {
				if _, ok := DuckDBNested(typ, s); ok {
					return "CAST(CAST(" + next(s) + " AS JSON) AS " + typ + ")"
				}
			}
			return next(v)
		})
	}
	if typ == serverText {
		if equalityOp(f.Op) {
			col = d.CastText(col)
		}
		return oneCondition(d, col, f, next)
	}
	if !equalityOp(f.Op) {
		if name, _ := chType(typ); name == "Map" {
			return "", noOrder
		}
		return oneCondition(d, col, f, func(v any) string {
			if s, ok := v.(string); ok {
				if e, ok := ClickHouseContainer(strings.ToLower(typ), s); ok {
					return e
				}
			}
			return next(v)
		})
	}
	shown, known := clickHouseShown(typ, col)
	vals, op, join := []string{f.Value}, "=", " OR "
	if strings.HasSuffix(f.Op, "IN") { // the server has no IN for these
		vals = SplitList(f.Value)
	}
	if f.Op == "<>" || f.Op == "NOT IN" {
		op, join = "<>", " AND "
	}
	parts := make([]string, len(vals))
	for i, v := range vals {
		if s, ok := canonicalJSON(v); ok && known {
			parts[i] = shown + " " + op + " " + next(s)
		} else { // ClickHouse's own spelling, ['a']
			parts[i] = col + " " + op + " " + next(v)
		}
	}
	if len(parts) == 1 {
		return parts[0], nil
	}
	return "(" + strings.Join(parts, join) + ")", nil
}
