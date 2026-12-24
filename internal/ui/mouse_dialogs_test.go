package ui

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/board"
	"manydb/internal/config"
	"manydb/internal/db"
)

// dlgAt is where the dialog on top shows s: the screen behind it can show the same text.
func (h *harness) dlgAt(s string) (x, y int) {
	h.t.Helper()
	screen := strings.Split(h.screen(), "\n")
	d := h.a.term.drawn
	for y := d.y; y < d.y+len(d.from); y++ {
		if in := string([]rune(screen[y])[d.x:]); strings.Contains(in, s) {
			return d.x + len([]rune(in[:strings.Index(in, s)])), y
		}
	}
	h.t.Fatalf("%q is not in the dialog:\n%s", s, strings.Join(screen, "\n"))
	return
}

func (h *harness) clickOn(s string) {
	h.t.Helper()
	x, y := h.dlgAt(s)
	h.click(x, y)
}

func (h *harness) doubleClickOn(s string) {
	h.t.Helper()
	x, y := h.dlgAt(s)
	h.click(x, y)
	h.screen() // what the first click changed is on the screen before the second one
	h.again(x, y)
}

// again is one more click at once.
func (h *harness) again(x, y int) {
	h.t.Helper()
	_, cmd := h.a.Update(tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseLeft})
	h.pump(cmd)
}

func (h *harness) rightClick(x, y int) {
	h.t.Helper()
	_, cmd := h.a.Update(tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseRight})
	h.pump(cmd)
}

func (h *harness) top() Overlay {
	if len(h.a.overlays) == 0 {
		return nil
	}
	return h.a.overlays[len(h.a.overlays)-1]
}

// #1084: in a list a click moves the cursor and runs nothing, a double click is Enter on the item of the first click, and
// a click beside the dialog does nothing.
func TestMouseInAPicker(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {200, 60}, {60, 12}} {
		h := newHarness(t, nil)
		h.connect()
		h.size(size[0], size[1])
		var picked []string
		p := &pickerDlg{title: "Pick", filter: true, onPick: func(it pickItem, _ bool) tea.Cmd { picked = append(picked, it.Label); return nil }}
		for i := range 40 {
			p.items = append(p.items, pickItem{Label: fmt.Sprintf("item-%02d", i)})
		}
		h.a.push(p)
		h.typeText("item")
		p.sel = 30 // scrolled
		h.screen()
		for i := p.top; i < p.top+p.listN; i++ {
			if h.clickOn(fmt.Sprintf("item-%02d", i)); p.sel != i {
				t.Fatalf("%v: click on %d chose %d", size, i, p.sel)
			}
		}
		at, sb := p.sel, h.a.ws().sb.sel
		for _, c := range [][2]int{{0, 5}, {size[0] - 1, 5}, {h.a.term.drawn.x - 1, h.a.term.drawn.y + 4}, {h.a.term.drawn.x + 4, h.a.term.drawn.y}} {
			h.click(c[0], c[1])
			h.again(c[0], c[1])
		}
		if h.top() != Overlay(p) || p.sel != at || h.a.ws().sb.sel != sb || len(picked) > 0 {
			t.Fatalf("%v: a click beside the list did something: %d, %v", size, p.sel, picked)
		}
		x, y := h.dlgAt(fmt.Sprintf("item-%02d", p.top+1))
		want := fmt.Sprintf("item-%02d", p.top+1)
		h.click(x, y)
		h.again(x, y)
		h.again(x, y) // the third click finds the workspace
		if len(h.a.overlays) != 0 || !slices.Equal(picked, []string{want}) || h.a.ws().sb.sel != sb {
			t.Fatalf("%v: double click: %v, want %s", size, picked, want)
		}
	}
}

// The second click runs nothing when the cursor was moved in between.
func TestDoubleClickIsOnTheItemOfTheFirst(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	picked := ""
	h.a.push(&pickerDlg{title: "Pick", items: []pickItem{{Label: "aaa"}, {Label: "bbb"}, {Label: "ccc"}},
		onPick: func(it pickItem, _ bool) tea.Cmd { picked = it.Label; return nil }})
	x, y := h.dlgAt("aaa")
	h.click(x, y)
	h.press("down")
	h.again(x, y)
	if h.top() == nil || h.top().(*pickerDlg).sel != 0 || picked != "" {
		t.Fatalf("ran %q", picked)
	}
}

