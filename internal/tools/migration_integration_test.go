package tools

import (
	"context"
	"fmt"
	"maps"
	"os"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/mariadb"
	_ "manydb/internal/db/mysql"
	_ "manydb/internal/db/postgres"
)

// The pair of schemas exercises what makes a down script hard: dropped and added columns and tables, keys between
// changed tables, a type change under a foreign key, a cycle, an index name that moves to another table, constraints
// that come back as indexes, and defaults that need a cast.
const pgOld = `
CREATE TYPE mood AS ENUM ('ok', 'sad');
CREATE TABLE same (id serial PRIMARY KEY, m mood DEFAULT 'ok'::mood, note text);
CREATE INDEX same_note ON same (lower(note)) WHERE m = 'ok'::mood;
CREATE TABLE a_customer (id int CONSTRAINT cust_key PRIMARY KEY, code varchar(20) NOT NULL CONSTRAINT cust_code_uniq UNIQUE, "Odd ""name" text, legacy int NOT NULL DEFAULT 7, score text DEFAULT 'none');
CREATE TABLE b_order (id bigserial PRIMARY KEY, customer_id int NOT NULL REFERENCES a_customer (id) ON DELETE CASCADE, customer_code varchar(20) REFERENCES a_customer (code), total numeric(12,4) DEFAULT 0, placed timestamp DEFAULT now());
CREATE INDEX order_placed ON b_order (placed);
CREATE TABLE old_x (id int PRIMARY KEY, y int);
CREATE TABLE old_y (id int PRIMARY KEY, x int REFERENCES old_x (id));
ALTER TABLE old_x ADD CONSTRAINT old_x_y FOREIGN KEY (y) REFERENCES old_y (id);
CREATE TABLE old_log (id int PRIMARY KEY, at timestamp, code varchar(20) REFERENCES a_customer (code));
CREATE INDEX log_at ON old_log (at);
CREATE TABLE carry (a int, b int, CONSTRAINT carry_nulls UNIQUE (a), CONSTRAINT carry_more UNIQUE (b) INCLUDE (a)); CREATE INDEX carry_ix ON carry (a) INCLUDE (b);
CREATE TABLE pair (id int PRIMARY KEY, a int, b int, CONSTRAINT pair_key UNIQUE (a), CONSTRAINT pair_was UNIQUE (b));
`
const pgNew = `
CREATE TYPE mood AS ENUM ('ok', 'sad');
CREATE TABLE same (id serial PRIMARY KEY, m mood DEFAULT 'ok'::mood, note text);
CREATE INDEX same_note ON same (lower(note)) WHERE m = 'ok'::mood;
CREATE TABLE a_customer (id bigint, region int NOT NULL, email text NOT NULL, "Odd ""name" text, score int DEFAULT 1, PRIMARY KEY (region, id), CONSTRAINT cust_id_uniq UNIQUE (id));
CREATE TABLE b_order (id bigserial PRIMARY KEY, customer_id bigint NOT NULL REFERENCES a_customer (id) ON DELETE CASCADE, total numeric(10,2), placed timestamp with time zone DEFAULT now(), note varchar(30) DEFAULT 'x');
CREATE TABLE new_x (id int PRIMARY KEY, y int, m mood);
CREATE TABLE new_y (id int PRIMARY KEY, x int REFERENCES new_x (id), region int, cust bigint, FOREIGN KEY (region, cust) REFERENCES a_customer (region, id));
ALTER TABLE new_x ADD CONSTRAINT new_x_y FOREIGN KEY (y) REFERENCES new_y (id);
CREATE TABLE new_log (id serial PRIMARY KEY, at timestamp);
CREATE INDEX log_at ON new_log (at);
CREATE TABLE carry (a int, b int, CONSTRAINT carry_nulls UNIQUE NULLS NOT DISTINCT (a), CONSTRAINT carry_more UNIQUE (b)); CREATE INDEX carry_ix ON carry (a);
CREATE TABLE pair (id int PRIMARY KEY, a int, b int, CONSTRAINT pair_key UNIQUE (a, b)); CREATE INDEX pair_was ON pair (b);
`
const myOld = "CREATE TABLE same (id int AUTO_INCREMENT PRIMARY KEY, note varchar(50) DEFAULT 'a.b', KEY n (note(10)));" +
	"CREATE TABLE a_customer (id int PRIMARY KEY, code varchar(20) NOT NULL, `odd ``name` text, legacy int NOT NULL DEFAULT 7, state enum('new','old','gone') DEFAULT 'new', UNIQUE KEY cust_code (code)) ;" +
	"CREATE TABLE b_order (id bigint unsigned AUTO_INCREMENT PRIMARY KEY, customer_id int NOT NULL, customer_code varchar(20), total decimal(12,4) DEFAULT 0, placed datetime(3) DEFAULT CURRENT_TIMESTAMP(3) COMMENT 'when; it was', KEY placed (placed), CONSTRAINT fk_cust FOREIGN KEY (customer_id) REFERENCES a_customer (id) ON DELETE CASCADE, CONSTRAINT fk_code FOREIGN KEY (customer_code) REFERENCES a_customer (code));" +
	"CREATE TABLE old_x (id int PRIMARY KEY, y int); CREATE TABLE old_y (id int PRIMARY KEY, x int, CONSTRAINT fk_y FOREIGN KEY (x) REFERENCES old_x (id)); ALTER TABLE old_x ADD CONSTRAINT fk_x FOREIGN KEY (y) REFERENCES old_y (id);" +
	"CREATE TABLE old_log (id int PRIMARY KEY, code varchar(20), CONSTRAINT fk_log FOREIGN KEY (code) REFERENCES a_customer (code));"
