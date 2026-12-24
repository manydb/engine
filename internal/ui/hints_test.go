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
