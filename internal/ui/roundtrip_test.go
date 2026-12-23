package ui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
)

// runScript runs text in the open editor, all of it.
func (h *harness) runScript(text string) *queryTab {
	h.t.Helper()
	h.prefix("e")
	h.queryTab().ed.SetText(text)
	h.run("run_all")
	return h.queryTab()
}

// The table tabs belong to the database the connection ends on: they are not closed for a visit elsewhere.
func TestUseAndBackKeepsTheTableTabs(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	w := h.a.ws()
	tt := w.tab().(*tableTab)
	h.press("right", "enter")
	h.typeText("X")
	h.press("ctrl+s")
	q := h.runScript("select * from customers; USE other; select * from customers; USE shop; select * from customers")
	h.want("if they stop before that")
	h.press("y")
	if tableTabs(w) != 1 || w.shown != "shop" || w.away != nil || !tt.Dirty() {
		t.Fatalf("%d table tabs, on %s, away %v, edit kept %v", tableTabs(w), w.shown, w.away != nil, tt.Dirty())
	}
	if len(q.res) != 5 || q.res[0].ref == nil || q.res[2].ref != nil || q.res[2].grid.Editable || q.res[4].ref == nil {
		t.Fatalf("a result of the other database can be edited, or one of this cannot: %+v", q.res)
	}
}

// A run that stops on the way leaves the connection elsewhere: then the tabs of the old database do close.
func TestUseAndBackThatStopsOnTheWay(t *testing.T) {
	for name, script := range map[string]string{"use fails": "USE other; use boom boom; USE shop", "never meant to": "USE other; USE shop; USE other"} {
		h := newHarness(t, nil)
		h.connect()
		h.openCustomers()
		h.runScript(script)
		w := h.a.ws()
		if tableTabs(w) != 0 || w.shown != "other" || w.away != nil {
			t.Errorf("%s: %d table tabs, on %s, away %v", name, tableTabs(w), w.shown, w.away != nil)
		}
	}
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.a.d.Cfg.Editor.ReturnOnError = true
	h.runScript("USE other; boom; USE shop")
	if w := h.a.ws(); tableTabs(w) != 0 || w.shown != "other" {
		t.Errorf("stopped by an error: %d table tabs, on %s", tableTabs(w), w.shown)
	}
}

// A table that was read while the run was elsewhere holds the rows of the other database.
func TestTablesReadDuringTheTripAreReadAgain(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	w := h.a.ws()
	tt := w.tab().(*tableTab)
	h.prefix("e")
	q := h.queryTab()
	q.ed.SetText("USE other; select 1; USE shop")
	cmd := q.runAll()
	step := func() { // one statement and its answer; what else was asked for (timers) is left alone
		t.Helper()
		got := make(chan wsMsg, 8)
		runLeaves(cmd, func(m tea.Msg) {
			if wm, ok := m.(wsMsg); ok {
				if _, ok := wm.msg.(queryDoneMsg); ok {
					got <- wm
				}
			}
		})
		select {
		case m := <-got:
			_, cmd = h.a.Update(m)
		case <-time.After(5 * time.Second):
			t.Fatal("no statement ran")
		}
	}
	step()
	if w.away == nil || tableTabs(w) != 1 {
		t.Fatalf("away %v, %d table tabs", w.away != nil, tableTabs(w))
	}
	h.fake.rows[0][1] = "Other"
	h.pump(tt.load())
	h.fake.rows[0][1] = "Ann"
	if got := tt.grid.Rows[0].Cur[1]; got != "Other" {
		t.Fatalf("the test read %v", got)
	}
	h.pump(cmd)
	if w.away != nil || tt.loading || tt.grid.Rows[0].Cur[1] != "Ann" {
		t.Fatalf("away %v, loading %v, row %v", w.away != nil, tt.loading, tt.grid.Rows[0].Cur)
	}
}

// runLeaves runs cmd and the commands in it, each on its own goroutine as Bubble Tea does.
func runLeaves(cmd tea.Cmd, got func(tea.Msg)) {
	if cmd == nil {
		return
	}
	go func() {
		m := cmd()
		if b, ok := m.(tea.BatchMsg); ok {
			for _, c := range b {
				runLeaves(c, got)
			}
			return
		}
		got(m)
	}()
}

func TestReturnsNamesTheLastSwitch(t *testing.T) {
	for script, want := range map[string]bool{"USE b; USE a": true, "USE b; USE `a`; select 1": true, "USE b; USE a; USE b": false, "select 1": false, "USE b": false} {
		q := db.Split("mysql", script)
		if got := returns("mysql", "a", q); got != want {
			t.Errorf("%s: %v", strings.TrimSpace(script), got)
		}
	}
}