const myNew = "CREATE TABLE same (id int AUTO_INCREMENT PRIMARY KEY, note varchar(50) DEFAULT 'a.b', KEY n (note(10)));" +
	"CREATE TABLE a_customer (region int NOT NULL, id bigint NOT NULL, email varchar(99) NOT NULL, `odd ``name` text, state enum('new','old') DEFAULT 'old', PRIMARY KEY (region, id), UNIQUE KEY cust_id (id));" +
	"CREATE TABLE b_order (id bigint unsigned AUTO_INCREMENT PRIMARY KEY, note varchar(30) DEFAULT 'x', customer_id bigint NOT NULL, total decimal(10,2), placed datetime DEFAULT CURRENT_TIMESTAMP, CONSTRAINT fk_cust FOREIGN KEY (customer_id) REFERENCES a_customer (id) ON DELETE CASCADE);" +
	"CREATE TABLE new_x (id int PRIMARY KEY, y int); CREATE TABLE new_y (id int PRIMARY KEY, x int, region int, cust bigint, CONSTRAINT fk_y FOREIGN KEY (x) REFERENCES new_x (id), CONSTRAINT fk_ny FOREIGN KEY (region, cust) REFERENCES a_customer (region, id)); ALTER TABLE new_x ADD CONSTRAINT fk_x FOREIGN KEY (y) REFERENCES new_y (id);" +
	"CREATE TABLE new_log (id int PRIMARY KEY, code varchar(20), CONSTRAINT fk_log FOREIGN KEY (id) REFERENCES new_x (id));"

