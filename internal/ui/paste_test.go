package ui

import (
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// Text pasted into a cell is stored as it was, line breaks and tabs too.
func TestPasteIntoACellKeepsLineBreaks(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.press("l", "e", "ctrl+u")
	h.a.Update(tea.PasteMsg{Content: "one\r\ntwo\tthree\rfour\n"})
	h.press("enter")
	if v := h.a.ws().tab().(*tableTab).grid.Rows[0].Cur[1]; v != "one\ntwo\tthree\nfour" {
		t.Errorf("the cell holds %q", v)
	}
	h.want("one⏎two→three⏎four│")
}

// A paste is text and nothing else: no line of it answers a dialog, saves or runs.
func TestPasteWithLineBreaksActsOnNothing(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.a.push(newForm("Name it", []formField{{Key: "n", Label: "Name"}, {Key: "x", Label: "Other"}}, func(map[string]string) tea.Cmd {
		t.Error("the form was sent")
		return nil
	}))
	h.pump(func() tea.Msg { return tea.PasteMsg{Content: "a\ny\nb"} })
	h.want("a y b")
	h.press("esc")
	asked := &confirmDlg{title: "Delete?", yes: "Delete", onYes: func() tea.Cmd { t.Error("the paste answered yes"); return nil }}
	h.a.push(asked)
	h.pump(func() tea.Msg { return tea.PasteMsg{Content: "y\n"} })
	h.want("Delete?")
	h.press("n")
	h.pump(func() tea.Msg { return tea.PasteMsg{Content: "x\ndd\n"} })
	g := h.a.ws().tab().(*tableTab).grid
	if len(g.Rows) != 5 || g.PendingRows() != 2 || g.Rows[1].Cur[0] != "x" || g.Rows[2].Cur[0] != "dd" { // two new rows of text: no letter acted as a key
		t.Errorf("a paste into the grid gave %d rows, %d changed", len(g.Rows), g.PendingRows())
	}
}

// clipboardWith makes text the clipboard of the paste keys, or err the reason that it cannot be read.
func clipboardWith(t *testing.T, text string, err error) {
	t.Helper()
	for k, v := range map[string]string{"SSH_TTY": "", "SSH_CONNECTION": "", "MANYDB_OSC52": "", "TERM": "xterm-256color", "TERM_PROGRAM": ""} {
		t.Setenv(k, v)
	}
	read, wait := readSystemClip, clipWait
	t.Cleanup(func() { readSystemClip, clipWait = read, wait })
	readSystemClip, clipWait = func() (string, error) { return text, err }, time.Millisecond
}

// Most terminals do not answer an OSC 52 query, so the paste keys read the clipboard with the system's tool.
func TestPasteKeysReadTheSystemClipboard(t *testing.T) {
	clipboardWith(t, "7\tDee\tdee@x.io", nil)
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.prefix("v")
	g := h.a.ws().tab().(*tableTab).grid
	if len(g.Rows) != 4 || g.Rows[1].Cur[1] != "Dee" {
		t.Fatalf("paste_rows: %d rows", len(g.Rows))
	}
	h.want("pasted 1 row(s)")
	h.press("g")
	h.prefix("V")
	if g.Rows[0].Cur[2] != "dee@x.io" {
		t.Errorf("paste_cells: %v", g.Rows[0].Cur)
	}
	h.a.ws().showDetail, h.a.ws().focusDetail = true, true
	h.prefix("v")
	if len(g.Rows) != 5 {
		t.Error("nothing was pasted from the row detail pane")
	}
	h.a.ws().focusDetail = false
	h.prefix("e")
	h.press("ctrl+v")
	if got := queryTab1(h).ed.Text(); got != "7\tDee\tdee@x.io" && got != "7  Dee  dee@x.io" {
		t.Errorf("the editor holds %q", got)
	}
}

func TestPasteKeysSayWhyNothingCame(t *testing.T) {
	const why = "did not hand over the clipboard"
	clipboardWith(t, "", errors.New("no tool"))
	h := newHarness(t, nil)
	h.wait = 60 * time.Millisecond // for clipWait
	h.connect()
	h.openCustomers()
	g := h.a.ws().tab().(*tableTab).grid
	for _, k := range []string{"v", "V"} {
		h.a.toast = ""
		h.prefix(k)
		if !strings.Contains(h.a.toast, why) || !h.a.toastErr {
			t.Errorf("C-d %s: toast %q", k, h.a.toast)
		}
	}
	h.pump(func() tea.Msg { return tea.PasteMsg{Content: "9\rZoe"} }) // C-d V was asked for: its answer is the terminal's own paste
	if len(g.Rows) != 3 || g.Rows[0].Cur[0] != "9" || g.Rows[1].Cur[0] != "Zoe" {
		t.Errorf("after C-d V: %d rows, %v, %v", len(g.Rows), g.Rows[0].Cur, g.Rows[1].Cur)
	}
	h.prefix("v")
	h.a.Update(tea.ClipboardMsg{Content: "7\tDee"}) // the terminal asked its user first
	if len(g.Rows) != 4 {
		t.Error("a late answer was dropped")
	}
	h.a.toast = ""
	h.a.Update(clipLateMsg{h.a.clipAsked})
	if h.a.toast != "" {
		t.Errorf("answered, and still %q", h.a.toast)
	}
	h.prefix("e")
	h.press("ctrl+v")
	h.want(why)

	t.Setenv("SSH_CONNECTION", "1.2.3.4 1 5.6.7.8 22") // the tool would read the server's clipboard
	readSystemClip = func() (string, error) { t.Error("the server's clipboard was read"); return "", nil }
	h.press("ctrl+v")
}

func TestTerminalPasteIntoTheGrid(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	g := h.a.ws().tab().(*tableTab).grid
	paste := func(s string) { h.pump(func() tea.Msg { return tea.PasteMsg{Content: s} }) }
	paste("7\tDee\td@x.io\r8\tEve\te@x.io\r")
	if len(g.Rows) != 5 || g.Rows[2].Cur[1] != "Eve" || g.Rows[2].State != rowNew {
		t.Fatalf("%d rows after the paste", len(g.Rows))
	}
	h.press("g", "l", "shift+down") // two cells, the cursor on the lower one
	paste("A\nB")
	if len(g.Rows) != 5 || g.Rows[0].Cur[1] != "A" || g.Rows[1].Cur[1] != "B" {
		t.Errorf("selected cells: %v, %v", g.Rows[0].Cur, g.Rows[1].Cur)
	}
	g.Editable = false
	paste("x")
	if len(g.Rows) != 5 || !strings.Contains(h.a.toast, "read-only") {
		t.Errorf("read-only: %d rows, toast %q", len(g.Rows), h.a.toast)
	}
	queryResult(h, "select * from customers")
	paste("x")
	h.want("paste into the table tab")
}

// A terminal without bracketed paste sends the text as keys, as fast as it can: the editor holds all of it.
func TestFastTypingIntoTheEditor(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	want := strings.TrimSuffix(strings.Repeat("select 日本 from t where a = 1;\n", 40), "\n")
	for i, l := range strings.Split(want, "\n") {
		if i > 0 {
			h.a.Update(keyMsg("enter"))
		}
		for _, r := range l {
			h.a.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
	}
	e := queryTab1(h).ed
	if e.Text() != want {
		t.Errorf("the editor holds %q", e.Text())
	}
	if s := ansi.Strip(h.screen()); !strings.Contains(s, " 40 │ select 日本") {
		t.Errorf("the last line is not on screen:\n%s", s)
	}
}
