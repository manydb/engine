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

// TestMySQLIndexKindsAndGeneratedColumns: every pair is planned, sent, compared by SHOW CREATE TABLE, diffed again, and taken back (#923).
func TestMySQLIndexKindsAndGeneratedColumns(t *testing.T) {
	const both, mysql, maria = "", "mysql", "mariadb"
	cases := []struct{ name, only, from, to, rows, left, want string }{
		{"spatial", mysql, "CREATE TABLE t (id int PRIMARY KEY, g geometry NOT NULL SRID 4326)", "CREATE TABLE t (id int PRIMARY KEY, g geometry NOT NULL SRID 4326, SPATIAL INDEX g_ix (g) COMMENT 'x'); CREATE TABLE n (id int PRIMARY KEY, g geometry NOT NULL SRID 4326, SPATIAL INDEX g_ix (g))", "", "", ""},
		{"spatial", maria, "CREATE TABLE t (id int PRIMARY KEY, g geometry NOT NULL)", "CREATE TABLE t (id int PRIMARY KEY, g geometry NOT NULL, SPATIAL INDEX g_ix (g)); CREATE TABLE n (id int PRIMARY KEY, g geometry NOT NULL, SPATIAL INDEX g_ix (g))", "", "", ""},
		{"primary key on a prefix", both, "CREATE TABLE a (b varchar(200) NOT NULL, PRIMARY KEY (b(20))); CREATE TABLE b (b varchar(200) NOT NULL, PRIMARY KEY (b)); CREATE TABLE c (x int, b text NOT NULL, c int, PRIMARY KEY (x))",
			"CREATE TABLE a (b varchar(200) NOT NULL, PRIMARY KEY (b(30))); CREATE TABLE b (b varchar(200) NOT NULL, PRIMARY KEY (b(5))); CREATE TABLE c (x int, b text NOT NULL, c int, PRIMARY KEY (c DESC, b(7)) COMMENT 'pk'); CREATE TABLE docs (v int, b text NOT NULL, c int, PRIMARY KEY (c, b(20)))",
			"INSERT INTO a VALUES ('x'); INSERT INTO b VALUES ('y'); INSERT INTO c VALUES (1, 'z', 2)", "", ""},
		{"other kinds", both, "CREATE TABLE t (id int PRIMARY KEY, a varchar(50), b text, n int)", "CREATE TABLE t (id int PRIMARY KEY, a varchar(50), b text, n int, KEY k1 (a(10), n DESC), KEY k2 (b(9)), FULLTEXT KEY k3 (b), KEY k4 (n) USING BTREE COMMENT 'it''s', UNIQUE KEY k5 (n, id), KEY k6 (a) USING HASH)", "", "", ""},
		{"parser, functional, invisible", mysql, "CREATE TABLE t (id int PRIMARY KEY, a varchar(50), b text)", "CREATE TABLE t (id int PRIMARY KEY, a varchar(50), b text, FULLTEXT KEY k1 (b) WITH PARSER ngram, KEY k2 ((lower(a)), id DESC), UNIQUE KEY k3 ((concat(a, 'x'))), KEY k4 (a) INVISIBLE)", "", "", ""},
		{"ignored", maria, "CREATE TABLE t (id int PRIMARY KEY, a varchar(50), b text)", "CREATE TABLE t (id int PRIMARY KEY, a varchar(50), b text, KEY k4 (a) IGNORED, UNIQUE KEY k5 (b) USING HASH)", "", "", ""},
		{"stored and virtual", both, "CREATE TABLE t (id int PRIMARY KEY, a int, b int AS (a + 1) STORED, c int AS (a + 2) VIRTUAL, d int AS (a + 3) STORED, n int, KEY kb (b), KEY kc (c, a))",
			"CREATE TABLE t (id int PRIMARY KEY, a int, b int AS (a + 1) VIRTUAL, c bigint AS (a + 22) STORED, d int AS (a + 33) STORED, n bigint, KEY kb (b), KEY kc (c, a))", "INSERT INTO t (id, a, n) VALUES (1, 5, 7)", "", "[1 5 6 27 38 7]"},
		{"ordinary and generated", both, "CREATE TABLE t (id int PRIMARY KEY, a int, v int AS (a + 1) VIRTUAL, o int, p int, n int)", "CREATE TABLE t (id int PRIMARY KEY, a int, v int, o int AS (a + 1) STORED, p int AS (a + 1) VIRTUAL, n bigint)", "INSERT INTO t (id, a, o, p, n) VALUES (1, 5, 77, 78, 7)",
			"t: column \"v\" stays VIRTUAL: the server cannot make an ordinary column of it, and dropping it would lose its values; add another column, fill it and drop this one by hand\nt: column \"o\" stays an ordinary one: a column with values cannot become a generated one; drop the column and add it again by hand\nt: column \"p\" stays", "[1 5 6 77 78 7]"},
		{"stored in use", both, "CREATE TABLE t (id int PRIMARY KEY, a int, b int AS (a + 1) STORED, c int AS (b + 1) STORED, n int)", "CREATE TABLE t (id int PRIMARY KEY, a int, b int AS (a + 1) VIRTUAL, c int AS (b + 1) STORED, n bigint)", "INSERT INTO t (id, a, n) VALUES (1, 5, 7)",
			`t: column "b" stays STORED and does not become VIRTUAL: it would have to be dropped and added, and column "c" uses it`, "[1 5 6 7 7]"},
		{"stored in a check", both, "CREATE TABLE t (id int PRIMARY KEY, a int, b int AS (a + 1) STORED, n int, CONSTRAINT ck CHECK (b < 100))", "CREATE TABLE t (id int PRIMARY KEY, a int, b int AS (a + 1) VIRTUAL, n bigint, CONSTRAINT ck CHECK (b < 100))", "INSERT INTO t (id, a, n) VALUES (1, 5, 7)",
			`and the check "ck" uses it`, "[1 5 6 7]"},
	}
	for _, e := range [][3]string{{mysql, "MANYDB_TEST_ROOT_URL_MYSQL", "mysql://root:root@127.0.0.1:53306/"}, {maria, "MANYDB_TEST_ROOT_URL_MARIADB", "mariadb://root:root@127.0.0.1:53307/"}} {
		for _, c := range cases {
			if c.only != both && c.only != e[0] {
				continue
			}
			t.Run(e[0]+"/"+c.name, func(t *testing.T) {
				ctx := context.Background()
				name := fmt.Sprintf("qa_differ_%d", rand.IntN(1e9))
				var ss [2]db.Session
				for i, sql := range []string{c.from + ";" + c.rows, c.to} {
					s := openURL(t, e[1], e[2])
					n := fmt.Sprint(name, "_", i)
					exec(t, s, "CREATE DATABASE "+n)
					t.Cleanup(func() { s.Exec(ctx, "DROP DATABASE "+n, 0) })
					if err := s.UseDatabase(ctx, n); err != nil {
						t.Fatal(err)
					}
					runScript(t, s, sql)
					ss[i] = s
				}
				a, b := ss[0], ss[1]
				text := func(s db.Session) string {
					var out []string
					for _, d := range read(t, s, "") {
						lines := strings.Split(strings.ReplaceAll(fmt.Sprint(exec(t, s, "SHOW CREATE TABLE "+d.Name).Rows[0][1]), ",\n", "\n"), "\n")
						slices.Sort(lines) // the order of the indexes is that of their making
						out = append(out, lines...)
					}
					return strings.Join(out, "\n")
				}
				before, goal, was := schemaOf(t, a, ""), schemaOf(t, b, ""), text(a)
				up, left := compared(t, a, before, goal)
				for _, st := range up {
					t.Log(st.Text)
				}
				if c.left == "" && len(left) > 0 || !strings.Contains(left.Error(), c.left) || len(up) == 0 {
					t.Fatalf("%d statements, left out: %s", len(up), left)
				}
				m, err := Migrate(before, goal, a.PlanTable, MigrationOptions{Dialect: "mysql", Drops: true})
				if err != nil {
					t.Fatal(err)
				}
				if err := a.Apply(ctx, up); err != nil {
					t.Fatal(err)
				}
				if c.left == "" && text(a) != text(b) {
					t.Errorf("after the plan:\n%s\nwant:\n%s", text(a), text(b))
				}
				if c.want != "" {
					if got := fmt.Sprint(exec(t, a, "SELECT * FROM t").Rows[0]); got != c.want {
						t.Errorf("the row is %s, want %s", got, c.want)
					}
				}
				if again, stays := compared(t, a, schemaOf(t, a, ""), goal); len(again) > 0 || (len(stays) > 0) != (c.left != "") {
					t.Errorf("the second diff: %v, left out: %s", again, stays)
				}
				runScript(t, a, m.Text(true))
				if back, l := compared(t, a, schemaOf(t, a, ""), before); len(back) > 0 || len(l) > 0 {
					t.Errorf("after the down script: %v %s\n%s", back, l, m.Text(true))
				}
				if got := text(a); got != was {
					t.Errorf("after the down script:\n%s\nwant:\n%s", got, was)
				}
			})
		}
	}
}

