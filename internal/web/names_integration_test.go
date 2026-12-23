package web_test

import "testing"

// The same name in two schemas: after SET search_path the edit goes to the table the rows were read from, whether the run had a
// connection for itself only or the tab keeps one.
func TestPostgresEditsFollowTheSearchPath(t *testing.T) {
	sid, call := openPostgres(t)
	exec := func(q, tab, pin string) map[string]any {
		t.Helper()
		rs := call("POST", "/api/sessions/"+sid+"/exec", map[string]any{"text": q, "tab": tab, "pin": pin})["results"].([]any)
		r := rs[len(rs)-1].(map[string]any)
		if r["error"] != nil {
			t.Fatalf("%s: %v", q, r["error"])
		}
		return r
	}
	drop := "DROP SCHEMA IF EXISTS qa_s2 CASCADE; DROP TABLE IF EXISTS public.qa_t"
	exec(drop, "", "")
	defer exec(drop, "", "")
	exec("CREATE TABLE public.qa_t (id int PRIMARY KEY, v text); INSERT INTO public.qa_t VALUES (1, 'public'); CREATE SCHEMA qa_s2; CREATE TABLE qa_s2.qa_t (id int PRIMARY KEY, v text); INSERT INTO qa_s2.qa_t VALUES (1, 's2')", "", "")
	value := func(table string) string {
		return *ptr(exec("SELECT v FROM "+table, "", "")["cells"].([]any)[0].([]any)[0])
	}
	edit := func(r map[string]any, v string) {
		t.Helper()
		if r["editable"] != true || r["table"].(map[string]any)["schema"] != "qa_s2" {
			t.Fatalf("editable %v, table %v", r["editable"], r["table"])
		}
		p := call("POST", "/api/sessions/"+sid+"/plan", map[string]any{"resultId": r["resultId"], "updates": []any{map[string]any{"row": 0, "set": map[string]any{"v": v}}}})
		call("POST", "/api/sessions/"+sid+"/apply", map[string]any{"planId": p["planId"], "confirmed": true})
	}
	r := exec("SET search_path TO qa_s2; SELECT * FROM qa_t", "one", "")
	edit(r, "one run")
	if a, b := value("public.qa_t"), value("qa_s2.qa_t"); a != "public" || b != "one run" {
		t.Errorf("public.qa_t holds %q, qa_s2.qa_t %q", a, b)
	}
	if again := exec(r["stmt"].(string), "one", ""); *ptr(again["cells"].([]any)[0].([]any)[1]) != "one run" {
		t.Errorf("a refresh with %v reads another table", r["stmt"])
	}
	exec("BEGIN", "two", "")
	exec("SET search_path TO qa_s2", "two", "two")
	edit(exec("SELECT * FROM qa_t", "two", "two"), "in a transaction")
	exec("COMMIT", "two", "two")
	if a, b := value("public.qa_t"), value("qa_s2.qa_t"); a != "public" || b != "in a transaction" {
		t.Errorf("public.qa_t holds %q, qa_s2.qa_t %q", a, b)
	}
	exec("BEGIN", "three", "")
	exec("CREATE TEMP TABLE qa_t (id int PRIMARY KEY, v text); INSERT INTO qa_t VALUES (1, 'temporary')", "three", "three")
	if r := exec("SELECT * FROM qa_t", "three", "three"); r["editable"] == true {
		t.Errorf("the rows of a temporary table are taken for those of %v", r["table"])
	}
	exec("ROLLBACK", "three", "three")
}