// A menu that a right click opened is used with the mouse, down to the confirmation.
func TestMouseInMenuAndConfirm(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	yes, no := 0, 0
	open := func(danger bool, title string) {
		h.a.push(&confirmDlg{title: title, lines: []string{"DROP TABLE a"}, yes: "Drop it", danger: danger,
			onYes: func() tea.Cmd { yes++; return nil }, onNo: func() tea.Cmd { no++; return nil }})
	}
	for _, w := range []int{120, 80, 36} { // at 36 the buttons are on two lines
		for _, danger := range []bool{true, false} {
			for _, title := range []string{"Sure?", strings.Repeat("a long question ", 8) + "?"} {
				h.size(w, 24)
				yes, no = 0, 0
				open(danger, title)
				h.clickOn("DROP")
				h.click(h.a.term.drawn.x-1, 3)
				if h.top() == nil || yes+no > 0 {
					t.Fatalf("a click beside the buttons answered")
				}
				h.clickOn("Cancel")
				if h.top() != nil || yes != 0 || no != 1 {
					t.Fatalf("%d %v: Cancel: %d %d\n%s", w, danger, yes, no, h.screen())
				}
				open(danger, title)
				key := map[bool]string{true: " y ", false: "↵/y"}[danger]
				h.clickOn(key)
				if h.top() != nil || yes != 1 || no != 1 {
					t.Fatalf("%d %v: Drop it: %d %d\n%s", w, danger, yes, no, h.screen())
				}
			}
		}
	}
	h.size(120, 36)
	// one more click where a double click just opened a question does not answer it
	h.a.push(&pickerDlg{title: "Menu", items: []pickItem{{Label: "Drop…"}}, onPick: func(pickItem, bool) tea.Cmd { open(false, "Sure?"); return nil }})
	h.doubleClickOn("Drop…")
	x, y := h.dlgAt("↵/y")
	h.a.term.mouse.lastX, h.a.term.mouse.lastY = x, y // as if it had opened right under the pointer
	yes = 0
	h.again(x, y)
	if h.top() == nil || yes != 0 {
		t.Fatal("the third click answered the question")
	}
}

func TestMouseInAForm(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {200, 60}, {80, 14}} {
		h := newHarness(t, nil)
		h.connect()
		h.size(size[0], size[1])
		var got map[string]string
		f := newForm("Form", []formField{
			{Key: "a", Label: "First", Kind: fText, Value: "héllo"},
			{Kind: fHeading, Value: "More"},
			{Kind: fLabel, Value: strings.Repeat("a note over two lines ", 5)},
			{Key: "b", Label: "Tick", Kind: fBool},
			{Key: "c", Label: "Choice", Kind: fChoice, Options: []string{"one", "two", "three"}, Value: "one"},
			{Key: "d", Label: "Hidden", Kind: fText, Show: func(v map[string]string) bool { return v["b"] == "true" }},
			{Key: "e", Label: "Last", Kind: fText, Hint: "type N"},
		}, func(v map[string]string) tea.Cmd { got = v; return nil }).checked(func(v map[string]string) error {
			if v["e"] != "N" {
				return fmt.Errorf("type N to confirm")
			}
			return nil
		})
		h.a.push(f)
		on := func(want string) {
			t.Helper()
			if k := f.fields[f.idx].Key; k != want {
				t.Fatalf("%v: the cursor is on %s, want %s\n%s", size, k, want, h.screen())
			}
		}
		val := func(k string) string { return f.values()[k] }
		h.press("down", "down") // on a low screen the fields scroll
		h.clickOn("Choice")
		on("c")
		h.clickOn("one")
		if val("c") != "one" {
			t.Fatalf("a click on the value: %s", val("c"))
		}
		h.clickOn("›")
		h.clickOn("›")
		h.clickOn("‹")
		if on("c"); val("c") != "two" {
			t.Fatalf("the arrows: %s", val("c"))
		}
		h.clickOn("Tick")
		if on("b"); val("b") == "true" {
			t.Fatal("a click on the label ticked the box")
		}
		h.clickOn("[ ]")
		if on("b"); val("b") != "true" {
			t.Fatal("the box is not ticked")
		}
		h.press("down", "down") // the last fields come into view
		h.clickOn("Hidden")
		on("d")
		h.press("down")
		h.clickOn("Last")
		on("e")
		h.doubleClickOn("Last") // no Enter: the form is not sent
		h.clickOn("↵")
		if h.top() != Overlay(f) || got != nil || f.err == "" {
			t.Fatalf("%v: sent without the confirmation: %v", size, got)
		}
		h.clickOn("Last")
		h.typeText("N")
		h.press("up", "up", "up", "up")
		h.clickOn("llo") // the caret goes there
		h.typeText("X")
		h.clickOn("OK")
		if h.top() != nil || got["a"] != "héXllo" || got["e"] != "N" || got["c"] != "two" {
			t.Fatalf("%v: submitted %v\n%s", size, got, h.screen())
		}
		got = nil
		h.a.push(newForm("Again", []formField{{Key: "a", Label: "A", Kind: fText}}, func(v map[string]string) tea.Cmd { got = v; return nil }))
		h.clickOn("cancel")
		if h.top() != nil || got != nil {
			t.Fatalf("Esc: %v", got)
		}
	}
}

