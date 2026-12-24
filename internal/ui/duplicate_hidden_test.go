package ui

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

// #571: the grid does not have the values of a hidden column, a copy of the row must have them all the same.
func TestDuplicateKeepsHiddenColumns(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	tt := h.a.ws().tab().(*tableTab)
	tt.hidden["email"] = true
	h.pump(tt.load())
	h.wantNot("ann@x.io")
	h.press("l", "e") // an edit of the row that is still to be sent
	h.typeText("ie")
	h.press("enter", "g")
	h.press("shift+down")
	h.prefix("D")
	h.want("duplicated 2 row(s), with the hidden email")
	inserts := func() (out [][]db.KeyVal) {
		for _, c := range tt.grid.Changes(tt.ref) {
			if c.Kind == db.Insert {
				out = append(out, c.Set)
			}
		}
		return out
	}
	want := [][]db.KeyVal{{{Col: "id", Val: int64(1)}, {Col: "name", Val: "Annie"}, {Col: "email", Val: "ann@x.io"}}, {{Col: "id", Val: int64(2)}, {Col: "name", Val: "Bob"}, {Col: "email", Val: nil}}}
	if got := inserts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}
	if tt.grid.row != 2 || len(tt.grid.Rows) != 5 {
		t.Errorf("cursor on row %d of %d", tt.grid.row, len(tt.grid.Rows))
	}
	h.prefix("D") // a copy of the copy
	if got := inserts(); len(got) != 3 || !reflect.DeepEqual(got[1], want[0]) {
		t.Errorf("a copy of a copy: %+v", got)
	}
	kept := tt.grid.pendingRows() // over a reload, as after a commit that saved a part
	h.pump(tt.load())
	tt.grid.putBack(kept)
	if got := inserts(); len(got) != 3 || !reflect.DeepEqual(got[0], want[0]) || !reflect.DeepEqual(got[2], want[1]) {
		t.Errorf("after a reload: %+v", got)
	}
	tt.grid.DiscardPending()
	h.press("g", "shift+down")
	h.prefix("D")
	h.prefix("z")
	if len(inserts()) != 0 {
		t.Errorf("undo leaves %+v", inserts())
	}

	h.fake.mu.Lock()
	h.fake.rows[2][1] = "Cyd" // someone else changes the row
	h.fake.mu.Unlock()
	h.press("G")
	h.prefix("D")
	h.want("not duplicated: row 3 is not the same on the server any more")
	if len(inserts()) != 0 {
		t.Errorf("%+v", inserts())
	}
}

func TestDuplicateKeepsHiddenFields(t *testing.T) { // of documents: a field that this one does not have stays out
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	tt := h.a.ws().tab().(*tableTab)
	tt.grid.SetDocs([]string{`{"id":1,"name":"Ann"}`, "", ""})
	res := &db.Result{Columns: []db.ResultColumn{{Name: "id"}, {Name: "name"}, {Name: "email"}, {Name: "a"}, {Name: "b"}},
		Rows: [][]any{{int64(1), "Ann", "ann@x.io", nil, nil}}, Docs: []string{`{"id":1,"name":"Ann","email":"ann@x.io","a":null}`}}
	tt.duplicateWhole(wholeRowsMsg{seq: tt.seq, rows: tt.grid.Rows[:1], res: res})
	ch := tt.grid.Changes(tt.ref)
	if len(ch) != 1 || ch[0].Like != res.Docs[0] || !reflect.DeepEqual(ch[0].Set[3:], []db.KeyVal{{Col: "a", Val: nil}}) {
		t.Errorf("%+v", ch)
	}
	tt.duplicateWhole(wholeRowsMsg{seq: tt.seq - 1, rows: tt.grid.Rows[:1], res: res}) // the table was loaded again
	if len(tt.grid.Changes(tt.ref)) != 1 {
		t.Error("an answer for rows that are gone made a copy")
	}
}

// #766: the same for a query result, whose statement did not select every column.
func TestDuplicateInAResultKeepsTheOtherColumns(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	h.typeText("select id, name from customers")
	h.run("run_current")
	q := h.queryTab()
	q.focusResults = true
	g := q.curResult().grid
	h.press("right", "e") // an edit that is still to be sent
	h.typeText("ie")
	h.press("enter", "shift+down")
	h.prefix("D")
	h.want("duplicated 2 row(s), with the unselected email")
	inserts := func() (out [][]db.KeyVal) {
		for _, c := range g.Changes(*q.curResult().ref) {
			if c.Kind == db.Insert {
				out = append(out, c.Set)
			}
		}
		return out
	}
	want := [][]db.KeyVal{{{Col: "id", Val: int64(1)}, {Col: "name", Val: "Annie"}, {Col: "email", Val: "ann@x.io"}}, {{Col: "id", Val: int64(2)}, {Col: "name", Val: "Bob"}, {Col: "email", Val: nil}}}
	if got := inserts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}
	h.prefix("z")
	if len(inserts()) != 0 {
		t.Errorf("undo leaves %+v", inserts())
	}

	h.fake.mu.Lock()
	h.fake.rows[0][1] = "Eve" // someone else changes the row
	h.fake.mu.Unlock()
	h.press("g", "shift+down")
	h.prefix("D")
	h.want("not duplicated: row 1 is not the same on the server any more")
	h.fake.mu.Lock()
	h.fake.down = errors.New("connection reset")
	h.fake.mu.Unlock()
	h.prefix("D")
	h.want("not duplicated: the columns that are not in the result could not be read")
	if len(inserts()) != 0 {
		t.Errorf("%+v", inserts())
	}
}

// #902: SELECT * leaves an INVISIBLE column out, so a copy of the row needs it read by name.
func TestDuplicateReadsInvisibleColumns(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	tt := h.a.ws().tab().(*tableTab)
	tt.cols = slices.Clone(tt.cols)
	tt.cols[len(tt.cols)-1].Invisible = true
	h.prefix("D")
	h.want("duplicated 1 row(s)")
	if got := strings.Join(h.fake.lastQuery.Columns, ","); got != "id,name,email" {
		t.Errorf("read %q", got)
	}
}
