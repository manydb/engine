package db

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
)

// ClickHouseExpr writes a decoded JSON value (numbers as json.Number) as a ClickHouse expression: [..] and map(..).
func ClickHouseExpr(v any) string {
	switch x := v.(type) {
	case map[string]any:
		var parts []string
		for _, k := range slices.Sorted(maps.Keys(x)) {
			parts = append(parts, ClickHouse.Literal(k), ClickHouseExpr(x[k]))
		}
		return "map(" + strings.Join(parts, ", ") + ")"
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = ClickHouseExpr(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	return ClickHouse.Literal(v) // text, json.Number, bool, nil
}

// ClickHouseContainer is the expression for an array, map or unnamed tuple column of type typ (in lower case) whose
// value the driver gives as JSON. ok is false for any other type, and for tuples inside a container: their JSON does
// not tell them from arrays, nor in which order the fields of a named one come.
func ClickHouseContainer(typ, text string) (expr string, ok bool) {
	tuple := strings.HasPrefix(typ, "tuple(")
	if !tuple && !strings.HasPrefix(typ, "array(") && !strings.HasPrefix(typ, "map(") || strings.Count(typ, "tuple(") > 1 || !tuple && strings.Contains(typ, "tuple(") {
		return "", false
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return "", false
	}
	if !tuple {
		return ClickHouseExpr(v), true
	}
	list, ok := v.([]any)
	if !ok {
		return "", false
	}
	parts := make([]string, len(list))
	for i, e := range list {
		parts[i] = ClickHouseExpr(e)
	}
	return "tuple(" + strings.Join(parts, ", ") + ")", true
}
