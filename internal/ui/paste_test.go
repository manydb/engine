package ui

import (
	"strings"
	"testing"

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
	h.want("one⏎t…")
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
	if h.a.ws().dirty() {
		t.Error("a paste beside an editor changed a row")
	}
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
