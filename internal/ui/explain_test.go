package ui

import (
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/tools"
)

// bigTable plans a filter that keeps ten of a million customers.
func bigTable(explain string) string {
	rows := "1000000"
	if strings.Contains(explain, "WHERE") {
		rows = "10"
	}
	return `[{"Plan":{"Node Type":"Seq Scan","Schema":"public","Relation Name":"customers","Alias":"customers","Total Cost":1.5,"Plan Rows":` + rows + `,"Filter":"(customers.name = 'x'::text)"}}]`
}

func TestExplainSuggestsIndex(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.fake.plan = bigTable
	h.prefix("e")
	h.typeText("select * from customers WHERE name = 'x'")
	h.run("explain")
	h.want("Index suggestions")
	h.want("The query reads all of customers (about 1,000,000 rows)")
	h.want(`CREATE INDEX "customers_name_idx" ON "public"."customers" ("name");`)
	h.want("CREATE INDEX CONCURRENTLY does not")
	h.press("o")
	h.want("-- The query reads all of customers")
	for _, q := range h.fake.execs {
		if strings.Contains(q, "CREATE INDEX") {
			t.Errorf("ran %s", q)
		}
	}
	if len(h.fake.applied) != 0 {
		t.Errorf("applied %v", h.fake.applied)
	}
}

func TestExplainWithoutSuggestion(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	h.typeText("select * from customers")
	h.run("explain")
	h.want("none: " + tools.NoSuggestion)
	h.press("o") // nothing to open
	h.want("Hash Join")
}

func TestM5ExplainShowsTree(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	h.typeText("select * from customers")
	h.run("explain")
	h.want("Explain")
	h.want("Hash Join")
	h.want("Seq Scan")
	if !strings.Contains(h.fake.execs[len(h.fake.execs)-1], "EXPLAIN (FORMAT JSON") {
		t.Fatalf("execs %v", h.fake.execs)
	}
}

func TestExplainNeverRunsAStatement(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	h.typeText("ANALYZE DELETE FROM customers")
	before := len(h.fake.execs)
	h.run("explain")
	h.want("ANALYZE")
	h.queryTab().ed.SetText("select 1; delete from customers")
	h.queryTab().ed.SelectAll()
	h.run("explain")
	h.want("exactly one statement")
	if len(h.fake.execs) != before {
		t.Fatalf("sent %v", h.fake.execs[before:])
	}
}

// Explain asks for the values of parameters as a run does. With query_params off the server is asked first, because a
// :name may be the engine's own.
func TestExplainAsksForParameters(t *testing.T) {
	for _, on := range []bool{true, false} {
		h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.Editor.QueryParams = on })
		h.connect()
		h.fake.plan = func(explain string) string {
			if strings.Contains(explain, ":") {
				return ""
			}
			return bigTable(explain)
		}
		h.prefix("e")
		h.typeText("delete from a where b = :other;\nselect * from customers WHERE name = :n")
		h.a.ws().vars = map[string]string{"n": "Ann"} // of the last run
		before := len(h.fake.execs)
		h.run("explain")
		h.want("Variables")
		h.want("explain")
		h.wantNot("other  ")
		if n := len(h.fake.execs) - before; on && n != 0 || !on && n != 1 {
			t.Fatalf("query_params %v: sent %q before the question", on, h.fake.execs[before:])
		}
		h.press("esc")
		if on {
			h.wantNot("refused")
		} else {
			h.want("the plan was refused")
		}
		h.run("explain")
		h.press("enter")
		h.want("Index suggestions")
		sent := false
		for _, q := range h.fake.execs[before:] {
			sent = sent || strings.HasSuffix(q, "WHERE name = 'Ann'") && strings.HasPrefix(q, "EXPLAIN")
			if !strings.HasPrefix(q, "EXPLAIN") {
				t.Errorf("ran %s", q)
			}
		}
		if !sent {
			t.Errorf("query_params %v: sent %q", on, h.fake.execs[before:])
		}
		past, err := h.a.d.Hist.List(h.a.ws().conn.Name, "", 100)
		if err != nil || len(past) == 0 {
			t.Fatal(past, err)
		}
		for _, e := range past {
			if strings.Contains(e.SQL, "Ann") {
				t.Errorf("the history has the value: %s", e.SQL)
			}
		}
	}
}

// Explain starts from the format and the values a statement was last run with, whatever the settings say.
func TestExplainAsTheLastRun(t *testing.T) {
	for _, on := range []bool{true, false} {
		h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.Editor.QueryParams = on })
		h.connect()
		h.fake.plan = func(explain string) string {
			if strings.Contains(explain, "?") {
				return ""
			}
			return bigTable(explain)
		}
		h.prefix("e")
		q := h.queryTab()
		q.ed.SetText("select * from a WHERE b = ?;\nselect * from customers WHERE name = ?;")
		q.ed.SelectAll()
		h.run("variables")
		h.typeText("first")
		h.press("tab")
		h.typeText("second")
		h.press("enter")
		before := len(h.fake.execs)
		q.ed.anchor = nil
		q.ed.cur = pos{1, 3}
		h.run("explain")
		f := h.a.overlays[len(h.a.overlays)-1].(*formDlg)
		if v := f.values(); v[formatKey] != "question" || len(v) != 2 || v["1"] != "second" {
			t.Fatalf("query_params %v: fields %q", on, v)
		}
		h.press("enter")
		if last := h.fake.execs[len(h.fake.execs)-1]; len(h.fake.execs) == before || !strings.Contains(strings.Join(h.fake.execs[before:], "|"), "WHERE name = 'second'") {
			t.Fatalf("query_params %v: sent %q", on, last)
		}
		h.press("esc")
		h.run("cleanup_variables")
		if h.a.ws().varRuns != nil {
			t.Fatal("the values of the runs must be forgotten too")
		}
	}
}
