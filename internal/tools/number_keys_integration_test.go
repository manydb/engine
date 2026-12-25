package tools

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"manydb/internal/db"
)

// TestNumberUnderKey: a column of a foreign key, on either side, gets AUTO_INCREMENT and loses it in a schema diff, both of its scripts and
// a structure change; the keys stay, are never dropped, and hold afterwards. What the server refuses changes nothing (#1146).
func TestNumberUnderKey(t *testing.T) {
	ctx := context.Background()
	const plain, auto = "CREATE TABLE t (id int NOT NULL PRIMARY KEY, n int, m int)", "CREATE TABLE t (id int NOT NULL AUTO_INCREMENT PRIMARY KEY, n int, m int)"
	const child = "; CREATE TABLE child (id int PRIMARY KEY, up int, CONSTRAINT to_t FOREIGN KEY (up) REFERENCES t (id) ON DELETE CASCADE ON UPDATE CASCADE)"
	const rows = "; SET sql_mode = CONCAT(@@sql_mode, ',NO_AUTO_VALUE_ON_ZERO'); INSERT INTO t (id, n, m) VALUES (0, 100, 0), (1, 101, 0), (5, 105, 1)"
	own := func(s string) string {
		return strings.TrimSuffix(s, ")") + ", CONSTRAINT own FOREIGN KEY (m) REFERENCES t (id))"
	}
	for _, e := range [][3]string{{"mysql", "MANYDB_TEST_ROOT_URL_MYSQL", "mysql://root:root@127.0.0.1:53306/"}, {"mariadb", "MANYDB_TEST_ROOT_URL_MARIADB", "mariadb://root:root@127.0.0.1:53307/"}} {
		maria := e[0] == "mariadb"
		open := func(t *testing.T, script string) (db.Session, string) {
			t.Helper()
			s, name := openURL(t, e[1], e[2]), fmt.Sprintf("qa10_my_autoinc_%d", rand.IntN(1e9))
			exec(t, s, "CREATE DATABASE "+name)
			t.Cleanup(func() { s.Exec(ctx, "DROP DATABASE "+name, 0) })
			if err := s.UseDatabase(ctx, name); err != nil {
				t.Fatal(err)
			}
			run(t, s, script)
			return s, name
		}
		ddl := func(t *testing.T, s db.Session, tables ...string) (out string) {
			for _, name := range tables {
				out += fmt.Sprintln(exec(t, s, "SHOW CREATE TABLE "+name).Rows[0][1])
			}
			return out
		}
		settings := func(t *testing.T, s db.Session) string {
			return fmt.Sprint(exec(t, s, "SELECT @@SESSION.sql_mode, @manydb_sql_mode, @@SESSION.foreign_key_checks, @manydb_key_checks").Rows)
		}
		keepsKeys := func(t *testing.T, text string) {
			t.Helper()
			if strings.Contains(text, "FOREIGN KEY") {
				t.Errorf("a foreign key is dropped or added:\n%s", text)
			}
			if off := strings.Count(text, db.KeysOff); off != strings.Count(text, db.KeysOn) || (off > 0) == maria {
				t.Errorf("%d lines for the keys:\n%s", off, text)
			}
		}
		texts := func(sts []db.Statement) (out string) {
			for _, st := range sts {
				out += st.Text + ";\n"
			}
			return out
		}

		for _, c := range []struct{ name, from, to, bad string }{
			{"another table points to it", plain + child, auto + child, "INSERT INTO child VALUES (9, 99)"},
			{"the table points to itself", own(plain), own(auto), "INSERT INTO t (id, m) VALUES (9, 99)"},
			{"it points to another table", plain + "; CREATE TABLE child (id int NOT NULL PRIMARY KEY, CONSTRAINT to_t FOREIGN KEY (id) REFERENCES t (id))",
				plain + "; CREATE TABLE child (id int NOT NULL AUTO_INCREMENT PRIMARY KEY, CONSTRAINT to_t FOREIGN KEY (id) REFERENCES t (id))", "INSERT INTO child VALUES (99)"},
			{"with other changes", plain + child, "CREATE TABLE t (id int NOT NULL AUTO_INCREMENT PRIMARY KEY, n bigint, x int, KEY (n))" + child, "INSERT INTO child VALUES (9, 99)"},
		} {
			for _, back := range []bool{false, true} {
				from, to, name := c.from, c.to, c.name
				if back {
					from, to, name = to, from, name+", taken away"
				}
				t.Run(e[0]+"/diff/"+name, func(t *testing.T) {
					fill := strings.Replace(rows, "n, m) VALUES (0, 100, 0), (1, 101, 0), (5, 105, 1)", "n) VALUES (0, 100), (1, 101), (5, 105)", 1)
					a, base := open(t, from+fill)
					b, _ := open(t, to)
					other := openURL(t, e[1], e[2]) // has the tables open since before
					exec(t, other, "SELECT * FROM "+base+".t")
					before, goal := schemaOf(t, a, ""), schemaOf(t, b, "")
					m, err := Migrate(before, goal, a.PlanTable, MigrationOptions{Dialect: "mysql", Drops: true})
					if err != nil {
						t.Fatal(err)
					}
					up, left := compared(t, a, before, goal)
					if len(left) > 0 {
						t.Error(left)
					}
					keepsKeys(t, texts(up))
					keepsKeys(t, m.Text(true))
					was := settings(t, a)
					if err := a.Apply(ctx, up); err != nil {
						t.Fatalf("%v\n%s", err, texts(up))
					}
					if now := settings(t, a); now != was {
						t.Errorf("the session was %s and is %s", was, now)
					}
					check := func(goal Schema) {
						t.Helper()
						if again, stays := compared(t, a, schemaOf(t, a, ""), goal); len(again) > 0 || len(stays) > 0 {
							t.Errorf("the next diff: %v %s", again, stays)
						}
						if got := fmt.Sprint(exec(t, a, "SELECT id, n FROM t ORDER BY n").Rows); got != "[[0 100] [1 101] [5 105]]" {
							t.Errorf("the rows are %s", got)
						}
						exec(t, other, "USE "+base)
						for _, s := range []db.Session{a, other} {
							if _, err := s.Exec(ctx, c.bad, 0); err == nil || !strings.Contains(err.Error(), "1452") {
								t.Errorf("the key does not hold: %v", err)
							}
						}
					}
					check(goal)
					run(t, a, m.Text(true))
					check(before)
					run(t, a, m.Text(false))
					check(goal)
				})
			}
		}
		t.Run(e[0]+"/diff/a key that only one side has", func(t *testing.T) { // the server does not have it when the down script is planned, or has it no more
			for _, c := range [][2]string{{auto, plain + child}, {plain + child, auto}} {
				a, _ := open(t, c[0]+rows)
				b, _ := open(t, c[1])
				before, goal := schemaOf(t, a, ""), schemaOf(t, b, "")
				m, err := Migrate(before, goal, a.PlanTable, MigrationOptions{Dialect: "mysql", Drops: true})
				if err != nil {
					t.Fatal(err)
				}
				for i, want := range []Schema{goal, before, goal} {
					run(t, a, m.Text(i == 1))
					if again, stays := compared(t, a, schemaOf(t, a, ""), want); len(again) > 0 || len(stays) > 0 {
						t.Errorf("the next diff: %v %s", again, stays)
					}
				}
			}
		})

		edit := func(t *testing.T, s db.Session, change func(d *db.TableDef)) ([]db.Statement, error) {
			t.Helper()
			var was, now db.TableDef
			for _, d := range read(t, s, "") {
				if d.Name == "t" {
					was, now = withOrig(d), withOrig(d)
				}
			}
			change(&now)
			return s.PlanTable(&was, &now)
		}
		number := func(d *db.TableDef) {
			if d.Columns[0].Extra == "" {
				d.Columns[0].Extra = "auto_increment"
			} else {
				d.Columns[0].Extra = ""
			}
		}
		t.Run(e[0]+"/edit", func(t *testing.T) {
			s, _ := open(t, plain+child+rows+"; INSERT INTO child VALUES (1, 0), (2, 5)")
			keys := ddl(t, s, "child")
			for range 2 { // there and back
				st, err := edit(t, s, number)
				if err != nil {
					t.Fatal(err)
				}
				keepsKeys(t, texts(st))
				if err := s.Apply(ctx, st); err != nil {
					t.Fatal(err)
				}
				if now := ddl(t, s, "child"); now != keys {
					t.Errorf("before\n%s\nafter\n%s", keys, now)
				}
			}
			for _, to := range []string{"nr", "id"} { // both servers refuse a new name in the same ALTER
				st, err := edit(t, s, func(d *db.TableDef) {
					number(d)
					d.Columns[0].Name, d.PrimaryKey = to, []string{to}
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := s.Apply(ctx, st); err != nil {
					t.Fatalf("%v\n%s", err, texts(st))
				}
				if got := fmt.Sprint(exec(t, s, "SELECT t.n FROM child JOIN t ON t."+to+" = child.up ORDER BY 1").Rows); got != "[[100] [105]]" {
					t.Errorf("the child has %s", got)
				}
			}
			if now := ddl(t, s, "child"); now != keys {
				t.Errorf("before\n%s\nafter\n%s", keys, now)
			}
		})
		t.Run(e[0]+"/refused", func(t *testing.T) { // by an index that the rows do not allow: all before it is taken back
			for _, start := range []string{plain, auto} {
				s, _ := open(t, own(start)+child+rows)
				was, mode := ddl(t, s, "t", "child"), settings(t, s)
				for _, key := range []bool{false, true} {
					st, err := edit(t, s, func(d *db.TableDef) {
						number(d)
						d.Columns[0].Name, d.PrimaryKey = "nr", []string{"nr"}
						d.ForeignKeys[0].RefColumns = []string{"nr"}
						d.Indexes = append(d.Indexes, db.Index{Name: "twice", Columns: []string{"m"}, Unique: true})
						if key { // dropped in an ALTER of its own
							d.ForeignKeys[0].OnDelete = "CASCADE"
						}
					})
					if err != nil {
						t.Fatal(err)
					}
					err = s.Apply(ctx, st)
					if err == nil || !strings.Contains(err.Error(), "nothing was changed") || db.MayBePartial(s, st, err) {
						t.Errorf("%v\n%s", err, texts(st))
					}
					if now := ddl(t, s, "t", "child"); now != was {
						t.Errorf("before\n%s\nafter\n%s", was, now)
					}
					if got := fmt.Sprint(exec(t, s, "SELECT id, n, m FROM t ORDER BY n").Rows); got != "[[0 100 0] [1 101 0] [5 105 1]]" {
						t.Errorf("the rows are %s", got)
					}
					for range 3 {
						if now := settings(t, s); now != mode {
							t.Errorf("the session was %s and is %s", mode, now)
						}
					}
				}
			}
		})
		t.Run(e[0]+"/no index begins with it", func(t *testing.T) {
			s, _ := open(t, "CREATE TABLE t (a int NOT NULL, id int NOT NULL, PRIMARY KEY (a, id)); CREATE TABLE child (a int, up int, CONSTRAINT to_t FOREIGN KEY (a, up) REFERENCES t (a, id))")
			st, err := edit(t, s, func(d *db.TableDef) {
				d.Columns[1].Extra = "auto_increment"
				d.Indexes = append(d.Indexes, db.Index{Name: "by_id", Columns: []string{"id"}})
			})
			if maria {
				if err == nil {
					err = s.Apply(ctx, st)
				}
				if err != nil {
					t.Error(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "no index begins with the column") {
				t.Errorf("%v %v", st, err)
			}
		})
	}
}
