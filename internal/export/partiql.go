package export

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"
)

// noInsert are the engines that have no INSERT statement to read an SQL file with.
var noInsert = []string{"mongo", "redis", "elasticsearch", "influxql", "influxsql"}

// FormatsFor is Formats without the ones that make no sense on an engine. The web app has the same list (exportFormats).
func FormatsFor(dialect string) []string {
	if slices.Contains(noInsert, dialect) {
		return slices.DeleteFunc(slices.Clone(Formats), func(f string) bool { return f == "sql" })
	}
	return Formats
}

// SQLStructure says whether an SQL export can create or drop its table. PartiQL has no statement for either.
func SQLStructure(dialect string) bool { return dialect != "partiql" }

// Check refuses options that would write a file nothing can read.
func Check(o Options) error {
	if slices.Contains(Formats, string(o.Format)) && !slices.Contains(FormatsFor(o.Dialect), string(o.Format)) {
		return errors.New("this engine has no INSERT statement, so nothing could read an SQL file: use JSON or CSV")
	}
	if o.Format == "sql" && (o.Structure || o.Drop) && !SQLStructure(o.Dialect) {
		return errors.New("PartiQL cannot create or drop a table: export the rows only")
	}
	return nil
}

// maxPartiQL is how long a statement DynamoDB takes, in characters.
const maxPartiQL = 8192

// partiqlEnc writes one INSERT per item, from the item's own JSON (db.Result.Docs): a cell does not show whether 5 is a
// number or a text.
type partiqlEnc struct {
	w     io.Writer
	table string
	cols  []string // empty = all
	n     int
}

func (e *partiqlEnc) head([]string, []string) error { return nil }
func (e *partiqlEnc) close() error                  { return nil }

func (e *partiqlEnc) row([]any) error {
	return errors.New("the types of these items are not known, as in a page with unsent edits: commit or undo the edits first, or use JSON")
}

func (e *partiqlEnc) doc(doc string) error {
	e.n++
	dec := json.NewDecoder(strings.NewReader(doc))
	dec.UseNumber()
	var item map[string]any
	if err := dec.Decode(&item); err != nil {
		return err
	}
	if len(e.cols) > 0 {
		maps.DeleteFunc(item, func(k string, _ any) bool { return !slices.Contains(e.cols, k) })
	}
	var b strings.Builder
	b.WriteString(`INSERT INTO "` + strings.ReplaceAll(e.table, `"`, `""`) + `" VALUE `)
	if err := partiqlMap(&b, item); err != nil {
		return fmt.Errorf("item %d: %w: use JSON", e.n, err)
	}
	if n := utf8.RuneCountInString(b.String()); n > maxPartiQL {
		return fmt.Errorf("item %d makes a statement of %d characters, and DynamoDB takes %d: use JSON", e.n, n, maxPartiQL)
	}
	_, err := io.WriteString(e.w, b.String()+";\n")
	return err
}

func partiqlText(b *strings.Builder, s string) {
	b.WriteString("'" + strings.ReplaceAll(s, "'", "''") + "'")
}

func partiqlMap(b *strings.Builder, m map[string]any) error {
	b.WriteByte('{')
	for i, k := range slices.Sorted(maps.Keys(m)) {
		if i > 0 {
			b.WriteString(", ")
		}
		partiqlText(b, k)
		b.WriteString(": ")
		if err := partiqlValue(b, m[k]); err != nil {
			return fmt.Errorf("attribute %s: %w", k, err)
		}
	}
	b.WriteByte('}')
	return nil
}

// partiqlValue writes a value of an item's JSON, in which one-key objects stand for sets and binary data (see the DynamoDB
// driver's toJSON).
func partiqlValue(b *strings.Builder, v any) error {
	list := func(open string, vals []any, end string) error {
		b.WriteString(open)
		for i, e := range vals {
			if i > 0 {
				b.WriteString(", ")
			}
			if err := partiqlValue(b, e); err != nil {
				return err
			}
		}
		b.WriteString(end)
		return nil
	}
	switch x := v.(type) {
	case nil:
		b.WriteString("NULL")
	case bool:
		fmt.Fprint(b, x)
	case json.Number:
		b.WriteString(x.String())
	case string:
		partiqlText(b, x)
	case []any:
		return list("[", x, "]")
	case map[string]any:
		if len(x) == 1 {
			for k, e := range x {
				set, ok := e.([]any)
				switch {
				case k == "$binary" || k == "$bs":
					return errors.New("PartiQL cannot write binary data")
				case ok && (k == "$ss" || k == "$ns"):
					return list("<<", set, ">>")
				}
			}
		}
		return partiqlMap(b, x)
	}
	return nil
}
