// Package diagram builds the ER diagram: tables, FK clusters and a text rendering.
package diagram

import (
	"context"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/mattn/go-runewidth"

	"manydb/internal/db"
)

type Table struct {
	Ref     db.ObjRef
	Columns []db.Column
	FKs     []db.ForeignKey
}

func key(schema, name string) string { return schema + "." + name }

// Load fetches every table in schema with its columns and foreign keys.
func Load(ctx context.Context, sess db.Session, schema string) ([]Table, error) {
	objs, err := sess.Objects(ctx, schema)
	if err != nil {
		return nil, err
	}
	var out []Table
	for _, o := range objs {
		if o.Kind != db.KindTable {
			continue
		}
		t := Table{Ref: o.ObjRef}
		if t.Columns, err = sess.Columns(ctx, o.ObjRef); err != nil {
			return nil, err
		}
		if sess.Caps().ForeignKeys {
			if t.FKs, err = sess.ForeignKeys(ctx, o.ObjRef); err != nil {
				return nil, err
			}
		}
		out = append(out, t)
	}
	return out, nil
}

// Schemas lists the schemas the diagram can be loaded for; nil when the engine has none.
func Schemas(ctx context.Context, sess db.Session) ([]string, error) {
	if !sess.Caps().Schemas {
		return nil, nil
	}
	return sess.Schemas(ctx)
}

// WithFK returns a copy of def with fk appended (for the structure planner); def is not modified. An FK the table
// already has, by name or by the same columns and referenced columns, is not added again.
func WithFK(def db.TableDef, fk db.ForeignKey) db.TableDef {
	for _, o := range def.ForeignKeys {
		if fk.Name != "" && o.Name == fk.Name ||
			len(fk.Columns) > 0 && slices.Equal(o.Columns, fk.Columns) && o.RefSchema == fk.RefSchema && o.RefTable == fk.RefTable && slices.Equal(o.RefColumns, fk.RefColumns) {
			return def
		}
	}
	def.ForeignKeys = append(append([]db.ForeignKey(nil), def.ForeignKeys...), fk)
	return def
}

// ColumnNames lists t's column names in order.
func ColumnNames(t Table) []string {
	out := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		out[i] = c.Name
	}
	return out
}

// Cluster numbers tables by FK connectivity (union-find); ids are 0.. in table order.
func Cluster(tables []Table) map[string]int {
	parent := map[string]string{}
	var find func(string) string
	find = func(a string) string {
		if p, ok := parent[a]; ok && p != a {
			parent[a] = find(p)
			return parent[a]
		}
		parent[a] = a
		return a
	}
	for _, t := range tables {
		k := key(t.Ref.Schema, t.Ref.Name)
		find(k)
		for _, fk := range t.FKs {
			parent[find(k)] = find(refKey(t, fk))
		}
	}
	ids, out := map[string]int{}, map[string]int{}
	for _, t := range tables {
		k := key(t.Ref.Schema, t.Ref.Name)
		r := find(k)
		if _, ok := ids[r]; !ok {
			ids[r] = len(ids)
		}
		out[k] = ids[r]
	}
	return out
}

// refKey is the table a foreign key points at; an engine that names no schema means the table's own.
func refKey(t Table, fk db.ForeignKey) string {
	if fk.RefSchema == "" {
		return key(t.Ref.Schema, fk.RefTable)
	}
	return key(fk.RefSchema, fk.RefTable)
}

// Detail is how much of a table a box shows: the terminal's zoom (a terminal cannot scale text, so zooming out
// shows less of each table instead).
type Detail int

const (
	Names Detail = iota // the table name only
	Keys                // the name, the key columns and the references
	Full                // every column with its type
)

