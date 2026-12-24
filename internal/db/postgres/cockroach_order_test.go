package postgres

import (
	"strings"
	"testing"

	"manydb/internal/db"
)

func TestCrdbAlter(t *testing.T) {
	old := func() *db.TableDef {
		return &db.TableDef{Schema: "s", Name: "t", Columns: []db.Column{{Name: "id", OrigName: "id", Type: "int", PK: true}, {Name: "a", OrigName: "a", Type: "int"}, {Name: "b", OrigName: "b", Type: "int"}},
			Indexes:     []db.Index{{Name: "i", Columns: []string{"a"}, Unique: true}, {Name: "j", Columns: []string{"b"}}},
			ForeignKeys: []db.ForeignKey{{Name: "f k", Columns: []string{"a"}, RefSchema: "s", RefTable: "p t", RefColumns: []string{"id"}}, {Name: "up", Columns: []string{"b"}, RefSchema: "s", RefTable: "t", RefColumns: []string{"id"}}}}
	}
	cons := map[string]constraint{"i": {name: "i", typ: "u", head: "UNIQUE"}}
	for name, c := range map[string]struct {
		change     func(n *db.TableDef)
		want, undo []string // after "|": the steps after the transaction
	}{
		"only new ones": {func(n *db.TableDef) { n.Indexes = append(n.Indexes, db.Index{Name: "k", Columns: []string{"b"}}) }, []string{`CREATE INDEX "k" ON "s"."t" ("b")`}, nil},
		"only a drop":   {func(n *db.TableDef) { n.ForeignKeys = n.ForeignKeys[1:] }, []string{`T DROP CONSTRAINT "f k"`}, nil},
		"a unique constraint and a column": {func(n *db.TableDef) {
			n.Indexes = n.Indexes[1:]
			n.Columns = append(n.Columns, db.Column{Name: "c", Type: "int", Nullable: true})
		},
			[]string{`T ADD COLUMN "c" int`, "|", `T DROP CONSTRAINT IF EXISTS "i"`}, []string{`T ADD CONSTRAINT "i" UNIQUE ("a")`}},
		"a rule": {func(n *db.TableDef) { n.ForeignKeys[0].OnDelete = "CASCADE" },
			[]string{"|", `T ADD CONSTRAINT "f k_manydb_new" FOREIGN KEY ("a") REFERENCES "s"."p t" ("id") ON DELETE CASCADE`, `T DROP CONSTRAINT IF EXISTS "f k"`, `T RENAME CONSTRAINT "f k_manydb_new" TO "f k"`},
			[]string{`T DROP CONSTRAINT "f k_manydb_new"`, `T ADD CONSTRAINT "f k" FOREIGN KEY ("a") REFERENCES "s"."p t" ("id")`, `T RENAME CONSTRAINT "f k" TO "f k_manydb_new"`}},
		"a unique constraint": {func(n *db.TableDef) { n.Indexes[0].Columns = []string{"b"} },
			[]string{"|", `T ADD CONSTRAINT "i_manydb_new" UNIQUE ("b")`, `T DROP CONSTRAINT IF EXISTS "i"`, `T RENAME CONSTRAINT "i_manydb_new" TO "i"`},
			[]string{`T DROP CONSTRAINT "i_manydb_new"`, `T ADD CONSTRAINT "i" UNIQUE ("a")`, `T RENAME CONSTRAINT "i" TO "i_manydb_new"`}},
		"an index, a new name, a renamed table and column": {func(n *db.TableDef) {
			n.Name, n.Columns[2].Name, n.Indexes[1].Unique = "t2", "bb", true
			n.ForeignKeys[0].Name, n.ForeignKeys[1].OnDelete = "g", "CASCADE"
		}, []string{`T RENAME COLUMN "b" TO "bb"`, `T RENAME TO "t2"`, "|", `ALTER TABLE "s"."t2" RENAME CONSTRAINT "f k" TO "g"`, `CREATE UNIQUE INDEX "j_manydb_new" ON "s"."t2" ("bb")`,
			`ALTER TABLE "s"."t2" ADD CONSTRAINT "up_manydb_new" FOREIGN KEY ("bb") REFERENCES "s"."t2" ("id") ON DELETE CASCADE`, `ALTER TABLE "s"."t2" DROP CONSTRAINT IF EXISTS "up"`, `DROP INDEX IF EXISTS "s"."j"`,
			`ALTER INDEX "s"."j_manydb_new" RENAME TO "j"`, `ALTER TABLE "s"."t2" RENAME CONSTRAINT "up_manydb_new" TO "up"`},
			[]string{`ALTER TABLE "s"."t2" RENAME CONSTRAINT "g" TO "f k"`, `DROP INDEX "s"."j_manydb_new"`, `ALTER TABLE "s"."t2" DROP CONSTRAINT "up_manydb_new"`,
				`ALTER TABLE "s"."t2" ADD CONSTRAINT "up" FOREIGN KEY ("bb") REFERENCES "s"."t2" ("id")`, `CREATE INDEX "j" ON "s"."t2" ("bb")`, `ALTER INDEX "s"."j" RENAME TO "j_manydb_new"`,
				`ALTER TABLE "s"."t2" RENAME CONSTRAINT "up" TO "up_manydb_new"`}},
		"with its column": {func(n *db.TableDef) {
			n.Columns = n.Columns[:2]
			n.ForeignKeys = n.ForeignKeys[:1]
			n.Indexes[1].Columns, n.Indexes[0].Columns = []string{"a", "id"}, []string{"id", "a"}
		}, []string{`T DROP CONSTRAINT "up"`, `DROP INDEX "s"."j"`, `T DROP COLUMN "b"`, "|", `T ADD CONSTRAINT "i_manydb_new" UNIQUE ("id", "a")`, `CREATE INDEX "j" ON "s"."t" ("a", "id")`, `T DROP CONSTRAINT IF EXISTS "i"`, `T RENAME CONSTRAINT "i_manydb_new" TO "i"`}, nil},
		"the name of a dropped one": {func(n *db.TableDef) {
			n.ForeignKeys = n.ForeignKeys[:1]
			n.ForeignKeys[0].Name = "up"
			n.Indexes[1].Unique = true
		},
			[]string{"|", `CREATE UNIQUE INDEX "j_manydb_new" ON "s"."t" ("b")`, `T ADD CONSTRAINT "up_manydb_new" FOREIGN KEY ("a") REFERENCES "s"."p t" ("id")`, `T DROP CONSTRAINT IF EXISTS "f k"`, `T DROP CONSTRAINT IF EXISTS "up"`, `DROP INDEX IF EXISTS "s"."j"`,
				`ALTER INDEX "s"."j_manydb_new" RENAME TO "j"`, `T RENAME CONSTRAINT "up_manydb_new" TO "up"`}, nil},
	} {
		n := old()
		c.change(n)
		st, err := crdbAlter(old(), n, cons, constraint{}, nil)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var got, undo []string
		for i, x := range st {
			if after := strings.HasSuffix(x.Display, crdbAfterCommit); after != (x.Undo != "") {
				t.Errorf("%s: %+v", name, x)
			} else if after {
				if undo = append(undo, x.Undo); len(undo) == 1 {
					got = append(got, "|")
				}
			}
			got = append(got, st[i].Text)
		}
		full := func(l []string) string {
			return strings.ReplaceAll("\n"+strings.Join(l, "\n"), "\nT ", "\nALTER TABLE \"s\".\"t\" ")
		}
		if full(got) != full(c.want) {
			t.Errorf("%s: got%s\nwant%s", name, full(got), full(c.want))
		}
		if c.undo != nil && full(undo) != full(c.undo) {
			t.Errorf("%s: undo%s\nwant%s", name, full(undo), full(c.undo))
		}
	}
	if got := crdbReferenced([]db.Statement{stmt(`ALTER TABLE "s"."t" ADD CONSTRAINT "f k" FOREIGN KEY ("a") REFERENCES "s"."p t" ("id")`)}); len(got) != 1 || got[0] != `"s"."p t"` {
		t.Errorf("referenced: %q", got)
	}
}

// A generated column goes before the column it is made from.
func TestDropGeneratedFirst(t *testing.T) {
	old := &db.TableDef{Schema: "s", Name: "t", Columns: []db.Column{{Name: "a", OrigName: "a", Type: "int"}, {Name: "id", OrigName: "id", Type: "int"}, {Name: "g", OrigName: "g", Type: "int", Extra: "GENERATED ALWAYS AS (a) STORED"}}}
	nw := &db.TableDef{Schema: "s", Name: "t", Columns: old.Columns[1:2]}
	out, err := planAlter(old, nw, nil, constraint{})
	if got := strings.Join(texts(out), "\n"); err != nil || got != "ALTER TABLE \"s\".\"t\" DROP COLUMN \"g\"\nALTER TABLE \"s\".\"t\" DROP COLUMN \"a\"" {
		t.Errorf("%v\n%s", err, got)
	}
}
