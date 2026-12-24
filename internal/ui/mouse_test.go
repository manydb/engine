package ui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/menus"
)

func TestM15MouseSelectsTab(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.a.run("new_query_tab")
	w := h.a.ws()
	if w.cur != 1 {
		t.Fatalf("cur %d", w.cur)
	}
	sbW, _, _, _, _ := layoutOf(w.showSB, w.showDetail, w.showConsole, h.a.w, h.a.bodyH())
	x := sbW + 1 + 3 + 2 // inside the first label
	h.a.Update(tea.MouseClickMsg{X: x, Y: 1, Button: tea.MouseLeft})
	if w.cur != 0 {
		t.Fatalf("clicking the first tab left cur=%d", w.cur)
	}
	// right click opens the tab menu
	h.a.Update(tea.MouseClickMsg{X: x, Y: 1, Button: tea.MouseRight})
	if got, want := h.menuLabels(), menus.Labels(menus.Tab, menus.Env{}); !sameLabels(got, want) {
		t.Errorf("right click menu %v", got)
	}
}

func TestM15MouseSidebarAndGrid(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	w := h.a.ws()
	rows := w.sb.rows()
	if len(rows) < 3 {
		t.Fatalf("rows %d", len(rows))
	}
	w.focusSB = false
	// a click on the sidebar's third visible row selects it and gives the sidebar the focus
	h.a.Update(tea.MouseClickMsg{X: 4, Y: 1 + 1 + 2 + 2, Button: tea.MouseLeft})
	if !w.focusSB || w.sb.sel != 2 {
		t.Errorf("sidebar click: focus=%v sel=%d", w.focusSB, w.sb.sel)
	}
	w.sb.sel = 1 // customers
	h.press("enter")
	h.want("ann@x.io")
	t0 := w.tab().(*tableTab)
	sbW, _, _, _, _ := layoutOf(w.showSB, w.showDetail, w.showConsole, h.a.w, h.a.bodyH())
	gx := sbW + 1 + 2 // grid column 0
	// row 3 of the grid (header is the first line under the tab bar and the filter bar)
	h.a.Update(tea.MouseClickMsg{X: gx + t0.grid.gutterW() + 12, Y: 1 + 1 + t0.barLines() + 1 + 2, Button: tea.MouseLeft})
	if t0.grid.row != 2 {
		t.Errorf("grid click: row=%d", t0.grid.row)
	}
}

func TestM15HeaderClickSortsAndDragResizes(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	w := h.a.ws()
	t0 := w.tab().(*tableTab)
	sbW, _, _, _, _ := layoutOf(w.showSB, w.showDetail, w.showConsole, h.a.w, h.a.bodyH())
	gx := sbW + 1 + 2
	hy := 1 + 1 + t0.barLines() // top bar, frame edge, filter bar
	col1 := t0.grid.gutterW() + 1 + t0.grid.Cols[0].Width + 1 + 2
	h.a.Update(tea.MouseClickMsg{X: gx + col1, Y: hy, Button: tea.MouseLeft})
	if len(t0.sort) != 1 || t0.sort[0].Column != t0.grid.Cols[1].Name {
		t.Errorf("header click sort: %+v", t0.sort)
	}
	// drag the right edge of column 0
	edge := gx + t0.grid.gutterW() + 1 + t0.grid.Cols[0].Width
	before := t0.grid.Cols[0].Width
	h.a.Update(tea.MouseClickMsg{X: edge, Y: hy, Button: tea.MouseLeft})
	h.a.Update(tea.MouseMotionMsg{X: edge + 3, Y: hy, Button: tea.MouseLeft})
	h.a.Update(tea.MouseReleaseMsg{X: edge + 3, Y: hy, Button: tea.MouseLeft})
	if got := t0.grid.Cols[0].Width; got != before+3 {
		t.Errorf("drag: width %d -> %d", before, got)
	}
	if got := h.a.d.State.Table(t0.stateKey()).ColWidths[t0.grid.Cols[0].Name]; got != before+3 {
		t.Errorf("width not saved: %d", got)
	}
}

// An earlier version saved the width of every column with the one the user dragged.
func TestSavedWidthsOfUntouchedColumnsStayAutomatic(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	tab := h.a.ws().tab().(*tableTab)
	ts := h.a.d.State.Table(tab.stateKey())
	ts.ColWidths = map[string]int{}
	for _, c := range tab.grid.Cols {
		ts.ColWidths[c.Name] = c.Width
	}
	ts.ColWidths["name"] = 25
	h.a.d.State.SetTable(tab.stateKey(), ts)
	h.prefix("w")
	h.openCustomers()
	for _, c := range h.a.ws().tab().(*tableTab).grid.Cols {
		if c.Sized != (c.Name == "name") {
			t.Errorf("%s: width %d, chosen by the user: %v", c.Name, c.Width, c.Sized)
		}
	}
}

