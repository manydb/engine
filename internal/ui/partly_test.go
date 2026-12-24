package ui

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

// A commit that broke off half way on an engine without transactions: what it saved is not pending any more, and the next
// commit sends only the rest. A new row that was sent again was stored twice.
func TestPartlySavedCommitKeepsOnlyTheRest(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	tab := h.a.ws().tab().(*tableTab)
	g := tab.grid
	g.row, g.col = 0, 1
	g.DeleteRows()
	g.row = 1
	g.SetCell("edited")
	kept := db.FormatValue(g.Rows[1].Orig[0])
	add := func(name string) {
		g.row = len(g.Rows) - 1
		g.AddRow()
		g.SetCell(name)
	}
	add("NEW")
	add("BAD")
	all := len(g.Changes(tab.ref))
	if all != 4 {
		t.Fatalf("%d changes", all)
	}
	h.fake.failApply = db.PartlyApplied(errors.New("E11000 duplicate key"), []int{0, 2}) // the delete and the first new row
	h.fake.rows = slices.Delete(slices.Clone(h.fake.rows), 0, 1)
	h.fake.rows = append([][]any{append([]any{int64(500), "NEW"}, make([]any, len(h.fake.rows[0])-2)...)}, h.fake.rows...) // it pushes the others down
	h.run("commit")
	h.want("2 of 4 changes saved, 2 still pending")
	h.want("E11000")
	hist, _ := h.a.d.Hist.List("shop", "", 0)
	if len(hist) != 2 || !hist[0].Partial || !hist[1].Partial || !strings.Contains(hist[1].SQL, "DELETE") || !strings.Contains(hist[0].SQL, "NEW") {
		t.Errorf("the history of what was saved: %+v", hist)
	}
	if l := h.a.ws().console.Lines(); len(l) < 4 || l[len(l)-4].Failed || !l[len(l)-3].Failed || l[len(l)-2].Failed || !l[len(l)-1].Failed {
		t.Errorf("console: %+v", l)
	}
	h.press("esc")
	left := g.Changes(tab.ref)
	if len(left) != 2 || left[0].Kind != db.Update || db.FormatValue(left[0].Key[0].Val) != kept || left[0].Set[0].Val != "edited" || left[1].Kind != db.Insert ||
		!slices.ContainsFunc(left[1].Set, func(kv db.KeyVal) bool { return kv.Val == "BAD" }) {
		t.Fatalf("still pending: %+v", left)
	}
	if g.Undo() {
		t.Error("undo brings back marks of saved changes")
	}
	h.fake.failApply = nil
	h.run("commit")
	if n := len(h.fake.applied); n != 1 || len(h.fake.applied[0]) != 2 || g.HasPending() {
		t.Errorf("the second commit: %+v", h.fake.applied)
	}
}

// The changes of a tool (a data diff) are pending nowhere.
func TestSavedTitle(t *testing.T) {
	saved := []bool{true, false, false}
	if a, b := savedTitle(saved, true), savedTitle(saved, false); a != "1 of 3 changes saved, 2 still pending" || b != "1 of 3 changes saved, 2 not saved" {
		t.Errorf("%q %q", a, b)
	}
}

// Rolled back as a whole, nothing is saved and everything stays.
func TestFailedCommitOfATransactionKeepsAll(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	tab := h.a.ws().tab().(*tableTab)
	tab.grid.row, tab.grid.col = 0, 1
	tab.grid.SetCell("a")
	tab.grid.row = 1
	tab.grid.SetCell("b")
	h.fake.failApply = errors.New("statement 2: refused")
	h.run("commit")
	h.want("nothing was committed")
	if n := tab.grid.PendingRows(); n != 2 {
		t.Errorf("%d rows pending", n)
	}
}

// Without transactions a failed batch may have been applied in part, unless the driver says that nothing was changed yet.
func TestRefusedCommitWithoutTransactions(t *testing.T) {
	refused := errors.New("nothing was changed, the values do not fit")
	for _, c := range []struct {
		err   error
		title string
	}{{db.NothingSaved(refused), "nothing was committed"}, {refused, "earlier statements in the batch may have been applied"}} {
		h := newHarness(t, nil)
		h.fake.noTx = true
		h.connect()
		h.openCustomers()
		tab := h.a.ws().tab().(*tableTab)
		tab.grid.row, tab.grid.col = 0, 1
		tab.grid.SetCell("a")
		h.fake.failApply = c.err
		h.run("commit")
		h.want(c.title)
	}
}

// Pending edits that a reload has no row for are counted, not put on another row.
func TestPutBackFindsRowsByKey(t *testing.T) {
	g := &Grid{Editable: true}
	cols := []gridCol{{Name: "id", PK: true}, {Name: "name"}}
	g.SetData(cols, [][]any{{int64(1), "a"}, {int64(2), "b"}, {int64(3), "c"}})
	g.row, g.col = 1, 1
	g.SetCell("B")
	g.row = 2
	g.SetCell("C")
	g.row = 0
	g.DuplicateRows() // the copy keeps the values behind it, which say what its cells hold
	keep := g.pendingRows()
	g.SetData([]gridCol{{Name: "id", PK: true}, {Name: "extra"}, {Name: "name"}}, [][]any{{int64(2), nil, "b2"}, {int64(9), nil, "z"}})
	if lost, cols := g.putBack(keep); lost != 1 || cols != nil {
		t.Errorf("%d lost, columns %v", lost, cols)
	}
	if ch := g.Changes(db.ObjRef{Name: "t"}); len(ch) != 2 || ch[0].Key[0].Val != int64(2) || ch[0].Set[0] != (db.KeyVal{Col: "name", Val: "B"}) {
		t.Errorf("%+v", ch)
	}
	if r := g.Rows[len(g.Rows)-1]; r.State != rowNew || len(r.Src) != 3 || r.Src[0] != int64(1) || r.Src[1] != nil || r.Src[2] != "a" {
		t.Errorf("the copy: %+v", r)
	}
}

// The index of a Redis list names a place: an edit goes back only on the element it was made on.
func TestPutBackOnAListLooksAtTheElement(t *testing.T) {
	g := &Grid{Editable: true}
	cols := []gridCol{{Name: "index", PK: true, Place: true}, {Name: "value"}}
	g.SetData(cols, [][]any{{int64(0), "a"}, {int64(1), "b"}, {int64(2), "c"}})
	g.row, g.col = 0, 1
	g.SetCell("A")
	g.row = 2
	g.DeleteRows()
	if ch := g.Changes(db.ObjRef{Name: "l"}); len(ch) != 2 || len(ch[0].Key) != 1 || ch[0].Was[1] != (db.KeyVal{Col: "value", Val: "c"}) || ch[1].Was[1] != (db.KeyVal{Col: "value", Val: "a"}) {
		t.Errorf("%+v", ch)
	}
	keep := g.pendingRows()
	g.SetData(cols, [][]any{{int64(0), "a"}, {int64(1), "NEW"}, {int64(2), "b"}, {int64(3), "c"}})
	if lost, _ := g.putBack(keep); lost != 1 || g.PendingRows() != 1 || g.Rows[0].Cur[1] != "A" || g.Rows[2].State != rowClean {
		t.Errorf("%d lost, %d pending", lost, g.PendingRows())
	}
}
