package postgres

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

// namedKinds is a schema with one object of every kind that DDL writes, each naming others of the schema. In the order
// they can be made.
var namedKinds = []struct {
	kind db.Kind
	name string
	sql  string
}{
	{db.KindType, "mood", `CREATE TYPE mood AS ENUM ('good', 'bad')`},
	{db.KindFunction, "twice", `CREATE FUNCTION twice(int) RETURNS int IMMUTABLE LANGUAGE sql AS 'SELECT $1 * 2'`},
	{db.KindFunction, "is_good", `CREATE FUNCTION is_good(m mood DEFAULT 'good'::mood) RETURNS boolean IMMUTABLE LANGUAGE sql AS 'SELECT $1::text = ''good'''`},
	{db.KindFunction, "stamp", `CREATE FUNCTION stamp() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END'`},
	{db.KindType, "feeling", `CREATE DOMAIN feeling AS mood DEFAULT 'good'::mood CHECK (is_good(VALUE))`},
	{db.KindType, "place", `CREATE TYPE place AS (town text, m mood)`},
	{db.KindSequence, "codes", `CREATE SEQUENCE codes START 5`},
	{db.KindTable, "customers", `CREATE TABLE customers (id serial PRIMARY KEY, m mood DEFAULT 'good'::mood, f feeling, at place, code int DEFAULT nextval('codes'), CHECK (twice(code) > 0))`},
	{db.KindTable, "orders", `CREATE TABLE orders (id serial PRIMARY KEY, customer_id int REFERENCES customers(id), m mood, d int GENERATED ALWAYS AS (twice(customer_id)) STORED);
		CREATE INDEX orders_twice ON orders (twice(customer_id)) WHERE m = 'good'::mood; COMMENT ON TABLE orders IS 'all orders'; COMMENT ON COLUMN orders.m IS 'a mood'`},
	{db.KindTable, "parent", `CREATE TABLE parent (a int)`},
	{db.KindTable, "child", `CREATE TABLE child (b mood) INHERITS (parent)`},
	{db.KindTable, "parts", `CREATE TABLE parts (a int, m mood) PARTITION BY LIST (m)`},
	{db.KindTable, "parts_good", `CREATE TABLE parts_good PARTITION OF parts FOR VALUES IN ('good')`},
	{db.KindView, "totals", `CREATE VIEW totals AS SELECT customer_id, twice(count(*)::int) AS n FROM orders WHERE m = 'good'::mood GROUP BY 1`},
	{db.KindMatView, "kept", `CREATE MATERIALIZED VIEW kept AS SELECT n FROM totals; CREATE INDEX kept_n ON kept (twice(n))`},
	{db.KindProcedure, "tidy", `CREATE PROCEDURE tidy(m mood) LANGUAGE sql AS 'SELECT 1'`},
}

// catalogOf lists what a schema holds and what each object depends on, read from the catalog and not from DDL.
func catalogOf(t *testing.T, s db.Session, schema string) []string {
	t.Helper()
	res := must(s.Exec(context.Background(), strings.ReplaceAll(`WITH me AS (SELECT oid FROM pg_namespace WHERE nspname = 'SCHEMA'), addr AS (
		SELECT 'pg_class'::regclass::oid AS c, oid AS o FROM pg_class WHERE relnamespace = (SELECT oid FROM me)
		UNION ALL SELECT 'pg_proc'::regclass, oid FROM pg_proc WHERE pronamespace = (SELECT oid FROM me)
		UNION ALL SELECT 'pg_type'::regclass, oid FROM pg_type WHERE typnamespace = (SELECT oid FROM me)
		UNION ALL SELECT 'pg_constraint'::regclass, oid FROM pg_constraint WHERE connamespace = (SELECT oid FROM me)
		UNION ALL SELECT 'pg_attrdef'::regclass, d.oid FROM pg_attrdef d JOIN pg_class k ON k.oid = d.adrelid WHERE k.relnamespace = (SELECT oid FROM me)
		UNION ALL SELECT 'pg_rewrite'::regclass, w.oid FROM pg_rewrite w JOIN pg_class k ON k.oid = w.ev_class WHERE k.relnamespace = (SELECT oid FROM me)
		UNION ALL SELECT 'pg_trigger'::regclass, g.oid FROM pg_trigger g JOIN pg_class k ON k.oid = g.tgrelid WHERE k.relnamespace = (SELECT oid FROM me) AND NOT g.tgisinternal)
		SELECT DISTINCT pg_describe_object(d.classid, d.objid, d.objsubid) || ' -> ' || pg_describe_object(d.refclassid, d.refobjid, d.refobjsubid) || ' ' || d.deptype::text
		FROM pg_depend d JOIN addr ON addr.c = d.classid AND addr.o = d.objid ORDER BY 1`, "SCHEMA", schema), 0))
	var out []string
	for _, r := range res.Rows {
		out = append(out, fmt.Sprint(r[0]))
	}
	if len(out) < 40 {
		t.Fatalf("only %d dependencies in %s", len(out), schema)
	}
	return out
}

