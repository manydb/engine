package tools

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"manydb/internal/db"
	_ "manydb/internal/db/cockroach"
)

// #732: a schema diff over several tables of CockroachDB can be sent, gives TO, and keeps the rows.
func TestIntegrationSchemaDiffCockroach(t *testing.T) {
	s, ctx := openURL(t, "MANYDB_TEST_URL_COCKROACH", "cockroachdb://manydb@127.0.0.1:56257/manydb?sslmode=disable"), context.Background()
	one := func(q string) string {
		t.Helper()
		r, err := s.Exec(ctx, q, 0)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return fmt.Sprint(r.Rows)
	}
	setup := func(t *testing.T, from, to string) (a, b []db.TableDef) {
		for name, ddl := range map[string]string{"qa_diff_from": from, "qa_diff_to": to} {
			runScript(t, s, "DROP SCHEMA IF EXISTS "+name+" CASCADE; CREATE SCHEMA "+name)
			t.Cleanup(func() { s.Exec(ctx, "DROP SCHEMA "+name+" CASCADE", 0) })
			if err := s.(db.SchemaSetter).SetSchema(ctx, name); err != nil {
				t.Fatal(err)
			}
			runScript(t, s, ddl)
		}
		if err := s.(db.SchemaSetter).SetSchema(ctx, "public"); err != nil {
			t.Fatal(err)
		}
		a, b = read(t, s, "qa_diff_from"), read(t, s, "qa_diff_to")
		Rebase(b, "qa_diff_from")
		return a, b
	}
	const rows = "; INSERT INTO a (id) VALUES (1), (2); INSERT INTO b (id) VALUES (1), (2)"
	for name, c := range map[string][2]string{
		"two columns":           {"CREATE TABLE a (id int PRIMARY KEY); CREATE TABLE b (id int PRIMARY KEY)" + rows, "CREATE TABLE a (id int PRIMARY KEY, x int); CREATE TABLE b (id int PRIMARY KEY, x int)"},
		"one new, one gone":     {"CREATE TABLE a (id int PRIMARY KEY); CREATE TABLE b (id int PRIMARY KEY); CREATE TABLE c (id int PRIMARY KEY)" + rows, "CREATE TABLE a (id int PRIMARY KEY, x int); CREATE TABLE b (id int PRIMARY KEY); CREATE TABLE d (id int PRIMARY KEY, a int REFERENCES a (id), b int REFERENCES b (id))"},
		"keys and indexes":      {"CREATE TABLE a (id int PRIMARY KEY, n int, UNIQUE INDEX u (n)); CREATE TABLE b (id int PRIMARY KEY, a int, CONSTRAINT k FOREIGN KEY (a) REFERENCES a (id), INDEX i (a))" + rows, "CREATE TABLE a (id int PRIMARY KEY, n int, UNIQUE INDEX u (n, id)); CREATE TABLE b (id int PRIMARY KEY, a int, CONSTRAINT k FOREIGN KEY (a) REFERENCES a (id) ON DELETE CASCADE, INDEX i (a, id))"},
		"types":                 {"CREATE TABLE a (id int PRIMARY KEY, n int); CREATE TABLE b (id int PRIMARY KEY, n int)" + rows, "CREATE TABLE a (id int PRIMARY KEY, n text); CREATE TABLE b (id int PRIMARY KEY, n text)"},
		"type under a key":      {"CREATE TABLE a (id int PRIMARY KEY, n int, UNIQUE INDEX u (n)); CREATE TABLE b (id int PRIMARY KEY, n int, CONSTRAINT k FOREIGN KEY (n) REFERENCES a (n))" + rows, "CREATE TABLE a (id int PRIMARY KEY, n text, UNIQUE INDEX u (n)); CREATE TABLE b (id int PRIMARY KEY, n text, CONSTRAINT k FOREIGN KEY (n) REFERENCES a (n))"},
		"a type with a key in":  {"CREATE TABLE a (id int PRIMARY KEY, n int); CREATE TABLE b (id int PRIMARY KEY, a int, CONSTRAINT k FOREIGN KEY (a) REFERENCES a (id))" + rows, "CREATE TABLE a (id int PRIMARY KEY, n text); CREATE TABLE b (id int PRIMARY KEY, a int, x int, CONSTRAINT k FOREIGN KEY (a) REFERENCES a (id))"},
		"a key to a new column": {"CREATE TABLE a (id int PRIMARY KEY); CREATE TABLE b (id int PRIMARY KEY)" + rows, "CREATE TABLE a (id int PRIMARY KEY, x int, UNIQUE INDEX u (x)); CREATE TABLE b (id int PRIMARY KEY, x int, CONSTRAINT k FOREIGN KEY (x) REFERENCES a (x))"},
	} {
		t.Run(name, func(t *testing.T) {
			from, to := setup(t, c[0], c[1])
			st, err := SchemaDiff(from, to, s.PlanTable, s.Caps().Dialect)
			if err != nil {
				t.Fatal(err)
			}
			var text []string
			for _, x := range st {
				text = append(text, x.Shown())
			}
			if err := s.Apply(ctx, st); err != nil {
				t.Fatalf("%v\n%s", err, strings.Join(text, ";\n"))
			}
			if left := diffText(t, s, read(t, s, "qa_diff_from"), to); left != "" {
				t.Errorf("still to do:\n%s\nafter\n%s", left, strings.Join(text, ";\n"))
			}
			for _, tbl := range []string{"a", "b"} {
				if n := one("SELECT count(*) FROM qa_diff_from." + tbl); n != "[[2]]" {
					t.Errorf("%s has %s rows", tbl, n)
				}
				if ddl := one("SHOW CREATE TABLE qa_diff_from." + tbl); !strings.Contains(ddl, "schema_locked = true") || strings.Contains(ddl, "NOT VALID") {
					t.Error(ddl)
				}
			}
		})
	}

	const dup = "; INSERT INTO a (id, n) VALUES (1, 7), (2, 7); INSERT INTO b (id, n) VALUES (1, 7), (2, 7)"
	const two = "CREATE TABLE a (id int PRIMARY KEY, n int); CREATE TABLE b (id int PRIMARY KEY, n int)"
	for name, c := range map[string]struct{ from, to, said string }{
		"the first": {two + dup, "CREATE TABLE a (id int PRIMARY KEY, n int, UNIQUE INDEX u (n)); CREATE TABLE b (id int PRIMARY KEY, n int, x int)", ""},
		"the second": {two + dup, "CREATE TABLE a (id int PRIMARY KEY, n int, x int); CREATE TABLE b (id int PRIMARY KEY, n int, UNIQUE INDEX u (n))",
			`is saved: the first 3 of the 6 statements, up to ALTER TABLE "qa_diff_from"."a" ADD COLUMN "x" bigint`},
	} {
		t.Run("refused/"+name, func(t *testing.T) {
			from, to := setup(t, c.from, c.to)
			before := one("SHOW CREATE TABLE qa_diff_from.a") + one("SHOW CREATE TABLE qa_diff_from.b")
			st, err := SchemaDiff(from, to, s.PlanTable, s.Caps().Dialect)
			if err != nil {
				t.Fatal(err)
			}
			if err = s.Apply(ctx, st); err == nil {
				t.Fatal("not refused")
			}
			t.Log(err)
			a, b := one("SHOW CREATE TABLE qa_diff_from.a"), one("SHOW CREATE TABLE qa_diff_from.b")
			if c.said == "" && a+b != before || c.said != "" && (!strings.Contains(a, "x INT8") || !strings.HasSuffix(before, b)) {
				t.Errorf("before\n%s\nafter\n%s%s", before, a, b)
			}
			if !strings.Contains(err.Error(), c.said) || c.said == "" && strings.Contains(err.Error(), "is saved") || !strings.Contains(a, "schema_locked = true") {
				t.Errorf("said %v\n%s", err, a)
			}
			if c.said != "" && !db.MayBePartial(s, st, err) {
				t.Error("said to have changed nothing")
			}
		})
	}
}
