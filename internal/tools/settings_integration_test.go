package tools

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

// ownPair is two schemas of this run's own, A and B in ddl.
func ownPair(t *testing.T, env, url, from, to string) (s db.Session, a, b string) {
	t.Helper()
	s = openURL(t, env, url)
	names := [2]string{}
	for i, ddl := range []string{from, to} {
		names[i] = fmt.Sprintf("qa8_settings_%d_%c", rand.IntN(1e9), 'a'+i)
		runScript(t, s, "CREATE SCHEMA "+names[i])
		t.Cleanup(func() { s.Exec(context.Background(), "DROP SCHEMA "+names[i]+" CASCADE", 0) })
		if err := s.(db.SchemaSetter).SetSchema(context.Background(), names[i]); err != nil {
			t.Fatal(err)
		}
		runScript(t, s, ddl)
	}
	if err := s.(db.SchemaSetter).SetSchema(context.Background(), names[0]); err != nil {
		t.Fatal(err)
	}
	return s, names[0], names[1]
}

// #971: what a table has besides its columns, keys and indexes is planned, both ways, and the rows stay.
func TestTableSettingsPostgres(t *testing.T) {
	const env, url = "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb"
	forms := map[string]string{
		"plain":     "",
		"unlogged":  "ALTER TABLE %[1]s SET UNLOGGED",
		"fill":      "ALTER TABLE %[1]s SET (fillfactor = 70, autovacuum_enabled = off, toast.autovacuum_enabled = off)",
		"fill2":     "ALTER TABLE %[1]s SET (fillfactor = 80)",
		"comment":   "COMMENT ON TABLE %[1]s IS 'it''s qa8 /* one */'",
		"comment2":  "COMMENT ON TABLE %[1]s IS E'two\nlines'",
		"replica":   "ALTER TABLE %[1]s REPLICA IDENTITY FULL",
		"nothing":   "ALTER TABLE %[1]s REPLICA IDENTITY NOTHING",
		"stats":     "ALTER TABLE %[1]s ALTER q SET STATISTICS 300, ALTER name SET (n_distinct = -0.5)",
		"extended":  "CREATE STATISTICS %[1]s_st (ndistinct, mcv) ON q, name FROM %[1]s; CREATE STATISTICS %[1]s_ex ON (lower(name)) FROM %[1]s",
		"extended2": "CREATE STATISTICS %[1]s_st ON q, name FROM %[1]s",
		"rules":     "ALTER TABLE %[1]s ENABLE ROW LEVEL SECURITY; CREATE POLICY own ON %[1]s USING (up(name) = current_user); CREATE POLICY \"No \"\"big\" ON %[1]s AS RESTRICTIVE FOR UPDATE TO manydb USING (q < 9) WITH CHECK (q < 8)",
		"rules2":    "ALTER TABLE %[1]s FORCE ROW LEVEL SECURITY; CREATE POLICY own ON %[1]s FOR SELECT USING (q > 0 AND EXISTS (SELECT 1 FROM last WHERE last.id = q)); CREATE POLICY ins ON %[1]s FOR INSERT WITH CHECK (q > 0)",
		"identity":  "ALTER TABLE %[1]s ALTER id SET INCREMENT BY 7 SET START WITH 5 SET CACHE 3 SET CYCLE SET MAXVALUE 5000; ALTER SEQUENCE %[1]s_n_seq INCREMENT BY 3 MINVALUE -10",
		"identity2": "ALTER TABLE %[1]s ALTER id SET INCREMENT BY 2; ALTER SEQUENCE %[1]s_n_seq START WITH 2 MAXVALUE 900",
	}
	const table = "CREATE TABLE %[1]s (id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, q int, name text, n serial); "
	const fn = "CREATE FUNCTION up(text) RETURNS text LANGUAGE sql IMMUTABLE AS 'SELECT upper($1)'; "
	from, to := fn+"CREATE TABLE last (id int); ", fn+"CREATE TABLE last (id int, more int); "
	for a, fa := range forms {
		for b, fb := range forms { // to and from nothing, and into another of its kind
			if a != "plain" && b != "plain" && strings.TrimSuffix(a, "2") != strings.TrimSuffix(b, "2") {
				continue
			}
			n := a + "_" + b
			from += fmt.Sprintf(table+fa+"; INSERT INTO %[1]s (q, name) VALUES (1, 'A'), (2, 'b'); ", n)
			to += fmt.Sprintf(table+fb+"; ", n)
		}
		from += fmt.Sprintf(table+fa+"; ", "gone_"+a)
		to += fmt.Sprintf(table+fa+"; ", "new_"+a)
	}
	// other changes of the same tables, and what the server does not take in every order
	from += `CREATE TABLE mix (id int PRIMARY KEY, q int, x int, name text); INSERT INTO mix VALUES (1, 2, 3, 'x'); ALTER TABLE mix ENABLE ROW LEVEL SECURITY; CREATE POLICY p ON mix USING (q > 1); CREATE POLICY same ON mix USING (id > 1); CREATE STATISTICS mix_x ON q, x FROM mix;
		CREATE TABLE a1 (id int PRIMARY KEY); CREATE TABLE a2 (id int PRIMARY KEY REFERENCES a1); CREATE TABLE a3 (id int PRIMARY KEY, a int REFERENCES a2); INSERT INTO a1 VALUES (1); INSERT INTO a2 VALUES (1); INSERT INTO a3 VALUES (1, 1);
		CREATE UNLOGGED TABLE b1 (id int PRIMARY KEY); CREATE UNLOGGED TABLE b2 (id int PRIMARY KEY REFERENCES b1); CREATE UNLOGGED TABLE b3 (id int PRIMARY KEY, a int REFERENCES b2); INSERT INTO b1 VALUES (1); INSERT INTO b2 VALUES (1);
		CREATE TABLE c1 (id int PRIMARY KEY); CREATE TABLE c2 (id int REFERENCES c1); CREATE TABLE c0 (id int REFERENCES c1); CREATE UNLOGGED TABLE d1 (id int PRIMARY KEY); CREATE TABLE d2 (id int);
		CREATE TABLE old_st (a int, b int); CREATE STATISTICS moved ON a, b FROM old_st; CREATE TABLE p (id int, v text) PARTITION BY LIST (id); CREATE TABLE p1 PARTITION OF p FOR VALUES IN (1); INSERT INTO p VALUES (1, 'x');
		CREATE TABLE kinds (id int GENERATED ALWAYS AS IDENTITY (INCREMENT BY 5), s serial, z int); INSERT INTO kinds (z) VALUES (1), (2); ALTER SEQUENCE kinds_s_seq INCREMENT BY 4;`
	to += `CREATE TABLE mix (id int PRIMARY KEY, q bigint, name varchar(9) DEFAULT 'k'); ALTER TABLE mix ENABLE ROW LEVEL SECURITY; CREATE POLICY p ON mix USING (q > 2); CREATE POLICY same ON mix USING (id > 1); CREATE STATISTICS mix_x ON q, name FROM mix; ALTER TABLE mix SET UNLOGGED;
		CREATE UNLOGGED TABLE a1 (id int PRIMARY KEY); CREATE UNLOGGED TABLE a2 (id int PRIMARY KEY REFERENCES a1); CREATE UNLOGGED TABLE a3 (id int PRIMARY KEY, a int REFERENCES a2, b int REFERENCES a1);
		CREATE TABLE b1 (id int PRIMARY KEY); CREATE TABLE b2 (id int PRIMARY KEY REFERENCES b1); CREATE TABLE b3 (id int PRIMARY KEY, a int REFERENCES b2); CREATE TABLE b4 (id int REFERENCES b1);
		CREATE UNLOGGED TABLE c1 (id int PRIMARY KEY); CREATE TABLE c2 (id int); CREATE UNLOGGED TABLE d1 (id int PRIMARY KEY); CREATE UNLOGGED TABLE d2 (id int REFERENCES d1); CREATE UNLOGGED TABLE d3 (id int REFERENCES d1);
		CREATE TABLE new_st (a int, b int); CREATE STATISTICS moved ON a, b FROM new_st; CREATE TABLE p (id int, v text) PARTITION BY LIST (id); COMMENT ON TABLE p IS 'all'; CREATE UNLOGGED TABLE p1 PARTITION OF p FOR VALUES IN (1) WITH (fillfactor = 60); CREATE UNLOGGED TABLE p2 PARTITION OF p FOR VALUES IN (2) WITH (fillfactor = 50); COMMENT ON TABLE p2 IS 'two'; ALTER TABLE p2 ALTER v SET STATISTICS 9;
		CREATE TABLE kinds (id serial, s int GENERATED BY DEFAULT AS IDENTITY (INCREMENT BY 6), z int, fresh int GENERATED ALWAYS AS IDENTITY (START WITH 50 INCREMENT BY 10)); ALTER SEQUENCE kinds_id_seq INCREMENT BY 8;`
	s, a, b := ownPair(t, env, url, from, to)
	rows := func() string {
		res := exec(t, s, "SELECT * FROM mix_rows()")
		return fmt.Sprint(res.Rows)
	}
	runScript(t, s, `CREATE FUNCTION mix_rows() RETURNS text LANGUAGE plpgsql AS $$DECLARE r text; o text := ''; n text; BEGIN
		FOR n IN SELECT c.oid::regclass::text FROM pg_class c WHERE c.relkind = 'r' AND c.relnamespace = current_schema()::regnamespace AND c.relname NOT LIKE 'gone%' AND c.relname NOT IN ('mix', 'kinds', 'last') AND c.relname NOT LIKE 'new%' AND c.relname NOT LIKE 'a3' ORDER BY 1 LOOP
			EXECUTE 'SELECT string_agg(x::text, '','' ORDER BY x::text) FROM ' || n || ' x' INTO r; IF r IS NOT NULL THEN o := o || n || r; END IF; END LOOP; RETURN o; END$$`)
	was := rows()
	goal := schemaOf(t, s, b)
	// the function is only here, and named
	m := thereAndBack(t, s, s, a, b, "mix_rows")
	if now := rows(); now != was || !strings.Contains(was, "unlogged_plain(1,1,A,1)") {
		t.Errorf("the rows were\n%s\nand are\n%s", was, now)
	}
	if err := s.Apply(context.Background(), statements(m.Up)); err != nil {
		t.Fatal(err)
	}
	if now := rows(); now != was {
		t.Errorf("after up the rows are\n%s", now)
	}
	have := schemaOf(t, s, a)
	Rebase(goal.Tables, a)
	for i, x := range have.Tables {
		if g := goal.Tables[i]; g.Name != x.Name || fmt.Sprint(g.Settings.Is) != fmt.Sprint(x.Settings.Is) {
			t.Errorf("%s has %v, want %s %v", x.Name, x.Settings.Is, g.Name, g.Settings.Is)
		}
	}
	// the numbers go on, with the new step
	if got := fmt.Sprint(exec(t, s, "INSERT INTO plain_identity (q) VALUES (3) RETURNING id, n").Rows, exec(t, s, "INSERT INTO new_identity (q) VALUES (3) RETURNING id, n").Rows); got != "[[3 3]] [[5 1]]" && got != "[[9 5]] [[5 1]]" {
		t.Errorf("the numbers are %s", got)
	}
}