func TestIntegrationDDLNamesSchemas(t *testing.T) {
	s, ctx, name := openTest(t), context.Background(), tempName()
	run := func(sql string) {
		t.Helper()
		for _, st := range db.Split("postgres", sql) {
			if _, err := s.Exec(ctx, st.Text, 0); err != nil {
				t.Fatalf("%v\n%s", err, st.Text)
			}
		}
	}
	build := func(schema string) {
		run("CREATE SCHEMA IF NOT EXISTS " + schema)
		if err := s.(db.SchemaSetter).SetSchema(ctx, schema); err != nil {
			t.Fatal(err)
		}
		for _, o := range namedKinds {
			run(o.sql)
		}
		run("CREATE TRIGGER stamped BEFORE UPDATE ON orders FOR EACH ROW WHEN (is_good(NEW.m)) EXECUTE FUNCTION stamp()")
	}
	run("CREATE DATABASE " + name)
	home := s.CurrentDatabase()
	t.Cleanup(func() {
		if err := s.UseDatabase(ctx, home); err == nil {
			s.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)", 0)
		}
	})
	if err := s.UseDatabase(ctx, name); err != nil {
		t.Fatal(err)
	}
	build("shop")
	build("public") // the same names in the schema that every path has
	want, others := catalogOf(t, s, "shop"), catalogOf(t, s, "public")

	read := func() (out []string) {
		for _, o := range namedKinds {
			ddl, err := s.DDL(ctx, db.ObjRef{Schema: "shop", Name: o.name, Kind: o.kind})
			if err != nil {
				t.Fatalf("%s: %v", o.name, err)
			}
			out = append(out, ddl)
		}
		trigs, err := s.Triggers(ctx, db.ObjRef{Schema: "shop", Name: "orders"})
		if err != nil || len(trigs) != 1 {
			t.Fatalf("%v %v", trigs, err)
		}
		return append(out, db.TriggerSQL("postgres", db.ObjRef{Schema: "shop", Name: "orders"}, trigs[0]))
	}
	texts := read()
	if err := s.(db.SchemaSetter).SetSchema(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	for i, x := range read() {
		if x != texts[i] {
			t.Errorf("the text depends on the schema shown:\n%s\n---\n%s", texts[i], x)
		}
	}
	if res := must(s.Exec(ctx, "SHOW search_path", 0)); fmt.Sprint(res.Rows[0][0]) != "shop, public" {
		t.Errorf("reading left another path: %v", res.Rows[0][0])
	}
	if err := s.(db.SchemaSetter).SetSchema(ctx, "public"); err != nil {
		t.Fatal(err)
	}
	// under its own name and, with every "shop" replaced, under another: no name was left out
	for _, to := range []string{"shop", "store"} {
		run("DROP SCHEMA shop CASCADE")
		run("CREATE SCHEMA " + to)
		for _, x := range texts {
			run(strings.ReplaceAll(x, "shop", to))
		}
		got := catalogOf(t, s, to)
		for i := range got {
			got[i] = strings.ReplaceAll(got[i], to+".", "shop.")
			got[i] = strings.ReplaceAll(got[i], "schema "+to, "schema shop")
		}
		slices.Sort(got)
		slices.Sort(want)
		for _, x := range got {
			if !slices.Contains(want, x) {
				t.Errorf("%s: more: %s", to, x)
			}
		}
		for _, x := range want {
			if !slices.Contains(got, x) {
				t.Errorf("%s: missing: %s", to, x)
			}
		}
	}
	if now := catalogOf(t, s, "public"); !slices.Equal(now, others) {
		t.Error("public was changed")
	}
}
