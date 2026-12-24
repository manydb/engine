package ui

import (
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
)

// #121: a table without columns can have rows: copying and editing in it must not end the program.
func TestTableWithoutColumns(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	g := h.a.ws().tab().(*tableTab).grid
	g.SetData(nil, [][]any{{}, {}})
	g.Editable = true
	for _, a := range []string{"copy_cells", "copy_rows", "copy_column"} {
		h.a.toast = ""
		h.run(a)
		h.want("nothing to copy")
	}
	h.press("c", "e", "enter", "esc")
	queryResult(h, "select * from customers")
	h.queryTab().curResult().grid.SetData(nil, [][]any{{}})
	h.press("c")
	h.want("nothing to copy")
}

// #125: a cancelled load leaves the tab as it was: same page, order and row numbers, still editable.
func TestCancelledLoadGoesBack(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	tt := h.a.ws().tab().(*tableTab)
	tt.offset, tt.sort = 100, []db.Sort{{Column: "name"}}
	tt.load() // never answered
	tt.CancelWork()
	if tt.offset != 0 || tt.sort != nil || !tt.grid.Editable || !tt.counted || tt.loading {
		t.Fatalf("offset %d sort %v editable %v counted %v loading %v", tt.offset, tt.sort, tt.grid.Editable, tt.counted, tt.loading)
	}
	h.want("rows 1–3 of 3")
}

// #126: reloading everything while another tab loads: its dropped answer is asked for again.
func TestReloadKeepsOtherTabsLoading(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	tt := h.a.ws().tab().(*tableTab)
	cmd := tt.load()
	h.prefix("e") // another tab in front
	h.run("reload")
	h.pump(cmd) // the answers of the old generation
	if tt.loading || !tt.grid.Editable || !tt.counted {
		t.Fatalf("loading %v editable %v counted %v", tt.loading, tt.grid.Editable, tt.counted)
	}
}

// #143: an editing key that a read-only grid refuses says so.
func TestReadOnlyGridAnswersEditKeys(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	tt := h.a.ws().tab().(*tableTab)
	tt.grid.Editable = false
	for _, act := range []func(){
		func() { h.press("i") }, func() { h.press("e") }, func() { h.press("delete") },
		func() { h.run("add_row") }, func() { h.run("delete_rows") }, func() { h.run("duplicate_rows") },
	} {
		h.a.toast = ""
		act()
		h.want("customers is read-only")
	}
	tt.grid.Editable, tt.loading = false, true
	h.press("i")
	h.want("customers is still loading")
}

// #144: an empty value is copied like any other, so an older copy is not pasted by mistake.
func TestCopyEmptyValue(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.rows = [][]any{{int64(1), "", "x"}}
	h.connect()
	h.press("enter", "right")
	h.run("copy_cells")
	h.want("copied an empty value")
}

// #128: the message line under the rows of a statement that also raised a notice.
func TestNoticeUnderRows(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	queryResult(h, "select * from customers")
	h.queryTab().curResult().msg = "NOTICE: careful"
	h.want("NOTICE: careful")
	h.want("Cy") // and the rows
}

// #141: after a cancel the process list opens only when the server still runs something.
func TestCancelOpensProcessesOnlyWhenBusy(t *testing.T) {
	for _, procs := range [][]db.ProcessInfo{nil, {{ID: "5", State: "Sleep", Idle: true}}, {{ID: "5", Idle: true}, {ID: "7", Query: "select pg_sleep(9)"}}} {
		h := newHarness(t, nil)
		h.connect()
		h.openCustomers()
		h.fake.procs = procs
		h.a.ws().caps.ProcessList = true
		h.a.ws().tab().(*tableTab).load()
		h.a.term.lastKey = time.Now()
		h.run("cancel_queries")
		if got := len(h.a.overlays) == 1; got != (len(procs) == 2) {
			t.Errorf("%d processes left: list open %v", len(procs), got)
		}
	}
	h := newHarness(t, nil)
	h.connect()
	h.fake.procs = []db.ProcessInfo{{ID: "7"}}
	h.a.ws().caps.ProcessList = true
	cmd := h.a.ws().processesLeft()
	h.a.Update(tea.KeyPressMsg{Code: 'j', Text: "j"})
	h.pump(cmd)
	if len(h.a.overlays) > 0 {
		t.Error("the list opened under a key press")
	}
}
