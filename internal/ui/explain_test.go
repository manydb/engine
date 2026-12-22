package ui

import (
	"strings"
	"testing"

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
