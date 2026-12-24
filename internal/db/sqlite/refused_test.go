package sqlite

import (
	"context"
	"fmt"
	"testing"

	"manydb/internal/db"
)

// An edit of a key or an index that is refused leaves the table as it was: all of it is one transaction.
func TestRefusedStructureEdit(t *testing.T) {
	s, _ := open(t, nil)
	ctx := context.Background()
	for _, q := range []string{"CREATE TABLE p (id int PRIMARY KEY)", "INSERT INTO p VALUES (1), (2)", "CREATE TABLE o (id int PRIMARY KEY)", "INSERT INTO o VALUES (1)",
		"CREATE TABLE f (id int PRIMARY KEY, pid int CONSTRAINT k REFERENCES p (id), same int, a int)", "CREATE UNIQUE INDEX u ON f (a)", "INSERT INTO f VALUES (1, 1, 7, 1), (2, 2, 7, 2)"} {
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	state := func() string {
		r, err := s.Exec(ctx, "SELECT name, sql FROM sqlite_master ORDER BY name", 0)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(r.Rows)
	}
	ref := db.ObjRef{Name: "f", Kind: db.KindTable}
	def := func() *db.TableDef {
		cols, err := s.Columns(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		d := &db.TableDef{Name: "f", Columns: cols}
		for i := range cols {
			cols[i].OrigName = cols[i].Name
		}
		d.Indexes, _ = s.Indexes(ctx, ref)
		d.ForeignKeys, _ = s.ForeignKeys(ctx, ref)
		return d
	}
	for name, change := range map[string]func(d *db.TableDef){
		"another table": func(d *db.TableDef) { d.ForeignKeys[0].RefTable = "o" },
		"unique columns": func(d *db.TableDef) {
			for i := range d.Indexes {
				if d.Indexes[i].Name == "u" {
					d.Indexes[i].Columns = []string{"same"}
				}
			}
		},
	} {
		n := def()
		change(n)
		before := state()
		st, err := s.PlanTable(def(), n)
		if name == "another table" { // the structure editor has no way to do it on SQLite
			if err == nil {
				t.Errorf("planned: %v", st)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Apply(ctx, st); err == nil || db.MayBePartial(s, st, err) || state() != before {
			t.Errorf("%s: %v\nbefore %s\nafter %s\n%v", name, err, before, state(), st)
		}
	}
}
