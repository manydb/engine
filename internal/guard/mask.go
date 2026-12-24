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
	plain := func(s string) string { return strings.ReplaceAll(strings.ToLower(s), "/", "\x00") } // a * in a path stops at a slash, one in a name does not
	ok, _ := path.Match(plain(pattern), plain(name))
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
	hidden := func(n string) bool { return hides(rules, "", "", n, false) }
	names, every := make([]string, len(res.Columns)), make([]int, len(res.Columns))
	for i, c := range res.Columns {
		names[i], every[i] = c.Name, i
	}
	shape := db.Reshaped(dialect, stmt, hidden)
	if shape.All {
		hideCols(res, every)
	}
	if shape.Names {
		res.Columns = slices.Clone(res.Columns)
		for i := range res.Columns {
			res.Columns[i].Name = fmt.Sprintf("%s %d", Masked, i+1)
		}
	}
	if shape.Stats && len(names) > 2 { // column_name, column_type, min, max, ...
		for i, r := range res.Rows {
			if n, ok := r[0].(string); ok && hidden(n) {
				hideCols(&db.Result{Rows: res.Rows[i : i+1]}, every[2:])
			}
		}
	}
	sources, ok := db.ResultSources(dialect, stmt, names)
	if !ok {
		hideCols(res, every)
		res.Message = strings.TrimSpace(res.Message + "\nThe values are not shown: this connection has masked columns, and they cannot be followed through this statement.")
		return
	}
	var cols []int
	var unknown []string
	for i, from := range sources {
		if slices.Contains(from, db.UnknownSource) {
			unknown = append(unknown, names[i])
		}
		if slices.Contains(from, db.UnknownSource) || slices.ContainsFunc(from, hidden) {
			cols = append(cols, i)
		}
	}
	hideCols(res, cols)
	if len(unknown) > 0 {
		res.Message = strings.TrimSpace(res.Message + "\nNot shown, because this connection has masked columns and the statement does not say which column of a table it is: " + strings.Join(unknown, ", ") + ". Name the columns instead of using * or new names for them.")
	}
}

// maskMongo masks what a MongoDB statement shows of a masked field under another name (a pipeline, distinct, a script),
// and says so: unlike a column of a table, such a value has no name that explains it.
func maskMongo(rules []Rule, res *db.Result, stmt string) {
	if res == nil {
		return
	}
	src := db.MongoResultSources(stmt, func(path string) bool { return hides(rules, "", "", path, false) })
	if !src.All && len(src.Paths) == 0 {
		return
	}
	if !res.HasRows {
		if res.Message != "" && res.Message != "OK" { // what a script printed, or the text it ended with
			res.Message = "The statement ran. Its output is not shown: this connection has masked fields, and they cannot be followed through a script."
		}
		return
	}
	at := func(path string) bool { return src.All || slices.Contains(src.Paths, path) }
	for i, c := range res.Columns {
		if at(c.Name) || slices.ContainsFunc(src.Paths, func(p string) bool { return strings.HasPrefix(c.Name, p+".") }) {
			hideCols(res, []int{i})
			continue
		}
		for _, r := range res.Rows {
			if i >= len(r) {
				continue
			}
			if t, ok := r[i].(string); ok && t != "" && (t[0] == '{' || t[0] == '[') {
				r[i] = maskJSON(t, c.Name, func(path, _ string) bool { return at(path) })
			}
		}
	}
	for i, doc := range res.Docs {
		res.Docs[i] = maskJSON(doc, "", func(path, _ string) bool { return at(path) })
	}
	note := "Hidden, because made from a masked field or from what may hold one: " + strings.Join(src.Paths, ", ") + "."
	switch {
	case src.Lost:
		note = "The values are not shown: this connection has masked fields, and they cannot be followed through this statement."
	case src.All:
		note = "The values are not shown: they are made from a masked field."
	}
	res.Message = strings.TrimSpace(res.Message + "\n" + note)
}

// maskDoc masks matching keys of a JSON document; text that is not JSON is hidden whole when any rule could apply,
// because its fields cannot be told apart.
func maskDoc(rules []Rule, doc, schema, table string, known bool) string {
	return maskJSON(doc, "", func(_, name string) bool { return hides(rules, schema, table, name, known) })
}

// maskJSON masks the members of a JSON document that hide picks by their path (through lists, below at) or name. The rest of
// the text stays as it is: the order of the fields is part of a MongoDB document, and a data diff copies from this text.
func maskJSON(doc, at string, hide func(path, name string) bool) string {
	if _, ok := parseJSON(doc); !ok {
		return doc
	}
	var out strings.Builder
	dec, done := json.NewDecoder(strings.NewReader(doc)), 0
	dec.UseNumber()
	var walk func(at string) error
	walk = func(at string) error {
		t, err := dec.Token()
		if err != nil || t != json.Delim('{') && t != json.Delim('[') {
			return err
		}
		for dec.More() {
			path := at
			if t == json.Delim('{') {
				k, err := dec.Token()
				if err != nil {
					return err
				}
				name, _ := k.(string)
				if path = name; at != "" {
					path = at + "." + name
				}
				if hide(path, name) {
					var v json.RawMessage
					if err := dec.Decode(&v); err != nil {
						return err
					}
					if string(v) != "null" {
						end := int(dec.InputOffset())
						out.WriteString(doc[done:end-len(v)] + `"` + Masked + `"`)
						done = end
					}
					continue
				}
			}
			if err := walk(path); err != nil {
				return err
			}
		}
		_, err = dec.Token()
		return err
	}
	if walk(at) != nil {
		return `"` + Masked + `"`
	}
	if done == 0 {
		return doc
	}
	return out.String() + doc[done:]
}

func parseJSON(text string) (v any, ok bool) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	err := dec.Decode(&v)
	return v, err == nil
}

// jsonText is v as JSON with <, > and & as they are, or instead when it has no such form.
func jsonText(v any, instead string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) != nil {
		return instead
	}
	return strings.TrimRight(b.String(), "\n")
}
