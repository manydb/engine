package db

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

var duckBit = regexp.MustCompile(`(?i)\bbit\b`)

// DuckDBNested is the expression for a list, array, struct, map or union column of type typ whose value a cell shows as
// JSON: read as text, DuckDB would take the \n of a JSON string for the letter n, and a map not at all. ok is false for any
// other type, for text that is no JSON (DuckDB's own spelling, which it reads itself) and for BIT, which it does not read
// from JSON.
func DuckDBNested(typ, text string) (expr Expr, ok bool) {
	t := strings.ToUpper(typ)
	if !strings.HasSuffix(t, "]") && !strings.HasPrefix(t, "STRUCT(") && !strings.HasPrefix(t, "MAP(") && !strings.HasPrefix(t, "UNION(") || duckBit.MatchString(t) {
		return "", false
	}
	if s := strings.TrimSpace(text); s == "" || s[0] != '[' && s[0] != '{' || !json.Valid([]byte(s)) {
		return "", false
	}
	return Expr("'" + strings.ReplaceAll(text, "'", "''") + "'::JSON"), true
}

var (
	duckFloat  = regexp.MustCompile(`\bFLOAT\b`)
	duckNumber = regexp.MustCompile(`\b(FLOAT|DOUBLE)\b`)
)

// DuckDBRead is the expression that reads a column with FLOATs so that a cell shows the digits DuckDB itself names them with, as
// the double of that text: the tool prints the double next to them, 0.10000000149011612 for 0.1. Another program's shortest digits
// are not always DuckDB's. The order stays. "" = the column as it is: no FLOAT in it, or in a UNION, which cannot be rebuilt.
func DuckDBRead(typ, col string) string {
	d, _ := DialectFor("duckdb")
	if !duckFloat.MatchString(typ) {
		return ""
	}
	e, _ := d.duckFloats(typ, col, 0, func(typ, e string) string {
		if typ == "FLOAT" {
			return "CAST(CAST(" + e + " AS VARCHAR) AS DOUBLE)"
		}
		return e
	}, false)
	if e == col {
		return ""
	}
	return e
}

// duckShown is the text of a nested value as cells show it: the JSON of what DuckDBRead reads, with the NaN and Infinity that
// JSON does not have in quotes.
func (d Dialect) duckShown(typ, col string) string {
	e, ok := d.duckFloats(typ, col, 0, func(typ, e string) string {
		n := e
		if typ == "FLOAT" {
			n = "CAST(CAST(" + e + " AS VARCHAR) AS DOUBLE)"
		}
		return "CASE WHEN isfinite(" + e + ") THEN to_json(" + n + ") WHEN isnan(" + e + ") THEN to_json('NaN') WHEN " + e + " > 0 THEN to_json('Infinity') WHEN " + e + " < 0 THEN to_json('-Infinity') END"
	}, true)
	if ok {
		col = e
	}
	return "CAST(to_json(" + col + ") AS VARCHAR)"
}

// duckFloats rebuilds e, of type typ, with num around each FLOAT and DOUBLE in it. ok is false, and the answer "", for a type
// that cannot be rebuilt; a UNION can be only as JSON.
func (d Dialect) duckFloats(typ, e string, depth int, num func(typ, e string) string, asJSON bool) (string, bool) {
	typ = strings.TrimSpace(typ)
	switch {
	case !duckNumber.MatchString(typ):
		return e, true
	case typ == "FLOAT" || typ == "DOUBLE":
		return num(typ, e), true
	case strings.HasSuffix(typ, "]"):
		of := typ[:strings.LastIndexByte(typ, '[')]
		v := fmt.Sprintf("manydb_%d", depth)
		x, ok := d.duckFloats(of, v, depth+1, num, asJSON)
		if !ok {
			return "", false
		}
		return "[" + x + " FOR " + v + " IN CAST(" + e + " AS " + of + "[])]", true
	}
	word, names, types := DuckDBFields(typ)
	parts := make([]string, len(names))
	for i, n := range names {
		from, name := "struct_extract(", d.Quote(n)+" := "
		if word == "UNION" {
			from, name = "union_extract(", " WHEN "+d.Literal(n)+" THEN json_object("+d.Literal(n)+", "
		}
		x, ok := d.duckFloats(types[i], from+e+", "+d.Literal(n)+")", depth, num, asJSON)
		if !ok {
			return "", false
		}
		parts[i] = name + x
	}
	switch {
	case word == "STRUCT":
		return "CASE WHEN " + e + " IS NOT NULL THEN struct_pack(" + strings.Join(parts, ", ") + ") END", true
	case word == "UNION" && asJSON:
		return "CASE CAST(union_tag(" + e + ") AS VARCHAR)" + strings.Join(parts, ")") + ") END", true
	case word == "MAP":
		v := fmt.Sprintf("manydb_%d", depth)
		if x, ok := d.duckFloats(types[1], v+".value", depth+1, num, asJSON); ok {
			return "map_from_entries([struct_pack(k := " + v + ".key, v := " + x + ") FOR " + v + " IN map_entries(" + e + ")])", true
		}
	}
	return "", false
}

// DuckDBFields takes STRUCT(a FLOAT, "b c" INTEGER) and UNION(...) apart, and MAP(VARCHAR, FLOAT) into two types without
// names. word is "" for any other type.
func DuckDBFields(typ string) (word string, names, types []string) {
	word, in, ok := strings.Cut(typ, "(")
	if !ok || !strings.HasSuffix(in, ")") {
		return "", nil, nil
	}
	parts := SplitKeys(in[:len(in)-1], func(string) bool { return false })
	if word == "MAP" && len(parts) == 2 {
		return word, nil, parts
	}
	if word != "STRUCT" && word != "UNION" {
		return "", nil, nil
	}
	for _, p := range parts {
		name, t, _ := strings.Cut(p, " ")
		if strings.HasPrefix(p, `"`) {
			end := 1
			for end < len(p) && (p[end] != '"' || end+1 < len(p) && p[end+1] == '"') {
				if p[end] == '"' {
					end++
				}
				end++
			}
			if end >= len(p) {
				return "", nil, nil
			}
			name, t = strings.ReplaceAll(p[1:end], `""`, `"`), p[end+1:]
		}
		if t = strings.TrimSpace(t); t == "" { // a struct without names
			return "", nil, nil
		}
		names, types = append(names, name), append(types, t)
	}
	return word, names, types
}
