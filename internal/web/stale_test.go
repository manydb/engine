package web

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

// Two pages load the same row, of a table or of a query, and save the same column one after the other (#505).
func TestStaleSaveIsRefusedAndNamed(t *testing.T) {
	for _, mode := range []string{db.CheckEdited, db.CheckOff} {
		for _, from := range []string{"table", "query"} {
			t.Run(mode+" "+from, func(t *testing.T) {
				e, _ := realEnv(t, config.Connection{Driver: "sqlite", Database: filepath.Join(t.TempDir(), "t.db")})
				e.s.o.Cfg.Table.CheckChanged = mode
				p := "/api/sessions/" + e.open()
				exec := func(q string) map[string]any {
					t.Helper()
					r := e.ok("POST", p+"/exec", map[string]any{"text": q})["results"].([]any)[0].(map[string]any)
					if r["error"] != nil {
						t.Fatalf("%s: %v", q, r["error"])
					}
					return r
				}
				exec("CREATE TABLE orders (id INTEGER PRIMARY KEY, total NUMERIC, note TEXT)")
				exec("INSERT INTO orders VALUES (1, 10, 'a'), (2, 20, 'b')")
				load := func() any {
					t.Helper()
					if from == "query" {
						return exec("SELECT * FROM orders ORDER BY id")["resultId"]
					}
					return e.ok("POST", p+"/rows", map[string]any{"ref": map[string]string{"Schema": "main", "Name": "orders", "Kind": "table"}})["resultId"]
				}
				save := func(rid any, col, v string) (int, map[string]any) {
					t.Helper()
					pl := e.ok("POST", p+"/plan", map[string]any{"resultId": rid, "updates": []any{map[string]any{"row": 1, "set": map[string]any{col: v}}}})
					return e.call("POST", p+"/apply", map[string]any{"planId": pl["planId"], "confirmed": true}, "tok")
				}
				one, two, three := load(), load(), load()
				if code, out := save(one, "total", "999.99"); code != 200 {
					t.Fatal(out)
				}
				code, out := save(two, "total", "21")
				if mode == db.CheckOff {
					if code != 200 {
						t.Errorf("off: %v", out)
					}
					return
				}
				st, _ := out["stale"].(map[string]any)
				if code != 400 || st == nil || fmt.Sprint(st["columns"]) != "[total]" || st["change"] != 1.0 || !strings.HasPrefix(fmt.Sprint(st["message"]), "total of orders id=2 was changed by someone else") || out["partial"] != false {
					t.Errorf("%d %v", code, out)
				}
				if !strings.Contains(fmt.Sprint(out["error"]), "was changed by someone else") { // all that an older page shows
					t.Errorf("%v", out["error"])
				}
				if code, out := save(three, "note", "mine"); code != 200 {
					t.Errorf("another column: %v", out)
				}
				if got := fmt.Sprint(exec("SELECT total, note FROM orders WHERE id = 2")["cells"]); got != "[[999.99 mine]]" {
					t.Errorf("%s", got)
				}
			})
		}
	}
}
