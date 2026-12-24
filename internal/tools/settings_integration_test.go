package tools

import (
	"context"
	"fmt"
	"math/rand/v2"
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
	s, a, b := ownPair(t, env, url, `CREATE TABLE x (id int PRIMARY KEY, y int); CREATE TABLE y (id int PRIMARY KEY REFERENCES x); ALTER TABLE x ADD CONSTRAINT xy FOREIGN KEY (y) REFERENCES y; CREATE TABLE r (id int PRIMARY KEY); CREATE TABLE p (id int) PARTITION BY LIST (id); CREATE TABLE f (id int)`,
		`CREATE UNLOGGED TABLE x (id int PRIMARY KEY, y int); CREATE UNLOGGED TABLE y (id int PRIMARY KEY REFERENCES x); ALTER TABLE x ADD CONSTRAINT xy FOREIGN KEY (y) REFERENCES y; COMMENT ON TABLE x IS 'c'; CREATE TABLE r (id int PRIMARY KEY); ALTER TABLE r REPLICA IDENTITY USING INDEX r_pkey, SET (fillfactor = 50);
		CREATE UNLOGGED TABLE p (id int) PARTITION BY LIST (id); CREATE TABLE f (id int); ALTER TABLE f ENABLE ROW LEVEL SECURITY; CREATE FUNCTION may(int) RETURNS bool LANGUAGE sql AS 'SELECT true'; CREATE POLICY pp ON f USING (may(id)); CREATE TABLE n (id int PRIMARY KEY); ALTER TABLE n REPLICA IDENTITY USING INDEX n_pkey; COMMENT ON TABLE n IS 'n'`)
	stays := []string{"p: it is logged here and unlogged in the other schema", "r: its replica identity is not set here and USING INDEX in the other schema", "f: it needs the function may", "x: whether it is UNLOGGED is left as it is", "y: whether it is UNLOGGED is left as it is", "n: its replica identity", "functions and procedures: only in the other schema"}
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
	if again, l := compared(t, s, schemaOf(t, s, a), schemaOf(t, s, b)); len(again) > 0 || len(l) != len(left) || len(sts) != 4 {
		t.Errorf("the second diff: %q\n%s", texts(again), l)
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
	s, a, b := ownPair(t, env, url, from+"CREATE TABLE ttl (id int PRIMARY KEY)", to+fmt.Sprintf(table, "fresh", " (START 100 INCREMENT 7)", " (MINVALUE -5)", "'n'")+"CREATE TABLE ttl (id int PRIMARY KEY) WITH (ttl_expire_after = '3 days'); ALTER TABLE ttl ENABLE ROW LEVEL SECURITY; CREATE POLICY p ON ttl USING (id > 1); COMMENT ON TABLE ttl IS 'x'; CREATE SEQUENCE free START 5 INCREMENT 3;")
	thereAndBack(t, s, s, a, b, "its policy", "its row security", "its storage parameter ttl ", "its storage parameter ttl_expire_after")
	runScript(t, s, "INSERT INTO t01 (q) VALUES (2)")
	if got := fmt.Sprint(exec(t, s, "SELECT * FROM t01 ORDER BY q").Rows); got != "[[1 1 1] [2 2 2]]" {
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
