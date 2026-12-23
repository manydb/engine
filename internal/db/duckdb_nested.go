package db

import (
	"encoding/json"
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
