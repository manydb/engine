package ui

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

// staleHarness is the customers table with two edited rows, of which the server refuses the second: Eve wrote to it since.
func staleHarness(t *testing.T) (*harness, *Grid) {
	h := newHarness(t, nil)
	h.a.d.Cfg.Table.CheckChanged = db.CheckEdited
	h.connect()
	h.openCustomers()
	g := h.a.ws().tab().(*tableTab).grid
	g.row, g.col = 0, 1
	g.SetCell("mine 0")
	g.row = 1
	g.SetCell("mine 1")
	id := g.Rows[1].Orig[0]
	h.fake.rows[1] = append([]any{id, "Eve"}, h.fake.rows[1][2:]...)
	h.fake.failApply = fmt.Errorf("statement 2: %w", &db.StaleError{Ref: db.ObjRef{Name: "customers"}, Key: []db.KeyVal{{Col: "id", Val: id}}, Columns: []string{"name"}, Change: 2})
	return h, g
}

func TestStaleCommitOffersReload(t *testing.T) {
	h, g := staleHarness(t)
	was := db.FormatValue(g.Rows[1].Orig[1])
	h.run("commit")
	h.want("Nothing was committed")
	h.want("name of customers id=")
	h.want("was changed by someone else")
	h.want("reload, keep my changes")
	h.want("drop my change of this row, reload")
	if g.PendingRows() != 2 {
		t.Fatalf("%d rows pending", g.PendingRows())
	}
	h.press("esc") // everything stays, and the offer comes again
	if g.PendingRows() != 2 || db.FormatValue(g.Rows[1].Orig[1]) != was {
		t.Fatal("closing it changed the rows")
	}
	h.run("commit")
	h.press("r")
	h.want("is Eve now (it was " + was + "), yours is mine 1")
	if g.PendingRows() != 2 || g.Rows[1].Orig[1] != "Eve" || g.Rows[1].Cur[1] != "mine 1" {
		t.Fatalf("%d pending, %v %v", g.PendingRows(), g.Rows[1].Orig[:2], g.Rows[1].Cur[:2])
	}
	h.fake.failApply = nil
	h.run("commit")
	if n := len(h.fake.applied); n != 1 || g.HasPending() {
		t.Fatalf("applied %d", n)
	}
	st := h.fake.applied[0][1]
	if !strings.Contains(st.Shown(), "\n  AND ") || !strings.Contains(st.Shown(), "'Eve'") || !slices.Equal(st.Check.Seen, []string{"name"}) {
		t.Errorf("the second commit is made on the new value: %s", st.Shown())
	}
}

func TestStaleCommitDropsOneEdit(t *testing.T) {
	h, g := staleHarness(t)
	h.run("commit")
	h.press("x")
	if g.PendingRows() != 1 || g.Rows[0].Cur[1] != "mine 0" || g.Rows[1].Cur[1] != "Eve" {
		t.Errorf("%d pending, %v %v", g.PendingRows(), g.Rows[0].Cur[:2], g.Rows[1].Cur[:2])
	}
}

// A delete is refused for the same reason, and the reload says what the row holds now.
func TestStaleDelete(t *testing.T) {
	h, g := staleHarness(t)
	g.DiscardPending()
	g.row = 1
	g.DeleteRows()
	h.fake.failApply = &db.StaleError{Ref: db.ObjRef{Name: "customers"}, Key: []db.KeyVal{{Col: "id", Val: g.Rows[1].Orig[0]}}, Columns: []string{"name"}, Change: 1}
	h.run("commit")
	h.want("drop my delete of this row, reload")
	h.press("r")
	h.want("still marked to be deleted")
	if g.PendingRows() != 1 || g.Rows[1].State != rowDeleted {
		t.Error("the mark is gone")
	}
}

// The setting decides what the statement compares.
func TestCheckChangedSetting(t *testing.T) {
	for mode, want := range map[string]int{db.CheckOff: 0, db.CheckEdited: 1, db.CheckRow: 2} {
		h := newHarness(t, nil)
		h.a.d.Cfg.Table.CheckChanged = mode
		h.connect()
		h.openCustomers()
		tab := h.a.ws().tab().(*tableTab)
		tab.grid.row, tab.grid.col = 0, 1
		tab.grid.SetCell("x")
		st, err := tab.Statements()
		if err != nil {
			t.Fatal(err)
		}
		if n := len(st[0].Check.Seen); n != want && !(mode == db.CheckRow && n >= want) {
			t.Errorf("%s: %d columns are compared: %s", mode, n, st[0].Shown())
		}
	}
}

// A query result is read again under its edits as well.
func TestStaleResultKeepsEdits(t *testing.T) {
	h := newHarness(t, nil)
	h.a.d.Cfg.Table.CheckChanged = db.CheckEdited
	h.connect()
	h.typeSQL("select * from customers")
	h.run("run_current")
	rv := h.queryTab().editableResult()
	if rv == nil {
		t.Fatal(h.screen())
	}
	g := rv.grid
	g.row, g.col = 1, 1
	g.SetCell("mine")
	id := g.Rows[1].Orig[0]
	h.fake.failApply = &db.StaleError{Ref: *rv.ref, Key: []db.KeyVal{{Col: "id", Val: id}}, Columns: []string{"name"}, Change: 1}
	h.run("commit")
	h.want("changed by someone else")
	h.press("r")
	now := h.queryTab().editableResult()
	if now == rv || now.grid.PendingRows() != 1 || now.grid.Rows[1].Cur[1] != "mine" {
		t.Errorf("%d pending in the new result", now.grid.PendingRows())
	}
	h.run("commit")
	h.press("x")
	if now = h.queryTab().editableResult(); now == nil || now.grid.HasPending() {
		t.Error("the edit was to be dropped")
	}
}
