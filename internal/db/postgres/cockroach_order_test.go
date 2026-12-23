package postgres

import (
	"strings"
	"testing"

	"manydb/internal/db"
)

func TestCrdbReplace(t *testing.T) {
	in := []db.Statement{stmt(`ALTER TABLE "s"."t" DROP CONSTRAINT "f k"`), stmt(`DROP INDEX "s"."i"`), stmt(`DROP INDEX "s"."gone"`), stmt(`ALTER TABLE "s"."t" ADD CONSTRAINT "f k" FOREIGN KEY ("a") REFERENCES "s"."p t" ("id")`),
		stmt(`CREATE UNIQUE INDEX "i" ON "s"."t" ("a")`), stmt(`ALTER TABLE "s"."t" RENAME TO "t2"`)}
	want := `ALTER TABLE "s"."t" RENAME CONSTRAINT "f k" TO "f k_manydb_old"
ALTER INDEX "s"."i" RENAME TO "i_manydb_old"
DROP INDEX "s"."gone"
ALTER TABLE "s"."t" ADD CONSTRAINT "f k" FOREIGN KEY ("a") REFERENCES "s"."p t" ("id")
CREATE UNIQUE INDEX "i" ON "s"."t" ("a")
ALTER TABLE "s"."t" DROP CONSTRAINT IF EXISTS "f k_manydb_old"
DROP INDEX IF EXISTS "s"."i_manydb_old"
ALTER TABLE "s"."t" RENAME TO "t2"`
	if got := strings.Join(texts(crdbReplace(in)), "\n"); got != want {
		t.Errorf("got\n%s", got)
	}
	if got := crdbReferenced(in); len(got) != 1 || got[0] != `"s"."p t"` {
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
