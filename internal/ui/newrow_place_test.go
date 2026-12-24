package ui

import (
	"fmt"
	"strings"
	"testing"
)

func rowNames(g *Grid) string {
	var out []string
	for _, r := range g.Rows {
		n := fmt.Sprint(r.Cur[1])
		if r.State == rowNew {
			n = "+" + n
		}
		out = append(out, n)
	}
	return strings.Join(out, " ")
}

// #996: a new row stands under the row it was made on, as in the browser (addUnder in web/src/utils/pending.ts).
func TestNewRowsStandUnderTheirRow(t *testing.T) {
	want := func(g *Grid, names string, row int) {
		t.Helper()
		if got := rowNames(g); got != names || g.row != row {
			t.Fatalf("%s, the cursor on %d; want %s and %d", got, g.row, names, row)
		}
	}
	g := testGrid()
	g.GoRow(1, false)
	g.DuplicateRows()
	want(g, "Ann Bob +Bob Cy", 2)
	g.SetCell("7")
	g.MoveField(1)
	g.SetCell("B2")
	g.DuplicateRows() // a copy of the copy
	want(g, "Ann Bob +B2 +B2 Cy", 3)
	g.Undo()
	want(g, "Ann Bob +B2 Cy", 2)
	g.GoRow(3, false)
	g.DuplicateRows() // the last row
	want(g, "Ann Bob +B2 Cy +Cy", 4)

	kept := g.pendingRows() // over a reload that brings the rows in another order, and without one of them
	g.SetData(g.Cols, [][]any{{int64(3), "Cy", nil}, {int64(1), "Ann", nil}, {int64(2), "Bob", "x"}})
	g.putBack(kept)
	want(g, "Cy +Cy Ann Bob +B2", 1) // the cursor too
	g.SetData(g.Cols, [][]any{{int64(3), "Cy", nil}, {int64(1), "Ann", nil}})
	g.putBack(kept)
	if got := rowNames(g); got != "Cy +Cy Ann +B2" {
		t.Errorf("without its row: %s", got)
	}
}

func TestNewRowsStayUnderTheirRowWhenTheSortEnds(t *testing.T) {
	g := testGrid()
	g.SortLocal("name", -1)
	g.GoRow(1, false)
	g.GoCol(2, false)
	g.SetCell("edited since")
	g.DuplicateRows()
	if got := rowNames(g); got != "Cy Bob +Bob Ann" {
		t.Fatal(got)
	}
	g.SortLocal("name", 0)
	if got := rowNames(g); got != "Ann Bob +Bob Cy" {
		t.Error(got)
	}
}

// After a commit the new row is where the table has it, and the cursor with it.
func TestCursorFollowsANewRowOverACommit(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	tt := h.a.ws().tab().(*tableTab)
	commit := func(name string, row int) {
		t.Helper()
		h.prefix("s")
		if tt.grid.HasPending() || tt.grid.row != row || fmt.Sprint(tt.grid.Rows[row].Cur[1]) != name {
			t.Errorf("%s, the cursor on %d; want it on %s, %d", rowNames(tt.grid), tt.grid.row, name, row)
		}
	}
	h.press("g")
	h.prefix("D")
	tt.grid.GoCol(0, false)
	tt.grid.SetCell("9")
	h.fake.mu.Lock()
	h.fake.rows = append(h.fake.rows, []any{int64(9), "Ann", "ann@x.io"})
	h.fake.mu.Unlock()
	commit("Ann", 3)

	h.press("g", "down")
	h.prefix("i") // the server makes the key: back to the row it stood under
	tt.grid.GoCol(1, false)
	tt.grid.SetCell("Zed")
	h.fake.mu.Lock()
	h.fake.rows = append(h.fake.rows, []any{int64(10), "Zed", nil})
	h.fake.mu.Unlock()
	commit("Bob", 1)
}
