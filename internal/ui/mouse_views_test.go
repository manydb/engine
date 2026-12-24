package ui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
)

func (h *harness) doubleClick(x, y int) {
	h.t.Helper()
	h.click(x, y)
	h.a.term.mouse.lastAt = time.Now()
	_, cmd := h.a.Update(tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseLeft})
	h.pump(cmd)
}

func (h *harness) wheel(x, y int, b tea.MouseButton) {
	h.t.Helper()
	_, cmd := h.a.Update(tea.MouseWheelMsg{X: x, Y: y, Button: b})
	h.pump(cmd)
}

// mainAt is where the main pane shows s: the sidebar can show the same text.
func (h *harness) mainAt(s string) (x, y int) {
	h.t.Helper()
	sbW, _, _, _, _ := h.a.ws().layout(h.a.w, h.a.bodyH())
	for y, l := range strings.Split(h.screen(), "\n") {
		if r := []rune(l); y > 1 && len(r) > sbW {
			if i := strings.Index(string(r[sbW:]), s); i >= 0 {
				return sbW + len([]rune(string(r[sbW:])[:i])), y
			}
		}
	}
	h.t.Fatalf("%q is not in the main pane:\n%s", s, h.screen())
	return
}

// #995: a click in the Structure and Index views puts the cursor on the cell, a double click is Enter there, and a click
// on a name in the footer shows that view.
func TestMouseInTheStructureViews(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	w, tab := h.a.ws(), h.a.ws().tab().(*tableTab)
	view := func(name string, want int) {
		t.Helper()
		_, y := h.mainAt(" Structure ")
		x := strings.Index(stripANSI(tab.footer(h.a.th, tab.grid.W)), " "+name)
		sbW, _, _, _, _ := w.layout(h.a.w, h.a.bodyH())
		h.click(sbW+1+2+x+1, y)
		if tab.view != want {
			t.Fatalf("a click on %s shows %s:\n%s", name, viewNames[tab.view], h.screen())
		}
	}
	w.focusSB = true
	view("Structure", viewStructure)
	if w.focusSB {
		t.Error("the sidebar still has the keys")
	}
	g := tab.structGrid
	for i := len(g.Rows) - 1; i >= 0; i-- {
		x, y := h.mainAt("column_name")
		h.click(x+1, y+1+i)
		if g.row != i || g.col != scName {
			t.Fatalf("click on row %d: cursor %d/%d", i, g.row, g.col)
		}
	}
	x, y := h.mainAt("is_nullable")
	h.click(x, y) // the header is no row
	if g.row != 0 || g.col != scName || g.HasPending() {
		t.Fatalf("click on the header: %d/%d", g.row, g.col)
	}
	was := cellStr(g.Rows[1].Cur[scNull])
	h.doubleClick(x, y+2)
	if now := cellStr(g.Rows[1].Cur[scNull]); g.row != 1 || g.col != scNull || now == was {
		t.Fatalf("double click toggles: %d/%d %s -> %s", g.row, g.col, was, now)
	}
	x, _ = h.mainAt("column_name")
	h.doubleClick(x, y+2)
	if !g.Editing() {
		t.Fatal("double click edits a name")
	}
	h.typeText("x")
	typed := string(g.edit.r)
	h.click(x, y+1) // another cell: the text stays in the one it was typed in
	if g.Editing() || g.row != 0 || cellStr(g.Rows[1].Cur[scName]) != typed || g.Rows[0].Dirty[scName] {
		t.Fatalf("after the click: %v / %v, want %q", g.Rows[0].Cur, g.Rows[1].Cur, typed)
	}
	h.a.Update(tea.MouseClickMsg{X: x, Y: y + 2, Button: tea.MouseRight})
	h.wantDialog("Structure")
	if g.row != 1 {
		t.Errorf("the menu is for row %d", g.row)
	}
	h.press("esc")

	view("Index", viewIndex)
	h.screen()        // the grid learns its height when it is drawn
	h.press("i", "i") // two new indexes
	x, y = h.mainAt("algorithm")
	h.click(x, y+len(tab.idxGrid.Rows)-1)
	if ig := tab.idxGrid; ig.row != len(ig.Rows)-2 || ig.col != icAlgo {
		t.Fatalf("index view: %d/%d of %d", ig.row, ig.col, len(ig.Rows))
	}
	view("DDL", viewDDL)
	view("Data", viewData)
}

// A new table has a line above its columns.
func TestMouseInANewTable(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.pump(h.a.ws().newTableDialog())
	h.typeText("fresh")
	h.press("enter")
	h.screen()
	h.press("i", "i")
	g := h.a.ws().tab().(*tableTab).structGrid
	x, y := h.mainAt("data_type")
	for i := range g.Rows {
		if h.click(x, y+1+i); g.row != i || g.col != scType {
			t.Fatalf("row %d: cursor %d/%d", i, g.row, g.col)
		}
	}
}

func TestMouseInTheTreeView(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	tab := h.a.ws().tab().(*tableTab)
	tab.view, tab.tree = viewTree, newDocTree([]string{`{"a":1,"sub":{"b":2}}`, `{"c":3}`})
	x, y := h.mainAt("sub")
	h.click(x, y)
	if tab.tree.sel != 2 {
		t.Fatalf("cursor on %d", tab.tree.sel)
	}
	h.wantNot("b: 2")
	h.doubleClick(x, y)
	h.want("b: 2")
	h.wheel(x, y, tea.MouseWheelUp)
	if tab.tree.sel != 0 {
		t.Fatalf("after the wheel: %d", tab.tree.sel)
	}
	h.click(x, y+20) // below the last row
	if tab.tree.sel != 0 {
		t.Fatalf("below the last row: %d", tab.tree.sel)
	}
}