func TestMouseInAChecklist(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.size(80, 24)
	applied := false
	c := &checklistDlg{title: "Tick", onOK: func([]checkItem) tea.Cmd { applied = true; return nil }}
	for i := range 30 {
		c.items = append(c.items, checkItem{Label: fmt.Sprintf("col-%02d", i)})
	}
	c.sel = 25
	h.a.push(c)
	h.clickOn("col-20")
	if c.sel != 20 || c.items[20].Checked {
		t.Fatalf("click on the name: %d %v", c.sel, c.items[20].Checked)
	}
	x, y := h.dlgAt("col-22")
	h.click(x-4, y)
	if c.sel != 22 || !c.items[22].Checked {
		t.Fatalf("click on the box: %d %v", c.sel, c.items[22].Checked)
	}
	h.again(x-4, y)
	if h.top() == nil || c.items[22].Checked {
		t.Fatal("a second click on the box unticks it and applies nothing")
	}
	h.clickOn("apply")
	if h.top() != nil || !applied {
		t.Fatal("the key named in the frame applies")
	}
}

func TestMouseInTheOtherDialogs(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	w := h.a.ws()

	// the file of the selected job is a line of its own, and the row under the pointer moves with the cursor
	for i := range 12 {
		w.jobs = append(w.jobs, &jobEntry{kind: "export", title: fmt.Sprintf("job-%02d", i), done: true, file: "/x/y"})
	}
	h.a.run("jobs")
	d := h.top().(*jobsDlg)
	h.clickOn("job-07")
	h.clickOn("/x/y")
	if d.sel != 7 {
		t.Fatalf("job %d", d.sel)
	}
	d.sel = 0
	h.doubleClickOn("job-05")
	if h.wantDialog("job-05"); d.sel != 5 {
		t.Fatalf("double click: job %d", d.sel)
	}
	h.press("esc")
	x, y := h.dlgAt("job-09")
	h.rightClick(x, y)
	if h.wantDialog("job-09"); d.sel != 9 {
		t.Fatalf("right click: job %d", d.sel)
	}
	h.press("esc", "esc")

	h.a.run("settings")
	s := h.top().(*settingsDlg)
	h.press("/")
	h.typeText("auto_update")
	h.screen()
	key := s.rows()[1].f.Key
	h.clickOn(key)
	if s.find || s.sel != 1 {
		t.Fatalf("settings: find %v row %d", s.find, s.sel)
	}
	was := s.value(s.rows()[1].f)
	h.doubleClickOn(key)
	if h.top() == Overlay(s) && s.value(s.rows()[1].f) == was {
		t.Fatalf("double click on %s did nothing", key)
	}
	h.a.overlays = nil

	d2 := newThemeDlg([]string{"alpha", "beta", "gamma"}, "alpha", config.Defaults().Theme, func(string) {})
	h.a.push(d2)
	h.clickOn("gamma")
	if d2.cur != "gamma" {
		t.Fatalf("the preview shows %s", d2.cur)
	}
	h.clickOn("customers") // in the preview
	if d2.cur != "gamma" || h.top() != Overlay(d2) {
		t.Fatalf("a click in the preview chose %s", d2.cur)
	}
	h.a.overlays = nil

	h.a.showHelp()
	hd := h.top().(*helpDlg)
	hd.sel = len(hd.rows) - 1 // scrolled to the end
	h.screen()
	seen := 0
	for y, i := range slices.Clone(hd.at) {
		if i < 0 {
			continue
		}
		seen++
		if h.click(h.a.term.drawn.x+5, h.a.term.drawn.y+2+y); hd.sel != i {
			t.Fatalf("help: click on row %d chose %d", i, hd.sel)
		}
		h.screen()
	}
	if seen < 5 {
		t.Fatalf("%d rows of the help on screen", seen)
	}
	h.a.overlays = nil

	q := newQuickLook("doc", `{"a":1,"sub":{"b":2}}`)
	h.a.push(q)
	h.clickOn("sub")
	h.wantNot("b: 2")
	h.doubleClickOn("sub")
	h.want("b: 2")
	h.a.overlays = nil

	ce := newCellEdit("c", "one\ntwo", func(string) tea.Cmd { return nil })
	h.a.push(ce)
	h.clickOn("wo")
	h.typeText("X")
	if got := ce.ed.Text(); got != "one\ntXwo" {
		t.Fatalf("cell editor: %q", got)
	}
	h.a.overlays = nil

	tr := w.newTriggerEdit(db.ObjRef{Name: "customers"}, db.Trigger{Name: "trg", Timing: "AFTER", Event: "UPDATE", Statement: "begin\nend"})
	h.a.push(tr)
	for i, text := range []string{"trg", "AFTER", "UPDATE", "begin"} {
		if h.clickOn(text); tr.focus != i {
			t.Fatalf("trigger: a click on %s went to %d", text, tr.focus)
		}
	}
	h.a.overlays = nil

	var panels []board.Panel
	for i := range 8 {
		panels = append(panels, board.Panel{Title: fmt.Sprintf("panel-%d", i), Kind: "input", Var: fmt.Sprintf("v%d", i)})
	}
	h.pump(w.openBoard(board.Board{Name: "b", Panels: panels}))
	pd := h.top().(*paneDlg)
	for _, i := range []int{1, 0, 3} {
		h.clickOn(fmt.Sprintf("panel-%d", i))
		if x, _ := h.dlgAt(fmt.Sprintf("panel-%d", i)); x < 0 || !strings.Contains(h.screen(), "▸ ") {
			t.Logf("board:\n%s", h.screen())
		}
		h.press("enter")
		h.wantDialog(fmt.Sprintf("v%d", i))
		h.press("esc")
		if h.top() != Overlay(pd) {
			t.Fatal("the board is gone")
		}
	}
}