// What stays as it is has a reason, stops nothing else, and is the same in the second diff.
func TestTableSettingsNamedPostgres(t *testing.T) {
	const env, url = "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb"
	s, a, b := ownPair(t, env, url, `CREATE TABLE r (id int PRIMARY KEY); CREATE TABLE p (id int) PARTITION BY LIST (id); CREATE TABLE f (id int); CREATE TABLE q (id int PRIMARY KEY) PARTITION BY LIST (id); CREATE TABLE q1 PARTITION OF q FOR VALUES IN (1);
		CREATE DOMAIN held AS int; CREATE TABLE holds (h held[]); CREATE DOMAIN based AS int; CREATE TYPE span AS RANGE (SUBTYPE = int); CREATE TYPE pair AS (a int)`,
		`CREATE TABLE r (id int PRIMARY KEY); ALTER TABLE r SET (fillfactor = 50);
		CREATE UNLOGGED TABLE p (id int) PARTITION BY LIST (id); CREATE TABLE f (id int); ALTER TABLE f ENABLE ROW LEVEL SECURITY; CREATE FUNCTION may(int) RETURNS bool LANGUAGE sql AS 'SELECT true'; CREATE POLICY pp ON f USING (may(id));
		CREATE TABLE q (id int PRIMARY KEY) PARTITION BY LIST (id); CREATE TABLE q1 PARTITION OF q FOR VALUES IN (1); ALTER TABLE q1 REPLICA IDENTITY USING INDEX q1_pkey; COMMENT ON TABLE q1 IS 'n';
		CREATE DOMAIN held AS int CHECK (VALUE > 0); CREATE TABLE holds (h held[]); CREATE DOMAIN based AS bigint; CREATE TYPE span AS RANGE (SUBTYPE = bigint); CREATE TYPE pair AS (a int, b int);
		CREATE FUNCTION far(int, int) RETURNS float8 LANGUAGE sql IMMUTABLE AS 'SELECT 1.0::float8'; CREATE TYPE measured AS RANGE (SUBTYPE = int, SUBTYPE_DIFF = far)`)
	stays := []string{"p: it is logged here and unlogged in the other schema", "f: it needs the function may", "q1: its replica identity is not set here and USING INDEX of the primary key in the other schema", "functions and procedures: only in the other schema", "types and domains: only in the other schema: measured; different: based, held, pair, span"}
	sts, left := compared(t, s, schemaOf(t, s, a), schemaOf(t, s, b))
	all := strings.Join(left, "\n")
	t.Log(strings.Join(texts(sts), "\n"), "\n", all)
	for _, w := range stays {
		if !strings.Contains(all, w) {
			t.Errorf("not named: %s", w)
		}
	}
	if err := s.Apply(context.Background(), sts); err != nil {
		t.Fatal(err)
	}
	if again, l := compared(t, s, schemaOf(t, s, a), schemaOf(t, s, b)); len(again) > 0 || len(l) != len(left) || len(left) != len(stays) || len(sts) != 2 {
		t.Errorf("the second diff: %q\n%s", texts(again), l)
	}
}

