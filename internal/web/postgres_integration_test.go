package web_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"manydb/internal/config"
	"manydb/internal/store"
	"manydb/internal/web"

	_ "manydb/internal/db/postgres"
)

// Real driver, real server: open -> rows -> edit -> plan -> apply -> verify -> restore.
// Run with MANYDB_INTEGRATION=1 and `make up` (compose postgres).
func TestPostgresRoundTrip(t *testing.T) {
	sid, call := openPostgres(t)
	// a run that names no tab keeps its transaction on one connection too
	run := func(text string) map[string]any {
		return call("POST", "/api/sessions/"+sid+"/exec", map[string]any{"text": text, "confirmed": true})
	}
	run("DROP TABLE IF EXISTS web_no_tab; CREATE TABLE web_no_tab AS SELECT 1 AS id")
	run("BEGIN; DELETE FROM web_no_tab; ROLLBACK")
	if r := run("BEGIN; DELETE FROM web_no_tab"); r["rolledBack"] != true {
		t.Errorf("a transaction left open: %v", r)
	}
	b, _ := json.Marshal(run("SELECT count(*) FROM web_no_tab")["results"])
	if !bytes.Contains(b, []byte(`"cells":[["1"]]`)) {
		t.Errorf("after the rollbacks: %s, want 1 row", b)
	}
	run("DROP TABLE web_no_tab")

	ref := map[string]any{"Schema": "public", "Name": "customers", "Kind": "table"}
	name := func() string {
		r := call("POST", "/api/sessions/"+sid+"/rows", map[string]any{"ref": ref, "sort": []any{map[string]any{"Column": "id"}}})
		return *ptr(r["cells"].([]any)[0].([]any)[1])
	}
	orig := name()
	set := func(v string) {
		r := call("POST", "/api/sessions/"+sid+"/rows", map[string]any{"ref": ref, "sort": []any{map[string]any{"Column": "id"}}})
		p := call("POST", "/api/sessions/"+sid+"/plan", map[string]any{
			"resultId": r["resultId"],
			"updates":  []any{map[string]any{"row": 0, "set": map[string]any{"name": v}}},
		})
		call("POST", "/api/sessions/"+sid+"/apply", map[string]any{"planId": p["planId"]})
	}
	defer set(orig) // leave the seed data as it was
	set("web-roundtrip")
	if got := name(); got != "web-roundtrip" {
		t.Fatalf("name after apply = %q", got)
	}
}

func ptr(v any) *string { s, _ := v.(string); return &s }

// openPostgres starts the server with a session on a real PostgreSQL; call sends a request to it.
func openPostgres(t *testing.T) (sid string, call func(method, path string, body any) map[string]any) {
	t.Helper()
	if os.Getenv("MANYDB_INTEGRATION") == "" {
		t.Skip("set MANYDB_INTEGRATION=1 (and `make up`) to run")
	}
	url := os.Getenv("MANYDB_TEST_POSTGRES")
	if url == "" {
		url = "postgres://manydb:manydb@127.0.0.1:55432/manydb"
	}
	c, err := config.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	c.Name = "pg"
	dir := t.TempDir()
	st, _ := store.LoadState(dir + "/state.json")
	srv := httptest.NewServer(web.New(web.Options{
		Cfg: config.Defaults(), Conns: []config.Connection{c}, State: st, Secure: true, Token: "t",
		Hist: &store.History{Dir: dir + "/h"}, Queries: &store.Queries{Root: dir + "/q"},
	}).Handler())
	t.Cleanup(srv.Close)

	call = func(method, path string, body any) map[string]any {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, srv.URL+path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer t")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		if resp.StatusCode != 200 {
			t.Fatalf("%s %s: %d %v", method, path, resp.StatusCode, out)
		}
		return out
	}
	sid = call("POST", "/api/sessions", map[string]any{"Name": "pg"})["id"].(string)
	t.Cleanup(func() { call("DELETE", "/api/sessions/"+sid, nil) })
	return sid, call
}

// PostgreSQL folds A to Z of an unquoted name and nothing else. The edit goes to the table that was read.
func TestPostgresEditsTheTableItRead(t *testing.T) {
	sid, call := openPostgres(t)
	exec := func(q string) map[string]any {
		t.Helper()
		r := call("POST", "/api/sessions/"+sid+"/exec", map[string]any{"text": q})["results"].([]any)[0].(map[string]any)
		if r["error"] != nil {
			t.Fatalf("%s: %v", q, r["error"])
		}
		return r
	}
	for _, n := range []string{`Ünder_QA`, `"ünder_qa"`, `Заказы_QA`} {
		exec("DROP TABLE IF EXISTS " + n)
		exec("CREATE TABLE " + n + " (id int PRIMARY KEY, v text)")
		defer exec("DROP TABLE IF EXISTS " + n)
		exec("INSERT INTO " + n + " VALUES (1, 'old')")
	}
	for _, c := range [][3]string{{"SELECT * FROM Ünder_QA", "Ünder_qa", "ünder_qa"}, {"SELECT * FROM Заказы_QA", "Заказы_qa", "ünder_qa"}} {
		r := exec(c[0])
		if r["editable"] != true || r["table"].(map[string]any)["name"] != c[1] {
			t.Errorf("%s: %v %v", c[0], r["editable"], r["table"])
			continue
		}
		p := call("POST", "/api/sessions/"+sid+"/plan", map[string]any{"resultId": r["resultId"], "updates": []any{map[string]any{"row": 0, "set": map[string]any{"v": "new"}}}})
		call("POST", "/api/sessions/"+sid+"/apply", map[string]any{"planId": p["planId"]})
		for name, want := range map[string]string{c[1]: "new", c[2]: "old"} {
			if got := *ptr(exec(`SELECT v FROM "` + name + `"`)["cells"].([]any)[0].([]any)[0]); got != want {
				t.Errorf("%s: %s holds %s, want %s", c[0], name, got, want)
			}
		}
	}
}
