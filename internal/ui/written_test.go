package ui

import (
	"slices"
	"testing"

	"manydb/internal/db"
)

func TestNames(t *testing.T) {
	for _, c := range []struct {
		text, name string
		want       bool
	}{
		{"UPDATE customers SET a = 1", "customers", true}, {`DELETE FROM "Customers"`, "customers", true}, {"db.customers.deleteOne({})", "customers", true},
		{"UPDATE customers_old SET a = 1", "customers", false}, {"UPDATE my_customers SET customers = 1", "customers", true}, {"UPDATE älteste SET a = 1", "teste", false},
		{"HSET user:1 a 1", "user:1", true}, {"HSET user:12 a 1", "user:1", false}, {"UPDATE t", "", false},
	} {
		if got := names(c.text, c.name); got != c.want {
			t.Errorf("%q in %q: %v", c.name, c.text, got)
		}
	}
}

// Every other tab of a table shows what was written to it from somewhere else, once it is there for others to see (#947).
func TestOtherTabsOfTheTable(t *testing.T) {
	open := func(t *testing.T) (h *harness, first, second *tableTab) {
		h = newHarness(t, nil)
		h.connect()
		h.openCustomers()
		first = h.a.ws().tab().(*tableTab)
		h.pump(h.a.ws().openObject(first.ref, true))
		return h, first, h.a.ws().tab().(*tableTab)
	}
	name := func(tab *tableTab) string { return db.FormatValue(tab.grid.Rows[0].Cur[1]) }
	t.Run("commit", func(t *testing.T) {
		h, first, second := open(t)
		h.press("right", "e")
		h.typeText("XX")
		h.press("enter")
		h.run("commit")
		if name(first) != "AnnXX" || name(second) != "AnnXX" || first.behind {
			t.Errorf("first %q, second %q", name(first), name(second))
		}
	})
	t.Run("commit, and the other tab has an edit", func(t *testing.T) {
		h, first, second := open(t)
		h.a.ws().selectTab(slices.Index(h.a.ws().tabs, tabber(first)))
		h.press("right", "e")
		h.typeText("YY")
		h.press("enter")
		h.a.ws().selectTab(slices.Index(h.a.ws().tabs, tabber(second)))
		h.press("right", "e")
		h.typeText("XX")
		h.press("enter")
		h.run("commit")
		if name(first) != "AnnYY" || !first.behind || second.behind {
			t.Errorf("first %q behind %v", name(first), first.behind)
		}
	})
	t.Run("statement", func(t *testing.T) {
		h, first, second := open(t)
		h.prefix("e")
		q := h.a.ws().tab().(*queryTab)
		for _, c := range []struct {
			sql  string
			inTx bool
			want bool
		}{{"select * from customers", false, false}, {"update orders set a = 1", false, false}, {"update customers set a = 1", false, true}, {"update customers set a = 2", true, false}} {
			for _, tab := range []*tableTab{first, second} {
				tab.grid.Rows[0].Cur[1] = "OLD"
			}
			q.running, q.inTx = false, c.inTx
			q.noteWrite(queryDoneMsg{stmt: db.Stmt{Text: c.sql}})
			h.pump(q.tellWrites())
			if got := name(first) != "OLD" && name(second) != "OLD"; got != c.want {
				t.Errorf("%s: read again %v", c.sql, got)
			}
		}
		q.inTx = false
		q.noteWrite(queryDoneMsg{stmt: db.Stmt{Text: "COMMIT"}})
		h.pump(q.tellWrites())
		if name(first) == "OLD" {
			t.Error("the COMMIT did not tell the tabs")
		}
		q.noteWrite(queryDoneMsg{stmt: db.Stmt{Text: "update customers set a = 1"}})
		q.noteWrite(queryDoneMsg{stmt: db.Stmt{Text: "ROLLBACK"}})
		if len(q.writes) != 0 {
			t.Errorf("rolled back, and still to tell: %v", q.writes)
		}
	})
}
