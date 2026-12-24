package ui

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
	"manydb/internal/importer"
)

// #833: what loads the rows again after it wrote to the table asks about unsent edits first, as a sort does.
func TestActionsThatReloadAskAboutEdits(t *testing.T) {
	file := filepath.Join(t.TempDir(), "in.csv")
	if err := os.WriteFile(file, []byte("id,name\n9,Zoe\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for what, act := range map[string]func(h *harness, tt *tableTab){
		"structure": func(h *harness, tt *tableTab) {
			if tt.view != viewStructure {
				h.run("show_structure")
				h.press("right", "e")
				h.typeText("2")
				h.press("enter")
			}
			h.prefix("s")
		},
		"import": func(h *harness, tt *tableTab) {
			h.pump(h.a.ws().startImport(file, importer.Options{Source: "csv", Table: tt.ref, Header: true}))
		},
		"bulk update": func(h *harness, tt *tableTab) {
			h.run("bulk_update")
			setField(t, h, "set", "email=x@y.z")
			h.press("enter", "enter")
		},
	} {
		h := newHarness(t, nil)
		tt := editName(h)
		tt.filters = db.FilterSet{Filters: []db.Filter{{Column: "id", Op: ">", Value: "0", Enabled: true}}}
		tt.markApplied()
		act(h, tt)
		h.want("Discard pending changes?")
		h.press("esc")
		if len(h.fake.applied) != 0 || !tt.grid.HasPending() {
			t.Errorf("%s: after Cancel %d batches were sent, edits kept: %v", what, len(h.fake.applied), tt.grid.HasPending())
		}
		act(h, tt)
		h.press("y")
		if len(h.fake.applied) != 1 || tt.grid.HasPending() {
			t.Errorf("%s: after Discard %d batches were sent, edits left: %v", what, len(h.fake.applied), tt.grid.HasPending())
		}
	}
}

// What is edited while an import runs is still there after the reload; a cell editor that is open is not closed.
func TestImportKeepsWhatIsEditedMeanwhile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "in.csv")
	if err := os.WriteFile(file, []byte("id,name\n9,Zoe\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, typing := range []bool{false, true} {
		h := newHarness(t, nil)
		h.connect()
		h.openCustomers()
		tt := h.a.ws().tab().(*tableTab)
		start := h.a.ws().startImport(file, importer.Options{Source: "csv", Table: tt.ref, Header: true})
		h.press("right", "e")
		h.typeText("XX")
		if !typing {
			h.press("enter")
		}
		h.fake.mu.Lock()
		h.fake.rows = append([][]any{{int64(0), "First", nil}}, h.fake.rows...)
		h.fake.mu.Unlock()
		h.pump(start)
		if typing {
			if !tt.grid.Editing() {
				t.Error("the cell editor was closed")
			}
			h.want("reload customers to see them")
			continue
		}
		if r := tt.grid.Rows[1]; len(tt.grid.Rows) != 4 || r.Cur[1] != "AnnXX" || !r.Dirty[1] || tt.grid.PendingRows() != 1 {
			t.Errorf("%d rows, row 2 %v dirty %v", len(tt.grid.Rows), r.Cur, r.Dirty)
		}
	}
}

// An edit of a column that is gone is dropped and named; the other edits of its row stay.
func TestPutBackNamesColumnsThatAreGone(t *testing.T) {
	g := &Grid{Editable: true}
	g.SetData([]gridCol{{Name: "id", PK: true}, {Name: "name"}, {Name: "city"}}, [][]any{{int64(1), "a", "x"}, {int64(2), "b", "y"}})
	g.row, g.col = 0, 1
	g.SetCell("A")
	g.col = 2
	g.SetCell("X")
	g.row = 1
	g.SetCell("Y")
	keep := g.pendingRows()
	g.SetData([]gridCol{{Name: "id", PK: true}, {Name: "name"}, {Name: "town"}}, [][]any{{int64(1), "a", "x"}, {int64(2), "b", "y"}})
	lost, cols := g.putBack(keep)
	if lost != 0 || !reflect.DeepEqual(cols, []string{"city"}) {
		t.Errorf("%d rows, columns %v", lost, cols)
	}
	if ch := g.Changes(db.ObjRef{Name: "t"}); len(ch) != 1 || len(ch[0].Set) != 1 || ch[0].Set[0] != (db.KeyVal{Col: "name", Val: "A"}) {
		t.Errorf("%+v", ch)
	}
	if got := droppedEdits(lost, cols); got != "The table was reloaded: pending values of city were dropped: the rows have no such column now" {
		t.Error(got)
	}
}

// Edits that are on their way to the server are not offered for discarding.
func TestGuardRefusesWhileSending(t *testing.T) {
	h := newHarness(t, nil)
	tt := editName(h)
	w := h.a.ws()
	w.applying, w.apply = true, &applyRun{tab: tt}
	h.pump(w.guardRows(tt.ref, func() tea.Cmd { t.Error("it ran"); return nil }))
	h.want("a change is still being sent")
	if len(h.a.overlays) > 0 || !tt.grid.HasPending() {
		t.Error("it asked, or the edits are gone")
	}
}
