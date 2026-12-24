package postgres

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

// An edit of a key or an index that PostgreSQL refuses leaves the table as it was: all of it is one transaction.
func TestIntegrationRefusedStructureEdit(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	f := tempName()
	p, o := f+"_p", f+"_o"
	run := func(q string) *db.Result {
		t.Helper()
		return must(s.Exec(ctx, q, 0))
	}
	t.Cleanup(func() { s.Exec(ctx, "DROP TABLE IF EXISTS "+strings.Join([]string{f, o, p}, ", ")+" CASCADE", 0) })
	for _, q := range []string{"CREATE TABLE " + p + " (id int PRIMARY KEY)", "INSERT INTO " + p + " VALUES (1), (2)", "CREATE TABLE " + o + " (id int PRIMARY KEY)", "INSERT INTO " + o + " VALUES (1)",
		"CREATE TABLE " + f + " (id int PRIMARY KEY, pid int CONSTRAINT k REFERENCES " + p + ", a int UNIQUE, same int, CHECK (a > 0))", "CREATE INDEX " + f + "_i ON " + f + " (same)",
		"INSERT INTO " + f + " VALUES (1, 1, 1, 7), (2, 2, 2, 7)"} {
		run(q)
	}
	ref := db.ObjRef{Schema: "public", Name: f, Kind: db.KindTable}
	state := func() string {
		return fmt.Sprint(run("SELECT conname::text, pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = '"+f+"'::regclass ORDER BY 1").Rows, run("SELECT indexdef FROM pg_indexes WHERE tablename = '"+f+"' ORDER BY 1").Rows, run("SELECT attname::text FROM pg_attribute WHERE attrelid = '"+f+"'::regclass AND attnum > 0 ORDER BY attnum").Rows)
	}
	def := func() *db.TableDef {
		cols := must(s.Columns(ctx, ref))
		for i := range cols {
			cols[i].OrigName = cols[i].Name
		}
		return &db.TableDef{Schema: "public", Name: f, Columns: cols, Indexes: must(s.Indexes(ctx, ref)), ForeignKeys: must(s.ForeignKeys(ctx, ref))}
	}
	ix := func(d *db.TableDef, name string) *db.Index {
		return &d.Indexes[slices.IndexFunc(d.Indexes, func(x db.Index) bool { return x.Name == name })]
	}
	for name, change := range map[string]func(d *db.TableDef){
		"another table":          func(d *db.TableDef) { d.ForeignKeys[0].RefTable = o },
		"a rule and a bad index": func(d *db.TableDef) { d.ForeignKeys[0].OnDelete = "CASCADE"; ix(d, f+"_i").Unique = true },
		"unique columns":         func(d *db.TableDef) { ix(d, f+"_a_key").Columns = []string{"same"} },
		"primary key":            func(d *db.TableDef) { d.PrimaryKey = []string{"same"} },
		"another name and column": func(d *db.TableDef) {
			d.ForeignKeys[0].RefTable, d.ForeignKeys[0].Name, d.Columns[1].Name = o, "k2", "parent"
		},
	} {
		n, before := def(), state()
		change(n)
		st := must(s.PlanTable(def(), n))
		if err := s.Apply(ctx, st); err == nil || db.MayBePartial(s, st, err) || state() != before {
			t.Errorf("%s: %v\nbefore %s\nafter %s", name, err, before, state())
		}
	}
}
