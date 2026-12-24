package web

import (
	"fmt"
	"manydb/internal/config"
	"manydb/internal/db"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDataTools(t *testing.T) {
	e := newEnv(t, "alert1")
	id := e.open()
	stmts := func(p map[string]any) []string {
		var out []string
		for _, x := range p["statements"].([]any) {
			out = append(out, x.(map[string]any)["display"].(string))
		}
		return out
	}

	sd := e.ok("POST", "/api/sessions/"+id+"/tools/schema-diff", map[string]any{"from": "public", "to": "other"})
	if got := strings.Join(stmts(sd), "|"); got != `CREATE t3|DROP TABLE "public"."t2"` {
		t.Fatalf("schema diff: %s", got)
	}
	if len(e.fake.applied) != 0 || sd["gate"].(map[string]any)["confirm"] != true {
		t.Fatalf("a diff only plans, and the plan is gated: %v", sd)
	}
	if sd["ask"] != "This drops 1 table. This cannot be undone." {
		t.Errorf("schema diff asks %q", sd["ask"])
	}
	if code, _ := e.call("POST", "/api/sessions/"+id+"/tools/schema-diff", map[string]any{}, "tok"); code != 400 {
		t.Fatalf("same schema: %d", code)
	}

	dd := e.ok("POST", "/api/sessions/"+id+"/tools/data-diff", map[string]any{"from": map[string]string{"Name": "t1"}, "to": map[string]string{"Name": "d2"}})
	if dd["changes"] != float64(2) || len(stmts(dd)) != 2 {
		t.Fatalf("data diff: %v", dd)
	}
	if dd["ask"] != "This deletes 1 row. This cannot be undone." { // whatever its statement looks like
		t.Errorf("data diff asks %q for %v", dd["ask"], stmts(dd))
	}
	if dd["done"] != "data diff: 1 updated, 1 deleted" && dd["done"] != "data diff: 1 inserted, 1 deleted" {
		t.Errorf("data diff is announced as %q", dd["done"])
	}
	same := e.ok("POST", "/api/sessions/"+id+"/tools/data-diff", map[string]any{"from": map[string]string{"Name": "d2"}, "to": map[string]string{"Name": "d2"}})
	if same["changes"] != float64(0) {
		t.Fatalf("identical tables: %v", same)
	}

	bu := e.ok("POST", "/api/sessions/"+id+"/tools/bulk-update", map[string]any{
		"ref": map[string]string{"Name": "t1"}, "set": []map[string]any{{"col": "name", "val": "x"}},
		"filters": map[string]any{"Filters": []map[string]any{{"Column": "id", "Op": "=", "Value": "1", "Enabled": true}}},
	})
	if s := stmts(bu); len(s) != 1 || !strings.HasPrefix(s[0], "UPDATE") || !strings.Contains(s[0], "WHERE") {
		t.Fatalf("bulk update: %v", bu)
	}
	if code, _ := e.call("POST", "/api/sessions/"+id+"/tools/bulk-update", map[string]any{"ref": map[string]string{"Name": "t1"}, "set": []map[string]any{{"col": "name", "val": "x"}}}, "tok"); code != 400 {
		t.Fatalf("no filter must be refused: %d", code)
	}

	fr := e.ok("POST", "/api/sessions/"+id+"/tools/fake-rows", map[string]any{"ref": map[string]string{"Name": "t1"}, "n": 3, "seed": 7})
	if len(stmts(fr)) != 3 || fr["seed"] != float64(7) {
		t.Fatalf("fake rows: %v", fr)
	}
	many := e.ok("POST", "/api/sessions/"+id+"/tools/fake-rows", map[string]any{"ref": map[string]string{"Name": "t1"}, "n": 101, "seed": 7})
	if fr["ask"] != "" || many["ask"] != "A large batch: check the preview before applying." {
		t.Errorf("fake rows ask %q, 101 of them %q", fr["ask"], many["ask"])
	}
	if code, _ := e.call("POST", "/api/sessions/"+id+"/tools/fake-rows", map[string]any{"ref": map[string]string{"Name": "t1"}, "n": 0}, "tok"); code != 400 {
		t.Fatalf("n=0: %d", code)
	}
	if len(e.fake.applied) != 0 {
		t.Fatal("tools must never apply by themselves")
	}
}

func TestDataDiffRefusesTruncatedRead(t *testing.T) {
	// t1 has 3 rows: a limit of 2 cuts it (a limit of 3 holds it whole, P2-082)
	e := newEnvCfg(t, "", func(c *config.Config) { c.General.RowLimit = 2 })
	id := e.open()
	code, out := e.call("POST", "/api/sessions/"+id+"/tools/data-diff", map[string]any{"from": map[string]string{"Name": "t1"}, "to": map[string]string{"Name": "d2"}}, "tok")
	if code != 400 || !strings.Contains(out["error"].(string), "row limit") {
		t.Errorf("%d %v", code, out)
	}
}

// A diff previewed as an up and a down file: nothing is written before saving, the browser cannot pick the folder, a
// preview is saved once, and the numbers continue from the folder.
func TestMigrationFiles(t *testing.T) {
	dir := t.TempDir()
	e := newEnvCfg(t, "", func(c *config.Config) { c.General.MigrationsDir = dir })
	id := e.open()
	base := "/api/sessions/" + id + "/tools/migration"
	os.WriteFile(filepath.Join(dir, "007_mine.sql"), []byte("mine"), 0o600)
	files := func() (out []string) {
		es, _ := os.ReadDir(dir)
		for _, x := range es {
			out = append(out, x.Name())
		}
		return
	}
	p := e.ok("POST", base, map[string]any{"from": "public", "to": "other", "drops": true})
	up, down := p["up"].(map[string]any), p["down"].(map[string]any)
	if !strings.Contains(up["text"].(string), "CREATE t3;") || !strings.Contains(up["text"].(string), `-- LOSES DATA: table "t2"`) || !strings.Contains(up["summary"].(string), "LOSES DATA") {
		t.Errorf("up: %v", up)
	}
	if !strings.Contains(down["text"].(string), "CREATE t2;") || !strings.Contains(down["text"].(string), `DROP TABLE "public"."t3"`) {
		t.Errorf("down: %v", down)
	}
	if p["folder"] != dir || p["style"] != "numbered" || len(files()) != 1 || len(e.fake.applied) != 0 {
		t.Fatalf("a preview writes nothing: %v %v", p, files())
	}
	if code, _ := e.call("POST", base+"/save", map[string]any{"id": p["id"], "name": "x", "style": "roman"}, "tok"); code != 400 {
		t.Errorf("unknown numbering: %d", code)
	}
	s := e.ok("POST", base+"/save", map[string]any{"id": p["id"], "name": "../../Add t3", "style": "numbered", "folder": "/tmp"}) // a refused save keeps the preview
	if s["up"] != filepath.Join(dir, "008_add_t3.up.sql") || s["down"] != filepath.Join(dir, "008_add_t3.down.sql") {
		t.Fatalf("saved %v", s)
	}
	if b, err := os.ReadFile(s["up"].(string)); err != nil || string(b) != up["text"] {
		t.Errorf("the file is not the preview: %v", err)
	}
	if code, _ := e.call("POST", base+"/save", map[string]any{"id": p["id"], "name": "x", "style": "numbered"}, "tok"); code != 400 || len(files()) != 3 {
		t.Errorf("a preview is saved once: %d %v", code, files())
	}
	if !e.s.revealable(s["up"].(string)) || e.s.revealable(filepath.Join(dir, "007_mine.sql")) {
		t.Error("only the files saved here can be revealed")
	}
	if p = e.ok("POST", base, map[string]any{"from": "public", "to": "other"}); strings.Contains(p["up"].(map[string]any)["text"].(string), "DROP TABLE") || p["kept"].([]any)[0] != "t2" {
		t.Errorf("without drops t2 stays: %v", p)
	}
	if code, _ := e.call("POST", base, map[string]any{"from": "public", "to": "nope"}, "tok"); code != 400 {
		t.Errorf("unknown schema: %d", code)
	}
}

// TO can be in another saved connection of the same SQL family, which is how engines without schemas compare.
func TestSchemaDiffWithConnection(t *testing.T) {
	e := newEnv(t, "")
	e.s.o.Conns = append(e.s.o.Conns, config.Connection{Name: "c2", Driver: config.Postgres}, config.Connection{Name: "my", Driver: config.MySQL},
		config.Connection{Name: "asks", Driver: config.Postgres, Password: config.PasswordAsk})
	id := e.open()
	path := "/api/sessions/" + id + "/tools/schema-diff"
	if c := e.ok("GET", path, nil)["connections"].([]any); len(c) != 1 || c[0] != "c2" {
		t.Errorf("targets %v", c)
	}
	if p := e.ok("POST", path, map[string]any{"from": "public", "with": "c2", "to": "other"}); len(p["statements"].([]any)) != 2 {
		t.Errorf("diff %v", p)
	}
	if p := e.ok("POST", path, map[string]any{"from": "public", "with": "c2"}); len(p["statements"].([]any)) != 0 || !strings.Contains(fmt.Sprint(p["same"]), "No differences: the two schemas have the same structure. Not compared: CHECK constraints, triggers") { // the same schema name elsewhere is a fair comparison
		t.Errorf("same %v", p)
	}
	if p := e.ok("POST", path, map[string]any{"from": "public", "with": "c2", "to": "other", "text": true}); !strings.HasPrefix(fmt.Sprint(p["text"]), "-- schema diff: ") || p["planId"] != nil { // as in the terminal
		t.Errorf("text %v", p)
	}
	for _, with := range []string{"my", "asks", "nope"} {
		if code, _ := e.call("POST", path, map[string]any{"from": "public", "with": with, "to": "other"}, "tok"); code < 400 || code >= 500 {
			t.Errorf("%s: %d", with, code)
		}
	}
}

// #69: a bulk update converts typed values like a cell edit does.
func TestBulkUpdateTypesValues(t *testing.T) {
	e := newEnv(t, "")
	e.fake.capsFn = func() db.Capabilities { return db.Capabilities{Dialect: "mysql", Editor: "sql", Transactions: true} }
	id := e.open()
	body := func(val string) map[string]any {
		return map[string]any{"ref": map[string]string{"Name": "bits"}, "set": []map[string]any{{"col": "flags", "val": val}},
			"filters": map[string]any{"Filters": []map[string]any{{"Column": "id", "Op": "=", "Value": "1", "Enabled": true}}}}
	}
	if out := e.ok("POST", "/api/sessions/"+id+"/tools/bulk-update", body("6")); !strings.Contains(fmt.Sprint(out["statements"]), "`flags` = 6 ") {
		t.Errorf("%v", out)
	}
	if code, out := e.call("POST", "/api/sessions/"+id+"/tools/bulk-update", body("abc"), "tok"); code != 400 {
		t.Errorf("abc for a BIT column: %d %v", code, out)
	}
}

// A bulk update and the shown WHERE match the rows the grid shows: the blanks of an Oracle CHAR do not count in either.
func TestBulkUpdateOfOracleChar(t *testing.T) {
	e := newEnv(t, "")
	e.fake.capsFn = func() db.Capabilities { return db.Capabilities{Dialect: "oracle", Editor: "sql", Transactions: true} }
	id := e.open()
	for col, want := range map[string]string{"c": `"c" <> CAST('ab' AS CHAR(2000))`, "v": `"v" <> 'ab'`} {
		body := map[string]any{"ref": map[string]string{"Name": "chars"}, "set": []map[string]any{{"col": "v", "val": "x"}},
			"filters": map[string]any{"Filters": []map[string]any{{"Column": col, "Op": "<>", "Value": "ab", "Enabled": true}}}}
		if out := e.ok("POST", "/api/sessions/"+id+"/tools/bulk-update", body); !strings.Contains(fmt.Sprint(out["statements"]), "WHERE "+want) {
			t.Errorf("bulk update: %v, want %s", out["statements"], want)
		}
		if out := e.ok("POST", "/api/sessions/"+id+"/filters/sql", body); out["where"] != want {
			t.Errorf("filter SQL: %v, want %s", out["where"], want)
		}
	}
}

// The page reads the open tables again that these statements name (#947).
func TestWritesOf(t *testing.T) {
	caps := db.Capabilities{Dialect: "postgres"}
	for _, c := range []struct {
		ran    []string
		want   string
		undone bool
	}{
		{[]string{"SELECT * FROM t"}, "", false}, {[]string{"SELECT 1", "UPDATE t SET a = 1", "DELETE FROM u"}, "UPDATE t SET a = 1|DELETE FROM u", false},
		{[]string{"BEGIN", "UPDATE t SET a = 1", "ROLLBACK", "UPDATE u SET a = 1"}, "UPDATE u SET a = 1", true}, {[]string{"UPDATE t SET a = 1", "UPDATE t SET a = 1"}, "UPDATE t SET a = 1", false},
	} {
		got, undone := writesOf(caps, c.ran)
		if strings.Join(got, "|") != c.want || undone != c.undone {
			t.Errorf("%q: %q %v", c.ran, got, undone)
		}
	}
	if got, _ := writesOf(caps, []string{"INSERT INTO t VALUES ('" + strings.Repeat("é", 5000) + "')"}); len(got) != 1 || len(got[0]) > 2000 || !strings.HasPrefix(got[0], "INSERT INTO t ") {
		t.Errorf("a long statement: %d, %.40q", len(got), got)
	}
}
