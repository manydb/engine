package ui

import (
	"strings"
	"testing"
)

// #867: the row-detail pane shows the row of a query result as it shows one of a table.
func TestRowDetailsOfAResult(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	w := h.a.ws()
	h.run("toggle_row_detail")
	q := h.runScript("select * from customers")
	pane := func() string { return stripANSI(w.detailView(h.a.th, 40, 30)) }
	if p := pane(); !strings.Contains(p, "Ann") || !strings.Contains(p, "ann@x.io") {
		t.Fatalf("the first row is not shown:\n%s", p)
	}
	h.run("focus_right")
	h.want("ROW DETAILS")
	h.press("j") // the next field, not the next row
	if g := q.res[0].grid; g.col != 1 || g.row != 0 {
		t.Fatalf("column %d, row %d", g.col, g.row)
	}
	h.press("enter")
	h.press("ctrl+a")
	h.typeText("Zed")
	h.press("ctrl+s")
	h.press("esc") // back in the rows
	if !strings.Contains(pane(), "*name") || !strings.Contains(pane(), "Zed") || q.Pending() != 1 {
		t.Fatalf("the edit is not staged:\n%s", pane())
	}
	h.press("j")
	if p := pane(); !strings.Contains(p, "Bob") || !strings.Contains(p, "NULL") {
		t.Fatalf("the pane did not follow to the next row:\n%s", p)
	}

	h.runScript("select 1 as n from t")
	h.run("focus_right")
	h.press("enter") // not editable: quick look
	if len(h.a.overlays) != 1 {
		t.Fatalf("no quick look\n%s", h.screen())
	}
	h.press("esc")
	h.run("chart")
	if p := pane(); !strings.Contains(p, "the chart is shown") {
		t.Fatalf("under a chart:\n%s", p)
	}
}

// The pane must not take the keys meant for an editor.
func TestRowDetailsLeaveTheEditorItsKeys(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.run("toggle_row_detail")
	h.run("focus_right")
	h.prefix("e")
	h.typeText("select 1")
	if got := h.queryTab().ed.Text(); got != "select 1" {
		t.Fatalf("the editor has %q", got)
	}
	h.run("focus_right") // no rows: nothing to go to
	h.typeText("0")
	if got := h.queryTab().ed.Text(); got != "select 10" {
		t.Fatalf("the editor has %q", got)
	}
	h.want("no row: run a query")
}
