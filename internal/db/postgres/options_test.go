package postgres

import (
	"strings"
	"testing"

	"manydb/internal/db"
)

// A schema diff plans what a UNIQUE constraint gains or loses besides its columns; a form, which does not show it, keeps it.
func TestPlanUniqueOptions(t *testing.T) {
	cols := []db.Column{{Name: "a", OrigName: "a", Type: "int"}, {Name: "x", OrigName: "x", Type: "int"}}
	table := func(options string) *db.TableDef {
		return &db.TableDef{Name: "t", Columns: cols, Exact: true, Indexes: []db.Index{{Name: "u", Unique: true, Algorithm: "btree", Columns: []string{"a"}, Options: options}}}
	}
	run := func(old, nw *db.TableDef, c constraint) string {
		t.Helper()
		st, err := planAlter(old, nw, map[string]constraint{"u": c}, constraint{})
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(texts(st), "\n")
	}
	plain := constraint{name: "u", typ: "u", head: "UNIQUE"}
	for _, c := range []struct{ options, head, tail, add string }{
		{"NULLS NOT DISTINCT", "UNIQUE NULLS NOT DISTINCT", "", `UNIQUE NULLS NOT DISTINCT ("a")`},
		{"INCLUDE (x)", "UNIQUE", "INCLUDE (x)", `UNIQUE ("a") INCLUDE (x)`},
		{"INCLUDE (x) NULLS NOT DISTINCT", "UNIQUE NULLS NOT DISTINCT", "INCLUDE (x)", `UNIQUE NULLS NOT DISTINCT ("a") INCLUDE (x)`},
	} {
		with := plain
		with.head, with.tail = c.head, strings.TrimSpace(c.tail+" DEFERRABLE")
		if got := run(table(""), table(c.options), plain); !strings.HasSuffix(got, `ADD CONSTRAINT "u" `+c.add) {
			t.Errorf("gains %s:\n%s", c.options, got)
		}
		if got := run(table(c.options), table(""), with); !strings.HasSuffix(got, `ADD CONSTRAINT "u" UNIQUE ("a") DEFERRABLE`) {
			t.Errorf("loses %s:\n%s", c.options, got)
		}
		form := table("")
		form.Exact = false
		if got := run(table(c.options), form, with); got != "" {
			t.Errorf("a form that does not show %s:\n%s", c.options, got)
		}
	}
}

func TestPlanRenamedIncludedColumn(t *testing.T) {
	old := &db.TableDef{Name: "t", Columns: []db.Column{{Name: "a", Type: "int"}, {Name: "x", Type: "int"}},
		Indexes: []db.Index{{Name: "i", Algorithm: "btree", Columns: []string{"a"}, Options: "INCLUDE (x)"}}}
	nw := &db.TableDef{Name: "t", Columns: []db.Column{{Name: "a", OrigName: "a", Type: "int"}, {Name: "y z", OrigName: "x", Type: "int"}},
		Indexes: []db.Index{{Name: "i", Algorithm: "btree", Columns: []string{"a"}}}}
	for unique, want := range map[bool]string{false: "", true: `USING btree ("a") INCLUDE ("y z")`} {
		nw.Indexes[0].Unique = unique
		st, err := planAlter(old, nw, nil, constraint{})
		if got := strings.Join(texts(st), "\n"); err != nil || strings.Contains(got, "CREATE") != unique || !strings.Contains(got, want) {
			t.Errorf("unique %v: %v\n%s", unique, err, got)
		}
	}
	old.PrimaryKey, old.Columns[0].PK = []string{"a"}, true // a key that carries it, and changes
	old.Indexes = []db.Index{{Name: "p", Primary: true, Unique: true, Columns: []string{"a"}, Options: "INCLUDE (x)"}}
	nw.Indexes, nw.PrimaryKey, nw.Columns = nil, []string{"b"}, append(nw.Columns, db.Column{Name: "b", Type: "int", PK: true})
	st, err := planAlter(old, nw, nil, constraint{name: "p", typ: "p", head: "PRIMARY KEY", tail: "INCLUDE (x)"})
	if got := strings.Join(texts(st), "\n"); err != nil || !strings.Contains(got, `PRIMARY KEY ("b") INCLUDE ("y z")`) {
		t.Errorf("primary key: %v\n%s", err, got)
	}
}
