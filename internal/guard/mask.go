package guard

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"

	"manydb/internal/db"
)

// Masked is what a masked value reads as.
const Masked = db.Masked

// Rule is one entry of a connection's mask list: column, table.column or schema.table.column, each part a
// name or a pattern with * and ? (matched without regard to case).
type Rule struct{ Schema, Table, Column string }

// ParseRules reads the mask list. An entry that could never match anything is an error, not a silent no-op:
// a typo here would show the data it was meant to hide.
func ParseRules(list []string) ([]Rule, error) {
	var out []Rule
	for _, raw := range list {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		parts := strings.Split(s, ".")
		for _, p := range parts {
			if strings.TrimSpace(p) == "" {
				return nil, fmt.Errorf("mask %q: an empty name", raw)
			}
			if _, err := path.Match(strings.ToLower(p), "x"); err != nil {
				return nil, fmt.Errorf("mask %q: bad pattern", raw)
			}
		}
		r := Rule{Schema: "*", Table: "*"}
		switch len(parts) {
		case 1:
			r.Column = parts[0]
		case 2:
			r.Table, r.Column = parts[0], parts[1]
		case 3:
			r.Schema, r.Table, r.Column = parts[0], parts[1], parts[2]
		default:
			return nil, fmt.Errorf("mask %q: want column, table.column or schema.table.column", raw)
		}
		out = append(out, r)
	}
	return out, nil
}

func match(pattern, name string) bool {
	ok, _ := path.Match(strings.ToLower(pattern), strings.ToLower(name))
	return ok
}

// hides says whether the rules mask column of schema.table. known false means the table is not known (the result
// of a free statement): then the column name alone decides, whatever table a rule names. Hiding too much is
// the safe side.
func hides(rules []Rule, schema, table, column string, known bool) bool {
	if i := strings.IndexByte(column, '.'); i > 0 { // Elasticsearch names a nested field user.email: a rule on either part hides it
		for _, part := range strings.Split(column, ".") {
			if part != "" && hides(rules, schema, table, part, known) {
				return true
			}
		}
	}
	for _, r := range rules {
		if !match(r.Column, column) {
			continue
		}
		if !known {
			return true
		}
		if match(r.Table, table) && (schema == "" || match(r.Schema, schema)) {
			return true
		}
	}
	return false
}

// maskResult replaces the values of masked columns. documents: cells can hold JSON documents even when res has no Docs.
// It returns the names it masked.
func maskResult(rules []Rule, res *db.Result, schema, table string, known, documents bool) []string {
	if res == nil || len(rules) == 0 {
		return nil
	}
	var cols []int
	var names []string
	for i, c := range res.Columns {
		if hides(rules, schema, table, c.Name, known) {
			cols, names = append(cols, i), append(names, c.Name)
		}
	}
	hideCols(res, cols)
	if documents || len(res.Docs) > 0 { // a nested document sits in its cell as JSON text
		for _, r := range res.Rows {
			for i, v := range r {
				if t, ok := v.(string); ok && t != "" && (t[0] == '{' || t[0] == '[') {
					r[i] = maskDoc(rules, t, schema, table, known)
				}
			}
		}
	}
	for i, doc := range res.Docs { // document engines: the same keys inside the raw JSON, at any depth
		res.Docs[i] = maskDoc(rules, doc, schema, table, known)
	}
	return names
}

// maskRenamed masks what InfluxQL calls city_1 because the result has a city already: a tag and a field of one name, or a
// column that is selected twice. A column whose own name is city_1 is hidden too then, which is the safe side.
func maskRenamed(rules []Rule, res *db.Result, schema, table string, known bool) {
	if res == nil {
		return
	}
	var cols []int
	for i, c := range res.Columns {
		base, ok := strings.CutSuffix(strings.TrimRight(c.Name, "0123456789"), "_")
		if ok && base+"_" != c.Name && hides(rules, schema, table, base, known) && slices.ContainsFunc(res.Columns, func(o db.ResultColumn) bool { return o.Name == base }) {
			cols = append(cols, i)
		}
	}
	hideCols(res, cols)
}

func hideCols(res *db.Result, cols []int) {
	for _, r := range res.Rows {
		for _, i := range cols {
			if i < len(r) && r[i] != nil {
				r[i] = Masked
			}
		}
	}
}

// maskSources masks the columns of a free statement that show a masked column under another name: an alias, an
// aggregate or any other expression over it.
func maskSources(rules []Rule, res *db.Result, dialect, stmt string) {
	if res == nil || len(res.Columns) == 0 {
		return
	}
	names := make([]string, len(res.Columns))
	for i, c := range res.Columns {
		names[i] = c.Name
	}
	var cols []int
	for i, from := range db.ResultSources(dialect, stmt, names) {
		if slices.ContainsFunc(from, func(n string) bool { return hides(rules, "", "", n, false) }) {
			cols = append(cols, i)
		}
	}
	hideCols(res, cols)
}

// maskDoc masks matching keys of a JSON document; text that is not JSON is hidden whole when any rule could apply,
// because its fields cannot be told apart.
func maskDoc(rules []Rule, doc, schema, table string, known bool) string {
	dec := json.NewDecoder(strings.NewReader(doc))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return doc
	}
	changed := false
	var walk func(x any) any
	walk = func(x any) any {
		switch t := x.(type) {
		case map[string]any:
			for k, val := range t {
				if val != nil && hides(rules, schema, table, k, known) {
					t[k], changed = Masked, true
					continue
				}
				t[k] = walk(val)
			}
		case []any:
			for i := range t {
				t[i] = walk(t[i])
			}
		}
		return x
	}
	v = walk(v)
	if !changed {
		return doc
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) != nil {
		return doc
	}
	return strings.TrimRight(b.String(), "\n")
}
