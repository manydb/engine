package tools

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"manydb/internal/commitlog"
	"manydb/internal/db"
	"manydb/internal/export"
	"manydb/internal/importer"
	"manydb/internal/store"
)

// TestZeroInAutoIncrement: a row with a 0 in its AUTO_INCREMENT column stays that row when it is copied, on both servers, and no
// connection is left with another sql_mode (#1088).
func TestZeroInAutoIncrement(t *testing.T) {
	ctx := context.Background()
	servers := [][3]string{{"mysql", "MANYDB_TEST_URL_MYSQL", "mysql://manydb:manydb@127.0.0.1:53306/manydb"}, {"mariadb", "MANYDB_TEST_URL_MARIADB", "mariadb://manydb:manydb@127.0.0.1:53307/manydb"}}
	open := func(t *testing.T, e [3]string) (db.Session, string) {
		s, name := openURL(t, e[1], e[2]), fmt.Sprintf("qa8_keepzero_%d", rand.IntN(1e9))
		exec(t, s, "CREATE DATABASE "+name)
		t.Cleanup(func() { s.Exec(ctx, "DROP DATABASE "+name, 0) })
		if err := s.UseDatabase(ctx, name); err != nil {
			t.Fatal(err)
		}
		return s, name
	}
	rows := func(t *testing.T, s db.Session, table string) string {
		return fmt.Sprint(exec(t, s, "SELECT id, n FROM "+table+" ORDER BY id").Rows)
	}
	state := func(t *testing.T, s db.Session) string {
		return fmt.Sprint(exec(t, s, "SELECT CONNECTION_ID(), @@SESSION.sql_mode, @manydb_sql_mode").Rows)
	}
	ref := func(name string) db.ObjRef { return db.ObjRef{Name: name, Kind: db.KindTable} }
	tables := []struct{ name, ddl, rows, has, next string }{
		{"plain", "(id int AUTO_INCREMENT PRIMARY KEY, n int)", "(1, 1), (5, 5), (77, 0)", "[[0 0] [1 1] [5 5]]", "6"},
		{"later", "(n int, g int AS (n + 1) STORED, id bigint NOT NULL AUTO_INCREMENT COMMENT 'AUTO_INCREMENT=9', KEY (id)) COMMENT 'AUTO_INCREMENT=9'", "(1, 1), (5, 5), (77, 0)", "[[0 0] [1 1] [5 5]]", "6"},
		{"negative", "(id int AUTO_INCREMENT PRIMARY KEY, n int)", "(-3, 3), (5, 5), (77, 0)", "[[-3 3] [0 0] [5 5]]", "6"},
	}
	fill := func(t *testing.T, s db.Session, i int) {
		x := tables[i]
		runScript(t, s, "CREATE TABLE "+x.name+" "+x.ddl+"; INSERT INTO "+x.name+" (id, n) VALUES "+x.rows+"; UPDATE "+x.name+" SET id = 0 WHERE id = 77")
		if x.name == "plain" || x.name == "negative" { // the counter is at 78, a copy's follows its rows
			runScript(t, s, "ALTER TABLE "+x.name+" AUTO_INCREMENT = 1")
		}
	}
	next := func(t *testing.T, s db.Session, table, want string) {
		t.Helper()
		exec(t, s, "INSERT INTO "+table+" (n) VALUES (99)")
		if got := fmt.Sprint(exec(t, s, "SELECT id FROM "+table+" WHERE n = 99").Rows); got != "[["+want+"]]" {
			t.Errorf("%s: the next number is %s, want %s", table, got, want)
		}
	}
	for si, e := range servers {
		t.Run(e[0], func(t *testing.T) {
			s, _ := open(t, e)
			clone := func(t *testing.T, from, to, data string) []db.Statement {
				st, err := s.PlanAdmin(db.OpClone, ref(from), map[string]string{"new_name": to, "with_data": data})
				if err != nil {
					t.Fatal(err)
				}
				return st
			}
			send := func(t *testing.T, st []db.Statement) {
				t.Helper()
				was := state(t, s)
				if err := s.Apply(ctx, st); err != nil {
					t.Fatal(err)
				}
				if now := state(t, s); now != was {
					t.Errorf("the session was %s and is %s", was, now)
				}
			}
			for i, x := range tables {
				t.Run(x.name, func(t *testing.T) {
					fill(t, s, i)
					send(t, clone(t, x.name, x.name+"_c", "true"))
					if got := rows(t, s, x.name+"_c"); got != x.has {
						t.Errorf("the clone has %s, want %s", got, x.has)
					}
					next(t, s, x.name+"_c", x.next)
					send(t, clone(t, x.name, x.name+"_s", "")) // its rows say nothing about where it began
					next(t, s, x.name+"_s", "1")

					other, _ := open(t, servers[1-si])
					for _, whole := range []bool{true, false} { // or a page
						o, err := export.ForTable(ctx, s, ref(x.name), export.Options{Format: "sql", Dialect: "mysql"})
						if err != nil {
							t.Fatal(err)
						}
						runScript(t, other, "DROP TABLE IF EXISTS "+x.name+"; CREATE TABLE "+x.name+" "+x.ddl) // the DDL of one server is not for the other
						var file bytes.Buffer
						if whole {
							err = export.Table(ctx, s, ref(x.name), db.FilterSet{}, o, &file, nil)
						} else {
							o.Columns = []string{"n", "id"}
							var page *db.Result
							if page, err = s.Rows(ctx, db.RowQuery{ObjRef: ref(x.name)}); err == nil {
								err = export.Write(&file, page, o)
							}
						}
						if err != nil {
							t.Fatal(err)
						}
						if !strings.HasPrefix(file.String(), db.KeepZero+";\n") || !strings.HasSuffix(file.String(), db.KeepZeroEnd+";\n") {
							t.Errorf("the file:\n%s", file.String())
						}
						was := state(t, other)
						if err := importer.Run(ctx, other, &file, importer.Options{Source: "sql"}, nil); err != nil {
							t.Fatal(err)
						}
						if got := rows(t, other, x.name); got != x.has {
							t.Errorf("the other server has %s, want %s", got, x.has)
						}
						if now := state(t, other); now != was {
							t.Errorf("the session was %s and is %s", was, now)
						}
					}

					// a data diff brings the row over, and an undo of its delete brings it back
					read := func(table string) *db.Result {
						r, err := s.Rows(ctx, db.RowQuery{ObjRef: ref(table)})
						if err != nil {
							t.Fatal(err)
						}
						return r
					}
					cols, err := s.Columns(ctx, ref(x.name))
					if err != nil {
						t.Fatal(err)
					}
					exec(t, s, "DELETE FROM "+x.name+"_c")
					changes, _, err := DataDiffChecked(read(x.name+"_c"), read(x.name), []string{"id"}, "mysql", cols)
					if err != nil {
						t.Fatal(err)
					}
					for i := range changes {
						changes[i].ObjRef = ref(x.name + "_c")
					}
					st, err := s.Plan(changes)
					if err != nil {
						t.Fatal(err)
					}
					if n := len(slices.DeleteFunc(slices.Clone(st), func(x db.Statement) bool { return x.Text != db.KeepZero })); n != 1 || len(st) != 5 {
						t.Errorf("%d of %d statements set the mode, for one row with a 0", n, len(st))
					}
					send(t, st)
					if got := rows(t, s, x.name+"_c"); got != x.has {
						t.Errorf("after the data diff %s, want %s", got, x.has)
					}
					if x.name == "later" { // no primary key: such a commit is not undone
						return
					}
					del := []db.Change{{Kind: db.Delete, ObjRef: ref(x.name), Key: []db.KeyVal{{Col: "id", Val: int64(0)}}}}
					if st, err = s.Plan(del); err != nil {
						t.Fatal(err)
					}
					rec := commitlog.Before(ctx, s, del, false)
					send(t, st)
					rec.After(ctx, s)
					undo, _, err := commitlog.Undo(ctx, s, store.HistoryEntry{Database: s.CurrentDatabase(), Source: "gui", Original: rec.String()})
					if err != nil {
						t.Fatal(err)
					}
					if st, err = s.Plan(undo); err != nil {
						t.Fatal(err)
					}
					send(t, st)
					if got := rows(t, s, x.name); got != x.has {
						t.Errorf("after the undo %s, want %s", got, x.has)
					}
				})
			}
			t.Run("start", func(t *testing.T) {
				runScript(t, s, "CREATE TABLE began (id int AUTO_INCREMENT PRIMARY KEY COMMENT 'x', n int) AUTO_INCREMENT = 100 COMMENT 'AUTO_INCREMENT=7'")
				for _, data := range []string{"", "true"} { // no row is copied either way
					send(t, clone(t, "began", "began_c"+data, data))
					next(t, s, "began_c"+data, "100")
				}
			})
			t.Run("a new row", func(t *testing.T) { // a 0 typed or duplicated there still asks for a number
				st, err := s.Plan([]db.Change{{Kind: db.Insert, ObjRef: ref("plain"), Set: []db.KeyVal{{Col: "id", Val: int64(0)}, {Col: "n", Val: int64(8)}}}})
				if err != nil || len(st) != 1 {
					t.Errorf("%v %v", st, err)
				}
			})
			t.Run("a failure", func(t *testing.T) { // the row 0 is there already
				st, err := s.Plan([]db.Change{{Kind: db.Insert, KeepIdentity: true, ObjRef: ref("plain"), Set: []db.KeyVal{{Col: "id", Val: int64(0)}}}})
				if err != nil || len(st) != 3 {
					t.Fatal(st, err)
				}
				mode := func(s db.Session) string {
					return fmt.Sprint(exec(t, s, "SELECT @@SESSION.sql_mode, @manydb_sql_mode").Rows)
				}
				was := mode(s)
				if err := s.Apply(ctx, st); err == nil {
					t.Error("a second row 0 was taken")
				}
				for range 3 {
					if now := mode(s); now != was {
						t.Errorf("the mode was %s and is %s", was, now)
					}
				}
				pin, err := s.(db.Pinner).Pin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer pin.Close()
				exec(t, pin, "SET SESSION sql_mode = 'ANSI_QUOTES'")
				was = state(t, pin)
				if err := pin.Apply(ctx, st); err == nil {
					t.Error("a second row 0 was taken")
				}
				if now := state(t, pin); now != was {
					t.Errorf("pinned: the session was %s and is %s", was, now)
				}
				c := clone(t, "plain", "plain_f", "true")
				if err := s.Apply(ctx, append(c[:2:2], db.Statement{Text: "INSERT INTO nowhere VALUES (1)"}, c[3])); err == nil {
					t.Error("the statement in the middle did not fail")
				}
				for range 3 {
					if now := mode(s); !strings.Contains(now, "nil") || strings.Contains(now, "NO_AUTO_VALUE") {
						t.Errorf("the mode is %s", now)
					}
				}
			})
			t.Run("no transactions", func(t *testing.T) { // the row 0 stays, and counts as saved
				runScript(t, s, "CREATE TABLE loose (id int AUTO_INCREMENT PRIMARY KEY, n int) ENGINE = MyISAM; INSERT INTO loose VALUES (4, 4)")
				var cs []db.Change
				for _, id := range []int64{0, 4} {
					cs = append(cs, db.Change{Kind: db.Insert, KeepIdentity: true, ObjRef: ref("loose"), Set: []db.KeyVal{{Col: "id", Val: id}}})
				}
				st, err := s.Plan(cs)
				if err != nil {
					t.Fatal(err)
				}
				if saved := db.SavedChanges(st, s.Apply(ctx, st)); !slices.Equal(saved, []bool{true, false}) {
					t.Errorf("saved: %v", saved)
				}
			})
		})
	}
}