// #1147: a table that needs one ALTER or two before the one with the changes is as it was when the server refuses that one, also when
// another table was changed before it.
func TestRefusedMySQLDiffLeavesTheTable(t *testing.T) {
	for _, e := range [][3]string{{"mysql", "MANYDB_TEST_ROOT_URL_MYSQL", "mysql://root:root@127.0.0.1:53306/"}, {"mariadb", "MANYDB_TEST_ROOT_URL_MARIADB", "mariadb://root:root@127.0.0.1:53307/"}} {
		t.Run(e[0], func(t *testing.T) {
			ctx := context.Background()
			sizes := []string{" ROW_FORMAT=COMPRESSED KEY_BLOCK_SIZE=8", " ROW_FORMAT=COMPRESSED KEY_BLOCK_SIZE=4"}
			if e[0] == "mariadb" { // where a KEY_BLOCK_SIZE is not planned
				sizes = []string{"", ""}
			}
			for _, before := range []bool{false, true} { // another table is changed first
				var ss [2]db.Session
				for i, ddl := range []string{
					"CREATE TABLE t (id int PRIMARY KEY, up int, n int, CONSTRAINT own FOREIGN KEY (up) REFERENCES t (id))" + sizes[0] + "; INSERT INTO t VALUES (1, 1, 7), (2, 1, 7)",
					"CREATE TABLE t (id int PRIMARY KEY, up int, n int, UNIQUE KEY u (n), CONSTRAINT own FOREIGN KEY (up) REFERENCES t (id) ON DELETE CASCADE)" + sizes[1]} {
					s, n := openURL(t, e[1], e[2]), fmt.Sprintf("qa10_my_kbs_%d", rand.IntN(1e9))
					exec(t, s, "CREATE DATABASE "+n)
					t.Cleanup(func() { s.Exec(ctx, "DROP DATABASE "+n, 0) })
					if err := s.UseDatabase(ctx, n); err != nil {
						t.Fatal(err)
					}
					if before {
						ddl += "; CREATE TABLE a (id int PRIMARY KEY, " + []string{"n int", "n bigint"}[i] + ")"
					}
					runScript(t, s, ddl)
					ss[i] = s
				}
				s := ss[0]
				state := func(table string) string {
					return fmt.Sprint(exec(t, s, "SHOW CREATE TABLE "+table).Rows, exec(t, s, "SELECT * FROM "+table).Rows)
				}
				was := state("t")
				sts, left := compared(t, s, schemaOf(t, s, ""), schemaOf(t, ss[1], ""))
				if want := map[string]int{"mysql": 3, "mariadb": 2}[e[0]]; len(left) > 0 || before && len(sts) != want+1 || !before && len(sts) != want {
					t.Fatal(texts(sts), left)
				}
				err := s.Apply(ctx, sts)
				if err == nil || !strings.Contains(err.Error(), "Duplicate entry '7'") || db.MayBePartial(s, sts, err) != before || strings.Contains(err.Error(), "nothing was changed") == before {
					t.Errorf("%v", err)
				}
				if before && (!strings.Contains(err.Error(), "1 of ") || !strings.Contains(state("a"), "bigint")) {
					t.Errorf("%v\n%s", err, state("a"))
				}
				if now := state("t"); now != was {
					t.Errorf("before\n%s\nafter\n%s", was, now)
				}
				exec(t, s, "UPDATE t SET n = id") // now the server takes it
				thereAndBack(t, s, ss[1], "", "")
			}
		})
	}
}
