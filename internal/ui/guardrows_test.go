package ui

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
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
	h.pump(w.askLosing(w.tablesOf(tt.ref), func(func()) tea.Cmd { t.Error("it ran"); return nil }))
	h.want("a change is still being sent")
	if len(h.a.overlays) > 0 || !tt.grid.HasPending() {
		t.Error("it asked, or the edits are gone")
	}
}

// Discard agrees to lose the edits if the action happens: declined at a later question, or refused by the server, it loses nothing.
func TestDiscardLosesNothingWhenTheActionDoesNotHappen(t *testing.T) {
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
		h := newHarness(t, func(c *config.Connection, _ *config.Config) { c.SafeMode = "alert2" })
		tt := editName(h)
		tt.filters = db.FilterSet{Filters: []db.Filter{{Column: "id", Op: ">", Value: "0", Enabled: true}}}
		tt.markApplied()
		for _, refused := range []bool{false, true} {
			act(h, tt)
			h.want("Discard pending changes?")
			h.press("y")
			h.want("send to the server?")
			if refused {
				h.fake.failApply = errors.New("the server says no")
				h.press("y")
				h.want("the server says no")
				h.press("esc")
			} else {
				h.press("esc")
			}
			if len(h.fake.applied) != 0 || tt.grid.PendingRows() != 1 || tt.grid.Rows[0].Cur[1] != "AnnXX" {
				t.Errorf("%s, refused by the server %v: %d batches sent, %d rows pending", what, refused, len(h.fake.applied), tt.grid.PendingRows())
			}
		}
		h.fake.failApply = nil
		act(h, tt)
		h.press("y", "y")
		if len(h.fake.applied) != 1 || tt.grid.HasPending() {
			t.Errorf("%s: %d batches sent, edits left %v", what, len(h.fake.applied), tt.grid.HasPending())
		}
	}
}

// Two tabs of one table are asked about once. What is edited after the answer is not lost.
func TestImportAsksOnceForAllTabs(t *testing.T) {
	file := filepath.Join(t.TempDir(), "in.csv")
	if err := os.WriteFile(file, []byte("id,name\n9,Zoe\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, nil)
	first := editName(h)
	w := h.a.ws()
	h.pump(w.openObject(first.ref, true))
	h.press("right", "e")
	h.typeText("YY")
	h.press("enter")
	second := w.tab().(*tableTab)
	if first == second || !second.grid.HasPending() {
		t.Fatal("no second tab with an edit")
	}
	load := func() { h.pump(w.startImport(file, importer.Options{Source: "csv", Table: first.ref, Header: true})) }
	load()
	h.want("They are in tab 1 and tab 2.")
	h.press("esc")
	if len(h.a.overlays) != 0 || !first.grid.HasPending() || !second.grid.HasPending() || len(h.fake.applied) != 0 {
		t.Fatal("Cancel lost an edit, asked again, or imported")
	}
	load()
	_, start := h.a.Update(tea.KeyPressMsg{Code: 'y', Text: "y"}) // the import runs
	second.grid.row, second.grid.col = 1, 1
	second.grid.SetCell("later")
	h.pump(start)
	if len(h.fake.applied) != 1 || first.grid.HasPending() || second.grid.PendingRows() != 1 || second.grid.Rows[0].Cur[1] != "Ann" || second.grid.Rows[1].Cur[1] != "later" {
		t.Errorf("%d batches; first pending %v; second %v %v", len(h.fake.applied), first.grid.HasPending(), second.grid.Rows[0].Cur, second.grid.Rows[1].Cur)
	}
}

// The same for running over an edited result, and the form of a schema names the edits in its tables.
func TestRunAgainDeclinedKeepsTheResultEdits(t *testing.T) {
	h := newHarness(t, func(c *config.Connection, _ *config.Config) { c.SafeMode = "alert1" })
	h.connect()
	h.prefix("e")
	h.typeText("select * from customers")
	h.run("run_current")
	h.press("y")
	q := h.queryTab()
	g := q.curResult().grid
	q.focusResults = true
	h.press("right", "e")
	h.typeText("XX")
	h.press("enter")
	h.run("run_current")
	h.want("Discard pending result edits?")
	h.press("y")
	h.want("send to the server?")
	h.press("esc")
	if !g.HasPending() || q.curResult().grid != g {
		t.Error("the edits are gone, and nothing ran")
	}
	h.run("run_current")
	h.press("y", "y")
	if q.curResult().grid == g {
		t.Error("it did not run")
	}
}

func TestDropSchemaNamesTheEdits(t *testing.T) {
	h := newHarness(t, nil)
	tt := editName(h)
	w := h.a.ws()
	w.sb.schemas = []string{tt.ref.Schema}
	h.pump(w.sb.dropSchema())
	h.press("enter")
	h.want("Pending edits in 1 tab will be lost")
}
