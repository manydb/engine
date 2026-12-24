package ui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/keymap"
)

// pressHint types a key as a hint writes it: "C-d s", "C-s", "/".
func (h *harness) pressHint(key string) {
	for _, k := range strings.Fields(strings.ReplaceAll(key, "↵", "Enter")) {
		c, err := keymap.Parse(k)
		if err != nil {
			h.t.Fatalf("the hint %q: %v", key, err)
		}
		h.press(c)
	}
}

// Every key that the status line and the help name for a pane does something there, with the keys as they are and with
// bindings that need no prefix.
func TestHintsNameKeysThatWork(t *testing.T) {
	panes := map[string]func(h *harness){
		"sidebar":     func(h *harness) { h.connect() },
		"grid":        func(h *harness) { h.connect(); h.openCustomers() },
		"structure":   func(h *harness) { h.connect(); h.openCustomers(); h.run("show_structure") },
		"ddl":         func(h *harness) { h.connect(); h.openCustomers(); h.run("show_ddl") },
		"editor":      func(h *harness) { h.connect(); h.prefix("e"); h.typeText("select 1") },
		"results":     func(h *harness) { h.connect(); queryResult(h, "select * from customers") },
		"chart":       func(h *harness) { h.connect(); queryResult(h, "select * from customers"); h.run("chart") },
		"message":     func(h *harness) { h.connect(); queryResult(h, "select * from customers"); h.press("m") },
		"builder":     func(h *harness) { h.connect(); h.run("query_builder") },
		"assistant":   func(h *harness) { h.connect(); h.run("assistant") },
		"console":     func(h *harness) { h.connect(); h.openCustomers(); h.run("toggle_console"); h.run("focus_down") },
		"empty start": func(h *harness) {},
	}
	keys := map[string]map[string][]string{"defaults": nil,
		"without the prefix": {"commit": {"-n C-s"}, "run_current": {"-n F5"}, "help": {"-n F1"}, "chart": {"-n F6"}, "set_limit": {"-n F7"}, "toggle_console": {"-n F8"}}}
	for name, open := range panes {
		for set, over := range keys {
			t.Run(name+", "+set, func(t *testing.T) {
				start := func() *harness {
					h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.KeyOverrides = over })
					h.a.Update(tea.WindowSizeMsg{Width: 170, Height: 40})
					open(h)
					return h
				}
				h := start()
				if s := h.screen(); strings.Contains(s, "C-d ? commit") || strings.Contains(s, "?  run") || strings.Contains(s, "with  ?") {
					t.Fatalf("a question mark for a key:\n%s", s)
				}
				pairs := h.a.contextHintPairs()
				for i := 0; i+1 < len(pairs); i += 2 {
					key, label := pairs[i], pairs[i+1]
					if !strings.HasPrefix(key, "C-d ") && (!strings.HasPrefix(key, "F") || len(key) != 2) && name != "console" {
						continue // a key of the pane itself
					}
					h := start()
					h.a.toast = ""
					h.pressHint(key)
					if strings.Contains(h.a.toast, "nothing to do here") || strings.Contains(h.a.toast, "no binding") || strings.Contains(h.a.toast, " works in ") {
						t.Errorf("%s (%s) says %q", key, label, h.a.toast)
					}
				}
			})
		}
	}
}

// The console named "?" for all its keys, and "?" does none of it.
func TestConsoleHint(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.run("toggle_console")
	h.run("focus_down")
	h.want("/  find   n/N  next   y  copy   e  errors   m  menu   Esc  back")
}

// The query builder and the assistant take the editor's keys but have only some, or none, of its actions.
func TestHelpListsWhatThePaneHas(t *testing.T) {
	for _, c := range []struct {
		pane string
		want string // the actions of the pane, in order
	}{{"query_builder", "run_current run_all cancel_query set_limit"}, {"assistant", ""}} {
		h := newHarness(t, nil)
		h.connect()
		h.run(c.pane)
		h.a.showHelp()
		var got []string
		for _, r := range h.a.overlays[len(h.a.overlays)-1].(*helpDlg).rows {
			if r.ctx == keymap.Editor {
				got = append(got, r.action)
			}
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("%s: the help lists %q", c.pane, got)
		}
		h.press("esc")
		for _, a := range got {
			h.a.toast = ""
			h.run(a)
			if strings.Contains(h.a.toast, "nothing to do here") {
				t.Errorf("%s: %s", c.pane, h.a.toast)
			}
		}
	}
}

