package web

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/cockroach"
	_ "manydb/internal/db/duckdb"
)

// The column form names one column, the structure editor (and the terminal's) sends the whole table: the same change is
// the same statements, for a column of the primary key as well.
func TestParityColumnFormAndStructureEditor(t *testing.T) {
	for _, c := range []struct{ name, env, url string }{
		{"sqlite", "", ""}, {"duckdb", "", ""},
		{"postgres", "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb"},
		{"mysql", "MANYDB_TEST_URL_MYSQL", "mysql://manydb:manydb@127.0.0.1:53306/manydb"},
		{"cockroach", "MANYDB_TEST_URL_COCKROACH", "cockroachdb://manydb@127.0.0.1:56257/manydb?sslmode=disable"},
	} {
		t.Run(c.name, func(t *testing.T) {
			conn := config.Connection{Driver: c.name, Database: filepath.Join(t.TempDir(), "t.db")}
			switch {
			case c.url != "":
				if os.Getenv("MANYDB_INTEGRATION") != "1" {
					t.Skip("set MANYDB_INTEGRATION=1")
				}
				url := os.Getenv(c.env)
				if url == "" {
					url = c.url
				}
				var err error
				if conn, err = config.ParseURL(url); err != nil {
					t.Fatal(err)
				}
			case c.name == "duckdb":
				if _, err := exec.LookPath("duckdb"); err != nil {
					t.Skip("the duckdb command-line tool is not installed")
				}
			}
			e, _ := realEnv(t, conn)
			p := "/api/sessions/" + e.open()
			run := func(q string) {
				t.Helper()
				if r := e.ok("POST", p+"/exec", map[string]any{"text": q})["results"].([]any)[0].(map[string]any); r["error"] != nil {
					t.Fatalf("%s: %v", q, r["error"])
				}
			}
			one, two := fmt.Sprintf("colform_a_%d", os.Getpid()), fmt.Sprintf("colform_b_%d", os.Getpid())
			for _, n := range []string{one, two} {
				defer e.call("POST", p+"/exec", map[string]any{"text": "DROP TABLE " + n}, "tok")
			}
			run("CREATE TABLE " + one + " (id int PRIMARY KEY, b int NOT NULL, v int)")
			run("CREATE TABLE " + two + " (k1 int NOT NULL, k2 int NOT NULL, v int, PRIMARY KEY (k1, k2))")
			run("INSERT INTO " + two + " VALUES (1, 2, 3)")
			sess := e.s.sessions[strings.TrimPrefix(p, "/api/sessions/")].o.Sess
			ctx := context.Background()
			for _, x := range [][3]string{{one, "id", "id_x"}, {one, "b", "b x"}, {two, "k2", "k2_x"}, {two, "k1", "K"}} {
				ref := db.ObjRef{Schema: sess.CurrentSchema(), Name: x[0], Kind: db.KindTable}
				cols, err := sess.Columns(ctx, ref)
				if err != nil {
					t.Fatal(err)
				}
				nw := db.TableDef{Schema: ref.Schema, Name: ref.Name}
				var form db.Column
				for _, c := range cols {
					if c.OrigName = c.Name; c.Name == x[1] {
						c.Name = x[2]
						form = db.Column{Name: c.Name, Type: c.Type, Nullable: c.Nullable, Default: c.Default, HasDef: c.HasDef}
					}
					if nw.Columns = append(nw.Columns, c); c.PK {
						nw.PrimaryKey = append(nw.PrimaryKey, c.Name)
					}
				}
				_, editor := e.call("POST", p+"/structure/plan", map[string]any{"new": nw}, "tok")
				code, plan := e.call("POST", p+"/plan/table", map[string]any{"ref": ref, "op": "alter_column", "column": x[1], "col": form}, "tok")
				want, got := fmt.Sprint(editor["error"], editor["statements"]), fmt.Sprint(plan["error"], plan["statements"])
				if got != want || strings.Contains(got, "PRIMARY KEY") {
					t.Errorf("%s to %s\nthe form   %s\nthe editor %s", x[1], x[2], got, want)
				}
				if code != 200 {
					continue
				}
				_, sent := e.call("POST", p+"/apply", map[string]any{"planId": plan["planId"]}, "tok")
				after, err := sess.Columns(ctx, ref)
				if i := slices.IndexFunc(after, func(c db.Column) bool { return c.Name == x[2] }); err != nil || i < 0 || after[i].PK != (x[1] != "b") {
					t.Errorf("%s to %s: %v, the table has %+v (%v)", x[1], x[2], sent, after, err)
				}
			}
		})
	}
}
