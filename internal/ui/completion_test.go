package ui

import (
	"maps"
	"strings"
	"testing"

	"manydb/internal/config"
)

func TestM5AliasAwareComplete(t *testing.T) {
	if got := aliasesIn("select c.id from public.customers c join orders as o on o.cid = c.id where x"); got["c"] != "public.customers" || got["o"] != "orders" || got["where"] != "" {
		t.Fatalf("aliases %v", got)
	}
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	q := h.a.ws().tab().(*queryTab)
	q.cols["customers"] = []string{"id", "name"}
	q.ed.SetText("select c.na from customers c")
	q.ed.move(0, 11, false)
	got := q.complete("c.na")
	if len(got) == 0 || got[0].Text != "name" {
		t.Fatalf("complete %+v", got)
	}
}

// #12: every table of a comma-separated FROM resolves, not only the first.
func TestAliasesInCommaSeparatedFrom(t *testing.T) {
	for sql, want := range map[string]map[string]string{
		"select * from customers c, orders o where c.id = o.cid":           {"c": "customers", "o": "orders"},
		"select * from customers, app.orders as o, \"Items\" i order by 1": {"o": "app.orders", "i": "items"},
		"select * from (select a, b from inner_t t) s, orders o":           {"t": "inner_t", "o": "orders"},
		"select * from a x join b y on x.id = y.id, c z where 1 in (1, 2)": {"x": "a", "y": "b", "z": "c"},
		"select * from a x /* , no n */, b y -- , no m":                    {"x": "a", "y": "b"},
		"update a x, b y set x.n = 1, y.m = 2":                             {"x": "a", "y": "b"},
		"select extract(year from d), n from t x":                          {"x": "t"},
		"insert into a select p, q from b y":                               {"y": "b"},
		"select * from a x, ":                                              {"x": "a"},
	} {
		if got := aliasesIn(sql); !maps.Equal(got, want) {
			t.Errorf("%s: %v, want %v", sql, got, want)
		}
	}
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	q := h.queryTab()
	q.ed.SetText("select o. from customers c, orders o")
	h.pump(q.prefetch()) // the second table's columns are loaded too
	q.ed.move(0, 9, false)
	if got := q.complete("o."); len(got) == 0 || got[0].Kind != "column" {
		t.Fatalf("no columns for the second table's alias: %+v", got)
	}
}

// T-P1-02: accepting a completion after schema. or alias. keeps the qualifier, and alias. resolves with its schema.
func TestM18CompletionKeepsQualifier(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	q := h.a.ws().tab().(*queryTab)
	q.cols["app.customers"] = []string{"id", "city"}
	q.cols["customers"] = []string{"id", "meta"} // the sidebar schema's customers: must not be offered for app.customers c
	q.ed.SetText("select c.ci from app.customers c")
	q.ed.move(0, 12, false)
	if got := q.complete("c.ci"); len(got) == 0 || got[0].Text != "city" {
		t.Fatalf("alias of app.customers: %+v", got)
	}
	q.ed.SetText("select count(*) from public.cus")
	q.ed.move(0, 31, false)
	if !q.ed.openComplete() {
		t.Fatal("no completion for public.cus")
	}
	q.ed.acceptComplete()
	if got := strings.TrimSpace(q.ed.Text()); got != "select count(*) from public.customers" {
		t.Fatalf("schema. dropped: %q", got)
	}
	q.ed.SetText("select c. from app.customers c")
	q.ed.move(0, 9, false)
	if !q.ed.openComplete() {
		t.Fatal("no completion for c.")
	}
	q.ed.acceptComplete()
	if got := q.ed.Text(); !strings.HasPrefix(got, "select c.id") {
		t.Fatalf("alias dropped: %q", got)
	}
}

func TestM6MongoMethodSuggestions(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.dialect = "mongo"
	h.connect()
	h.prefix("e")
	got := h.queryTab().complete("db.users.fi")
	names := map[string]bool{}
	for _, c := range got {
		names[c.Text] = true
	}
	if !names["find"] || !names["findOne"] {
		t.Fatalf("suggestions %+v", got)
	}
	if len(mongoMethodCandidates("db.users")) != len(mongoMethods) || mongoMethodCandidates("users") != nil {
		t.Fatal("methods follow db.<collection>. only")
	}
}

// add_space puts a space after tables and views only: a comma, a bracket or a dot often follows anything else.
func TestAddSpaceAfterTables(t *testing.T) {
	for _, on := range []bool{true, false} {
		h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.Editor.AddSpace = on })
		h.connect()
		h.prefix("e")
		q := h.queryTab()
		for _, c := range []struct {
			kind  string
			space bool
		}{{"table", true}, {"view", true}, {"matview", true}, {"column", false}, {"function", false}, {"keyword", false}, {"method", false}, {"sequence", false}, {"saved", false}, {"snippet", false}} {
			q.ed.SetText("")
			q.ed.ac.items, q.ed.ac.sel = []Candidate{{Text: "X", Kind: c.kind}}, 0
			q.ed.acceptComplete()
			if got := strings.HasSuffix(q.ed.Text(), " "); got != (c.space && on) {
				t.Errorf("add_space %v, %s: %q", on, c.kind, q.ed.Text())
			}
		}
	}
}

// The words of the MongoDB shell keep their case, whatever [editor] uppercase_keywords says.
func TestMongoWordsKeepTheirCase(t *testing.T) {
	for _, upper := range []bool{true, false} {
		h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.Editor.UppercaseKeywords = upper })
		h.fake.dialect = "mongo"
		h.connect()
		h.prefix("e")
		h.typeText("ISOD")
		h.press("tab")
		if got := h.queryTab().ed.Text(); got != "ISODate" {
			t.Errorf("uppercase_keywords %v: %q", upper, got)
		}
	}
}
