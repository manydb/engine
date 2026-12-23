package cockroach

import (
	"context"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

// An index or a foreign key that is made again keeps its name and the rest of its definition, and a type change (which makes
// the table again) works on a table with a foreign key. The table it points to is locked against schema changes, as every new one.
func TestIntegrationReplaceIndexAndForeignKey(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	name, parent := tempName(), tempName()+" p"
	run := func(q string) {
		t.Helper()
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	t.Cleanup(func() { s.Exec(ctx, `DROP TABLE IF EXISTS "`+name+`", "`+parent+`" CASCADE`, 0) })
	run(`CREATE TABLE "` + parent + `" (id int PRIMARY KEY)`)
	run(`CREATE TABLE "` + name + `" (id int PRIMARY KEY, p int, a int, b text, c int, CONSTRAINT "f k" FOREIGN KEY (p) REFERENCES "` + parent + `" (id), INDEX i1 (a DESC, b) STORING (c), INDEX i2 (c) USING HASH, INDEX i3 (b DESC) WHERE c > 0)`)
	run(`INSERT INTO "` + parent + `" VALUES (1)`)
	run(`INSERT INTO "` + name + `" VALUES (1, 1, 1, 'x', 1)`)
	ref := db.ObjRef{Schema: "public", Name: name, Kind: db.KindTable}
	change := func(edit func(d *db.TableDef)) string {
		t.Helper()
		def := func() *db.TableDef {
			cols := must(s.Columns(ctx, ref))
			for i := range cols {
				cols[i].OrigName = cols[i].Name
			}
			return &db.TableDef{Schema: "public", Name: name, Columns: cols, Indexes: must(s.Indexes(ctx, ref)), ForeignKeys: must(s.ForeignKeys(ctx, ref))}
		}
		old, nw := def(), def()
		edit(nw)
		plan, err := s.PlanTable(old, nw)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Apply(ctx, plan); err != nil {
			t.Fatal(err)
		}
		return must(s.Exec(ctx, `SHOW CREATE TABLE "`+name+`"`, 0)).Rows[0][1].(string)
	}
	ix := func(d *db.TableDef, n string) *db.Index {
		return &d.Indexes[slices.IndexFunc(d.Indexes, func(x db.Index) bool { return x.Name == n })]
	}
	want := func(ddl string, parts ...string) {
		t.Helper()
		for _, p := range parts {
			if !strings.Contains(ddl, p) {
				t.Errorf("no %s in\n%s", p, ddl)
			}
		}
		if strings.Contains(ddl, "manydb_old") {
			t.Errorf("a leftover in\n%s", ddl)
		}
	}
	want(change(func(d *db.TableDef) { d.ForeignKeys[0].OnDelete = "CASCADE" }), `CONSTRAINT "f k" FOREIGN KEY (p)`, "ON DELETE CASCADE")
	want(change(func(d *db.TableDef) { ix(d, "i1").Unique = true }), "UNIQUE INDEX i1 (a DESC, b ASC) STORING (c)")
	want(change(func(d *db.TableDef) { ix(d, "i3").Unique = true }), "UNIQUE INDEX i3 (b DESC) WHERE c > 0")
	want(change(func(d *db.TableDef) { ix(d, "i2").Columns = []string{"c", "a"} }), "INDEX i2 (c ASC, a ASC) USING HASH")
	ddl := change(func(d *db.TableDef) { d.Columns[3].Type = "varchar(20)" })
	want(ddl, "b VARCHAR(20)", `CONSTRAINT "f k" FOREIGN KEY (p)`, "ON DELETE CASCADE", "i1 (a DESC, b ASC) STORING (c)")
	if strings.Contains(ddl, "NOT VALID") {
		t.Errorf("the foreign key is no longer checked for the rows that were there:\n%s", ddl)
	}
}
