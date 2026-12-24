package cockroach

import (
	"context"
	"strings"
	"testing"

	"manydb/internal/db"
)

func TestIntegrationDDLNamesSchemas(t *testing.T) {
	s, ctx, from, to := openTest(t), context.Background(), tempName(), tempName()
	home := s.CurrentDatabase()
	run := func(sql string) {
		t.Helper()
		if _, err := s.Exec(ctx, sql, 0); err != nil {
			t.Fatalf("%v\n%s", err, sql)
		}
	}
	use := func(database, schema string) {
		t.Helper()
		if err := s.UseDatabase(ctx, database); err != nil {
			t.Fatal(err)
		}
		if err := s.(db.SchemaSetter).SetSchema(ctx, schema); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		s.UseDatabase(ctx, home)
		s.Exec(ctx, "DROP DATABASE IF EXISTS "+from+" CASCADE", 0)
		s.Exec(ctx, "DROP DATABASE IF EXISTS "+to+" CASCADE", 0)
	})
	kinds := []struct {
		kind db.Kind
		name string
		sql  string
	}{
		{db.KindType, "mood", `CREATE TYPE mood AS ENUM ('good', 'bad')`},
		{db.KindFunction, "twice", `CREATE FUNCTION twice(a int) RETURNS int IMMUTABLE LANGUAGE sql AS 'SELECT a * 2'`},
		{db.KindFunction, "stamp", `CREATE FUNCTION stamp() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END'`},
		{db.KindSequence, "codes", `CREATE SEQUENCE codes START 5`}, // of nobody: not in the DDL of the table
		{db.KindTable, "customers", `CREATE TABLE customers (id int PRIMARY KEY DEFAULT nextval('codes'), m mood DEFAULT 'good'::mood, CONSTRAINT ck CHECK (twice(id) > 0))`},
		{db.KindTable, "orders", `CREATE TABLE orders (id int PRIMARY KEY, customer_id int REFERENCES customers(id), m mood, INDEX om (m) WHERE m = 'good'::mood)`},
		{db.KindView, "totals", `CREATE VIEW totals("who is", n) AS SELECT customer_id, count(*) FROM orders WHERE m = 'good'::mood GROUP BY 1`},
		{db.KindMatView, "kept", `CREATE MATERIALIZED VIEW kept AS SELECT n FROM totals`},
		{db.KindProcedure, "tidy", `CREATE PROCEDURE tidy(m mood) LANGUAGE sql AS 'SELECT id FROM orders'`},
	}
	run("CREATE DATABASE " + from)
	run("CREATE DATABASE " + to)
	use(from, "public")
	run("CREATE SCHEMA shop")
	for _, place := range [][2]string{{from, "shop"}, {from, "public"}, {to, "public"}} { // the same names in the schema that every path has
		use(place[0], place[1])
		for _, o := range kinds {
			for _, st := range db.Split("postgres", o.sql) {
				run(st.Text)
			}
		}
		run("CREATE TRIGGER stamped BEFORE UPDATE ON orders FOR EACH ROW EXECUTE FUNCTION stamp()")
	}
	read := func() (out []string) {
		t.Helper()
		for _, o := range kinds {
			ddl, err := s.DDL(ctx, db.ObjRef{Schema: "shop", Name: o.name, Kind: o.kind})
			if err != nil {
				t.Fatalf("%s: %v", o.name, err)
			}
			if strings.Contains(ddl, from) || strings.Contains(ddl, ":::@") {
				t.Errorf("%s belongs to its database:\n%s", o.name, ddl)
			}
			out = append(out, ddl)
		}
		trigs, err := s.Triggers(ctx, db.ObjRef{Schema: "shop", Name: "orders"})
		if err != nil || len(trigs) != 1 {
			t.Fatalf("%v %v", trigs, err)
		}
		return append(out, db.TriggerSQL("postgres", db.ObjRef{Schema: "shop", Name: "orders"}, trigs[0]))
	}
	same := func(what string, a, b []string) {
		t.Helper()
		for i := range a {
			if a[i] != b[i] {
				t.Errorf("%s:\n%s\n---\n%s", what, a[i], b[i])
			}
		}
	}
	use(from, "public")
	texts := read()
	use(from, "shop")
	same("the text depends on the schema shown", texts, read())

	use(to, "public")
	run("CREATE SCHEMA shop")
	for _, x := range texts {
		for _, st := range db.Split("postgres", x) {
			run(st.Text)
		}
	}
	same("made again it differs", texts, read())
	res := must(s.Exec(ctx, "SELECT count(*) FROM pg_constraint k JOIN pg_class c ON c.oid = k.conrelid JOIN pg_class r ON r.oid = k.confrelid WHERE k.contype = 'f' AND c.relnamespace <> r.relnamespace", 0))
	if res.Rows[0][0] != int64(0) {
		t.Errorf("%v foreign keys lead to another schema", res.Rows[0][0])
	}
}
