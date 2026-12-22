package ui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
)

// #127: a terminal reports a capital letter as shift and the small one; every list must know it.
func TestCapitalLetterKeys(t *testing.T) {
	c := &checklistDlg{items: []checkItem{{Label: "a", Checked: true}, {Label: "b", Checked: true}}}
	if c.Update(keyMsg("A")); c.items[0].Checked || c.items[1].Checked {
		t.Error("A did not uncheck all")
	}
	if v := (&textViewDlg{lines: make([]string, 99)}); true {
		if v.Update(keyMsg("G")); v.top == 0 {
			t.Error("text view: G did not go to the end")
		}
	}
	p, ran := &paneDlg{}, false
	p.keys = map[string]func() tea.Cmd{"S": func() tea.Cmd { ran = true; return nil }}
	p.Update(keyMsg("G"))
	if p.Update(keyMsg("S")); p.top == 0 || !ran {
		t.Errorf("pane dialog: top %d, S ran %v", p.top, ran)
	}
	b := &backupRunDlg{back: 5}
	if b.Update(keyMsg("G")); b.back != 0 {
		t.Error("backup output: G did not go to the newest line")
	}
	if o, _ := (&jobsDlg{w: &Workspace{}}).Update(keyMsg("alt+J")); o != nil {
		t.Error("the key that opens the jobs does not close them")
	}

	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	w := h.a.ws()
	h.press("space")
	w.focusDetail = true
	h.press("G")
	if g := w.tab().(*tableTab).grid; g.col != len(g.Cols)-1 {
		t.Errorf("row details: G went to column %d", g.col)
	}
	w.focusDetail = false
	h.prefix("ctrl+c")
	w.focusConsole = true
	h.press("g")
	if h.press("G"); w.con.sel != -1 && w.con.sel != len(w.consoleLines())-1 {
		t.Errorf("console: G went to line %d", w.con.sel)
	}
}

// #140: a press on the sidebar's border takes hold of it; it does not open the item on that line.
func TestBorderPressOpensNothing(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	w := h.a.ws()
	sbW, _, _, _, _ := w.layout(h.a.w, h.a.bodyH())
	y := 1 + 1 + 2 + w.sb.sel - w.sb.top
	h.click(sbW-1, y)
	if len(w.tabs) != 0 || h.a.term.mouse.pane == nil {
		t.Fatalf("%d tabs, drag %v", len(w.tabs), h.a.term.mouse.pane)
	}
	if !w.focusSB {
		t.Error("the focus moved")
	}
}