func TestM5MouseClickSelects(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	x, y := h.at("Cy")
	_, cmd := h.a.Update(tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseLeft})
	h.pump(cmd)
	g := h.a.ws().tab().(*tableTab).grid
	if g.row != 2 || g.col != 1 {
		t.Fatalf("cursor at row %d col %d, want 2/1", g.row, g.col)
	}
	if h.a.ws().focusSB {
		t.Fatal("a click in the grid moves the focus there")
	}
	x, y = h.at("orders")
	_, cmd = h.a.Update(tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseLeft})
	h.pump(cmd)
	w := h.a.ws()
	if r, ok := w.sb.current(); !w.focusSB || !ok || r.obj.Name != "orders" {
		t.Fatalf("sidebar selection %+v focus %v", r, w.focusSB)
	}
}

func TestMouseClickSidebarTabs(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	for _, c := range []struct {
		digit string
		tab   int
	}{{"3", 2}, {"2", 1}, {"1", 0}} {
		l := strings.Split(h.screen(), "\n")[1]
		x := len([]rune(l[:strings.Index(l, c.digit)]))
		_, cmd := h.a.Update(tea.MouseClickMsg{X: x, Y: 1, Button: tea.MouseLeft})
		h.pump(cmd)
		if w := h.a.ws(); w.sb.tab != c.tab || !w.focusSB {
			t.Fatalf("a click on %s shows tab %d:\n%s", c.digit, w.sb.tab, h.screen())
		}
	}
}

// Dragging the sidebar's edge resizes it; a narrower window takes the room back so the main pane keeps minMainW.
func TestPaneDragResizesSidebar(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	w := h.a.ws()
	W, H := h.a.w, h.a.bodyH()
	sbW, _, _, _, _ := w.layout(W, H)
	h.a.Update(tea.MouseClickMsg{X: sbW - 1, Y: 5, Button: tea.MouseLeft})
	h.a.Update(tea.MouseMotionMsg{X: sbW + 9, Y: 5, Button: tea.MouseLeft})
	h.a.Update(tea.MouseReleaseMsg{X: sbW + 9, Y: 5, Button: tea.MouseLeft})
	if got, _, _, _, _ := w.layout(W, H); got != sbW+10 {
		t.Fatalf("sidebar is %d wide after dragging 10 columns from %d", got, sbW)
	}
	if h.a.panes["sidebar"] != sbW+10 {
		t.Fatalf("pane sizes %v", h.a.panes)
	}
	h.a.panes["sidebar"] = 500 // far wider than the window
	if _, _, _, mainW, _ := w.layout(W, H); mainW < minMainW {
		t.Fatalf("main pane squeezed to %d columns", mainW)
	}
}

func (h *harness) click(x, y int) {
	h.t.Helper()
	h.a.term.mouse.lastAt = time.Time{} // never the second half of a double click
	_, cmd := h.a.Update(tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseLeft})
	h.pump(cmd)
}

// #20: in a query tab a click picks the result cell, sorts by a column name and switches result tabs.
func TestMouseClicksInQueryResults(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	queryResult(h, "select * from customers")
	q := h.queryTab()
	g := q.curResult().grid
	q.focusResults = false
	x, y := h.at("Cy")
	h.click(x, y)
	if !q.focusResults || g.row != 2 || g.Cols[g.col].Name != "name" {
		t.Fatalf("result click: focus %v row %d col %d", q.focusResults, g.row, g.col)
	}
	_, cmd := h.a.Update(tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseLeft}) // the same cell again at once: a double click
	h.pump(cmd)
	if len(h.a.overlays) == 0 {
		t.Fatal("a double click opens the cell")
	}
	h.press("esc")
	first := y - 1 - 2 // row 2's line, up to the header
	for i, want := range []string{"asc", "desc", "none"} {
		h.click(x, first)
		if got := map[bool]string{true: map[bool]string{true: "desc", false: "asc"}[g.SortDesc], false: "none"}[g.SortCol == "name"]; got != want {
			t.Errorf("header click %d: %s, want %s", i+1, got, want)
		}
	}

	h.press("esc")
	q.ed.SetText("select 1; select 2; select 3")
	h.run("run_all")
	if len(q.res) != 3 {
		t.Fatalf("%d results", len(q.res))
	}
	q.rc = 0
	h.screen()
	_, edY := h.at("run all")
	mainX, _, _, _, _ := h.a.ws().layout(h.a.w, h.a.bodyH())
	pos := mainX + 1 + 2
	for i, r := range q.res {
		h.click(pos+1, edY+1)
		if q.rc != i {
			t.Errorf("clicking result tab %d shows %d", i, q.rc)
		}
		pos += width(r.title) + 2 + 1
	}
	q.hideResults, q.focusResults = true, false // the whole tab is the editor then
	h.click(mainX+6, edY+2)
	if q.focusResults {
		t.Error("a click where hidden results would be moved the focus there")
	}
}

