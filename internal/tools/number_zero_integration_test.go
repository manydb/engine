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

// TestZeroWhenNumbered: a column that gets AUTO_INCREMENT keeps the 0 it has, in a structure change, a schema diff and both
// migration scripts, and the session keeps its sql_mode (#1121).
func TestZeroWhenNumbered(t *testing.T) {
	ctx := context.Background()
	const loose, child = "; CREATE TABLE child (id int PRIMARY KEY, up int)", "; CREATE TABLE child (id int PRIMARY KEY, up int, CONSTRAINT to_t FOREIGN KEY (up) REFERENCES t (id))"
	const rows = "; SET sql_mode = CONCAT(@@sql_mode, ',NO_AUTO_VALUE_ON_ZERO'); INSERT INTO t (id, n) VALUES (0, 100), (1, 101), (5, 105)"
	const plain, auto = "CREATE TABLE t (id int NOT NULL PRIMARY KEY, n int, m int)", "CREATE TABLE t (id int NOT NULL AUTO_INCREMENT PRIMARY KEY, n int, m int)"
	servers := [][3]string{{"mysql", "MANYDB_TEST_ROOT_URL_MYSQL", "mysql://root:root@127.0.0.1:53306/"}, {"mariadb", "MANYDB_TEST_ROOT_URL_MARIADB", "mariadb://root:root@127.0.0.1:53307/"}}
	for _, e := range servers {
		maria := e[0] == "mariadb"
		open := func(t *testing.T, script string) db.Session {
			t.Helper()
			s, name := openURL(t, e[1], e[2]), fmt.Sprintf("qa8_f_autoinc_%d", rand.IntN(1e9))
			exec(t, s, "CREATE DATABASE "+name)
			t.Cleanup(func() { s.Exec(ctx, "DROP DATABASE "+name, 0) })
			if err := s.UseDatabase(ctx, name); err != nil {
				t.Fatal(err)
			}
			run(t, s, script)
			return s
		}
		state := func(t *testing.T, s db.Session) string {
			return fmt.Sprint(exec(t, s, "SELECT CONNECTION_ID(), @@SESSION.sql_mode, @manydb_sql_mode").Rows)
		}
		lines := func(st []db.Statement) (n int) {
			for i, x := range st {
				if x.Text == db.KeepZero {
					if n++; i+2 >= len(st) || !strings.Contains(st[i+1].Text, "ALTER TABLE") || st[i+2].Text != db.KeepZeroEnd {
						t.Errorf("the lines do not stand around an ALTER: %v", st)
					}
				}
			}
			return n
		}
		send := func(t *testing.T, s db.Session, st []db.Statement) {
			t.Helper()
			was := state(t, s)
			if err := s.Apply(ctx, st); err != nil {
				t.Fatalf("%v\n%v", err, st)
			}
			if now := state(t, s); now != was {
				t.Errorf("the session was %s and is %s", was, now)
			}
		}
		check := func(t *testing.T, s db.Session, id string, joins bool) {
			t.Helper()
			if got := fmt.Sprint(exec(t, s, "SELECT "+id+", n FROM t ORDER BY n").Rows); got != "[[0 100] [1 101] [5 105]]" {
				t.Errorf("the rows are %s", got)
			}
			if joins {
				if got := fmt.Sprint(exec(t, s, "SELECT t.n FROM child JOIN t ON t."+id+" = child.up").Rows); got != "[[100]]" {
					t.Errorf("the child has %s", got)
				}
			}
		}
		next := func(t *testing.T, s db.Session, id, want string) {
			t.Helper()
			exec(t, s, "INSERT INTO t (n) VALUES (200)")
			if got := fmt.Sprint(exec(t, s, "SELECT "+id+" FROM t WHERE n = 200").Rows); got != "[["+want+"]]" {
				t.Errorf("the next number is %s, want %s", got, want)
			}
		}
		def := func(t *testing.T, s db.Session) *db.TableDef {
			t.Helper()
			for _, d := range read(t, s, "") {
				if d.Name == "t" {
					d = withOrig(d)
					return &d
				}
			}
			t.Fatal("no table t")
			return nil
		}
		edit := func(t *testing.T, s db.Session, change func(d *db.TableDef)) ([]db.Statement, error) {
			t.Helper()
			was, now := def(t, s), def(t, s)
			change(now)
			return s.PlanTable(was, now)
		}
		number := func(d *db.TableDef) { d.Columns[0].Extra, d.Columns[0].Nullable = "auto_increment", false }

		for _, c := range []struct {
			name, from, to string
			child          bool
			lines          int
		}{
			{"key", plain, auto, true, 1},
			{"key and type", plain, strings.Replace(auto, "id int", "id bigint", 1), false, 1},
			{"key and type under a foreign key", plain, strings.Replace(auto, "id int", "id bigint", 1), true, 1},
			{"no key before", "CREATE TABLE t (id int NOT NULL, n int, m int)", auto, false, 1},
			{"nullable before", "CREATE TABLE t (id int, n int, m int)", auto, false, 1},
			{"numbered already", auto, strings.Replace(auto, "id int", "id bigint", 1) + " ROW_FORMAT COMPACT COMMENT 'x'", false, 0},
			{"numbered already, another engine", auto + " ENGINE MyISAM", auto, false, 0},
			{"no longer numbered", auto, plain, true, 0},
		} {
			t.Run(e[0]+"/diff/"+c.name, func(t *testing.T) {
				from, to, child := c.from, c.to, child
				if !maria && !strings.Contains(c.to, "bigint") { // MySQL refuses the change under a key (error 1833), unless the type changes too: then the diff drops the key first
					child = loose
				}
				if c.child {
					from, to = from+child, to+strings.Replace(child, "up int", "up "+map[bool]string{true: "bigint", false: "int"}[strings.Contains(c.to, "bigint")], 1)
				}
				fill := rows
				if c.child {
					fill += "; INSERT INTO child VALUES (1, 0)"
				}
				a, b := open(t, from+fill), open(t, to)
				before, goal := schemaOf(t, a, ""), schemaOf(t, b, "")
				m, err := Migrate(before, goal, a.PlanTable, MigrationOptions{Dialect: "mysql", Drops: true})
				if err != nil {
					t.Fatal(err)
				}
				up, left := compared(t, a, before, goal)
				if lines(up) != c.lines || len(left) > 0 {
					t.Errorf("%v, left out: %s", up, left)
				}
				send(t, a, up)
				check(t, a, "id", c.child)
				if again, stays := compared(t, a, schemaOf(t, a, ""), goal); len(again) > 0 || len(stays) > 0 {
					t.Errorf("the second diff: %v %s", again, stays)
				}
				back := map[string]int{"no longer numbered": 1}[c.name]
				if lines(statements(m.Down)) != back || strings.Count(m.Text(true), db.KeepZero+";\n") != back || strings.Count(m.Text(false), db.KeepZero+";\n") != c.lines {
					t.Errorf("up:\n%s\ndown:\n%s", m.Text(false), m.Text(true))
				}
				run(t, a, m.Text(true))
				check(t, a, "id", c.child)
				run(t, a, m.Text(false)) // the file does what the plan did
				check(t, a, "id", c.child)
				if strings.Contains(c.to, "AUTO_INCREMENT") {
					next(t, a, "id", "6")
				}
			})
		}
		t.Run(e[0]+"/edit", func(t *testing.T) {
			s := open(t, plain+loose+rows+"; INSERT INTO child VALUES (1, 0)") // both servers refuse a new name together with the rest under a key
			st, err := edit(t, s, func(d *db.TableDef) {
				number(d)
				d.Columns[0].Name, d.PrimaryKey = "nr", []string{"nr"}
			})
			if err != nil || len(st) != 3 || lines(st) != 1 {
				t.Fatal(st, err)
			}
			send(t, s, st)
			check(t, s, "nr", true)
			next(t, s, "nr", "6")
		})
		t.Run(e[0]+"/no lines", func(t *testing.T) { // nothing to keep: a new column numbers every row, the word stands in a comment
			for name, change := range map[string]func(d *db.TableDef){
				"new column": func(d *db.TableDef) {
					d.Columns = append(d.Columns, db.Column{Name: "k", Type: "int", Extra: "auto_increment"})
					d.Indexes = append(d.Indexes, db.Index{Name: "k", Columns: []string{"k"}, Unique: true})
				},
				"comment": func(d *db.TableDef) { d.Columns[0].Extra = "COMMENT 'no auto_increment'" },
			} {
				s := open(t, plain+rows)
				st, err := edit(t, s, change)
				if err != nil || len(st) != 1 {
					t.Fatal(name, st, err)
				}
				send(t, s, st)
				check(t, s, "id", false)
			}
		})
		t.Run(e[0]+"/refused", func(t *testing.T) { // the key to itself, dropped before the lines, is taken back
			s := open(t, "CREATE TABLE t (id int NOT NULL PRIMARY KEY, n int, m int, CONSTRAINT own FOREIGN KEY (m) REFERENCES t (id))"+rows+"; UPDATE t SET m = 0")
			ddl := func() string { return fmt.Sprint(exec(t, s, "SHOW CREATE TABLE t").Rows[0][1]) }
			was, mode := ddl(), fmt.Sprint(exec(t, s, "SELECT @@SESSION.sql_mode, @manydb_sql_mode").Rows)
			for _, own := range []bool{false, true} {
				st, err := edit(t, s, func(d *db.TableDef) {
					number(d)
					d.Indexes = append(d.Indexes, db.Index{Name: "twice", Columns: []string{"m"}, Unique: true})
					if own {
						d.ForeignKeys[0].OnDelete = "CASCADE"
					}
				})
				if err != nil || lines(st) != 1 || (st[0].Undo != "") != own {
					t.Fatal(st, err)
				}
				err = s.Apply(ctx, st)
				if err == nil || !strings.Contains(err.Error(), "nothing was changed") || db.MayBePartial(s, st, err) || !strings.Contains(err.Error(), fmt.Sprintf("statement %d (ALTER", slices.IndexFunc(st, func(x db.Statement) bool { return x.Text == db.KeepZero })+2)) {
					t.Errorf("%v", err)
				}
				if now := ddl(); now != was {
					t.Errorf("before\n%s\nafter\n%s", was, now)
				}
				check(t, s, "id", false)
				for range 3 {
					if now := fmt.Sprint(exec(t, s, "SELECT @@SESSION.sql_mode, @manydb_sql_mode").Rows); now != mode {
						t.Errorf("the mode was %s and is %s", mode, now)
					}
				}
			}
		})
		t.Run(e[0]+"/rows without a number", func(t *testing.T) {
			null := "CREATE TABLE t (id int UNIQUE, n int, m int); INSERT INTO t (id, n) VALUES (NULL, 100), (NULL, 101), (5, 105)"
			s := open(t, null)
			st, err := edit(t, s, number)
			if err != nil || lines(st) != map[bool]int{true: 0, false: 1}[maria] {
				t.Fatal(st, err)
			}
			send(t, s, st)
			if got := fmt.Sprint(exec(t, s, "SELECT id FROM t ORDER BY n").Rows); got != "[[1] [2] [5]]" {
				t.Errorf("numbered %s", got)
			}
			s = open(t, null+"; INSERT INTO t (id, n) VALUES (0, 106)")
			st, err = edit(t, s, number)
			if maria {
				if err == nil || !strings.Contains(err.Error(), "rows with NULL and rows with 0") {
					t.Errorf("%v %v", st, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			send(t, s, st)
			if got := fmt.Sprint(exec(t, s, "SELECT id FROM t WHERE n = 106").Rows); got != "[[0]]" {
				t.Errorf("the 0 is %s", got)
			}
		})
	}
}

// run is runScript on one connection, as an editor tab and a migration tool run a file.
func run(t *testing.T, s db.Session, text string) {
	t.Helper()
	p, err := s.(db.Pinner).Pin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	runScript(t, p, text)
}
