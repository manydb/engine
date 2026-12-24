package ui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// P2-70: toggling vim off clears visual and ":" mode.
func TestTUI1VimOffClearsModes(t *testing.T) {
	e := NewEditor("postgres", EditorOpts{})
	e.Insert("select 1")
	e.extra("vim_mode")
	e.vim.vmode, e.vim.cmdOn, e.vim.cmd = 'v', true, "w"
	e.extra("vim_mode")
	if e.vim.on || e.vim.vmode != 0 || e.vim.cmdOn || e.vim.cmd != "" || e.HasSelection() {
		t.Fatalf("state %+v", e.vim)
	}
	e.extra("vim_mode")
	if e.vim.cmdOn {
		t.Fatal("re-enabling resumed command mode")
	}
}

func TestM3VimModeDeletesAChar(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	h.typeText("abc")
	h.prefix("v")
	h.want("[N]")
	h.press("0", "x")
	q := h.a.ws().tab().(*queryTab)
	if q.ed.Text() != "bc" {
		t.Fatalf("text %q", q.ed.Text())
	}
	h.typeText("z") // unknown normal-mode letters must not insert
	h.press("i", "q", "esc")
	if q.ed.Text() != "qbc" {
		t.Fatalf("insert mode: %q", q.ed.Text())
	}
	h.press("o")
	h.typeText("n")
	h.press("esc", "g", "g", "d", "d", "p")
	if q.ed.Text() != "n\nqbc" {
		t.Fatalf("dd p: %q", q.ed.Text())
	}
	h.press("u")
	h.prefix("v")
	h.wantNot("[N]")
}

func TestVimNormalModeIgnoresEditingKeys(t *testing.T) {
	e := NewEditor("postgres", EditorOpts{})
	e.SetText("select 1")
	e.vim.on, e.vim.insert = true, false
	e.cur = pos{0, 3}
	for _, c := range []rune{tea.KeyEnter, tea.KeyTab, tea.KeyBackspace, tea.KeyDelete} {
		e.Handle(tea.KeyPressMsg{Code: c})
		if e.Text() != "select 1" {
			t.Fatalf("key %v edited the buffer: %q", c, e.Text())
		}
	}
}

// Undo in visual mode can take away the line the selection began on.
func TestVimUndoInVisualMode(t *testing.T) {
	e := NewEditor("postgres", EditorOpts{})
	e.W, e.H = 40, 5
	e.Handle(tea.PasteMsg{Content: "a"})
	e.Handle(tea.PasteMsg{Content: "\nselect 1\nselect 2"})
	e.extra("vim_mode")
	for _, k := range []string{"v", "k", "ctrl+z"} {
		e.Handle(keyMsg(k))
	}
	e.View(NewTheme(configTheme()), true)
	e.Handle(keyMsg("o"))
	e.Handle(keyMsg("y"))
	if e.Text() != "a" || e.cur.row != 0 {
		t.Errorf("text %q, cursor %v", e.Text(), e.cur)
	}
}

// Esc ends whatever was started in normal mode: the tab kept the key for itself, so d, Esc, w deleted a word and the ":"
// line stayed open (engine#1021). f, t, z, r, / and " start nothing in this editor; they must not take the key after Esc either.
func TestVimEscEndsWhatWasStarted(t *testing.T) {
	for _, started := range []string{"", "d", "c", "y", ">", "<", "g", "3", "10", "2d", "d2", "2d3", "y3", "dg", "v", "V", "v3", "vg", "vl",
		":", ":w", ":3", "z", "f", "t", "df", "dt", "\"", "\"a", "r", "/", "/th", "i", "a", "3i"} {
		h := newHarness(t, nil)
		h.connect()
		h.prefix("e")
		q := h.queryTab()
		q.ed.SetText("one two three four five\nsix")
		q.ed.extra("vim_mode")
		q.ed.vim.reg = "kept"
		h.typeText(started)
		if strings.HasPrefix(started, ":") && !q.ed.vim.cmdOn {
			t.Fatalf("%s: the command line is not open", started)
		}
		h.press("esc")
		if v := q.ed.vim; v.pend != "" || v.count != 0 || v.opN != 0 || v.vmode != 0 || v.cmdOn || v.insert || v.reg != "kept" || q.ed.HasSelection() {
			t.Errorf("%s, Esc: %+v, selected %q", started, v, q.ed.Selection())
		}
		q.ed.cur = pos{}
		h.press("w")
		if q.ed.Text() != "one two three four five\nsix" || q.ed.cur != (pos{0, 4}) {
			t.Errorf("%s, Esc, w: text %q, cursor %v", started, q.ed.Text(), q.ed.cur)
		}
		if len(h.a.ws().tabs) != 1 {
			t.Errorf("%s: a tab was opened or closed", started)
		}
		h.press("esc", "i") // and the keys go on as usual
		h.typeText("x")
		if q.ed.Text() != "one xtwo three four five\nsix" {
			t.Errorf("%s: typed after it: %q", started, q.ed.Text())
		}
	}
}

// Without the Vim keys Esc closes the completion list and ends the selection.
func TestEscInTheEditor(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	h.typeText("select * from cus")
	q := h.queryTab()
	if !q.ed.ac.open {
		t.Fatal("no completion list")
	}
	h.press("esc")
	if q.ed.ac.open || q.ed.Text() != "select * from cus" {
		t.Errorf("list open %v, text %q", q.ed.ac.open, q.ed.Text())
	}
	h.press("ctrl+a", "esc")
	if q.ed.HasSelection() {
		t.Errorf("still selected: %q", q.ed.Selection())
	}
}