// The lock takes no click, and nothing under it does.
func TestMouseOnTheLock(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	l := &lockDlg{a: h.a, in: lineEdit{Secret: true}}
	h.a.push(l)
	at := h.a.ws().sb.sel
	h.screen()
	for y := range h.a.h {
		for x := 0; x < h.a.w; x += 7 {
			h.click(x, y)
		}
	}
	if h.top() != Overlay(l) || h.a.ws().sb.sel != at {
		t.Fatal("a click did something under the lock")
	}
}

func TestMouseOnTheStartPage(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {200, 60}, {60, 14}} {
		h := newHarness(t, nil)
		h.size(size[0], size[1])
		h.a.d.Conns = nil
		for i := range 30 {
			h.a.d.Conns = append(h.a.d.Conns, config.Connection{Name: fmt.Sprintf("conn-%02d", i), Driver: config.Postgres, Host: "h", Group: map[bool]string{true: "team"}[i > 25]})
		}
		h.a.d.Conns[3].Driver = config.MySQL
		w := h.a.welcome
		w.selectConn("conn-27") // scrolled
		h.screen()
		shown := slices.Clone(w.spots.names)
		if !slices.Contains(shown, "") || len(shown) < 4 && size[1] > 20 {
			t.Fatalf("%v: %v", size, shown)
		}
		for i, n := range shown {
			was := w.on
			if h.click(5, 1+w.spots.listY+i); n != "" && w.on != n || n == "" && w.on != was {
				t.Fatalf("%v: a click on %q went to %q", size, n, w.on)
			}
			h.screen()
		}
		if len(h.connected) > 0 {
			t.Fatal("a single click connects")
		}
		x, y := h.at("conn-26")
		h.rightClick(x, y)
		if h.wantDialog("Duplicate"); w.on != "conn-26" {
			t.Fatalf("the menu is for %s", w.on)
		}
		h.clickOn("cancel")
		if h.top() != nil {
			t.Fatal("the menu is still open")
		}
		if size[1] == 60 { // the engine tiles
			x, y := h.at("MySQL")
			h.click(x, y)
			h.want("MySQL connections (1 of 30)")
			x, y = h.at("All")
			h.click(x, y)
			h.want("Connections (30)")
		}
		h.press("/")
		h.typeText("conn-1")
		x, y = h.at("conn-12")
		h.click(x, y)
		if w.searching || w.on != "conn-12" || w.search.Value() != "conn-1" {
			t.Fatalf("while searching: %v %s", w.searching, w.on)
		}
		h.screen()
		h.again(x, y)
		h.again(x, y)
		if len(h.connected) != 1 || h.connected[0].Name != "conn-12" || h.a.ws() == nil {
			t.Fatalf("%v: double click: %v", size, h.connected)
		}
	}
}

// The keys after the prefix lie over the list: a click there is for no connection.
func TestMouseOnThePanelOverTheStartPage(t *testing.T) {
	h := newHarness(t, nil)
	h.size(80, 24)
	for i := range 30 {
		h.a.d.Conns = append(h.a.d.Conns, config.Connection{Name: fmt.Sprintf("conn-%02d", i), Driver: config.Postgres, Host: "h"})
	}
	h.press("ctrl+d")
	h.screen()
	was := h.a.welcome.on
	h.click(5, h.a.bodyH()-1)
	if h.a.welcome.on != was || h.a.machine.Pending() {
		t.Fatalf("on %s, prefix %v", h.a.welcome.on, h.a.machine.Pending())
	}
}