// A click in the filter bar picks the field, one in the rows takes the keys back from it.
func TestMouseInTheFilterBar(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	tab := h.a.ws().tab().(*tableTab)
	tab.filters.Filters = []db.Filter{{Column: "id", Op: "=", Value: "1", Enabled: true}, {Column: "name", Op: "Contains", Value: "zed", Enabled: true}}
	h.run("filters")
	_, y := h.mainAt("name ▾")
	for _, c := range []struct {
		text  string
		field int
	}{{"name ▾", ffColumn}, {"Contains ▾", ffOp}, {"zed", ffValue}, {"✓  name", ffCheck}} {
		h.press("up")
		tab.fb.field = ffValue
		x, _ := h.mainAt(strings.TrimPrefix(c.text, "✓  "))
		if c.field == ffCheck {
			x -= 4
		}
		h.click(x+1, y)
		if !tab.fb.focus || tab.fb.sel != 1 || tab.fb.field != c.field {
			t.Fatalf("%s: focus %v filter %d field %d\n%s", c.text, tab.fb.focus, tab.fb.sel, tab.fb.field, h.screen())
		}
	}
	gx, gy := h.mainAt("Cy")
	h.wheel(gx, gy, tea.MouseWheelDown) // over the rows: they scroll, the bar keeps the keys
	if !tab.fb.focus || tab.fb.sel != 1 || tab.grid.row != 2 {
		t.Fatalf("wheel over the rows: bar %v filter %d row %d", tab.fb.focus, tab.fb.sel, tab.grid.row)
	}
	h.click(gx, gy-1)
	if tab.fb.focus || !tab.showFilters || tab.grid.row != 1 {
		t.Fatalf("click on a row: bar %v shown %v row %d", tab.fb.focus, tab.showFilters, tab.grid.row)
	}
}

// The wheel scrolls what is under the pointer and leaves the keys where they are.
func TestWheelScrollsWhatIsUnderThePointer(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	w, tab := h.a.ws(), h.a.ws().tab().(*tableTab)
	gx, gy := h.mainAt("Cy")
	w.focusSB = true
	at := w.sb.sel
	h.wheel(gx, gy, tea.MouseWheelDown)
	if !w.focusSB || w.sb.sel != at || tab.grid.row != 2 {
		t.Fatalf("over the grid: sidebar focus %v row %d, grid row %d", w.focusSB, w.sb.sel, tab.grid.row)
	}
	w.focusSB, w.sb.sel = false, 0
	h.wheel(4, 8, tea.MouseWheelDown)
	if w.focusSB || w.sb.sel == 0 || tab.grid.row != 2 {
		t.Fatalf("over the sidebar: focus %v row %d, grid row %d", w.focusSB, w.sb.sel, tab.grid.row)
	}
	tabs := len(w.tabs)
	h.wheel(4, 8, tea.MouseWheelRight)
	if len(w.tabs) != tabs || w.focusSB {
		t.Fatal("sideways over the sidebar opened something")
	}
	h.run("new_query_tab")
	h.run("split_right")
	h.queryTab().ed.SetText("a\nb\nc\nd")
	tab.grid.row = 0
	x, y := h.mainAt("Cy")
	h.wheel(x, y, tea.MouseWheelDown)
	if _, ok := w.tab().(*queryTab); !ok || w.panes.pane != 1 || w.focusSB || tab.grid.row != 2 {
		t.Fatalf("over the other split pane: tab %T pane %d row %d", w.tab(), w.panes.pane, tab.grid.row)
	}
}

func TestMouseInTheRowDetails(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.size(160, 40)
	w, tab := h.a.ws(), h.a.ws().tab().(*tableTab)
	if !w.showDetail {
		h.run("toggle_row_detail")
	}
	h.screen()
	_, detW, _, _, _ := w.layout(h.a.w, h.a.bodyH())
	x := h.a.w - detW + 4
	line := func(col int) int {
		h.screen()
		for i, f := range w.detailField {
			if f == col {
				return 2 + i
			}
		}
		t.Fatalf("column %d is not in the details: %v", col, w.detailField)
		return 0
	}
	h.press("enter") // the cell editor of the first column
	h.press("esc")
	for _, col := range []int{2, 1} {
		h.click(x, line(col))
		if !w.detailOn() || tab.grid.col != col {
			t.Fatalf("click on field %d: details %v, column %d\n%s", col, w.detailOn(), tab.grid.col, h.screen())
		}
	}
	h.press("esc")
	h.wheel(x, line(1), tea.MouseWheelUp)
	if w.focusDetail || tab.grid.col != 0 {
		t.Fatalf("wheel: details %v column %d", w.focusDetail, tab.grid.col)
	}
	tab.grid.StartEdit()
	h.wheel(x, line(1), tea.MouseWheelDown)
	if !tab.grid.Editing() || tab.grid.col != 0 {
		t.Fatalf("the wheel took the typed value to column %d", tab.grid.col)
	}
	tab.grid.FinishEdit(false)
	h.doubleClick(x, line(1))
	if len(h.a.overlays) == 0 {
		t.Fatal("a double click opens the field")
	}
}
