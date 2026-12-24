package postgres

import (
	"strings"
	"testing"

	"manydb/internal/db"
)

func TestCrdbAlter(t *testing.T) {
	old := func() *db.TableDef {
		return &db.TableDef{Schema: "s", Name: "t", Columns: []db.Column{{Name: "id", OrigName: "id", Type: "int", PK: true}, {Name: "a", OrigName: "a", Type: "int", Nullable: true}, {Name: "b", OrigName: "b", Type: "int", Nullable: true}},
			Indexes:     []db.Index{{Name: "i", Columns: []string{"a"}, Unique: true}, {Name: "j", Columns: []string{"b"}}},
			ForeignKeys: []db.ForeignKey{{Name: "f k", Columns: []string{"a"}, RefSchema: "s", RefTable: "p t", RefColumns: []string{"id"}}, {Name: "up", Columns: []string{"b"}, RefSchema: "s", RefTable: "t", RefColumns: []string{"id"}}}}
	}
	cons := map[string]constraint{"i": {name: "i", typ: "u", head: "UNIQUE"}}
	for name, c := range map[string]struct {
		change     func(n *db.TableDef)
		want, undo []string // before "|": the steps before the transaction
	}{
		"only new ones": {func(n *db.TableDef) { n.Indexes = append(n.Indexes, db.Index{Name: "k", Columns: []string{"b"}}) }, []string{`CREATE INDEX "k" ON "s"."t" ("b")`}, nil},
		"only a drop":   {func(n *db.TableDef) { n.ForeignKeys = n.ForeignKeys[1:] }, []string{`T DROP CONSTRAINT "f k"`}, nil},
		"a unique constraint and a column": {func(n *db.TableDef) {
			n.Indexes = n.Indexes[1:]
			n.Columns = append(n.Columns, db.Column{Name: "c", Type: "int", Nullable: true})
		},
			[]string{`T ADD COLUMN "c" int`, `T DROP CONSTRAINT "i"`, "|"}, []string{`T DROP COLUMN "c"`, `T ADD CONSTRAINT "i" UNIQUE ("a")`}},
		"a rule": {func(n *db.TableDef) { n.ForeignKeys[0].OnDelete = "CASCADE" },
			[]string{`T ADD CONSTRAINT "f k_manydb_new" FOREIGN KEY ("a") REFERENCES "s"."p t" ("id") ON DELETE CASCADE`, `T DROP CONSTRAINT "f k"`, `T RENAME CONSTRAINT "f k_manydb_new" TO "f k"`, "|"},
			[]string{`T DROP CONSTRAINT "f k_manydb_new"`, `T ADD CONSTRAINT "f k" FOREIGN KEY ("a") REFERENCES "s"."p t" ("id")`, `T RENAME CONSTRAINT "f k" TO "f k_manydb_new"`}},
		"a unique constraint": {func(n *db.TableDef) { n.Indexes[0].Columns = []string{"b"} },
			[]string{`T ADD CONSTRAINT "i_manydb_new" UNIQUE ("b")`, `T DROP CONSTRAINT "i"`, `T RENAME CONSTRAINT "i_manydb_new" TO "i"`, "|"},
			[]string{`T DROP CONSTRAINT "i_manydb_new"`, `T ADD CONSTRAINT "i" UNIQUE ("a")`, `T RENAME CONSTRAINT "i" TO "i_manydb_new"`}},
		"an index, a new name, a renamed table and column": {func(n *db.TableDef) {
			n.Name, n.Columns[2].Name, n.Indexes[1].Unique = "t2", "bb", true
			n.ForeignKeys[0].Name, n.ForeignKeys[1].OnDelete = "g", "CASCADE"
		}, []string{`T RENAME COLUMN "b" TO "bb"`, `T RENAME CONSTRAINT "f k" TO "g"`, `CREATE UNIQUE INDEX "j_manydb_new" ON "s"."t" ("bb")`,
			`T ADD CONSTRAINT "up_manydb_new" FOREIGN KEY ("bb") REFERENCES "s"."t" ("id") ON DELETE CASCADE`, `T DROP CONSTRAINT "up"`, `DROP INDEX "s"."j"`,
			`ALTER INDEX "s"."j_manydb_new" RENAME TO "j"`, `T RENAME CONSTRAINT "up_manydb_new" TO "up"`, "|", `T RENAME TO "t2"`},
			[]string{`T RENAME COLUMN "bb" TO "b"`, `T RENAME CONSTRAINT "g" TO "f k"`, `DROP INDEX "s"."j_manydb_new"`, `T DROP CONSTRAINT "up_manydb_new"`,
				`T ADD CONSTRAINT "up" FOREIGN KEY ("bb") REFERENCES "s"."t" ("id")`, `CREATE INDEX "j" ON "s"."t" ("bb")`, `ALTER INDEX "s"."j" RENAME TO "j_manydb_new"`,
				`T RENAME CONSTRAINT "up" TO "up_manydb_new"`}},
		"with its column": {func(n *db.TableDef) {
			n.Columns = n.Columns[:2]
			n.ForeignKeys = n.ForeignKeys[:1]
			n.Indexes[1].Columns, n.Indexes[0].Columns = []string{"a", "id"}, []string{"id", "a"}
		}, []string{`T ADD CONSTRAINT "i_manydb_new" UNIQUE ("id", "a")`, `CREATE INDEX "j_manydb_new" ON "s"."t" ("a", "id")`, `T DROP CONSTRAINT "up"`, `T DROP CONSTRAINT "i"`, `DROP INDEX "s"."j"`,
			`T RENAME CONSTRAINT "i_manydb_new" TO "i"`, `ALTER INDEX "s"."j_manydb_new" RENAME TO "j"`, "|", `T DROP COLUMN "b"`}, nil},
		"the name of a dropped one": {func(n *db.TableDef) {
			n.ForeignKeys = n.ForeignKeys[:1]
			n.ForeignKeys[0].Name = "up"
			n.Indexes[1].Unique = true
		},
			[]string{`CREATE UNIQUE INDEX "j_manydb_new" ON "s"."t" ("b")`, `T ADD CONSTRAINT "up_manydb_new" FOREIGN KEY ("a") REFERENCES "s"."p t" ("id")`, `T DROP CONSTRAINT "f k"`, `T DROP CONSTRAINT "up"`, `DROP INDEX "s"."j"`,
				`ALTER INDEX "s"."j_manydb_new" RENAME TO "j"`, `T RENAME CONSTRAINT "up_manydb_new" TO "up"`, "|"}, nil},
		"only what cannot be refused": {func(n *db.TableDef) {
			n.Columns = append(n.Columns[:2], db.Column{Name: "c", Type: "int", Nullable: true})
			n.Columns[1].Name = "x"
			n.Indexes, n.ForeignKeys = n.Indexes[:1], n.ForeignKeys[:1]
		}, []string{`T DROP CONSTRAINT "up"`, `DROP INDEX "s"."j"`, `T DROP COLUMN "b"`, `T RENAME COLUMN "a" TO "x"`, `T ADD COLUMN "c" int`}, nil},
		"NOT NULL and a default": {func(n *db.TableDef) {
			n.Columns[1].Nullable, n.Columns[2].Default = false, "7"
		}, []string{`T ALTER COLUMN "a" SET NOT NULL`, "|", `T ALTER COLUMN "b" SET DEFAULT 7`}, []string{`T ALTER COLUMN "a" DROP NOT NULL`}},
		"NOT NULL and a new column": {func(n *db.TableDef) {
			n.Columns[1].Nullable = false
			n.Columns = append(n.Columns, db.Column{Name: "c", Type: "int", Default: "1"})
		}, []string{`T ALTER COLUMN "a" SET NOT NULL`, `T ADD COLUMN "c" int DEFAULT 1 NOT NULL`}, nil},
		"a dropped column whose name is used again": {func(n *db.TableDef) {
			n.Columns = []db.Column{n.Columns[0], {Name: "a", OrigName: "b", Type: "int"}, {Name: "b", Type: "int", Default: "1"}}
			n.Indexes, n.ForeignKeys = nil, nil
		}, []string{`T RENAME COLUMN "a" TO "a_manydb_old"`, `T RENAME COLUMN "b" TO "a"`, `T ALTER COLUMN "a" SET NOT NULL`, `T ADD COLUMN "b" int DEFAULT 1 NOT NULL`, `T DROP CONSTRAINT "f k"`, `T DROP CONSTRAINT "up"`,
			`T DROP CONSTRAINT "i"`, `DROP INDEX "s"."j"`, "|", `T DROP COLUMN "a_manydb_old"`},
			[]string{`T RENAME COLUMN "a_manydb_old" TO "a"`, `T RENAME COLUMN "a" TO "b"`, `T ALTER COLUMN "a" DROP NOT NULL`, `T DROP COLUMN "b"`, `T ADD CONSTRAINT "f k" FOREIGN KEY ("a_manydb_old") REFERENCES "s"."p t" ("id")`,
				`T ADD CONSTRAINT "up" FOREIGN KEY ("a") REFERENCES "s"."t" ("id")`, `T ADD CONSTRAINT "i" UNIQUE ("a_manydb_old")`, `CREATE INDEX "j" ON "s"."t" ("a")`}},
		"a primary key": {func(n *db.TableDef) { n.PrimaryKey = []string{"id", "a"} }, []string{`T DROP CONSTRAINT "t_pkey"`, `T ADD PRIMARY KEY ("id", "a")`}, nil},
		"a primary key and a dropped column": {func(n *db.TableDef) {
			n.PrimaryKey, n.Columns, n.Indexes, n.ForeignKeys = []string{"a"}, n.Columns[:2], n.Indexes[:1], n.ForeignKeys[:1]
			n.Columns[0].Name = "no"
		}, []string{`T RENAME COLUMN "id" TO "no"`, `T DROP CONSTRAINT "t_pkey", ADD PRIMARY KEY ("a")`, `T DROP CONSTRAINT "up"`, `DROP INDEX "s"."j"`, "|", `T DROP COLUMN "b"`},
			[]string{`T RENAME COLUMN "no" TO "id"`, `T DROP CONSTRAINT "t_pkey", ADD CONSTRAINT "t_pkey" PRIMARY KEY ("no")`, `T ADD CONSTRAINT "up" FOREIGN KEY ("b") REFERENCES "s"."t" ("no")`, `CREATE INDEX "j" ON "s"."t" ("b")`}},
		"a key and an index without a name": {func(n *db.TableDef) {
			n.Indexes = append(n.Indexes, db.Index{Columns: []string{"b"}, Unique: true})
			n.ForeignKeys = append(n.ForeignKeys, db.ForeignKey{Columns: []string{"a"}, RefTable: "t2", RefColumns: []string{"id"}})
			n.Name = "t2"
		}, []string{`CREATE UNIQUE INDEX "t_b_key" ON "s"."t" ("b")`, `T ADD CONSTRAINT "t_a_fkey" FOREIGN KEY ("a") REFERENCES "t" ("id")`, "|", `T RENAME TO "t2"`}, []string{`DROP INDEX "s"."t_b_key"`, `T DROP CONSTRAINT "t_a_fkey"`}},
	} {
		n := old()
		c.change(n)
		st, err := crdbAlter(old(), n, cons, constraint{})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var got, undo []string
		for i, x := range st {
			step := strings.HasSuffix(x.Display, crdbBefore)
			if step != (x.Undo != "") || step && i > 0 && st[i-1].Undo == "" {
				t.Errorf("%s: %+v", name, x)
			}
			got = append(got, x.Text)
			if step {
				undo = append(undo, x.Undo)
			}
			if step && (i == len(st)-1 || st[i+1].Undo == "") {
				got = append(got, "|")
			}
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

func TestCrdbOwnIndexes(t *testing.T) {
	plan := []db.Statement{{Text: `DROP INDEX "s"."i ""x"`, Display: `DROP INDEX "s"."i ""x"` + crdbBefore, Undo: `CREATE INDEX "i ""x" ON "s"."t" ("a")`}, {Text: `ALTER INDEX "s"."a" RENAME TO "b"`, Undo: `ALTER INDEX "s"."b" RENAME TO "a"`}, stmt(`ALTER TABLE "s"."t" RENAME TO "u"`)}
	crdbOwnIndexes(plan, &db.TableDef{Schema: "s", Name: "t"})
	want := []db.Statement{{Text: `DROP INDEX "s"."t"@"i ""x"`, Display: `DROP INDEX "s"."t"@"i ""x"` + crdbBefore, Undo: `CREATE INDEX "i ""x" ON "s"."t" ("a")`}, {Text: `ALTER INDEX "s"."t"@"a" RENAME TO "b"`, Undo: `ALTER INDEX "s"."t"@"b" RENAME TO "a"`}, stmt(`ALTER TABLE "s"."t" RENAME TO "u"`)}
	for i := range want {
		if plan[i].Text != want[i].Text || plan[i].Display != want[i].Display || plan[i].Undo != want[i].Undo {
			t.Errorf("%+v", plan[i])
		}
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