func box(t Table, detail Detail) []string {
	fkCols := map[string]bool{}
	var refs []string
	for _, fk := range t.FKs {
		for _, c := range fk.Columns {
			fkCols[c] = true
		}
		to := fk.RefTable
		if fk.RefSchema != "" && fk.RefSchema != t.Ref.Schema { // not the table of that name in this diagram
			to = fk.RefSchema + "." + to
		}
		refs = append(refs, "-> "+to+" ("+strings.Join(fk.Columns, ",")+")")
	}
	body := []string{t.Ref.Name}
	for _, c := range t.Columns {
		m := "  "
		if c.PK {
			m = "pk"
		} else if fkCols[c.Name] || c.FK != nil {
			m = "fk"
		}
		switch {
		case detail == Full:
			body = append(body, m+" "+c.Name+" "+c.Type)
		case detail == Keys && m != "  ":
			body = append(body, m+" "+c.Name)
		}
	}
	if detail != Names {
		body = append(body, refs...)
	}
	for i := range body {
		body[i] = strings.Map(func(r rune) rune { // ESC/OSC/newline in a name must not reach the terminal
			if unicode.IsControl(r) {
				return '?'
			}
			return r
		}, body[i])
	}
	w := 0
	for _, l := range body {
		w = max(w, runewidth.StringWidth(l))
	}
	pad := func(l string) string { return "| " + l + strings.Repeat(" ", w-runewidth.StringWidth(l)) + " |" }
	bar := "+" + strings.Repeat("-", w+2) + "+"
	out := []string{bar, pad(body[0]), bar}
	if len(body) == 1 {
		return out
	}
	for _, l := range body[1:] {
		out = append(out, pad(l))
	}
	return append(out, bar)
}

// Render lays the tables out as text boxes, left to right, wrapping at width columns.
// sort is "name" or "columns" (count desc); filter keeps matching tables plus direct FK neighbours.
func Render(tables []Table, width int, sortBy, filter string) string {
	return Canvas(tables, width, sortBy, filter, Full, false)
}

// Dot is the mark of the dotted canvas: every 4th column of every 2nd line, which is about square in a terminal cell.
const Dot = '·'

// Canvas is Render with the detail level, and with dots set false the space around the boxes is blank; set true it
// is a dotted canvas width columns wide (the blank line between two rows of boxes holds only dots).
func Canvas(tables []Table, width int, sortBy, filter string, detail Detail, dots bool) string {
	keep := tables
	if f := strings.ToLower(filter); f != "" {
		hit := map[string]bool{}
		for _, t := range tables {
			if strings.Contains(strings.ToLower(t.Ref.Name), f) {
				hit[key(t.Ref.Schema, t.Ref.Name)] = true
			}
		}
		near := map[string]bool{}
		for k := range hit {
			near[k] = true
		}
		for _, t := range tables {
			k := key(t.Ref.Schema, t.Ref.Name)
			for _, fk := range t.FKs {
				r := refKey(t, fk)
				if hit[k] {
					near[r] = true
				}
				if hit[r] {
					near[k] = true
				}
			}
		}
		keep = nil
		for _, t := range tables {
			if near[key(t.Ref.Schema, t.Ref.Name)] {
				keep = append(keep, t)
			}
		}
	}
	keep = append([]Table(nil), keep...)
	sort.SliceStable(keep, func(i, j int) bool {
		if sortBy == "columns" && len(keep[i].Columns) != len(keep[j].Columns) {
			return len(keep[i].Columns) > len(keep[j].Columns)
		}
		return keep[i].Ref.Name < keep[j].Ref.Name
	})
	var out []string
	var row [][]string
	used := 0
	gap := func(x, n int) string { // n cells of canvas starting at column x of line len(out)
		if !dots {
			return strings.Repeat(" ", max(0, n))
		}
		var g strings.Builder
		for c := x; c < x+n; c++ {
			if len(out)%2 == 0 && c%4 == 0 {
				g.WriteRune(Dot)
			} else {
				g.WriteByte(' ')
			}
		}
		return g.String()
	}
	flush := func() {
		h := 0
		for _, b := range row {
			h = max(h, len(b))
		}
		for i := 0; i < h; i++ {
			var l strings.Builder
			x := 0
			for _, b := range row {
				bw := runewidth.StringWidth(b[0])
				if i < len(b) {
					l.WriteString(b[i])
				} else {
					l.WriteString(gap(x, bw))
				}
				l.WriteString(gap(x+bw, 2))
				x += bw + 2
			}
			if dots {
				l.WriteString(gap(x, width-x))
			}
			out = append(out, strings.TrimRight(l.String(), " "))
		}
		out = append(out, strings.TrimRight(gap(0, width), " "))
		row, used = nil, 0
	}
	for _, t := range keep {
		b := box(t, detail)
		w := runewidth.StringWidth(b[0]) + 2
		if len(row) > 0 && used+w > width {
			flush()
		}
		row, used = append(row, b), used+w // shortcut: a box wider than width overflows; the UI scrolls sideways
	}
	if len(row) > 0 {
		flush()
	}
	return strings.Join(out, "\n")
}