// What the frame and the status line say about Enter is what Enter does (#828): it depends on the row, the hidden columns,
// the connection and on whether something is typed.
func TestEnterDoesWhatItsHintSays(t *testing.T) {
	customers := func(h *harness) *Grid { h.openCustomers(); return h.a.ws().tab().(*tableTab).grid }
	structure := func(view string, col int) func(h *harness) {
		return func(h *harness) {
			h.openCustomers()
			h.run(view)
			if view == "show_index" {
				h.run("add_row") // the table has none to show
			}
			h.a.ws().tab().(*tableTab).editGrid().GoCol(col, false)
		}
	}
	for _, c := range []struct {
		name     string
		readOnly bool
		open     func(h *harness)
		hint     string // what stands behind ↵; "" = no ↵
		shows    string // what the screen shows after Enter
	}{
		{"a cell", false, func(h *harness) { customers(h) }, "edit", "Edit id"},
		{"hidden key", false, func(h *harness) {
			customers(h)
			tt := h.a.ws().tab().(*tableTab)
			tt.hidden["id"] = true
			h.pump(tt.load())
		}, "quick look", "Quick look"},
		{"read-only connection", true, func(h *harness) { customers(h) }, "quick look", "Quick look"},
		{"deleted row", false, func(h *harness) { customers(h).DeleteRows() }, "quick look", "Quick look"},
		{"typing in a cell", false, func(h *harness) { customers(h); h.press("l", "e"); h.typeText("Q") }, "save", "customers ●"},
		{"no rows", false, func(h *harness) { customers(h).Rows = nil }, "", ""},
		{"row details", false, func(h *harness) { customers(h); h.a.ws().showDetail, h.a.ws().focusDetail = true, true }, "edit", "Edit id"},
		{"row details, read-only", true, func(h *harness) { customers(h); h.a.ws().showDetail, h.a.ws().focusDetail = true, true }, "quick look", "Quick look"},
		{"a result", false, func(h *harness) { queryResult(h, "select * from customers") }, "edit", "Edit id"},
		{"a result without its key", false, func(h *harness) { queryResult(h, "select name from customers") }, "quick look", "Quick look"},
		{"deleted row of a result", false, func(h *harness) { queryResult(h, "select * from customers"); h.run("delete_rows") }, "quick look", "Quick look"},
		{"typing in a result", false, func(h *harness) { queryResult(h, "select * from customers"); h.press("l", "e"); h.typeText("Q") }, "save", "SQL 1 ●"},
		{"structure, name", false, structure("show_structure", scName), "edit", ""},
		{"structure, nullable", false, structure("show_structure", scNull), "toggle", "customers ●"},
		{"structure, extra", false, structure("show_structure", scExtra), "column form", "Column id"},
		{"index, unique", false, structure("show_index", icUnique), "toggle", "customers ●"},
		{"index, method", false, structure("show_index", icAlgo), "edit", ""},
		{"searching the sidebar", false, func(h *harness) { h.a.ws().focusSB = true; h.press("/"); h.typeText("cust") }, "to the list", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, func(cn *config.Connection, _ *config.Config) { cn.ReadOnly = c.readOnly })
			h.size(170, 40)
			h.connect()
			c.open(h)
			h.a.toast = ""
			h.screen() // sets focusHint
			enter := func(line string) string {
				line, ok := " "+squash(line)+" ", false
				if _, line, ok = strings.Cut(line, " ↵ "); !ok {
					return ""
				}
				return line
			}
			frame, pairs := h.a.ws().focusHint, h.a.contextHintPairs()
			status := stripANSI(h.a.renderHints(pairs))
			for where, got := range map[string]string{"frame": enter(frame), "status line": enter(status)} {
				if where == "status line" && c.hint != "" && got == "" && strings.Contains(c.name, "result") {
					continue // it leaves Enter to the frame there
				}
				if c.hint == "" && got != "" || !strings.HasPrefix(got, c.hint) {
					t.Errorf("%s: ↵ %q, want %q", where, got, c.hint)
				}
			}
			before := len(h.a.overlays)
			h.press("enter")
			if c.shows != "" {
				h.want(c.shows)
			} else if len(h.a.overlays) != before {
				t.Errorf("Enter opened something:\n%s", h.screen())
			}
		})
	}
}

// While the rows load again the hint says what holds after it, so that it does not flicker at every page.
func TestHintHoldsDuringALoad(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	tt := h.a.ws().tab().(*tableTab)
	tt.load()
	if got := squash(stripANSI(tt.Hint(h.a.th))); !strings.HasPrefix(got, "↵ edit ") {
		t.Errorf("loading: %q", got)
	}
	tt.hidden["id"] = true
	if got := squash(stripANSI(tt.Hint(h.a.th))); !strings.HasPrefix(got, "↵ quick look ") {
		t.Errorf("loading without the key: %q", got)
	}
}
