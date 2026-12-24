package ui

import (
	"errors"
	"testing"

	"manydb/internal/config"
)

func (h *harness) down(err error) {
	h.fake.mu.Lock()
	h.fake.down = err
	h.fake.mu.Unlock()
}

// commitsNothing: the server is back, and a commit of the open tab has nothing to send.
func (h *harness) commitsNothing(what string, before int) {
	h.t.Helper()
	h.down(nil)
	h.prefix("s")
	h.fake.mu.Lock()
	defer h.fake.mu.Unlock()
	if len(h.fake.applied) != before {
		h.t.Errorf("%s: the commit sent %v", what, h.fake.applied[before:])
	}
	if d, ok := h.a.ws().tab().(interface{ Dirty() bool }); ok && d.Dirty() {
		h.t.Errorf("%s: the tab is still dirty", what)
	}
}

// #750: "Discard" drops the edits when it is confirmed, also when the load after it fails.
func TestDiscardedEditsAreGoneWhenTheLoadFails(t *testing.T) {
	for what, load := range map[string]func(h *harness){
		"sort":   func(h *harness) { h.press("s") },
		"reload": func(h *harness) { h.run("reload_tab") },
		"filter": func(h *harness) { h.run("filters"); h.typeText("x"); h.press("enter") },
		"hide":   func(h *harness) { h.run("hide_column") },
	} {
		h := newHarness(t, nil)
		tt := editName(h)
		h.down(errors.New("connection reset"))
		load(h)
		h.want("iscard pending changes?")
		h.press("y")
		h.want("Could not load customers")
		if tt.grid.HasPending() {
			t.Errorf("%s: the edits are still pending", what)
		}
		h.commitsNothing(what, 0)
	}
}

// The same for the structure: a reload that fails, and the reload after a commit.
func TestStructureEditsAreGoneWhenTheLoadFails(t *testing.T) {
	for what, commit := range map[string]bool{"reload": false, "commit": true} {
		h := newHarness(t, nil)
		h.connect()
		h.openCustomers()
		tt := h.a.ws().tab().(*tableTab)
		h.run("show_structure")
		h.press("right", "e")
		h.typeText("2")
		h.press("enter")
		if !tt.structPending() {
			t.Fatal("no pending structure change")
		}
		sent := 0
		if commit {
			h.fake.downAfter = errors.New("connection reset")
			h.prefix("s")
			sent = 1
		} else {
			h.run("reload_tab")
			h.down(errors.New("connection reset"))
			h.press("y")
		}
		h.want("connection reset")
		h.commitsNothing(what, sent)
	}
}

// With result_mode = append the edited result stays, without the edits the user has discarded.
func TestRunAgainDropsTheResultEdits(t *testing.T) {
	h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.Editor.ResultMode = "append" })
	h.connect()
	h.prefix("e")
	h.typeText("select * from customers")
	h.run("run_current")
	q := h.queryTab()
	first := q.curResult()
	q.focusResults = true
	h.press("right", "e")
	h.typeText("XX")
	h.press("enter")
	if !first.grid.HasPending() {
		t.Fatal("no pending edit")
	}
	h.run("run_current")
	h.want("Discard pending result edits?")
	h.press("y")
	if len(q.res) != 2 || first.grid.HasPending() {
		t.Errorf("%d results, pending %v", len(q.res), first.grid.HasPending())
	}
}
