package importer

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"manydb/internal/db"
)

// A geometry is shown as text in both programs. What is typed there and what a filter gets is that text, and the bytes on the server
// are those of the geometry (engine#949).
func TestIntegrationGeometryText(t *testing.T) {
	each(t, func(t *testing.T, s db.Session, driver string, ref db.ObjRef, c trip, on func(string) string) {
		if !strings.HasSuffix(c.name, " geometry") {
			t.Skip("no geometry in this table")
		}
		ctx := context.Background()
		stored := func() string { return fmt.Sprint(query(t, s, on(c.check)).Rows) }
		load := func(f ...db.Filter) *db.Result {
			t.Helper()
			r, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Filters: db.FilterSet{Filters: f}, Sort: []db.Sort{{Column: "id"}}})
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		set := func(id any, col string, v any) {
			t.Helper()
			st, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: id}}, Set: []db.KeyVal{{Col: col, Val: v}}}})
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Apply(ctx, st); err != nil {
				t.Fatalf("%s: %v", st[0].Text, err)
			}
		}
		before, r := stored(), load()
		dialect, seen := s.Caps().Lexer(), 0
		for _, row := range r.Rows {
			for i, col := range r.Columns[1:] {
				old := row[i+1]
				text, ok := db.GeomText(old, col.Type)
				if ok != (old != nil) {
					t.Fatalf("row %v, %s (%s): %v has the text %q", row[0], col.Name, col.Type, old, text)
				}
				if !ok {
					continue
				}
				seen++
				if got := load(db.Filter{Column: col.Name, Op: "=", Value: text, Enabled: true}); !strings.Contains(text, "EMPTY") && (len(got.Rows) != 1 || got.Rows[0][0] != row[0]) {
					t.Errorf("%s = %s finds %v", col.Name, text, got.Rows)
				}
				for _, orig := range []any{old, nil} { // typed into the cell, and into a new row
					v, err := db.EditedValue(text, orig, col.Type, dialect)
					if err != nil {
						t.Fatal(err)
					}
					set(row[0], col.Name, v)
					if after := stored(); after != before {
						t.Errorf("%s typed into %s: %s, was %s", text, col.Name, after, before)
					}
				}
			}
		}
		if seen != 4 && seen != 6 {
			t.Errorf("%d geometries were read", seen)
		}
		v, err := db.EditedValue("SRID=4326;POINT(7 8)", r.Rows[0][1], r.Columns[1].Type, dialect)
		if err != nil {
			t.Fatal(err)
		}
		set(r.Rows[0][0], "p", v)
		if got, _ := db.GeomText(load().Rows[0][1], r.Columns[1].Type); got != "SRID=4326;POINT(7 8)" {
			t.Errorf("a new point reads %q", got)
		}
	})
}
