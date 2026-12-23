package postgres

import (
	"context"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

func TestNamesOnlySQLReadsNoText(t *testing.T) {
	for _, text := range []string{"pg_get_viewdef", "pg_get_functiondef", "prosrc", "oprcode", "/*text*/"} {
		if strings.Contains(namesOnlySQL, text) {
			t.Errorf("%s in the query that must work when a text cannot be read", text)
		}
	}
	if strings.Count(namesOnlySQL, "NULL::text") != 3 {
		t.Error(namesOnlySQL)
	}
}

func TestCutName(t *testing.T) {
	if got := cutName(strings.Repeat("a", 70)); len(got) != 63 {
		t.Errorf("%d bytes", len(got))
	}
	if got := cutName(strings.Repeat("a", 62) + "é"); got != strings.Repeat("a", 62) {
		t.Errorf("a cut character: %q", got)
	}
}

// Definitions finds an object under every way of writing its name and forgets it after DDL.
func TestIntegrationDefinitions(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	long := tempName() + strings.Repeat("x", 60)
	do := func(sql string) {
		t.Helper()
		if _, err := s.Exec(ctx, sql, 0); err != nil {
			t.Fatal(err)
		}
	}
	look := func(names db.Names) (out []string) {
		t.Helper()
		defs, ok, err := s.(db.DefinitionReader).Definitions(ctx, names)
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		for _, d := range defs {
			if d.Unreadable != "" {
				t.Errorf("%s: %s", d.Object, d.Unreadable)
			}
			out = append(out, d.Object)
		}
		return out
	}
	view := db.Names{Relations: []string{long, "customers", "select"}}
	if got := look(view); len(got) != 0 {
		t.Errorf("before: %v", got)
	}
	do("CREATE VIEW " + long + " AS SELECT 1 AS n")
	defer s.Exec(ctx, "DROP VIEW IF EXISTS "+long, 0)
	want := []string{"view public." + long[:63]}
	for range 2 { // from the catalog, then remembered
		if got := look(view); !slices.Equal(got, want) {
			t.Errorf("after CREATE: %v, want %v", got, want)
		}
	}
	do("ROLLBACK") // as after every read in a read-only transaction
	if len(s.(*session).defs) == 0 {
		t.Error("a ROLLBACK dropped what was remembered")
	}
	do("DROP VIEW " + long)
	if got := look(view); len(got) != 0 {
		t.Errorf("after DROP: %v", got)
	}
	if got := look(db.Names{Relations: []string{"pg_class"}, Functions: []string{"lower", "count"}, Operators: []string{"="}}); len(got) != 0 {
		t.Errorf("the server's own objects: %v", got)
	}
}