// #971: a replica identity by an index, another access method, two unlogged tables that reference each other, and sequences, domains and
// ranges, all changed where they are.
func TestMoreSettingsPostgres(t *testing.T) {
	const env, url = "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb"
	ctx, name := context.Background(), fmt.Sprintf("qa8_settings_%d", rand.IntN(1e9))
	admin := openURL(t, env, url)
	exec(t, admin, "CREATE DATABASE "+name) // an access method belongs to its database
	t.Cleanup(func() { admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)", 0) })
	s := openURL(t, env, url)
	if err := s.UseDatabase(ctx, name); err != nil {
		t.Fatal(err)
	}
	forms := []string{"", "ALTER TABLE %[1]s REPLICA IDENTITY USING INDEX %[1]s_pkey", "ALTER TABLE %[1]s REPLICA IDENTITY USING INDEX \"%[1]s q\"", "ALTER TABLE %[1]s REPLICA IDENTITY FULL", "ALTER TABLE %[1]s SET ACCESS METHOD heap2", "ALTER TABLE %[1]s SET ACCESS METHOD heap2, SET (fillfactor = 60); ALTER TABLE %[1]s SET UNLOGGED"}
	const table = `CREATE TABLE %[1]s (id int PRIMARY KEY, q int NOT NULL, name text); CREATE UNIQUE INDEX "%[1]s q" ON %[1]s (q); `
	from, to := "CREATE ACCESS METHOD heap2 TYPE TABLE HANDLER heap_tableam_handler; ", ""
	for i, a := range forms {
		for k, b := range forms {
			n := fmt.Sprintf("t%d%d", i, k)
			from += fmt.Sprintf(table+a+"; INSERT INTO %[1]s VALUES (1, 2, 'x'), (3, 4, 'y'); ", n)
			to += fmt.Sprintf(table+b+"; ", n)
		}
		from += fmt.Sprintf(table+a+"; ", fmt.Sprint("gone", i))
		to += fmt.Sprintf(table+a+"; ", fmt.Sprint("new", i))
	}
	from += `CREATE TABLE same (id int CONSTRAINT my_key PRIMARY KEY, q int NOT NULL); CREATE UNIQUE INDEX same_i ON same (q); ALTER TABLE same REPLICA IDENTITY USING INDEX same_i; INSERT INTO same VALUES (1, 2);
		CREATE TABLE keyed (id int CONSTRAINT my_key2 PRIMARY KEY, q int NOT NULL); ALTER TABLE keyed REPLICA IDENTITY USING INDEX my_key2; INSERT INTO keyed VALUES (1, 2);
		CREATE TABLE loose (id int PRIMARY KEY, q int NOT NULL CONSTRAINT loose_u UNIQUE); ALTER TABLE loose REPLICA IDENTITY USING INDEX loose_u; INSERT INTO loose VALUES (1, 2); CREATE TABLE late (id int NOT NULL, v text); INSERT INTO late VALUES (1, 'v');
		CREATE TABLE x (id int PRIMARY KEY, y int); CREATE TABLE y (id int PRIMARY KEY REFERENCES x); ALTER TABLE x ADD CONSTRAINT xy FOREIGN KEY (y) REFERENCES y; INSERT INTO x VALUES (1, NULL); INSERT INTO y VALUES (1); UPDATE x SET y = 1;
		CREATE UNLOGGED TABLE v (id int PRIMARY KEY, w int); CREATE UNLOGGED TABLE w (id int PRIMARY KEY REFERENCES v); ALTER TABLE v ADD CONSTRAINT vw FOREIGN KEY (w) REFERENCES w; INSERT INTO v VALUES (1, NULL); INSERT INTO w VALUES (1); UPDATE v SET w = 1;
		CREATE SEQUENCE "Free one" INCREMENT BY 2; CREATE SEQUENCE down INCREMENT BY -1 MINVALUE -50 MAXVALUE 9 START WITH 5; CREATE SEQUENCE typed AS int CYCLE; SELECT nextval('typed'), nextval('"Free one"'), nextval('down');
		CREATE DOMAIN "Amount" AS int DEFAULT 1 CONSTRAINT pos CHECK (VALUE > 0) CONSTRAINT stays CHECK (VALUE < 1000); CREATE DOMAIN plain AS text; CREATE TABLE uses (a "Amount", p plain); INSERT INTO uses VALUES (5, 'x'); CREATE DOMAIN kept AS int CONSTRAINT one CHECK (VALUE > 0); CREATE TABLE inside (k kept[])`
	to += `CREATE TABLE same (id int PRIMARY KEY, q int NOT NULL); CREATE UNIQUE INDEX same_i ON same (q) WITH (fillfactor = 70); ALTER TABLE same REPLICA IDENTITY USING INDEX same_i;
		CREATE TABLE keyed (id int, q int NOT NULL, CONSTRAINT other PRIMARY KEY (id, q)); ALTER TABLE keyed REPLICA IDENTITY USING INDEX other;
		CREATE TABLE loose (id int PRIMARY KEY, q int CONSTRAINT loose_u UNIQUE); ALTER TABLE loose REPLICA IDENTITY USING INDEX loose_pkey; CREATE TABLE late (id int PRIMARY KEY, v text); ALTER TABLE late REPLICA IDENTITY USING INDEX late_pkey;
		CREATE UNLOGGED TABLE x (id int PRIMARY KEY, y int); CREATE UNLOGGED TABLE y (id int PRIMARY KEY REFERENCES x); ALTER TABLE x ADD CONSTRAINT xy FOREIGN KEY (y) REFERENCES y;
		CREATE TABLE v (id int PRIMARY KEY, w int); CREATE TABLE w (id int PRIMARY KEY REFERENCES v); ALTER TABLE v ADD CONSTRAINT vw FOREIGN KEY (w) REFERENCES w;
		CREATE SEQUENCE "Free one" INCREMENT BY 3 MAXVALUE 900 CACHE 5 CYCLE; CREATE SEQUENCE down MINVALUE -7 START WITH 7; CREATE SEQUENCE typed AS bigint START WITH 4;
		CREATE SEQUENCE more; CREATE DOMAIN "Amount" AS int DEFAULT nextval('more') NOT NULL CONSTRAINT pos CHECK (VALUE > 1) CONSTRAINT other_name CHECK (VALUE < 1000); CREATE DOMAIN plain AS text DEFAULT 'it''s'; CREATE TABLE uses (a "Amount", p plain); CREATE DOMAIN kept AS int DEFAULT 3 CONSTRAINT two CHECK (VALUE > 0); CREATE TABLE inside (k kept[]);
		CREATE TYPE "Span" AS RANGE (SUBTYPE = float8, SUBTYPE_DIFF = float8mi); CREATE TYPE words AS RANGE (SUBTYPE = text, COLLATION = "C", SUBTYPE_OPCLASS = text_pattern_ops, MULTIRANGE_TYPE_NAME = many_words); CREATE TYPE amounts AS RANGE (SUBTYPE = "Amount");
		CREATE TABLE ranges (s "Span" DEFAULT '[1,2)', w words, m many_words, a amounts)`
	names := []string{"one", "two"}
	for i, ddl := range []string{from, to} {
		exec(t, s, "CREATE SCHEMA "+names[i])
		if err := s.(db.SchemaSetter).SetSchema(ctx, names[i]); err != nil {
			t.Fatal(err)
		}
		runScript(t, s, ddl)
	}
	if err := s.(db.SchemaSetter).SetSchema(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	rows := func() (out string) {
		for _, n := range []string{"t04", "t12", "t45", "t50", "same", "keyed", "loose", "late", "x", "y", "v", "w", "uses"} {
			out += fmt.Sprint(n, exec(t, s, "SELECT * FROM "+n+" ORDER BY 1").Rows)
		}
		return out
	}
	was := rows()
	m := thereAndBack(t, s, s, "one", "two")
	if now := rows(); now != was || !strings.Contains(was, "x[[1 1]]") {
		t.Errorf("the rows were %s and are %s", was, now)
	}
	if err := s.Apply(ctx, statements(m.Up)); err != nil {
		t.Fatal(err)
	}
	if now := rows(); now != was {
		t.Errorf("after up the rows are %s", now)
	}
	const state = `SELECT c.relname, c.relreplident, c.relpersistence, a.amname, (SELECT count(*) FROM pg_index i WHERE i.indrelid = c.oid AND i.indisreplident) FROM pg_class c JOIN pg_am a ON a.oid = c.relam WHERE c.relkind = 'r' AND c.relnamespace = '%s'::regnamespace ORDER BY 1`
	if a, b := fmt.Sprint(exec(t, s, fmt.Sprintf(state, "one")).Rows), fmt.Sprint(exec(t, s, fmt.Sprintf(state, "two")).Rows); a != b {
		t.Errorf("the tables are\n%s\nwant\n%s", a, b)
	}
	if got := fmt.Sprint(exec(t, s, `SELECT nextval('"Free one"'), nextval('typed')`).Rows); got != "[[4 2]]" { // the numbers go on
		t.Error(got)
	}
}

func TestTableSettingsCockroach(t *testing.T) {
	const env, url = "MANYDB_TEST_URL_COCKROACH", "cockroachdb://manydb@127.0.0.1:56257/manydb?sslmode=disable"
	const table = "CREATE TABLE %s (id int GENERATED ALWAYS AS IDENTITY%s PRIMARY KEY, q int, n int GENERATED BY DEFAULT AS IDENTITY%s); COMMENT ON TABLE %[1]s IS %[4]s; "
	forms := [][3]string{{"", "", "NULL"}, {" (START 100 INCREMENT 7)", " (MINVALUE -5 MAXVALUE 900 START 3)", "'it''s'"}, {" (INCREMENT 2)", "", "'b'"}}
	from, to := "", ""
	for i, a := range forms {
		for k, b := range forms { // each table is a schema change of its own there, which takes a second or more
			if k != (i+1)%3 {
				continue
			}
			n := fmt.Sprintf("t%d%d", i, k)
			from += fmt.Sprintf(table, n, a[0], a[1], a[2]) + "INSERT INTO " + n + " (q) VALUES (1); "
			to += strings.Replace(fmt.Sprintf(table, n, b[0], b[1], b[2]), "q int", "q int, more int DEFAULT 4", 1)
		}
	}
	s, a, b := ownPair(t, env, url, from+"CREATE TABLE ttl (id int PRIMARY KEY); CREATE TABLE par (id int PRIMARY KEY) WITH (exclude_data_from_backup = true); INSERT INTO par VALUES (1); CREATE SEQUENCE twice INCREMENT 2; SELECT nextval('twice')", to+fmt.Sprintf(table, "fresh", " (START 100 INCREMENT 7)", " (MINVALUE -5)", "'n'")+"CREATE TABLE ttl (id int PRIMARY KEY) WITH (ttl_expire_after = '3 days'); ALTER TABLE ttl ENABLE ROW LEVEL SECURITY; CREATE POLICY p ON ttl USING (id > 1); COMMENT ON TABLE ttl IS 'x'; CREATE SEQUENCE free START 5 INCREMENT 3; CREATE TABLE par (id int PRIMARY KEY, more int DEFAULT 4) WITH (sql_stats_automatic_collection_enabled = false); CREATE TABLE npar (id int PRIMARY KEY) WITH (exclude_data_from_backup = true); CREATE SEQUENCE twice INCREMENT 5 MAXVALUE 70 START 2;")
	thereAndBack(t, s, s, a, b, "its policy", "its row security", "its storage parameter ttl ", "its storage parameter ttl_expire_after")
	runScript(t, s, "INSERT INTO t01 (q) VALUES (2)")
	if got := fmt.Sprint(exec(t, s, "SELECT * FROM t01 ORDER BY q").Rows); got != "[[1 1 1] [100 2 3]]" { // a new step moves a number that is before the START to it
		t.Errorf("the rows are %s", got)
	}
}

// #971: a new sequence without an owner, a domain and a composite type are made before the tables that need them, in the order they
// need each other, and dropped again after them.
func TestSequencesAndDomainsPostgres(t *testing.T) {
	const env, url = "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb"
	s, a, b := ownPair(t, env, url, `CREATE TYPE mood AS ENUM ('ok'); CREATE TABLE t (id int); INSERT INTO t VALUES (4); CREATE TABLE has (counter_seq int)`,
		`CREATE TYPE mood AS ENUM ('ok', 'new'); CREATE SEQUENCE "z Seq" INCREMENT BY 3 START WITH 30 CYCLE MAXVALUE 99; CREATE DOMAIN a_last AS int DEFAULT nextval('"z Seq"') CHECK (VALUE > 0) NOT NULL;
		CREATE DOMAIN name_c AS text COLLATE "C" DEFAULT 'it''s'; CREATE DOMAIN b_mood AS mood DEFAULT 'new'; CREATE TYPE comp AS (x a_last, y name_c, z text COLLATE "POSIX");
		CREATE TABLE t (id int, d a_last, m b_mood, c comp); CREATE TABLE n (id int DEFAULT nextval('"z Seq"'), c comp[]); CREATE TABLE has (counter_seq int)`)
	m := thereAndBack(t, s, s, a, b)
	if !strings.Contains(m.Text(false), "NOTE: a statement below uses the value") {
		t.Error("the new value has no note")
	}
	if got := fmt.Sprint(exec(t, s, "SELECT * FROM t").Rows); got != "[[4]]" {
		t.Error(got)
	}
}

// #1112: only a sequence that belongs to the column makes it serial. One that several tables draw from, or another table's, stays the
// one they call, and is made before them.
func TestSharedSequences(t *testing.T) {
	const script = `CREATE SEQUENCE free START %[1]s 5 INCREMENT %[2]s 3; CREATE SEQUENCE own; CREATE SEQUENCE "it's Q"; CREATE SEQUENCE ser_id_seq; CREATE SEQUENCE more;
		CREATE TABLE draws (id %[3]s PRIMARY KEY DEFAULT nextval('free'), v int); CREATE TABLE also (id %[3]s PRIMARY KEY DEFAULT nextval('free'), v int, w %[3]s DEFAULT nextval('free') * 2, x %[3]s DEFAULT nextval('"it''s Q"'));
		CREATE TABLE ser (id %[3]s PRIMARY KEY DEFAULT nextval('ser_id_seq'), v int); ALTER SEQUENCE ser_id_seq OWNED BY ser.id; CREATE TABLE ide (id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, v int);
		CREATE TABLE given (v int PRIMARY KEY, id %[3]s NOT NULL DEFAULT nextval('own'), n %[3]s DEFAULT nextval('free')); ALTER SEQUENCE own OWNED BY given.id;
		CREATE TABLE others (v int PRIMARY KEY, id %[3]s DEFAULT nextval('ser_id_seq'), a %[3]s DEFAULT nextval('own')); CREATE TABLE grows (v int PRIMARY KEY, id %[3]s DEFAULT nextval('free'), s %[3]s, m %[3]s NOT NULL DEFAULT nextval('more')); ALTER SEQUENCE more OWNED BY grows.m`
	for _, e := range [][]any{{"postgres", "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb", "WITH", "BY", "bigint"},
		{"cockroach", "MANYDB_TEST_URL_COCKROACH", "cockroachdb://manydb@127.0.0.1:56257/manydb?sslmode=disable", "", "", "int8"}} {
		t.Run(e[0].(string), func(t *testing.T) {
			s, a, b := ownPair(t, e[1].(string), e[2].(string), "CREATE TABLE grows (v int PRIMARY KEY, s int8); INSERT INTO grows VALUES (1, 10), (2, 20)", fmt.Sprintf(script, e[3:]...))
			extra := map[string]string{}
			for _, d := range schemaOf(t, s, b).Tables {
				for _, c := range d.Columns {
					if c.Extra != "" {
						extra[d.Name+"."+c.Name] = c.Extra
					}
				}
			}
			if got, want := fmt.Sprint(extra), "map[given.id:serial grows.m:serial ide.id:GENERATED ALWAYS AS IDENTITY ser.id:serial]"; got != want {
				t.Errorf("columns with numbers of their own: %s, want %s", got, want)
			}
			m := thereAndBack(t, s, s, a, b)
			if err := s.Apply(context.Background(), statements(m.Up)); err != nil {
				t.Fatal(err)
			}
			runScript(t, s, "INSERT INTO draws (v) VALUES (1), (2); INSERT INTO also (v) VALUES (1); INSERT INTO draws (v) VALUES (3); INSERT INTO ser (v) VALUES (1); INSERT INTO others (v) VALUES (1)")
			i := slices.IndexFunc(schemaOf(t, s, a).Tables, func(d db.TableDef) bool { return d.Name == "draws" })
			was := schemaOf(t, s, a).Tables[i]
			now := withOrig(was)
			now.Columns[1].Type = "text"
			sts, err := s.PlanTable(&was, &now) // CockroachDB makes the table again, which must not take the sequence over
			if err == nil {
				err = s.Apply(context.Background(), sts)
			}
			if err != nil {
				t.Fatal(err)
			}
			runScript(t, s, "INSERT INTO draws (v) VALUES ('4')")
			for name, want := range map[string]string{"draws": "." + `"free", which a default calls`, "others": `"given_id_seq", `, "ser": ""} {
				ddl, err := s.DDL(context.Background(), db.ObjRef{Schema: a, Name: name, Kind: db.KindTable})
				if first, _, _ := strings.Cut(ddl, "\n"); err != nil || strings.HasPrefix(first, "-- Not in this script: the sequence ") != (want != "") || !strings.Contains(first, want) {
					t.Errorf("create script of %s: %v\n%s", name, err, ddl)
				}
			}
			for q, want := range map[string]string{
				"SELECT count(DISTINCT id), count(*) FROM (SELECT id FROM draws UNION ALL SELECT id FROM also UNION ALL SELECT id FROM grows) x": "[[7 7]]",
				"SELECT (SELECT id FROM ser), (SELECT id FROM others)":                                                                           "[[1 2]]",
				"SELECT v, s, m FROM grows ORDER BY m":                                                                                           "[[1 10 1] [2 20 2]]",
				"SELECT count(*) FROM pg_depend WHERE objid = 'free'::regclass AND classid = 'pg_class'::regclass AND deptype = 'a'":             "[[0]]",
			} {
				if got := fmt.Sprint(exec(t, s, q).Rows); got != want {
					t.Errorf("%s: %s, want %s", q, got, want)
				}
			}
		})
	}
}

// #971: compressed pages, which each server has in its own way, with row formats that do not go with them. An option of the other server is
// named, and the new table is made without it.
func TestPageCompressionMySQL(t *testing.T) {
	const cols = " (id int PRIMARY KEY, v text)"
	forms := map[string][]string{"mysql": {"", " COMPRESSION='zlib'", " COMPRESSION='lz4' COMMENT='c'", " ROW_FORMAT=COMPRESSED"}, "mariadb": {"", " PAGE_COMPRESSED=1", " PAGE_COMPRESSED=1 PAGE_COMPRESSION_LEVEL=3 COMMENT='c'", " ROW_FORMAT=COMPRESSED"}}
	urls := map[string][2]string{"mysql": {"MANYDB_TEST_ROOT_URL_MYSQL", "mysql://root:root@127.0.0.1:53306/"}, "mariadb": {"MANYDB_TEST_ROOT_URL_MARIADB", "mariadb://root:root@127.0.0.1:53307/"}}
	open := func(t *testing.T, server, ddl string) db.Session {
		t.Helper()
		s, n := openURL(t, urls[server][0], urls[server][1]), fmt.Sprintf("qa8_settings_%d", rand.IntN(1e9))
		exec(t, s, "CREATE DATABASE "+n+" COLLATE utf8mb4_general_ci")
		t.Cleanup(func() { s.Exec(context.Background(), "DROP DATABASE "+n, 0) })
		if err := s.UseDatabase(context.Background(), n); err != nil {
			t.Fatal(err)
		}
		runScript(t, s, ddl)
		return s
	}
	for server, tails := range forms {
		t.Run(server, func(t *testing.T) {
			from, to, rows := "", "", "SELECT 0, ''"
			for i, a := range tails {
				for k, b := range tails {
					n := fmt.Sprintf("t%d%d", i, k)
					from += "CREATE TABLE " + n + cols + a + "; INSERT INTO " + n + " VALUES (1, repeat('x', 3000)); "
					to += "CREATE TABLE " + n + cols + b + "; "
					rows += " UNION ALL SELECT id, md5(v) FROM " + n
				}
				from += "CREATE TABLE " + fmt.Sprint("gone", i) + cols + a + "; "
				to += "CREATE TABLE " + fmt.Sprint("new", i) + cols + a + "; "
			}
			s, other := open(t, server, from), open(t, server, to)
			was := fmt.Sprint(exec(t, s, rows).Rows)
			m := thereAndBack(t, s, other, "", "")
			if err := s.Apply(context.Background(), statements(m.Up)); err != nil {
				t.Fatal(err)
			}
			if now := fmt.Sprint(exec(t, s, rows).Rows); now != was {
				t.Errorf("the rows were %s and are %s", was, now)
			}
			foreign := open(t, map[string]string{"mysql": "mariadb", "mariadb": "mysql"}[server], "CREATE TABLE f"+cols+forms[map[string]string{"mysql": "mariadb", "mariadb": "mysql"}[server]][1])
			if sts, left := compared(t, open(t, server, ""), schemaOf(t, open(t, server, ""), ""), schemaOf(t, foreign, "")); len(sts) != 1 || !strings.Contains(left.Error(), "the new table is made without it") {
				t.Errorf("%q %s", texts(sts), left)
			}
		})
	}
}

// #1139: a sequence that a column owns without being a serial one, or that other tables draw from too, is made before all tables and
// belongs to its column after them, on both servers.
func TestOwnedSequences(t *testing.T) {
	const script = `CREATE SEQUENCE own START %[1]s 5 INCREMENT %[2]s 3 MAXVALUE 900 CACHE 4; CREATE TABLE expr (v int PRIMARY KEY, id %[3]s DEFAULT nextval('own') * 10); ALTER SEQUENCE own OWNED BY expr.id;
		CREATE SEQUENCE "Te""xt's"; CREATE TABLE words (v int PRIMARY KEY, id text DEFAULT 'A' || nextval('"Te""xt''s"')::text); ALTER SEQUENCE "Te""xt's" OWNED BY words.id;
		CREATE SEQUENCE c1; CREATE SEQUENCE c2; CREATE TABLE a1 (v int PRIMARY KEY, id %[3]s NOT NULL DEFAULT nextval('c1'), x %[3]s DEFAULT nextval('c2')); CREATE TABLE b1 (v int PRIMARY KEY, id %[3]s NOT NULL DEFAULT nextval('c2'), x %[3]s DEFAULT nextval('c1')); ALTER SEQUENCE c1 OWNED BY a1.id; ALTER SEQUENCE c2 OWNED BY b1.id;
		CREATE SEQUENCE both1; CREATE TABLE z_owner (v int PRIMARY KEY, id %[3]s NOT NULL DEFAULT nextval('both1')); ALTER SEQUENCE both1 OWNED BY z_owner.id; CREATE TABLE a_user (v int PRIMARY KEY, id %[3]s DEFAULT nextval('both1'));
		CREATE SEQUENCE idle START %[1]s 7; CREATE TABLE odd (v int PRIMARY KEY, id %[3]s); ALTER SEQUENCE idle OWNED BY odd.id;
		CREATE SEQUENCE two1; CREATE SEQUENCE two2 START %[1]s 100; CREATE TABLE sum (v int PRIMARY KEY, id %[3]s DEFAULT nextval('two1') + nextval('two2')); ALTER SEQUENCE two1 OWNED BY sum.id; ALTER SEQUENCE two2 OWNED BY sum.v;
		CREATE TABLE abroad (v int PRIMARY KEY, id %[3]s DEFAULT nextval('%[4]s.far'));
		CREATE SEQUENCE num; CREATE TABLE wide (v int PRIMARY KEY, id numeric NOT NULL DEFAULT nextval('num')); ALTER SEQUENCE num OWNED BY wide.id;
		CREATE SEQUENCE g1; CREATE SEQUENCE g2; CREATE TABLE grows (v int PRIMARY KEY, id %[3]s DEFAULT nextval('g1'), n %[3]s DEFAULT nextval('g2') * 2); ALTER SEQUENCE g1 OWNED BY grows.id; ALTER SEQUENCE g2 OWNED BY grows.n; CREATE TABLE a_grow (v int PRIMARY KEY, x %[3]s DEFAULT nextval('g1'));
		CREATE SEQUENCE moves INCREMENT %[2]s 2; CREATE TABLE m1 (v int PRIMARY KEY, id %[3]s); CREATE TABLE m2 (v int PRIMARY KEY, id %[3]s DEFAULT nextval('moves') * 2); ALTER SEQUENCE moves OWNED BY m2.id;
		CREATE SEQUENCE gets; CREATE TABLE m3 (v int PRIMARY KEY, id %[3]s DEFAULT nextval('gets') * 2); ALTER SEQUENCE gets OWNED BY m3.id;
		CREATE SEQUENCE loses; CREATE TABLE m4 (v int PRIMARY KEY, id %[3]s DEFAULT nextval('loses') * 2)`
	const before = `CREATE TABLE grows (v int PRIMARY KEY, id %[3]s); INSERT INTO grows VALUES (1, 10), (2, 20);
		CREATE SEQUENCE moves; CREATE TABLE m1 (v int PRIMARY KEY, id %[3]s DEFAULT nextval('moves') * 2); ALTER SEQUENCE moves OWNED BY m1.id; CREATE TABLE m2 (v int PRIMARY KEY, id %[3]s);
		CREATE SEQUENCE gets; CREATE TABLE m3 (v int PRIMARY KEY, id %[3]s DEFAULT nextval('gets') * 2);
		CREATE SEQUENCE loses; CREATE TABLE m4 (v int PRIMARY KEY, id %[3]s DEFAULT nextval('loses') * 2); ALTER SEQUENCE loses OWNED BY m4.id;
		CREATE SEQUENCE o1; CREATE SEQUENCE o2; CREATE TABLE old1 (v int PRIMARY KEY, id %[3]s DEFAULT nextval('o1') * 2, x %[3]s DEFAULT nextval('o2')); CREATE TABLE old2 (v int PRIMARY KEY, id %[3]s DEFAULT nextval('o2'), x %[3]s DEFAULT nextval('o1')); ALTER SEQUENCE o1 OWNED BY old1.id; ALTER SEQUENCE o2 OWNED BY old2.id`
	for _, e := range [][]any{{"postgres", "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb", "WITH", "BY", "bigint"},
		{"cockroach", "MANYDB_TEST_URL_COCKROACH", "cockroachdb://manydb@127.0.0.1:56257/manydb?sslmode=disable", "", "", "int8"}} {
		t.Run(e[0].(string), func(t *testing.T) {
			ctx := context.Background()
			env, url := e[1].(string), e[2].(string)
			_, far, _ := ownPair(t, env, url, "CREATE SEQUENCE far; CREATE TABLE f (id int8 DEFAULT nextval('far') * 2); ALTER SEQUENCE far OWNED BY f.id", "")
			from, to := before, script
			if e[0] == "postgres" { // CockroachDB does not change an identity
				from += `; CREATE SEQUENCE i_own; CREATE TABLE ident (v int PRIMARY KEY, id %[3]s NOT NULL DEFAULT nextval('i_own') * 2); ALTER SEQUENCE i_own OWNED BY ident.id; CREATE TABLE ident2 (v int PRIMARY KEY, id %[3]s GENERATED ALWAYS AS IDENTITY)`
				to += `; CREATE TABLE ident (v int PRIMARY KEY, id %[3]s GENERATED ALWAYS AS IDENTITY); CREATE SEQUENCE ident2_id_seq; CREATE TABLE ident2 (v int PRIMARY KEY, id %[3]s NOT NULL DEFAULT nextval('ident2_id_seq')); ALTER SEQUENCE ident2_id_seq OWNED BY ident2.id`
			}
			args := append(slices.Clone(e[3:]), far)
			s, a, b := ownPair(t, env, url, strings.ReplaceAll(from, "%[3]s", e[5].(string)), fmt.Sprintf(to, args...))
			m := thereAndBack(t, s, s, a, b)
			if err := s.Apply(ctx, statements(m.Up)); err != nil {
				t.Fatal(err)
			}
			owners := func(schema string) string {
				return fmt.Sprint(exec(t, s, `SELECT c.relname::text, t.relname::text, a.attname::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace LEFT JOIN pg_depend d ON d.objid = c.oid AND d.classid = 'pg_class'::regclass AND d.deptype = 'a' AND d.refobjsubid > 0
					LEFT JOIN pg_class t ON t.oid = d.refobjid LEFT JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = d.refobjsubid WHERE c.relkind = 'S' AND n.nspname = '`+schema+`' AND t.relname IS DISTINCT FROM 'a1' AND t.relname IS DISTINCT FROM 'b1' AND t.relname IS DISTINCT FROM 'z_owner' AND t.relname IS DISTINCT FROM 'wide' AND coalesce(t.relname, '') NOT LIKE 'ident%' AND (t.relname IS DISTINCT FROM 'grows' OR a.attname <> 'id') ORDER BY 1`).Rows)
			}
			if got, want := owners(a), owners(b); got != want { // the others are those of serial columns, whose names are not compared
				t.Errorf("the owners are\n%s, want\n%s", got, want)
			}
			count := "SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind = 'S' AND n.nspname = '%s'"
			if got, want := fmt.Sprint(exec(t, s, fmt.Sprintf(count, a)).Rows), fmt.Sprint(exec(t, s, fmt.Sprintf(count, b)).Rows); got != want {
				t.Errorf("%s sequences, want %s", got, want)
			}
			for _, n := range []string{"expr", "words", "a1", "b1", "a1", "b1", "z_owner", "a_user", "z_owner", "odd", "sum", "abroad", "wide", "grows", "a_grow", "m1", "m2", "m3", "m4"} {
				runScript(t, s, fmt.Sprintf("INSERT INTO %s (v) SELECT coalesce(max(v), 0) + 1 FROM %[1]s", n))
			}
			for q, want := range map[string]string{
				"SELECT id FROM expr":  "[[50]]",
				"SELECT id FROM words": "[[A1]]",
				"SELECT count(DISTINCT id), count(*) FROM (SELECT id FROM a1 UNION ALL SELECT x FROM b1) x":           "[[4 4]]",
				"SELECT count(DISTINCT id), count(*) FROM (SELECT id FROM b1 UNION ALL SELECT x FROM a1) x":           "[[4 4]]",
				"SELECT count(DISTINCT id), count(*) FROM (SELECT id FROM z_owner UNION ALL SELECT id FROM a_user) x": "[[3 3]]",
				"SELECT id FROM sum": "[[101]]",
				"SELECT count(DISTINCT id), min(id), count(*) FROM (SELECT id FROM grows UNION ALL SELECT x FROM a_grow) x": "[[4 10 4]]",
			} {
				if got := fmt.Sprint(exec(t, s, q).Rows); got != want {
					t.Errorf("%s: %s, want %s", q, got, want)
				}
			}
			runScript(t, s, "DROP TABLE expr; DROP TABLE odd; DROP TABLE sum")
			if got := fmt.Sprint(exec(t, s, "SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = '"+a+"' AND c.relname IN ('own', 'idle', 'two1', 'two2')").Rows); got != "[[0]]" {
				t.Errorf("%s sequences outlive their tables", got)
			}
		})
	}
}

// What stands in the way of an owned sequence leaves out the tables that need it, by name, and the rest is applied.
func TestOwnedSequencesLeftOut(t *testing.T) {
	const env, url = "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb"
	const owned = "CREATE SEQUENCE %[1]s; CREATE TABLE %[2]s (id int DEFAULT nextval('%[1]s') * 2); ALTER SEQUENCE %[1]s OWNED BY %[2]s.id; "
	s, a, b := ownPair(t, env, url, "CREATE VIEW held AS SELECT 1 AS x; "+fmt.Sprintf(owned, "s_kept", "kept")+"CREATE TABLE uses (id int DEFAULT nextval('s_kept'))",
		fmt.Sprintf(owned, "held", "t1")+"CREATE TABLE t2 (id int DEFAULT nextval('held')); "+fmt.Sprintf(owned, "fine", "t3")+
			"CREATE TABLE i1 (id int GENERATED ALWAYS AS IDENTITY); CREATE TABLE i2 (id int GENERATED ALWAYS AS IDENTITY, x int DEFAULT nextval('i1_id_seq')); ALTER TABLE i1 ADD x int DEFAULT nextval('i2_id_seq'); CREATE TABLE kept (id int)")
	m, err := Migrate(schemaOf(t, s, a), schemaOf(t, s, b), s.PlanTable, MigrationOptions{Dialect: "postgres"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`t1: its column "id" owns the sequence "held", and here something else has that name`, `t2: the default of its column "id" needs the sequence "held", which is not planned`,
		`kept: its sequence "s_kept" would go, and table "uses", which stays as it is, takes numbers from it`, `of an identity column of table "i`} {
		if !strings.Contains(m.Left.Error(), want) {
			t.Errorf("%s\nis not in\n%s", want, m.Left)
		}
	}
	for _, sts := range [][]Step{m.Up, m.Down} {
		if err := s.Apply(context.Background(), statements(sts)); err != nil {
			t.Fatalf("%v\n%s", err, m.Text(false))
		}
	}
	if !strings.Contains(m.Text(false), `"fine" OWNED BY`) {
		t.Error("the rest is not planned")
	}
}

// What a table has for itself on MySQL and MariaDB; a new default collation changes the columns that follow it, and no other.
func TestTableSettingsMySQL(t *testing.T) {
	for _, e := range [][3]string{{"mysql", "MANYDB_TEST_ROOT_URL_MYSQL", "mysql://root:root@127.0.0.1:53306/"}, {"mariadb", "MANYDB_TEST_ROOT_URL_MARIADB", "mariadb://root:root@127.0.0.1:53307/"}} {
		t.Run(e[0], func(t *testing.T) {
			ctx := context.Background()
			const cols = " (id int PRIMARY KEY, a varchar(20), b text COLLATE utf8mb4_bin, c enum('x','é'), n int, KEY a (a))"
			compressed := " ROW_FORMAT=COMPRESSED KEY_BLOCK_SIZE=4 STATS_PERSISTENT=0"
			if e[0] == "mariadb" { // which cannot take the size back
				compressed = " ROW_FORMAT=COMPRESSED STATS_PERSISTENT=0"
			}
			tails := []string{"", " ENGINE=MyISAM ROW_FORMAT=FIXED CHECKSUM=1", " COLLATE=utf8mb4_unicode_ci COMMENT='it''s \\\\ x'", compressed, " COLLATE=utf8mb4_bin MAX_ROWS=1000 COMMENT='b'", strings.Replace(compressed, "=4", "=8", 1)}
			from, to := "", ""
			for i, a := range tails {
				for k, b := range tails {
					if i != 0 && k != 0 && k != i%5+1 && i+k != 8 {
						continue
					}
					n := fmt.Sprintf("t%d%d", i, k)
					from += "CREATE TABLE " + n + cols + a + "; INSERT INTO " + n + " VALUES (1, 'Ä', 'b', 'é', 5); "
					to += "CREATE TABLE " + n + strings.Replace(cols, "n int", "n bigint", k%2) + b + "; "
				}
				from += "CREATE TABLE " + fmt.Sprint("gone", i) + cols + a + "; "
				to += "CREATE TABLE " + fmt.Sprint("new", i) + cols + a + "; "
			}
			from += `CREATE TABLE p (id int PRIMARY KEY, k varchar(9), UNIQUE KEY k (k)) ENGINE=MyISAM; CREATE TABLE q (id int PRIMARY KEY, k varchar(9)) ENGINE=MyISAM; INSERT INTO p VALUES (1, 'a'); INSERT INTO q VALUES (1, 'a');
				CREATE TABLE a_ref (id int PRIMARY KEY); CREATE TABLE b_own (id int PRIMARY KEY, r int, CONSTRAINT qa8_r FOREIGN KEY (r) REFERENCES a_ref (id)); INSERT INTO a_ref VALUES (1); INSERT INTO b_own VALUES (1, 1);
				CREATE TABLE c_ref (k varchar(9) PRIMARY KEY); CREATE TABLE d_own (k varchar(9), CONSTRAINT qa8_k FOREIGN KEY (k) REFERENCES c_ref (k)); INSERT INTO c_ref VALUES ('a'); INSERT INTO d_own VALUES ('a');
				CREATE TABLE part (id int, v varchar(5)) PARTITION BY HASH (id) PARTITIONS 2; INSERT INTO part VALUES (1, 'x')`
			to += `CREATE TABLE p (id int PRIMARY KEY, k varchar(9), UNIQUE KEY k (k)); CREATE TABLE q (id int PRIMARY KEY, k varchar(9), CONSTRAINT qa8_q FOREIGN KEY (k) REFERENCES p (k));
				CREATE TABLE a_ref (id int PRIMARY KEY) ENGINE=MyISAM; CREATE TABLE b_own (id int PRIMARY KEY, r int, KEY qa8_r (r)) ENGINE=MyISAM;
				CREATE TABLE c_ref (k varchar(9) PRIMARY KEY) COLLATE=utf8mb4_bin; CREATE TABLE d_own (k varchar(9), CONSTRAINT qa8_k FOREIGN KEY (k) REFERENCES c_ref (k)) COLLATE=utf8mb4_bin;
				CREATE TABLE part (id int, v varchar(5)) COLLATE=utf8mb4_bin COMMENT='p' PARTITION BY HASH (id) PARTITIONS 3`
			var ss [2]db.Session
			for i, ddl := range []string{from, to} {
				s, n := openURL(t, e[1], e[2]), fmt.Sprintf("qa8_settings_%d", rand.IntN(1e9))
				// each has a default collation of its own, which a table that says none follows
				exec(t, s, "CREATE DATABASE "+n+" COLLATE "+[]string{"utf8mb4_general_ci", "utf8mb4_unicode_520_ci"}[i])
				t.Cleanup(func() { s.Exec(ctx, "DROP DATABASE "+n, 0) })
				if err := s.UseDatabase(ctx, n); err != nil {
					t.Fatal(err)
				}
				runScript(t, s, ddl)
				ss[i] = s
			}
			s := ss[0]
			state := func() (out string) {
				for _, n := range []string{"t12", "t20", "t34", "t40", "part", "b_own", "d_own"} {
					out += fmt.Sprint(n, exec(t, s, "SELECT * FROM "+n).Rows)
				}
				return out
			}
			was, goal := state(), schemaOf(t, ss[1], "")
			m := thereAndBack(t, s, ss[1], "", "", "database settings")
			if now := state(); now != was {
				t.Errorf("the rows were %s and are %s", was, now)
			}
			if err := s.Apply(ctx, statements(m.Up)); err != nil {
				t.Fatal(err)
			}
			text := func(s db.Session, n string) string {
				return strings.ReplaceAll(fmt.Sprint(exec(t, s, "SHOW CREATE TABLE "+n).Rows[0][1]), " CHARACTER SET utf8mb4", "")
			}
			for _, d := range goal.Tables {
				a, b := text(s, d.Name), strings.ReplaceAll(text(ss[1], d.Name), "utf8mb4_unicode_520_ci", "utf8mb4_general_ci")
				if strings.TrimSpace(strings.ReplaceAll(a, " COLLATE=utf8mb4_general_ci", "")) != strings.TrimSpace(strings.ReplaceAll(b, " COLLATE=utf8mb4_general_ci", "")) {
					t.Errorf("%s is\n%s\nwant\n%s", d.Name, a, b)
				}
			}
			if now := state(); now != was {
				t.Errorf("after up the rows are %s", now)
			}
			runScript(t, ss[1], "CREATE TABLE mem (id int) ENGINE=MEMORY; CREATE TABLE kbs (id int PRIMARY KEY, n int); ALTER TABLE part ENGINE=InnoDB; CREATE TABLE gone_mem (id int)")
			runScript(t, s, "CREATE TABLE gone_mem (id int) ENGINE=MEMORY; CREATE TABLE kbs (id int PRIMARY KEY) ROW_FORMAT=COMPRESSED KEY_BLOCK_SIZE=4")
			sts, left := compared(t, s, schemaOf(t, s, ""), schemaOf(t, ss[1], ""))
			if maria := strings.Contains(left.Error(), "kbs: its option KEY_BLOCK_SIZE is 4 here and not set in the other schema: MariaDB keeps"); len(sts) != 2 || maria != (e[0] == "mariadb") || maria && strings.Contains(sts[1].Text, "ROW_FORMAT") || !strings.Contains(sts[0].Text, "ENGINE MEMORY") || !strings.Contains(left.Error(), "gone_mem: its storage engine is MEMORY here and InnoDB in the other schema") {
				t.Errorf("%q %s", texts(sts), left)
			}
		})
	}
}

// #1156: the cache of a sequence, which CockroachDB has per node and per session, is made and changed, whoever the sequence belongs to.
func TestSequenceCacheCockroach(t *testing.T) {
	const env, url = "MANYDB_TEST_URL_COCKROACH", "cockroachdb://manydb@127.0.0.1:56257/manydb?sslmode=disable"
	const pgEnv, pgURL = "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb"
	const serials = `CREATE TABLE ide%[1]s (id int8 GENERATED ALWAYS AS IDENTITY%[4]s PRIMARY KEY, v int8);
		CREATE SEQUENCE ser%[1]s_id_seq%[2]s; CREATE TABLE ser%[1]s (id int8 PRIMARY KEY DEFAULT nextval('ser%[1]s_id_seq'), v int8); ALTER SEQUENCE ser%[1]s_id_seq OWNED BY ser%[1]s.id;`
	const tables = serials + `CREATE SEQUENCE own%[1]s%[3]s; CREATE TABLE expr%[1]s (v int8 PRIMARY KEY, id int8 DEFAULT nextval('own%[1]s') * 10); ALTER SEQUENCE own%[1]s OWNED BY expr%[1]s.id;`
	node, session := " PER NODE CACHE 7", " PER SESSION CACHE 5"
	from, to := "", `CREATE SEQUENCE ca CACHE 7; CREATE SEQUENCE "PER NODE CACHE 3" PER SESSION CACHE 4;`+fmt.Sprintf(tables, "_new", node, session, " (PER SESSION CACHE 5)")
	forms := []string{"", node, session}
	for i, a := range forms {
		for k, b := range forms {
			if i != k {
				from += fmt.Sprintf("CREATE SEQUENCE s%d%d%s;", i, k, a)
				to += fmt.Sprintf("CREATE SEQUENCE s%d%d%s;", i, k, b)
			}
		}
	}
	from += fmt.Sprintf(tables, "", node, session, " (PER SESSION CACHE 5)")
	to += fmt.Sprintf(tables, "", session, "", " (PER NODE CACHE 7)")
	s, a, b := ownPair(t, env, url, from, to)
	caches := func(schema string) string {
		out := ""
		for _, r := range exec(t, s, "SELECT quote_ident(sequencename) FROM pg_sequences WHERE schemaname = '"+schema+"' ORDER BY 1").Rows {
			def := fmt.Sprint(exec(t, s, fmt.Sprintf("SELECT create_statement FROM [SHOW CREATE SEQUENCE %s.%s]", schema, r[0])).Rows)
			out += strings.ReplaceAll(def, schema+".", "") + "\n"
		}
		return out
	}
	was, want := caches(a), caches(b)
	m := thereAndBack(t, s, s, a, b)
	if got := caches(a); got != was {
		t.Errorf("after the down script\n%s\nwant\n%s", got, was)
	}
	if err := s.Apply(context.Background(), statements(m.Up)); err != nil {
		t.Fatal(err)
	}
	if got := caches(a); got != want {
		t.Errorf("after the up script\n%s\nwant\n%s", got, want)
	}

	// Against a PostgreSQL schema, which has a cache without a kind, in both directions.
	few := "CREATE SEQUENCE same PER NODE CACHE 6; CREATE SEQUENCE free PER SESSION CACHE 5;" + fmt.Sprintf(serials+"/* %[3]s */", "", node, "", " (PER NODE CACHE 7)")
	_, c, _ := ownPair(t, env, url, few, "")
	p, pa, pb := ownPair(t, pgEnv, pgURL, "", "CREATE SEQUENCE same CACHE 6; CREATE SEQUENCE free CACHE 9;"+fmt.Sprintf(serials+"/* %[3]s */", "", " CACHE 8", "", " (CACHE 9)"))
	t.Run("into PostgreSQL", func(t *testing.T) { thereAndBack(t, p, s, pa, c) })
	t.Run("into PostgreSQL's tables", func(t *testing.T) { thereAndBack(t, p, s, pb, c) })
	t.Run("into CockroachDB", func(t *testing.T) { thereAndBack(t, s, p, c, pb) })

	// Who has no privilege on a sequence cannot see the kind of its cache, and still gets a diff.
	user := fmt.Sprintf("qa10_crdb_cache_%d", rand.IntN(1e9))
	runScript(t, s, "CREATE USER "+user+"; GRANT USAGE ON SCHEMA "+c+" TO "+user+"; GRANT SELECT ON "+c+".ide TO "+user)
	t.Cleanup(func() {
		s.Exec(context.Background(), "REVOKE ALL ON "+c+".ide FROM "+user, 0)
		s.Exec(context.Background(), "REVOKE ALL ON SCHEMA "+c+" FROM "+user, 0)
		s.Exec(context.Background(), "DROP USER "+user, 0)
	})
	low := openURL(t, "", strings.Replace(url, "manydb@", user+"@", 1))
	got, err := low.(db.TableSettler).TableSettings(context.Background(), db.ObjRef{Schema: c, Name: "ide", Kind: db.KindTable})
	if err != nil || got.Is["SEQUENCE id"] != "CACHE 7" {
		t.Errorf("%v %v", got, err)
	}
}
