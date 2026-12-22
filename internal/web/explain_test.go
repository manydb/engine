package web

import (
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
