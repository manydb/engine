package web

import (
	"fmt"
	"manydb/internal/config"
	"strings"
	"testing"
)

func TestExplainCurrentStatement(t *testing.T) {
	e := newEnv(t, "")
	id := e.open()
	x := e.ok("POST", "/api/sessions/"+id+"/explain", map[string]any{"text": "select 1; select * from t", "current": true, "offset": 15})
	if !strings.Contains(x["statement"].(string), "select * from t") || strings.Contains(x["statement"].(string), "select 1") {
		t.Fatalf("explain at the cursor: %v", x)
	}
}

// The dialog gets the CREATE INDEX to review; nothing but EXPLAIN is sent.
func TestExplainSuggestsIndex(t *testing.T) {
	e := newEnv(t, "")
	id := e.open()
	path := "/api/sessions/" + id + "/explain"
	if x := e.ok("POST", path, map[string]any{"text": "select * from t"}); len(x["suggestions"].([]any)) != 0 || x["noSuggestion"] == "" {
		t.Errorf("no suggestion: %v", x)
	}
	e.fake.plan = func(q string) string {
		rows := "1000000"
		if strings.Contains(q, "WHERE") {
			rows = "10"
		}
		return `[{"Plan":{"Node Type":"Seq Scan","Schema":"public","Relation Name":"t","Alias":"t","Plan Rows":` + rows + `,"Filter":"(t.id = 5)"}}]`
	}
	x := e.ok("POST", path, map[string]any{"text": "select * from t WHERE id = 5"})
	l := x["suggestions"].([]any)
	if len(l) != 1 || l[0].(map[string]any)["sql"] != `CREATE INDEX "t_id_idx" ON "public"."t" ("id");` || !strings.Contains(x["indexNote"].(string), "may help") {
		t.Fatalf("%v", x)
	}
	for _, q := range e.fake.execs {
		if !strings.HasPrefix(q, "EXPLAIN (FORMAT JSON, VERBOSE, ANALYZE false) ") {
			t.Errorf("ran %s", q)
		}
	}
	// the plan is shown although the suggestions fail
	e.fake.plan = func(q string) string {
		if strings.Contains(q, "SELECT 1") {
			return "nonsense"
		}
		return `[{"Plan":{"Node Type":"Seq Scan","Schema":"public","Relation Name":"t","Alias":"t","Plan Rows":5,"Filter":"(t.id = 5)"}}]`
	}
	if x := e.ok("POST", path, map[string]any{"text": "select * from t WHERE id = 5"}); len(x["nodes"].([]any)) != 1 {
		t.Errorf("%v", x)
	}
}

func TestExplainNeverSendsAnalyze(t *testing.T) {
	e := newEnv(t, "safe1")
	id := e.open()
	code, r := e.call("POST", "/api/sessions/"+id+"/explain", map[string]any{"text": "ANALYZE DELETE FROM t"}, "tok")
	if msg, _ := r["error"].(string); code != 400 || !strings.Contains(msg, "ANALYZE") {
		t.Fatalf("%d %v", code, r)
	}
	if len(e.fake.execs) != 0 {
		t.Fatalf("sent: %v", e.fake.execs)
	}
}

// The answer to a statement with parameters is the question for their values; with query_params off only when the server refuses it.
func TestExplainAsksForParameters(t *testing.T) {
	for _, on := range []bool{true, false} {
		e := newEnvCfg(t, "", func(c *config.Config) { c.Editor.QueryParams = on })
		id := e.open()
		e.fake.plan = func(q string) string {
			if strings.Contains(q, ":n") {
				return ""
			}
			return `[{"Plan":{"Node Type":"Seq Scan"}}]`
		}
		body := map[string]any{"text": "delete from a where b = :b; select :n", "current": true, "offset": 35}
		before := len(e.fake.execs)
		code, out := e.call("POST", "/api/sessions/"+id+"/explain", body, "tok")
		if refused, _ := out["refused"].(bool); code != 422 || fmt.Sprint(out["params"]) != "[n]" || refused == on || len(e.fake.execs)-before != map[bool]int{true: 0, false: 1}[on] {
			t.Fatalf("query_params %v: %d %v, sent %q", on, code, out, e.fake.execs[before:])
		}
		// the format of the last run alone does not ask before the server refuses
		body["paramFormat"] = "at"
		if code, out := e.call("POST", "/api/sessions/"+id+"/explain", body, "tok"); code != 400 || out["params"] != nil {
			t.Fatalf("query_params %v, a format without parameters: %d %v", on, code, out)
		}
		delete(body, "paramFormat")
		body["vars"] = map[string]string{"n": "it's"}
		if x := e.ok("POST", "/api/sessions/"+id+"/explain", body); !strings.HasSuffix(x["statement"].(string), "select 'it''s'") {
			t.Fatalf("explained %v", x)
		}
	}
	e := newEnv(t, "")
	id := e.open()
	e.fake.plan = func(string) string { return "" }
	if code, out := e.call("POST", "/api/sessions/"+id+"/explain", map[string]any{"text": "select 1"}, "tok"); code != 400 || out["error"] != "the plan was refused" {
		t.Fatalf("no parameters: %d %v", code, out)
	}
}