func openURL(t *testing.T, env, url string) db.Session {
	t.Helper()
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
	}
	if u := os.Getenv(env); u != "" {
		url = u
	}
	c, err := config.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	d, err := db.Lookup(c.Driver)
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.Open(context.Background(), c, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func runScript(t *testing.T, s db.Session, text string) {
	t.Helper()
	for _, st := range db.Split(s.Caps().Dialect, text) {
		if _, err := s.Exec(context.Background(), st.Text, 0); err != nil {
			t.Fatalf("%v\nstatement: %s\nscript:\n%s", err, st.Text, text)
		}
	}
}

func read(t *testing.T, s db.Session, schema string) []db.TableDef {
	t.Helper()
	d, err := ReadTables(context.Background(), s, schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func diffText(t *testing.T, s db.Session, from, to []db.TableDef) string {
	t.Helper()
	to = append([]db.TableDef(nil), to...)
	if len(from) > 0 {
		Rebase(to, from[0].Schema)
	}
	got, err := SchemaDiff(from, to, s.PlanTable, s.Caps().Dialect)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, st := range got {
		out = append(out, st.Text)
	}
	return strings.Join(out, "\n")
}

// roundTrip runs the saved up file and expects TO, then the saved down file and expects FROM, by the app's own diff.
func roundTrip(t *testing.T, s, other db.Session, from, to string) {
	before, goal := read(t, s, from), read(t, other, to)
	if diffText(t, s, before, goal) == "" {
		t.Fatal("the schemas do not differ")
	}
	target := append([]db.TableDef(nil), goal...)
	Rebase(target, from)
	m, err := PlanMigration(before, target, s.PlanTable, MigrationOptions{Dialect: s.Caps().Dialect, Drops: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("UP\n%s\nDOWN\n%s", m.Text(false), m.Text(true))
	for i := range 2 { // twice: what down leaves behind must still take the same up script
		runScript(t, s, m.Text(false))
		if d := diffText(t, s, read(t, s, from), goal); d != "" {
			t.Fatalf("run %d: up does not give TO, still to do:\n%s", i, d)
		}
		runScript(t, s, m.Text(true))
		if d := diffText(t, s, read(t, s, from), before); d != "" {
			t.Fatalf("run %d: down does not give FROM back, still to do:\n%s", i, d)
		}
		if d := diffText(t, s, before, read(t, s, from)); d != "" {
			t.Fatalf("run %d: down leaves something extra:\n%s", i, d)
		}
		before = read(t, s, from)
		if m, err = PlanMigration(before, target, s.PlanTable, MigrationOptions{Dialect: s.Caps().Dialect, Drops: true}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMigrationRoundTripPostgres(t *testing.T) {
	s := openURL(t, "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb")
	for schema, ddl := range map[string]string{"mig_from": pgOld, "Mig to": pgNew} {
		q := db.PG.Quote(schema)
		runScript(t, s, "DROP SCHEMA IF EXISTS "+q+" CASCADE; CREATE SCHEMA "+q)
		t.Cleanup(func() { s.Exec(context.Background(), "DROP SCHEMA "+q+" CASCADE", 0) })
		if err := s.(db.SchemaSetter).SetSchema(context.Background(), schema); err != nil {
			t.Fatal(err)
		}
		runScript(t, s, ddl)
	}
	for _, cur := range []string{"mig_from", "Mig to", "public"} { // the spelling of types and defaults follows the search_path
		if err := s.(db.SchemaSetter).SetSchema(context.Background(), cur); err != nil {
			t.Fatal(err)
		}
		t.Run(cur, func(t *testing.T) { roundTrip(t, s, s, "mig_from", "Mig to") })
	}
	to := read(t, s, "Mig to")
	Rebase(to, "mig_from")
	m, err := PlanMigration(read(t, s, "mig_from"), to, s.PlanTable, MigrationOptions{Dialect: "postgres", Drops: true})
	if err != nil {
		t.Fatal(err)
	}
	marks := map[string]string{} // of the keys that are replaced and keep their names
	for _, st := range m.Up {
		for _, k := range []string{"cust_key", "pair_key"} {
			if strings.Contains(st.Text, `"`+k+`"`) {
				for _, mk := range st.Marks {
					marks[k] += mk.Kind + ";"
				}
			}
		}
	}
	if want := map[string]string{"cust_key": MayFail + ";", "pair_key": MayFail + ";"}; !maps.Equal(marks, want) {
		t.Errorf("marks %v, want %v", marks, want)
	}
}

func TestMigrationRoundTripMySQL(t *testing.T) {
	for _, c := range [][3]string{{"mysql", "MANYDB_TEST_ROOT_URL_MYSQL", "mysql://root:root@127.0.0.1:53306/"}, {"mariadb", "MANYDB_TEST_ROOT_URL_MARIADB", "mariadb://root:root@127.0.0.1:53307/"}} {
		t.Run(c[0], func(t *testing.T) {
			if c[0] == "mariadb" && os.Getenv(c[1]) == "" {
				t.Skip("set " + c[1])
			}
			s := openURL(t, c[1], c[2])
			ctx := context.Background()
			for name, ddl := range map[string]string{"mig_from": myOld, "mig_to": myNew} {
				runScript(t, s, fmt.Sprintf("DROP DATABASE IF EXISTS %s; CREATE DATABASE %[1]s", name))
				t.Cleanup(func() { s.Exec(ctx, "DROP DATABASE "+name, 0) })
				if err := s.UseDatabase(ctx, name); err != nil {
					t.Fatal(err)
				}
				runScript(t, s, ddl)
			}
			if err := s.UseDatabase(ctx, "mig_from"); err != nil {
				t.Fatal(err)
			}
			other := openURL(t, c[1], c[2])
			if err := other.UseDatabase(ctx, "mig_to"); err != nil {
				t.Fatal(err)
			}
			roundTrip(t, s, other, "", "")
		})
	}
}
