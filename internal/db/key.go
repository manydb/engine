package db

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	sqlText  = regexp.MustCompile(`'(?:[^']|'')*'|::[\w ."]+(?:\([^)]*\))?`) // strings, and PostgreSQL's casts
	computed = regexp.MustCompile(`(?i)\w\s*\(|\bnextval\b|\b(current_|local|sys)\w*`)
	numbered = regexp.MustCompile(`(?i)^(AUTO_?INCREMENT|IDENTITY|SERIAL|GENERATED (ALWAYS|BY DEFAULT( ON NULL)?) AS IDENTITY)\b`)
)

// ServerFills tells which columns a copy of a row leaves to the server: those it computes, and key columns that get a
// new value by themselves (auto increment, identity, serial, a default such as gen_random_uuid()). Any other key, a
// country code or an order and line number, is the user's: its copy has to be changed before it can be saved.
func ServerFills(dialect string, cols []Column) map[string]bool {
	out := map[string]bool{}
	for _, c := range cols {
		typ := strings.ToLower(c.Type)
		out[c.Name] = c.Generated() || c.AlwaysIdentity() || c.RowKey() && (numbered.MatchString(strings.TrimSpace(c.Extra)) ||
			computed.MatchString(sqlText.ReplaceAllString(c.Default, "")) ||
			c.RowID ||
			dialect == "mongo" && strings.Contains(typ, "objectid") ||
			dialect == "elasticsearch" && c.Name == "_id" ||
			dialect == "redis" && (c.Name == "index" || c.Name == "id")) // a list position, a stream id
	}
	return out
}

// PlaceKey says that a key column is the place of a row and not its name: the index of a list on Redis. Another client that adds an
// element gives it to another row.
func PlaceKey(dialect, col string) bool { return dialect == "redis" && col == "index" }

// CheckKeys refuses a new row without its key, or a key set to NULL, on SQLite, which stores a NULL key without a word
// and any number of them. Other servers refuse it themselves.
func CheckKeys(dialect string, cols []Column, changes []Change) error {
	if dialect != "sqlite" {
		return nil
	}
	filled := ServerFills(dialect, cols)
	for _, ch := range changes {
		if ch.Kind == Delete {
			continue
		}
		vals := map[string]any{}
		for _, kv := range ch.Set {
			vals[kv.Col] = kv.Val
		}
		for _, c := range cols {
			v, set := vals[c.Name]
			if !c.RowKey() || filled[c.Name] || !set && (ch.Kind == Update || c.HasDef) || set && !IsNull(v) && v != Default || v == Default && c.HasDef {
				continue
			}
			return fmt.Errorf("column %s is part of the primary key of %s: give it a value", c.Name, ch.Name)
		}
	}
	return nil
}
