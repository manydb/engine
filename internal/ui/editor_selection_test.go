package ui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// TestSelectionAfterwards: what is selected after each way to change or replace the text (engine#951). What stays selected
// is what the run key runs, so nothing may be selected that the user did not select.
func TestSelectionAfterwards(t *testing.T) {
	const script = "delete from log;\nselect 7;"
	key := func(e *Editor, keys ...string) {
		for _, k := range keys {
			e.Handle(keyMsg(k))
		}
	}
	typed := func(e *Editor, s string) {
		for _, r := range s {
			e.Handle(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
	}
	paste := func(e *Editor) { e.Handle(tea.PasteMsg{Content: script}) }
	for _, c := range []struct {
		name, text string
		do         func(*Editor)
		want, sel  string
	}{
		{"select all, paste", "", func(e *Editor) { key(e, "ctrl+a"); paste(e) }, script, ""},
		{"the action, paste", "", func(e *Editor) { e.SelectAll(); paste(e) }, script, ""},
		{"select all, type", "", func(e *Editor) { key(e, "ctrl+a"); typed(e, "select 41;") }, "select 41;", ""},
		{"select all, Enter, type", "", func(e *Editor) { key(e, "ctrl+a", "enter"); typed(e, "a") }, "\na", ""},
		{"select all, Tab, type", "", func(e *Editor) { key(e, "ctrl+a", "tab"); typed(e, "a") }, "    a", ""},
		{"select all, bracket, type", "", func(e *Editor) { key(e, "ctrl+a"); typed(e, "(a)b") }, "(a)b", ""},
		{"select all over text, paste", "old", func(e *Editor) { key(e, "ctrl+a"); paste(e) }, script, ""},
		{"paste over a part", "a b", func(e *Editor) { key(e, "shift+right"); paste(e) }, script + " b", ""},
		{"there and back, type", "xy", func(e *Editor) { key(e, "shift+right", "shift+left"); typed(e, "abc") }, "abcxy", ""},
		{"there and back, move", "xy", func(e *Editor) { key(e, "shift+right", "shift+left", "right") }, "xy", ""},
		{"there and back, backspace", "abc", func(e *Editor) { key(e, "ctrl+e", "shift+left", "shift+right", "backspace") }, "ab", ""},
		{"a bracket typed over a selection before one", "f(a)", func(e *Editor) {
			e.SelectBytes(2, 3)
			typed(e, ")")
		}, "f())", ""},
		{"undo and redo", "", func(e *Editor) { key(e, "ctrl+a"); paste(e); e.SelectAll(); e.Undo(); e.Redo() }, script, ""},
		{"undo", "one", func(e *Editor) { key(e, "ctrl+a"); paste(e); key(e, "ctrl+a", "ctrl+z") }, "one", ""},
		{"new text", "one", func(e *Editor) { e.SelectAll(); e.SetText(script) }, script, ""},
		{"Beautify's replace", "one", func(e *Editor) { e.SelectAll(); e.Replace(script) }, script, ""},
		{"Beautify's replace of nothing", "", func(e *Editor) { e.SelectAll(); e.Replace(script) }, script, ""},
		{"replace all", "one one", func(e *Editor) { e.SelectAll(); e.ReplaceAll("one", "three") }, "three three", ""},
		{"a completion", "", func(e *Editor) {
			e.Opts.Autocomplete = true
			e.Complete = func(string) []Candidate { return []Candidate{{Text: "saved", Insert: script}} }
			key(e, "ctrl+a")
			typed(e, "s")
			key(e, "tab")
		}, script, ""},
		{"a click", "one two", func(e *Editor) { e.SelectAll(); e.ClickAt(e.gutterW()+2, 0) }, "one two", ""},
		{"kill to the end", "one two", func(e *Editor) { key(e, "shift+right", "ctrl+k") }, "o", ""},
		{"an empty block, paste", "", func(e *Editor) { e.toggleBlock(); paste(e) }, script, ""},
		{"an empty block, type", "", func(e *Editor) { e.toggleBlock(); typed(e, "abc") }, "abc", ""},
		{"an empty block, backspace", "abc", func(e *Editor) { key(e, "ctrl+e"); e.toggleBlock(); key(e, "backspace") }, "ab", ""},
		{"a block, select all", "ab\ncd", func(e *Editor) { e.toggleBlock(); key(e, "right", "ctrl+a") }, "ab\ncd", "ab\ncd"},
		{"a block, find", "ab\ncd", func(e *Editor) { e.toggleBlock(); e.Find("d") }, "ab\ncd", "d"},
		{"vim: visual, paste", "x", func(e *Editor) { e.extra("vim_mode"); key(e, "v"); paste(e) }, script, ""},
		{"vim: visual, click", "one two", func(e *Editor) { e.extra("vim_mode"); key(e, "v"); e.ClickAt(e.gutterW()+2, 0) }, "one two", ""},
		{"vim: select all, i, type", "one", func(e *Editor) { e.extra("vim_mode"); key(e, "ctrl+a", "i"); typed(e, "a") }, "onea", ""},
		{"vim: select all, o, type", "one", func(e *Editor) { e.extra("vim_mode"); key(e, "ctrl+a", "o"); typed(e, "a") }, "one\na", ""},
		// what keeps a selection on purpose
		{"vim: visual, undo", "x", func(e *Editor) { e.extra("vim_mode"); paste(e); key(e, "V"); e.Undo() }, "x", "x"}, // the mode goes on, [VL] is shown
		{"select all", "one two", func(e *Editor) { key(e, "ctrl+a") }, "one two", "one two"},
		{"find", "one two", func(e *Editor) { e.Find("two") }, "one two", "two"},
		{"upper case", "one two", func(e *Editor) { e.Find("two"); e.transform("upper_case") }, "one TWO", "TWO"},
	} {
		e := NewEditor("postgres", EditorOpts{CloseBraces: true, CompleteKey: "enter_or_tab"})
		e.W, e.H = 60, 10
		e.SetText(c.text)
		c.do(e)
		if e.Text() != c.want || e.Selection() != c.sel {
			t.Errorf("%s: text %q, selected %q; want %q, %q", c.name, e.Text(), e.Selection(), c.want, c.sel)
		}
		if c.sel == "" && (e.anchor != nil || e.blk != nil) {
			t.Errorf("%s: a start of a selection is left behind", c.name)
		}
	}
}

// TestRunBarNamesWhatRuns: the hint beside the run key names the selection or the statement at the cursor, whichever the
// key runs, before it is pressed.
func TestRunBarNamesWhatRuns(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	h.press("ctrl+a")
	h.pump(func() tea.Msg { return tea.PasteMsg{Content: "select 1;\nselect 2;\nselect 3;"} })
	q := h.queryTab()
	is := func(want string, runs int) {
		t.Helper()
		h.want(want)
		if got := len(q.currentStmts()); got != runs {
			t.Errorf("%s: the key runs %d statements", want, got)
		}
	}
	is("run statement at cursor", 1)
	h.press("ctrl+a")
	is("run selection (3 statements)", 3)
	h.press("esc")
	is("run statement at cursor", 1)
	h.press("shift+left", "shift+left")
	is("run selection (1 statement)", 1)
	h.press("ctrl+e")
	h.typeText("  ")
	h.press("shift+left") // a blank is not a selection to run
	is("run statement at cursor", 1)
	th := h.a.th
	h.press("ctrl+a")
	q.status = "12.5ms"
	for w, want := range map[int]string{112: "limit 1000", 87: "run selection (3 statements)", 70: "C-d M-↵", 40: "run selection"} { // what gives way: the limit, the count, the status
		bar := stripANSI(q.runBar(th, w))
		if !strings.Contains(bar, "run selection") || !strings.Contains(bar, want) || w > 40 && !strings.Contains(bar, "12.5ms") || width(bar) > w {
			t.Errorf("%d wide: %q", w, bar)
		}
	}
	h.press("esc")
	h.press("ctrl+a")
	h.typeText("select 4;")
	if q.ed.Text() != "select 4;" {
		t.Errorf("typed over all: %q", q.ed.Text())
	}
}
