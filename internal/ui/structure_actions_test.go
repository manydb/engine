package ui

import (
	"testing"

	"manydb/internal/db"
)

func TestM5MoveStructureColumn(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.reorder = true
	h.connect()
	h.openCustomers()
	h.prefix(")")
	h.want("column_name")
	tt := h.a.ws().tab().(*tableTab)
	if tt.structPending() {
		t.Fatal("nothing is pending yet")
	}
	h.press("alt+down")
	if got := cellStr(tt.structGrid.Rows[0].Cur[scName]); got != "name" {
		t.Fatalf("first column is %q after the move", got)
	}
	if !tt.Dirty() {
		t.Fatal("a reorder is a pending structure change")
	}
	h.prefix("backspace")
	h.want("Discard the changes in 2 rows?")
	h.press("esc")
	h.press("alt+up")
	if tt.structPending() {
		t.Fatal("moving it back leaves nothing pending")
	}
	h.fake.reorder = false
}

// A new column goes behind the cursor where the server can put it there or the table is still to be made, else to the end:
// also where a column can be moved, but only by making the table again.
func TestStructureNewColumnPlace(t *testing.T) {
	for _, c := range []struct{ reorder, rebuilds, place bool }{{false, false, false}, {true, false, true}, {true, true, false}} {
		h, place := newHarness(t, nil), c.place
		h.fake.reorder, h.fake.moveRebuilds = c.reorder, c.rebuilds
		h.connect()
		h.openCustomers()
		h.prefix(")")
		h.want("column_name")
		tt := h.a.ws().tab().(*tableTab)
		g := tt.structGrid
		last := len(g.Rows)
		if last < 2 {
			t.Fatal("the table needs two columns")
		}
		want := last
		if place {
			want = 1
		}
		h.press("i")
		if g.row != want || g.Rows[want].State != rowNew || g.col != scName {
			t.Errorf("place %v: the cursor is at %d,%d, want the new row at %d", place, g.row, g.col, want)
		}
		if tt.structReordered() {
			t.Error("a new column moves none")
		}
		g.Undo()
		if len(g.Rows) != last || g.row != 0 {
			t.Errorf("undo: %d rows, cursor at %d", len(g.Rows), g.row)
		}
		tt.creating = true
		h.press("i")
		if g.row != 1 || g.Rows[1].State != rowNew {
			t.Errorf("new table: the row is at %d", g.row)
		}
		g.Undo()
		tt.creating = false
		h.press("alt+down")
		if tt.structReordered() != c.reorder {
			t.Errorf("%+v: moved %v", c, tt.structReordered())
		}
	}
}

func TestM8StructureRowFormEditsEveryAttribute(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.prefix(")") // structure
	h.want("column_name")
	h.press("space")
	h.want("Column id")
	setField(t, h, "name", "ident")
	setField(t, h, "type", "bigint")
	setChoice(t, h, "null", "true")
	setField(t, h, "default", "7")
	h.press("enter")
	g := h.a.ws().tab().(*tableTab).structGrid
	r := g.Rows[0]
	if cellStr(r.Cur[scName]) != "ident" || cellStr(r.Cur[scType]) != "bigint" || cellStr(r.Cur[scNull]) != "YES" || cellStr(r.Cur[scDefault]) != "7" {
		t.Fatalf("row %v", r.Cur)
	}
	if len(r.Dirty) != 4 {
		t.Fatalf("four attributes changed: %v", r.Dirty)
	}
}

// What nobody touched is planned as the server said it: names that differ in case only, with commas or blanks at the
// ends, index expressions, a key into another schema.
func TestStructureKeepsWhatWasNotTouched(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.moreCols = []db.Column{{Name: "Weird, col", Type: "int"}, {Name: "ID", Type: "int"}, {Name: " edge ", Type: "int"}}
	h.fake.idxs = []db.Index{{Name: "i", Columns: []string{"Weird, col", "coalesce(name, 'x, y')", " edge "}, Options: "INCLUDE (id)"}}
	h.fake.fks = []db.ForeignKey{{Name: "f", Columns: []string{"ID"}, RefSchema: "other", RefTable: "dep", RefColumns: []string{"a, b"}, Options: "DEFERRABLE"}}
	h.connect()
	h.openCustomers()
	h.prefix(")")
	h.want("column_name")
	tt := h.a.ws().tab().(*tableTab)
	nd, err := tt.newDef()
	if err != nil {
		t.Fatal(err)
	}
	if got := db.ChangedSince(tt.oldDef(), nd); got != "" {
		t.Errorf("an untouched draft: %s", got)
	}
	if nd.Indexes[0].Options != "INCLUDE (id)" || nd.ForeignKeys[0].Options != "DEFERRABLE" {
		t.Errorf("options lost: %+v %+v", nd.Indexes, nd.ForeignKeys)
	}
	if got := tt.fkTable(nd.ForeignKeys[0]); got != "other.dep" {
		t.Errorf("the key's table is shown as %q", got)
	}
}

// The web refuses a draft of a table that somebody else changed; the terminal wrote the old state back.
func TestStructureChangedMeanwhile(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.prefix(")")
	h.want("column_name")
	h.press("space")
	setField(t, h, "name", "ident")
	h.press("enter")
	h.fake.moreCols = []db.Column{{Name: "added_by_bob", Type: "int"}}
	h.pump(h.a.ws().tab().(*tableTab).commitStructure())
	h.want("changed since you opened it")
	h.a.toast, h.a.overlays = "", nil
	h.prefix("P")
	h.want("Preview")
	h.press("enter") // commits what the preview shows
	h.want("changed since you opened it")
	h.wantSent(0)
}
