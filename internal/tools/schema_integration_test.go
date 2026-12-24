package tools

import (
	"context"
	"errors"
	"fmt"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/duckdb"
)

func schemaOf(t *testing.T, s db.Session, name string) Schema {
	t.Helper()
	d, err := ReadSchema(context.Background(), s, name, nil)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// compared is the plan of a diff and what it leaves out.
func compared(t *testing.T, s db.Session, from, to Schema) (sts []db.Statement, left NotPlanned) {
	t.Helper()
	keep, drops, err := Compare(from, to, s.PlanTable, s.Caps().Dialect)
	if err != nil && !errors.As(err, &left) {
		t.Fatal(err)
	}
	return append(keep, drops...), left
}

// thereAndBack applies the up script, expects a diff without statements that names only what left says, applies the down script
// and expects the start. other is the session that has to.
func thereAndBack(t *testing.T, s, other db.Session, from, to string, stays ...string) *Migration {
	t.Helper()
	ctx := context.Background()
	before, goal := schemaOf(t, s, from), schemaOf(t, other, to)
	m, err := Migrate(before, goal, s.PlanTable, MigrationOptions{Dialect: s.Caps().Dialect, Drops: true})
	for i := 0; i < 5 && err == nil && strings.Contains(m.Left.Error(), "SQLSTATE 40001"); i++ { // CockroachDB while others change its schema, #885
		m, err = Migrate(before, goal, s.PlanTable, MigrationOptions{Dialect: s.Caps().Dialect, Drops: true})
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s\n%s", m.Text(false), m.Text(true))
	sts, _ := compared(t, s, before, goal)
	if a, b := fmt.Sprint(texts(sts)), fmt.Sprint(texts(statements(m.Up))); a != b {
		t.Errorf("the plan and the up script differ:\n%s\n%s", a, b)
	}
	if err := s.Apply(ctx, sts); err != nil {
		t.Fatalf("up: %v", err)
	}
	named := func(when string, left NotPlanned) {
		t.Helper()
		if len(left) != len(stays) {
			t.Errorf("%s: left out %q, want %q", when, left, stays)
			return
		}
		for i, l := range left {
			if !strings.Contains(l, stays[i]) {
				t.Errorf("%s: left out %q, want %q", when, l, stays[i])
			}
		}
	}
	sts, left := compared(t, s, schemaOf(t, s, from), goal)
	if len(sts) > 0 {
		t.Errorf("still to do:\n%s", strings.Join(texts(sts), "\n"))
	}
	named("after up", left)
	if err := s.Apply(ctx, statements(m.Down)); err != nil {
		t.Fatalf("down: %v", err)
	}
	sts, _ = compared(t, s, schemaOf(t, s, from), before)
	if len(sts) > 0 {
		t.Errorf("down leaves:\n%s", strings.Join(texts(sts), "\n"))
	}
	return m
}

func texts(sts []db.Statement) (out []string) {
	for _, s := range sts {
		out = append(out, s.Text)
	}
	return out
}

// #907: a new table lost its CHECKs, a different one was not mentioned, and an enum type that was missing made the whole plan fail.
func TestChecksAndEnumsPostgres(t *testing.T) {
	forms := []string{"", "CHECK (qty > 0)", "CHECK (qty > 0) NOT VALID", "CHECK (qty > 0) NO INHERIT", "CHECK (qty < id AND name <> 'it''s (')", "CHECK (up(name) = name)"}
	table := func(name, form string) string {
		out := "CREATE TABLE " + name + " (id int PRIMARY KEY, qty int, name text); "
		if form != "" {
			out += "ALTER TABLE " + name + " ADD CONSTRAINT " + name + "_c " + form + "; "
		}
		return out
	}
	const fn = "CREATE FUNCTION up(text) RETURNS text LANGUAGE sql IMMUTABLE AS 'SELECT upper($1)'; "
	from, to := fn, fn
	for i, a := range forms {
		for j, b := range forms {
			n := fmt.Sprintf("c_%d_%d", i, j)
			from += table(n, a) + "INSERT INTO " + n + " VALUES (9, 1, 'A'); "
			to += table(n, b)
		}
		to += table(fmt.Sprintf("new_%d", i), a)
		from += table(fmt.Sprintf("gone_%d", i), a)
	}
	from += `CREATE TABLE other_name (q int CONSTRAINT a CHECK (q > 0)); CREATE TABLE swapped (q int, CONSTRAINT a CHECK (q > 0), CONSTRAINT b CHECK (q > 1));
		CREATE TABLE taken (q int, CONSTRAINT a CHECK (q > 0));
		CREATE TABLE typed (id int, q varchar(9) CHECK (q <> ''), z int CHECK (z > 0), y int, CHECK (y > z)); INSERT INTO typed VALUES (1, 'x', 1, 2);
		CREATE TABLE p (id int, v int, CONSTRAINT both_c CHECK (v > 3)) PARTITION BY LIST (id); CREATE TABLE p1 PARTITION OF p (CONSTRAINT own CHECK (v > 1)) FOR VALUES IN (1);
		CREATE TABLE h (id int); CREATE TABLE h1 (z int, CONSTRAINT hc CHECK (id > 0)) INHERITS (h);
		CREATE TYPE mood AS ENUM ('ok', 'bad'); CREATE TYPE gone AS ENUM ('x'); CREATE TABLE uses (m mood DEFAULT 'ok', g gone, a mood[]); CREATE TYPE "Odd one" AS ENUM ('it''s');
		INSERT INTO uses VALUES ('bad', 'x', '{ok}');`
	to += `CREATE TABLE other_name (q int CONSTRAINT z CHECK (q > 0)); CREATE TABLE swapped (q int, CONSTRAINT b CHECK (q > 0), CONSTRAINT a CHECK (q > 1));
		CREATE TABLE taken (q int, CONSTRAINT b CHECK (q > 0), CONSTRAINT a CHECK (q < 9));
		CREATE TABLE typed (id int, q text CHECK (q <> ''), y int CHECK (y > 0));
		CREATE TABLE p (id int, v int, CONSTRAINT own CHECK (v > 1)) PARTITION BY LIST (id); CREATE TABLE p1 PARTITION OF p (CONSTRAINT own2 CHECK (v > 2)) FOR VALUES IN (1); CREATE TABLE p2 PARTITION OF p (CONSTRAINT own3 CHECK (v > 2)) FOR VALUES IN (2);
		CREATE TABLE h (id int, CONSTRAINT hc CHECK (id > 0)); CREATE TABLE h1 (z int) INHERITS (h); CREATE TABLE h2 (z int, CONSTRAINT h2c CHECK (z > 0)) INHERITS (h);
		CREATE TYPE mood AS ENUM ('first', 'ok', 'mid', 'bad', 'lost'); CREATE TYPE fresh AS ENUM ('n', 'O''k'); CREATE TYPE "Odd one" AS ENUM ('it''s');
		CREATE TABLE uses (m mood DEFAULT 'lost', a mood[] DEFAULT '{mid}', f fresh DEFAULT 'n', o "Odd one", CHECK (m <> 'first')); CREATE TABLE uses2 (m mood, f fresh DEFAULT 'O''k' CHECK (f <> 'n'));`
	s := pgPair(t, from, to)
	m := thereAndBack(t, s, s, "diff_from", "diff_to")
	if len(m.Left) > 0 || len(m.unread) != 4 { // a kind that could not be read is among them
		t.Error(m.Left, m.unread)
	}
	for _, st := range m.Up {
		if strings.Contains(st.Text, "other_name") {
			t.Errorf("a name alone is not a difference: %s", st.Text)
		}
	}
	values := fmt.Sprint(exec(t, s, "SELECT enum_range(NULL::diff_from.mood)::text").Rows[0][0])
	if values != "{first,ok,mid,bad,lost}" {
		t.Error(values)
	}
}

// What is compared and not planned is named, in the second diff too, and stops neither the rest nor a table that does not need it.
func TestRestIsNamedPostgres(t *testing.T) {
	const same = `CREATE FUNCTION f(int) RETURNS int LANGUAGE sql IMMUTABLE AS 'SELECT $1 + 1'; CREATE VIEW v AS SELECT f(1) AS x; CREATE DOMAIN dd AS int CHECK (VALUE > 0);
		CREATE FUNCTION tf() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN PERFORM f(1); RETURN NEW; END$$; CREATE TABLE same (id int, d dd DEFAULT f(3)); CREATE TRIGGER same_t BEFORE INSERT ON same FOR EACH ROW EXECUTE FUNCTION tf();
		CREATE SEQUENCE sq INCREMENT BY 3; ALTER TABLE same ENABLE ROW LEVEL SECURITY; CREATE POLICY pol ON same USING (d > f(1)); COMMENT ON TABLE same IS 'x'; CREATE TABLE num (id serial, i int GENERATED ALWAYS AS IDENTITY);`
	s := pgPair(t, same+`CREATE TABLE t (id int); CREATE VIEW w AS SELECT 1 AS a; CREATE TYPE r AS ENUM ('a', 'b', 'c'); CREATE TYPE ord AS ENUM ('a', 'b'); CREATE TYPE less AS ENUM ('a', 'b'); CREATE TYPE used AS ENUM ('a');
			CREATE SEQUENCE old_seq; CREATE FUNCTION g(used) RETURNS int LANGUAGE sql AS 'SELECT 1'; CREATE TABLE needs_r (r r);`,
		same+`CREATE TABLE t (id int, n int); CREATE VIEW w AS SELECT 2 AS a; CREATE TYPE r AS ENUM ('a', 'x', 'c'); CREATE TYPE ord AS ENUM ('b', 'a'); CREATE TYPE less AS ENUM ('a');
			CREATE TRIGGER trg AFTER INSERT ON t FOR EACH ROW EXECUTE FUNCTION tf(); ALTER TABLE t ENABLE ROW LEVEL SECURITY; CREATE RULE ru AS ON DELETE TO t DO INSTEAD NOTHING; CREATE STATISTICS st ON id, n FROM t;
			CREATE SEQUENCE free_seq; CREATE DOMAIN dom AS int; CREATE TYPE rng AS RANGE (subtype = int); CREATE TABLE needs_rng (x rng); CREATE FUNCTION h() RETURNS int LANGUAGE sql AS 'SELECT 1'; CREATE UNLOGGED TABLE un (id int);
			CREATE TABLE needs_r (r r DEFAULT 'x'); CREATE TABLE needs_seq (id int DEFAULT nextval('free_seq')); CREATE TABLE needs_dom (d dom); CREATE TABLE needs_h (d int DEFAULT h()); CREATE DOMAIN hd AS int CHECK (VALUE > h()); CREATE TABLE needs_hd (d hd); ALTER SEQUENCE num_id_seq INCREMENT BY 7;`)
	a, b := schemaOf(t, s, "diff_from"), schemaOf(t, s, "diff_to")
	sts, left := compared(t, s, a, b)
	all := strings.Join(left, "\n")
	t.Log(all)
	for _, want := range []string{"needs_r: it needs the value 'x' of the enum type r", "RENAME VALUE 'b' TO 'x'", "needs_h: it needs the function h",
		"enum type ord: the order", "enum type less: only here it has 'b'", "enum type used: it is only here, and not dropped because it is used by function", "views: different: w", "triggers: only in the other schema: trg on t", "rules: only in the other schema: ru on t",
		"functions and procedures: only in the other schema: h()", "only here: g(used)", "types and domains: only in the other schema: hd, rng", "needs_rng: it needs the type rng", "needs_hd: it needs the type hd", "sequences: only here: old_seq"} {
		if !strings.Contains(all, want) {
			t.Errorf("not named: %s", want)
		}
	}
	if strings.Contains(all, "same") || strings.Contains(all, "policies") {
		t.Error("named what is the same")
	}
	if err := s.Apply(context.Background(), sts); err != nil {
		t.Fatal(err)
	}
	again, left2 := compared(t, s, schemaOf(t, s, "diff_from"), b)
	if len(again) > 0 || !slices.Equal(slices.Sorted(slices.Values(left)), slices.Sorted(slices.Values(left2))) {
		t.Errorf("the second diff:\n%s\n%s", strings.Join(texts(again), "\n"), strings.Join(left2, "\n"))
	}
	if said := SameText(b, b); !strings.Contains(said, "Not compared: owners and grants") {
		t.Error(said)
	}
	if sts, left := compared(t, s, b, schemaOf(t, s, "diff_to")); len(sts)+len(left) > 0 {
		t.Error(texts(sts), left)
	}
}

func TestChecksMySQL(t *testing.T) {
	for _, e := range []struct{ name, env, url string }{{"mysql", "MANYDB_TEST_URL_MYSQL", "mysql://root:root@127.0.0.1:53306/manydb"}, {"mariadb", "MANYDB_TEST_URL_MARIADB", "mariadb://root:root@127.0.0.1:53307/manydb"}} {
		t.Run(e.name, func(t *testing.T) {
			ctx := context.Background()
			admin := openURL(t, e.env, e.url)
			open := func(name, ddl string) db.Session {
				runScript(t, admin, "DROP DATABASE IF EXISTS "+name+"; CREATE DATABASE "+name)
				t.Cleanup(func() { admin.Exec(ctx, "DROP DATABASE "+name, 0) })
				s := openURL(t, e.env, strings.Replace(e.url, "/manydb", "/"+name, 1))
				if err := s.UseDatabase(ctx, name); err != nil {
					t.Fatal(err)
				}
				runScript(t, s, ddl)
				return s
			}
			from := `CREATE TABLE t (id int PRIMARY KEY, q int, r int, s varchar(20), CONSTRAINT qa_a CHECK (q > 0), CONSTRAINT qa_b CHECK (r > q), CONSTRAINT qa_keep CHECK (s <> 'it''s ('), e enum('a','b'), f set('x','y'));
				INSERT INTO t VALUES (1, 1, 2, 'a', 'b', 'x'); CREATE TABLE renamed (id int, CONSTRAINT qa_moves CHECK (id > 0)); CREATE TABLE unnamed (id int, a int, CHECK (id > a)); CREATE VIEW v AS SELECT id FROM t;`
			to := `CREATE TABLE t (id int PRIMARY KEY, q bigint, s varchar(20), CONSTRAINT qa_a CHECK (q > 1 OR q = 1), CONSTRAINT qa_keep CHECK (s <> 'it''s ('), CONSTRAINT qa_new CHECK (s <> 'z' AND q < id + 9), e enum('a','b','c'), f set('x','y','z'));
				CREATE TABLE renamed2 (id int, CONSTRAINT qa_moves CHECK (id > 0)); CREATE TABLE unnamed (id int, a int, CONSTRAINT other_name CHECK (id > a)); CREATE TABLE n (id int, b int CHECK (b > 0), CHECK (id < b)); CREATE VIEW v AS SELECT id FROM t;`
			if e.name == "mysql" {
				to += "CREATE TABLE off (id int, CONSTRAINT qa_off CHECK (id > 0) NOT ENFORCED);"
			}
			a, b := open("qa_fix_differ_a", from), open("qa_fix_differ_b", to)
			name := func(s db.Session) string { return s.CurrentSchema() }
			m := thereAndBack(t, a, b, name(a), name(b))
			if len(m.Left) > 0 || strings.Contains(m.Text(false), "unnamed") {
				t.Error(m.Left)
			}
			runScript(t, b, "CREATE TRIGGER trg BEFORE INSERT ON unnamed FOR EACH ROW SET NEW.a = 1; ALTER TABLE unnamed COMMENT 'hi'; CREATE FUNCTION ff(x int) RETURNS int DETERMINISTIC RETURN x + 1")
			_, left := compared(t, a, schemaOf(t, a, name(a)), schemaOf(t, b, name(b)))
			if s := strings.Join(left, "\n"); !strings.Contains(s, "triggers: only in the other schema: trg on unnamed") || !strings.Contains(s, "routines: only in the other schema: ff") || len(left) != 2 {
				t.Error(s)
			}
		})
	}
}

func openFile(t *testing.T, driver, ddl string) db.Session {
	t.Helper()
	d, err := db.Lookup(driver)
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.Open(context.Background(), config.Connection{Name: "t", Driver: driver, Database: filepath.Join(t.TempDir(), "t.db")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	runScript(t, s, ddl)
	return s
}

func TestChecksSQLite(t *testing.T) {
	a := openFile(t, config.SQLite, `CREATE TABLE t (id INTEGER PRIMARY KEY, q INT CHECK (q > 0), r INT); INSERT INTO t VALUES (1, 2, 3); CREATE TABLE same (id INT, CHECK(id>0)); CREATE TABLE st (id INT); CREATE TABLE gone_col (id INT, x INT CHECK (x > 0)); CREATE INDEX t_r ON t (r)`)
	b := openFile(t, config.SQLite, `CREATE TABLE t (id INTEGER PRIMARY KEY, q INT CHECK (q > 1), r INT, CONSTRAINT rr CHECK (r > q)); CREATE TABLE same (id INT, CONSTRAINT x check ( id > 0 )); CREATE TABLE st (id INT) STRICT; CREATE TABLE gone_col (id INT, y INT CHECK (y > 0)); CREATE TABLE n (id INT CHECK (id > 0)); CREATE INDEX t_r ON t (r)`)
	m := thereAndBack(t, a, b, "", "")
	if len(m.Left) > 0 || strings.Contains(m.Text(false), "same") {
		t.Error(m.Left)
	}
	runScript(t, b, `CREATE VIEW v AS SELECT 1; CREATE TRIGGER trg AFTER INSERT ON same BEGIN SELECT 1; END`)
	if _, left := compared(t, a, schemaOf(t, a, ""), schemaOf(t, b, "")); fmt.Sprint(left) != "views: only in the other schema: v\ntriggers: only in the other schema: trg on same" && len(left) != 2 {
		t.Errorf("%q", left)
	}
}

func TestChecksDuckDB(t *testing.T) {
	if _, err := osexec.LookPath("duckdb"); err != nil {
		t.Skip("no duckdb tool")
	}
	s := openFile(t, config.DuckDB, `CREATE SCHEMA a; CREATE SCHEMA b; CREATE TABLE a.t (id INT, q INT CHECK (q > 0)); CREATE TABLE b.t (id INT, q INT CHECK (q > 1), z INT); CREATE TABLE b.n (id INT PRIMARY KEY, q INT, CHECK (q < id)); CREATE VIEW b.v AS SELECT 1 AS x;
		CREATE TABLE a.same (id INT CHECK (id > 0)); CREATE TABLE b.same (id INT CHECK (id > 0)); CREATE TABLE a.g (x INT, y INT); CREATE TABLE b.g (x INT, y INT); CREATE TABLE a.c (x VARCHAR); CREATE TABLE b.c (x VARCHAR COLLATE nocase)`)
	sts, left := compared(t, s, schemaOf(t, s, "a"), schemaOf(t, s, "b"))
	if len(left) != 2 || !strings.Contains(left[0], "t: its CHECK constraints are left as they are") || !strings.Contains(left[1], "views: only in the other schema: v") || len(sts) != 3 {
		t.Fatalf("%q %q", texts(sts), left)
	}
	if err := s.Apply(context.Background(), sts); err != nil {
		t.Fatal(err)
	}
	if again, left := compared(t, s, schemaOf(t, s, "a"), schemaOf(t, s, "b")); len(again) > 0 || len(left) != 2 {
		t.Errorf("%q %q", texts(again), left)
	}
	if _, err := s.Exec(context.Background(), "INSERT INTO a.n VALUES (1, 5)", 0); err == nil {
		t.Error("the new table takes a row that its CHECK forbids")
	}
}

// #971: comments of tables and columns, also of a table that is made again for another change.
func TestCommentsDuckDB(t *testing.T) {
	if _, err := osexec.LookPath("duckdb"); err != nil {
		t.Skip("no duckdb tool")
	}
	forms := []string{"", "COMMENT ON TABLE %[1]s IS 'it''s; -- one'; COMMENT ON COLUMN %[1]s.\"a \"\"b\" IS 'a'", "COMMENT ON TABLE %[1]s IS E'two\nlines'; COMMENT ON COLUMN %[1]s.id IS 'key'; COMMENT ON COLUMN %[1]s.v IS 'v'"}
	const table = `CREATE TABLE %[1]s (id INT PRIMARY KEY, "a ""b" INT, v %[2]s%[3]s); CREATE INDEX %[1]s_v ON %[1]s (v); `
	from, to := "", ""
	for i, a := range forms {
		for k, b := range forms {
			if k != (i+1)%3 { // each statement starts the duckdb tool
				continue
			}
			for _, typ := range []string{"INT", "BIGINT"} { // another type for an indexed column moves the rows
				n := fmt.Sprintf("t%d%d%s", i, k, typ)
				from += fmt.Sprintf(table+a+"; INSERT INTO %[1]s VALUES (1, 2, 3); ", n, "INT", "")
				to += fmt.Sprintf(table+b+"; ", n, typ, ", more INT")
				if k == 1 {
					to += "COMMENT ON COLUMN " + n + ".more IS 'more'; "
				}
			}
		}
		from += fmt.Sprintf(table+a+"; ", fmt.Sprint("gone", i), "INT", "")
		to += fmt.Sprintf(table+a+"; ", fmt.Sprint("new", i), "INT", "")
	}
	from += "CREATE TABLE p (id INT PRIMARY KEY); CREATE TABLE c (id INT REFERENCES p); COMMENT ON TABLE p IS 'p'; INSERT INTO p VALUES (1); INSERT INTO c VALUES (1)"
	to += "CREATE TABLE p (id INT PRIMARY KEY); CREATE TABLE c (id INT REFERENCES p); COMMENT ON COLUMN p.id IS 'p'; COMMENT ON TABLE c IS 'c'"
	a, b := openFile(t, config.DuckDB, from), openFile(t, config.DuckDB, to)
	const rows, notes = `SELECT * FROM t12BIGINT UNION ALL SELECT id, id, id FROM c`, `SELECT table_name, '' AS c, comment FROM duckdb_tables() WHERE comment IS NOT NULL UNION ALL SELECT table_name, column_name, comment FROM duckdb_columns() WHERE comment IS NOT NULL AND NOT internal ORDER BY 1, 2`
	was, notesWere := fmt.Sprint(exec(t, a, rows).Rows), fmt.Sprint(exec(t, a, notes).Rows)
	m := thereAndBack(t, a, b, "main", "main")
	if now, n := fmt.Sprint(exec(t, a, rows).Rows), fmt.Sprint(exec(t, a, notes).Rows); now != was || n != notesWere || len(m.Left) > 0 {
		t.Errorf("%s\n%s\nwant %s\n%s %q", now, n, was, notesWere, m.Left)
	}
	if err := a.Apply(context.Background(), statements(m.Up)); err != nil {
		t.Fatal(err)
	}
	if got, want := fmt.Sprint(exec(t, a, notes).Rows), fmt.Sprint(exec(t, b, notes).Rows); got != want {
		t.Errorf("comments are %s\nwant %s", got, want)
	}
}

// #970: a generated column was planned as one with a default, and a collation only named.
func TestGeneratedColumnsAndCollationsDuckDB(t *testing.T) {
	if _, err := osexec.LookPath("duckdb"); err != nil {
		t.Skip("no duckdb tool")
	}
	a := openFile(t, config.DuckDB, `CREATE TABLE coll (x VARCHAR, y VARCHAR COLLATE nocase, z VARCHAR COLLATE de); INSERT INTO coll VALUES ('a', 'b', 'c'); CREATE TABLE same (a INT, c INT AS (a + 1), s VARCHAR COLLATE nocase, up AS (upper(s)))`)
	b := openFile(t, config.DuckDB, `CREATE TABLE coll (x VARCHAR COLLATE nocase, y VARCHAR, z VARCHAR COLLATE de.noaccent, w VARCHAR COLLATE fr); CREATE TABLE same (a INT, c INT AS (a + 1), s VARCHAR COLLATE NOCASE, up AS (upper(s)));
		CREATE TABLE fresh (a INT, c INT AS (a + 1), s VARCHAR COLLATE nocase, up AS (upper(s)), d INT AS (c * 2)); CREATE INDEX fresh_c ON fresh (c)`)
	if m := thereAndBack(t, a, b, "main", "main"); len(m.Left) > 0 || strings.Contains(m.Text(false), "same") {
		t.Error(m.Left)
	}

	// what has no statement is named, both ways, and the rest of the table is planned
	a = openFile(t, config.DuckDB, `CREATE TABLE t (id INT, a INT, stops INT AS (a), starts INT, other INT AS (a + 1), only_here INT AS (a), z INT)`)
	b = openFile(t, config.DuckDB, `CREATE TABLE t (id INT, a BIGINT, stops INT, starts INT AS (a), other INT AS (a + 2), z INT, fresh INT AS (id), more VARCHAR COLLATE nocase); CREATE INDEX fi ON t (fresh)`)
	before, goal := schemaOf(t, a, "main"), schemaOf(t, b, "main")
	want := []string{`"a" stays INTEGER`, `"stops" stays`, `"starts" stays`, `"other" keeps`, `"fresh" is not added, nor is its index ("fi")`}
	check := func(left NotPlanned, want ...string) {
		t.Helper()
		if len(left) != len(want) {
			t.Fatalf("%q", left)
		}
		for i, w := range want {
			if !strings.Contains(left[i], w) {
				t.Errorf("%q, want %q", left[i], w)
			}
		}
	}
	sts, left := compared(t, a, before, goal)
	check(left, want...)
	if got := texts(sts); !slices.Equal(got, []string{`ALTER TABLE "main"."t" DROP COLUMN "only_here"`, `ALTER TABLE "main"."t" ADD COLUMN "more" VARCHAR COLLATE nocase`}) {
		t.Errorf("%q", got)
	}
	m, err := Migrate(before, goal, a.PlanTable, MigrationOptions{Dialect: "duckdb", Drops: true})
	if err != nil {
		t.Fatal(err)
	}
	check(m.Left, append(want, `the down script: column "only_here" is not added`)...)
	if up, down := texts(statements(m.Up)), texts(statements(m.Down)); len(up) != 1 || !slices.Equal(down, []string{`ALTER TABLE "main"."t" DROP COLUMN "more"`}) {
		t.Errorf("%q %q", up, down)
	}
	if err := a.Apply(context.Background(), sts); err != nil {
		t.Fatal(err)
	}
	again, left := compared(t, a, schemaOf(t, a, "main"), goal)
	if check(left, want...); len(again) > 0 {
		t.Errorf("%q", texts(again))
	}
}

// CockroachDB: the same, with its own order of things for a table that is there.
func TestChecksAndEnumsCockroach(t *testing.T) {
	s, ctx := openURL(t, "MANYDB_TEST_URL_COCKROACH", "cockroachdb://manydb@127.0.0.1:56257/manydb?sslmode=disable"), context.Background()
	for schema, ddl := range map[string]string{
		"qa_differ_from": `CREATE TYPE mood AS ENUM ('ok', 'bad'); CREATE TABLE t (id int PRIMARY KEY, q int, r int, CONSTRAINT a CHECK (q > 0), CONSTRAINT keep CHECK (id > 0)); INSERT INTO t VALUES (1, 2, 3);
			CREATE TABLE ty (id int PRIMARY KEY, q int CHECK (q > 0), z string, CONSTRAINT zz CHECK (length(z) > 0)); INSERT INTO ty VALUES (1, 2, 'x'); CREATE TABLE u (id int PRIMARY KEY, m mood)`,
		"qa_differ_to": `CREATE TYPE mood AS ENUM ('ok', 'bad', 'lost'); CREATE TYPE fresh AS ENUM ('n'); CREATE TABLE t (id int PRIMARY KEY, q int, CONSTRAINT a CHECK (q > 1), CONSTRAINT keep CHECK (id > 0), n int, CONSTRAINT nn CHECK (n > q));
			CREATE TABLE ty (id int PRIMARY KEY, q string CHECK (q <> ''), z string); CREATE TABLE u (id int PRIMARY KEY, m mood DEFAULT 'lost'); CREATE TABLE n (id int PRIMARY KEY, f fresh DEFAULT 'n', q int CHECK (q > 0), m mood DEFAULT 'lost')`} {
		runScript(t, s, "DROP SCHEMA IF EXISTS "+schema+" CASCADE; CREATE SCHEMA "+schema)
		t.Cleanup(func() { s.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE", 0) })
		if err := s.(db.SchemaSetter).SetSchema(ctx, schema); err != nil {
			t.Fatal(err)
		}
		runScript(t, s, ddl)
	}
	if m := thereAndBack(t, s, s, "qa_differ_from", "qa_differ_to"); len(m.Left) > 0 {
		t.Error(m.Left)
	}
}