// #20: a click focuses the split pane it lands in, and acts there.
func TestMouseClicksFocusSplitPanes(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.run("new_query_tab")
	h.run("split_right") // the editor moves right, the table stays left
	w := h.a.ws()
	if !w.panes.split || w.panes.pane != 1 {
		t.Fatalf("split %v pane %d", w.panes.split, w.panes.pane)
	}
	x, y := h.at("Cy")
	h.click(x, y)
	tt, ok := w.tab().(*tableTab)
	if !ok || w.panes.pane != 0 || tt.grid.row != 2 || tt.grid.col != 1 || w.focusSB {
		t.Fatalf("left pane: pane %d tab %T", w.panes.pane, w.tab())
	}
	sbW, _, _, mainW, _ := w.layout(h.a.w, h.a.bodyH())
	right := sbW + 1 + splitLeftW(mainW) + 1
	h.click(right+6, 4)
	if _, ok := w.tab().(*queryTab); !ok || w.panes.pane != 1 {
		t.Fatalf("right pane: pane %d tab %T", w.panes.pane, w.tab())
	}
	h.click(right-1, 4) // the blank column between them belongs to neither
	if w.panes.pane != 1 {
		t.Error("the gap changed the pane")
	}
	h.click(sbW+1+3+2, 1) // the left pane's own tab bar
	if _, ok := w.tab().(*tableTab); !ok || w.panes.pane != 0 {
		t.Fatalf("left tab bar: pane %d tab %T", w.panes.pane, w.tab())
	}
	h.a.Update(tea.MouseClickMsg{X: right + 5, Y: 1, Button: tea.MouseRight})
	if got, want := h.menuLabels(), menus.Labels(menus.Tab, menus.Env{}); w.panes.pane != 1 || !sameLabels(got, want) {
		t.Errorf("right click on the other pane's tab: pane %d menu %v", w.panes.pane, got)
	}
}

// TestDoubleClickInTheSidebar: the first click on the highlighted table opened it, which put it into "Recent" and moved
// the list by a row or two, and the second click then chose the table that had come under the pointer.
func TestDoubleClickInTheSidebar(t *testing.T) {
	h := newHarness(t, nil)
	names := sevenTables(h.fake)
	h.press("enter")
	h.want("golf")
	w := h.a.ws()
	click := func(b tea.MouseButton, x, y int) {
		_, cmd := h.a.Update(tea.MouseClickMsg{X: x, Y: y, Button: b})
		h.pump(cmd)
		h.screen()
	}
	row := func(name string) (int, int) { // its last row: the one in the full list
		t.Helper()
		h.screen()
		for i := len(w.sb.rows()) - 1; i >= 0; i-- {
			if r := w.sb.rows()[i]; r.kind == sbObject && r.obj.Name == name {
				return 4, 1 + 1 + 2 + i - w.sb.top
			}
		}
		t.Fatalf("%s is not in the sidebar", name)
		return 0, 0
	}
	later := func() { h.a.term.mouse.lastAt = time.Time{} } // the next click is not the second one of a double click
	opened := func(when, name string) {
		t.Helper()
		if tab, ok := w.tab().(*tableTab); !ok || tab.ref.Name != name {
			t.Fatalf("%s: %s is not open", when, name)
		}
		if r, ok := w.sb.current(); !ok || r.obj.Name != name || w.focusSB {
			t.Fatalf("%s: %s is open, the sidebar's cursor is on %q, the keyboard in the sidebar: %v", when, name, r.obj.Name, w.focusSB)
		}
	}
	for i, name := range names { // the first one is highlighted after connecting
		x, y := row(name)
		if i%2 == 1 { // highlighted by an earlier click; the others by the double click itself
			click(tea.MouseLeft, x, y)
			later()
		}
		click(tea.MouseLeft, x, y)
		click(tea.MouseLeft, x, y)
		opened("double click", name)
		click(tea.MouseLeft, x, y) // a third click in a row
		opened("triple click", name)
		later()
	}
	// two slow clicks: select, open
	x, y := row("bravo")
	click(tea.MouseLeft, x, y)
	if r, _ := w.sb.current(); r.obj.Name != "bravo" || !w.focusSB {
		t.Fatalf("one click selects: %q, focus %v", r.obj.Name, w.focusSB)
	}
	later()
	click(tea.MouseLeft, x, y)
	opened("second slow click", "bravo")
	later()
	// while a search is typed the first click only ends the typing
	h.press("ctrl+h", "/")
	h.typeText("echo")
	x, y = row("echo")
	click(tea.MouseLeft, x, y)
	click(tea.MouseLeft, x, y)
	opened("double click while searching", "echo")
	later()
	h.press("ctrl+h", "esc")
	// a right click takes the keyboard from the console too, on the highlighted row and on another one
	for _, name := range []string{"echo", "delta"} {
		w.showConsole, w.focusSB, w.focusConsole = true, false, true
		x, y = row(name)
		click(tea.MouseRight, x, y)
		h.pickLabel("Rename")
		h.wantDialog("Rename " + name)
		h.press("esc")
		if !w.focusSB || w.focusConsole {
			t.Fatalf("right click on %s: sidebar %v, console %v", name, w.focusSB, w.focusConsole)
		}
	}
}
