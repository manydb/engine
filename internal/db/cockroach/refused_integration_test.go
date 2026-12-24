package cockroach

import (
	"context"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

// #704: an edit of a key or an index that the server refuses leaves all of them as they were, and one it takes is done as asked.
func TestIntegrationRefusedStructureEdit(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	f := tempName()
	p, o, in := f+"_p", f+"_o", f+"_in"
	run := func(q string) *db.Result {
		t.Helper()
		r, err := s.Exec(ctx, q, 0)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}
	drop := func() {
		s.Exec(ctx, "DROP TABLE IF EXISTS "+strings.Join([]string{in, f, f + "_2", o, p}, ", ")+" CASCADE", 0)
	}
	t.Cleanup(drop)
	created := func(name string) string { return run("SHOW CREATE TABLE " + name).Rows[0][1].(string) }
	ref := db.ObjRef{Schema: "public", Name: f, Kind: db.KindTable}
	def := func() *db.TableDef {
		cols := must(s.Columns(ctx, ref))
		for i := range cols {
			cols[i].OrigName = cols[i].Name
		}
		return &db.TableDef{Schema: "public", Name: f, Columns: cols, Indexes: must(s.Indexes(ctx, ref)), ForeignKeys: must(s.ForeignKeys(ctx, ref))}
	}
	setup := func() {
		drop()
		run("CREATE TABLE " + p + " (id int PRIMARY KEY)")
		run("INSERT INTO " + p + " VALUES (1), (2)")
		run("CREATE TABLE " + o + " (id int PRIMARY KEY)")
		run("INSERT INTO " + o + " VALUES (1)")
		run("CREATE TABLE " + f + " (id int PRIMARY KEY, pid int, a int NOT NULL, b int NOT NULL, same int NOT NULL, up int, CONSTRAINT k FOREIGN KEY (pid) REFERENCES " + p + " (id)," +
			" CONSTRAINT up FOREIGN KEY (up) REFERENCES " + f + " (id), UNIQUE INDEX u (a), UNIQUE INDEX ref (b), INDEX i (same))")
		run("INSERT INTO " + f + " VALUES (1, 1, 1, 1, 7, NULL), (2, 2, 2, 2, 7, 1)")
		run("CREATE TABLE " + in + " (id int PRIMARY KEY, b int REFERENCES " + f + " (b))")
	}
	fk := func(d *db.TableDef, name string) *db.ForeignKey {
		return &d.ForeignKeys[slices.IndexFunc(d.ForeignKeys, func(x db.ForeignKey) bool { return x.Name == name })]
	}
	ix := func(d *db.TableDef, name string) *db.Index {
		return &d.Indexes[slices.IndexFunc(d.Indexes, func(x db.Index) bool { return x.Name == name })]
	}
	lines := func(ddl string) string { // a key that was put back may stand elsewhere
		l := strings.Split(strings.ReplaceAll(ddl, ",\n", "\n"), "\n")
		slices.Sort(l)
		return strings.Join(l, "\n")
	}
	for name, c := range map[string]struct {
		change  func(d *db.TableDef)
		partial string // what of the change stays
	}{
		"another table":        {func(d *db.TableDef) { fk(d, "k").RefTable = o }, ""},
		"another table, named": {func(d *db.TableDef) { fk(d, "k").RefTable, fk(d, "k").Name = o, "k2" }, ""},
		"a rule, and an index refused": {func(d *db.TableDef) {
			fk(d, "k").OnDelete, fk(d, "up").OnDelete = "CASCADE", "CASCADE"
			ix(d, "i").Unique = true
		}, ""},
		"unique columns": {func(d *db.TableDef) { ix(d, "u").Columns = []string{"same"} }, ""},
		"an index another table needs": {func(d *db.TableDef) {
			fk(d, "k").OnDelete = "CASCADE"
			ix(d, "ref").Columns, ix(d, "u").Columns = []string{"b", "id"}, []string{"a", "id"}
		}, ""},
		"primary key":    {func(d *db.TableDef) { d.PrimaryKey = []string{"same"} }, ""},
		"another type":   {func(d *db.TableDef) { fk(d, "k").RefTable = o; d.Columns[4].Type = "text" }, "a type"},
		"renamed column": {func(d *db.TableDef) { fk(d, "k").RefTable = o; d.Columns[4].Name = "other" }, "a name"},
	} {
		t.Run("refused/"+name, func(t *testing.T) {
			setup()
			before, was, now := created(f), def(), def()
			c.change(now)
			st, err := s.PlanTable(was, now)
			if err != nil {
				t.Fatal(err)
			}
			if err = s.Apply(ctx, st); err == nil {
				t.Fatalf("not refused\n%s", created(f))
			}
			t.Log(err)
			if c.partial != "" {
				before = map[string]*strings.Replacer{"a name": strings.NewReplacer("same", "other"), "a type": strings.NewReplacer("same INT8", "same STRING")}[c.partial].Replace(before)
			}
			if after := created(f); lines(after) != lines(before) {
				t.Errorf("before\n%s\nafter\n%s", before, after)
			}
			if got := db.MayBePartial(s, st, err); got != (c.partial != "") {
				t.Errorf("partial: %v", got)
			}
		})
	}
	for name, c := range map[string]struct {
		change func(d *db.TableDef)
		table  string
		want   []string
	}{
		"unique columns": {func(d *db.TableDef) { ix(d, "u").Columns = []string{"b"} }, f, []string{"UNIQUE INDEX u (b ASC)"}},
		"many": {func(d *db.TableDef) {
			fk(d, "k").OnDelete, fk(d, "up").OnDelete = "CASCADE", "CASCADE"
			ix(d, "u").Columns, ix(d, "i").Unique, ix(d, "i").Columns = []string{"b", "a"}, true, []string{"same", "id"}
			d.Columns[1].Name, d.Name = "parent", f+"_2"
		}, f + "_2", []string{"k FOREIGN KEY (parent) REFERENCES public." + p + "(id) ON DELETE CASCADE", "up FOREIGN KEY (up) REFERENCES public." + f + "_2(id) ON DELETE CASCADE", "UNIQUE INDEX u (b ASC, a ASC)", "UNIQUE INDEX i (same ASC, id ASC)"}},
		"with a dropped column": {func(d *db.TableDef) {
			ix(d, "u").Columns = []string{"same", "b"}
			d.Columns = slices.Delete(d.Columns, 2, 3)
		}, f, []string{"UNIQUE INDEX u (same ASC, b ASC)"}},
		"another type": {func(d *db.TableDef) {
			d.Columns[4].Type, fk(d, "k").OnDelete, ix(d, "u").Columns = "text", "CASCADE", []string{"same", "b"}
		}, f, []string{"k FOREIGN KEY (pid) REFERENCES public." + p + "(id) ON DELETE CASCADE", "UNIQUE INDEX u (same ASC, b ASC)", "up FOREIGN KEY (up) REFERENCES public." + f + "(id)", "same STRING"}},
		"a dropped unique and a new column": {func(d *db.TableDef) {
			d.Indexes = slices.DeleteFunc(d.Indexes, func(x db.Index) bool { return x.Name == "u" })
			d.Columns = append(d.Columns, db.Column{Name: "z", Type: "int", Nullable: true})
		}, f, []string{"z INT8 NULL"}},
		"an index no longer unique": {func(d *db.TableDef) { ix(d, "u").Unique = false }, f, []string{"\tINDEX u (a ASC)"}},
	} {
		t.Run("taken/"+name, func(t *testing.T) {
			setup()
			was, now := def(), def()
			c.change(now)
			st, err := s.PlanTable(was, now)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Apply(ctx, st); err != nil {
				for _, x := range st {
					t.Log(x.Shown())
				}
				t.Fatal(err)
			}
			got := created(c.table)
			for _, w := range append(c.want, "schema_locked = true") {
				if !strings.Contains(got, w) {
					t.Errorf("no %s in\n%s", w, got)
				}
			}
			if strings.Contains(got, "manydb_new") || strings.Contains(got, "NOT VALID") {
				t.Errorf("a name is left over\n%s", got)
			}
		})
	}
}
