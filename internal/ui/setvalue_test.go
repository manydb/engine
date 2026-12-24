package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/db"
)

func TestTUI3SetColumnSkipsUnchanged(t *testing.T) {
	g := &Grid{Cols: []gridCol{{Name: "a"}}, Editable: true}
	g.Rows = []*gridRow{
		{Cur: []any{"x"}, Orig: []any{"x"}, Dirty: map[int]bool{}},
		{Cur: []any{"y"}, Orig: []any{"y"}, Dirty: map[int]bool{}},
	}
	g.anchorRow, g.row, g.selecting = 0, 1, true
	if n := g.SetColumn("x"); n != 1 {
		t.Fatalf("changed %d, want 1", n)
	}
	g.Undo()
	g.Rows[1].Cur[0] = "x"
	if n := g.SetColumn("x"); n != 0 {
		t.Fatalf("changed %d for an unchanged value", n)
	}
	if g.HasPending() {
		t.Fatal("an unchanged value staged something")
	}
}

func TestM4SetValueDateAndFile(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	g := h.a.ws().tab().(*tableTab).grid
	h.a.pickSetValue(g, setValueDate{})
	setField(t, h, "date", "2026-01-02")
	h.press("enter")
	if v, _ := g.CursorValue(); v != "2026-01-02" {
		t.Fatalf("date cell %v", v)
	}
	h.a.pickSetValue(g, setValueDate{})
	setField(t, h, "date", "nope")
	h.press("enter")
	h.want("date must look like")
	h.press("esc")
	file := filepath.Join(t.TempDir(), "f.bin")
	os.WriteFile(file, []byte{1, 2, 3}, 0o600)
	h.a.pickSetValue(g, setValueFile{})
	setField(t, h, "path", file)
	h.press("enter")
	if v, _ := g.CursorValue(); string(v.([]byte)) != "\x01\x02\x03" {
		t.Fatalf("file cell %v", v)
	}
}

// Set Value acts on every selected row, as Delete and Duplicate do and as it does in the browser.
func TestSetValueInEverySelectedRow(t *testing.T) {
	for _, where := range []string{"table", "result"} {
		h := newHarness(t, nil)
		h.connect()
		var g *Grid
		if where == "table" {
			h.openCustomers()
			g = h.a.ws().tab().(*tableTab).grid
		} else {
			queryResult(h, "select * from customers")
			g = h.a.ws().tab().(*queryTab).curResult().grid
			if !g.Editable {
				t.Fatal("the result is not editable")
			}
		}
		h.press("g", "l", "shift+down", "shift+down")
		h.prefix("alt+enter")
		h.want("Set value in 3 rows")
		h.press("enter") // NULL
		for i, r := range g.Rows {
			if !db.IsNull(r.Cur[1]) || !r.Dirty[1] || r.Dirty[2] {
				t.Errorf("%s: row %d holds %v, dirty %v", where, i, r.Cur, r.Dirty)
			}
		}
		h.want("in 3 row(s)")
		if ch := g.Changes(db.ObjRef{Name: "customers"}); len(ch) != 3 {
			t.Errorf("%s: %d changes", where, len(ch))
		}
		if g.Undo(); g.HasPending() {
			t.Errorf("%s: one undo does not take it back", where)
		}

		h.press("g", "shift+down")
		file := filepath.Join(t.TempDir(), "f.txt")
		os.WriteFile(file, []byte("xyz"), 0o600)
		h.a.pickSetValue(g, setValueFile{})
		setField(t, h, "path", file)
		h.press("enter")
		if g.PendingRows() != 2 || !strings.Contains(h.a.toast, "into 2 rows") {
			t.Errorf("%s: a file went into %d rows, toast %q", where, g.PendingRows(), h.a.toast)
		}
		g.Undo()

		h.press("g")
		g.DeleteRows()
		h.press("g", "shift+down")
		h.prefix("alt+enter")
		h.wantNot("Set value in") // one of the two takes no value
		h.press("enter")
		if g.Rows[0].State != rowDeleted || db.IsNull(g.Rows[0].Cur[1]) || !db.IsNull(g.Rows[1].Cur[1]) {
			t.Errorf("%s: a row marked for deletion: %v, %v", where, g.Rows[0].Cur, g.Rows[1].Cur)
		}
	}
}
