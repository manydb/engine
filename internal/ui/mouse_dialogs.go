// mouse_dialogs.go: Clicks in dialogs and on the connection list.

package ui

import (
	"regexp"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"manydb/internal/config"
	"manydb/internal/keymap"
)

// clicker is a dialog with something to point at. click handles a click at column x of line y of its text (0,0 is the
// first cell inside the frame's padding, below the blank line): it moves the cursor and does nothing else. key is the key
// that a click there stands for (a button, a checkbox), the zero key for none; item is whether it chose something that a
// double click opens, as Enter does.
type clicker interface {
	click(x, y int) (key tea.KeyPressMsg, item bool)
}

// drawnDlg is the dialog on top as it was drawn last. A click counts only for what the user saw.
type drawnDlg struct {
	o Overlay
	placed
}

// double reports whether a left click is the second one at its place, and remembers it for the next.
func (ms *mouseState) double(m tea.Mouse) bool {
	d := time.Since(ms.lastAt) < doubleClick && ms.lastX == m.X && ms.lastY == m.Y
	ms.lastAt, ms.lastX, ms.lastY = time.Now(), m.X, m.Y
	return d
}

// clickDialog is a click while a dialog is open. It never reaches what is under the dialog, and it ends in a key for the
// dialog: a click cannot do more than the keyboard, and is refused where a key would be.
func (a *App) clickDialog(m tea.Mouse) tea.Cmd {
	top, ms := a.overlays[len(a.overlays)-1], &a.term.mouse
	var key tea.KeyPressMsg
	switch m.Button {
	case tea.MouseLeft:
		double := ms.double(m)
		if double && ms.opened {
			return nil
		}
		ms.opened = false
		if double && ms.item == any(top) { // on what the first click chose: the list can have moved under the pointer since
			key, ms.item = tea.KeyPressMsg{Code: tea.KeyEnter}, nil
			break
		}
		ms.item = nil
		var item bool
		if key, item = a.pointAt(top, m.X, m.Y); item {
			ms.item = top
		}
	case tea.MouseRight:
		ms.item = nil
		if d, ok := top.(interface{ hasMenu() bool }); ok && d.hasMenu() {
			if _, item := a.pointAt(top, m.X, m.Y); item {
				key = tea.KeyPressMsg{Code: 'm', Text: "m"}
			}
		}
	}
	if key.Code == 0 {
		return nil
	}
	cmd := a.updateTop(key)
	ms.opened = len(a.overlays) == 0 || a.overlays[len(a.overlays)-1] != top
	return cmd
}

// pointAt turns a screen cell into a place in dialog o and clicks there.
func (a *App) pointAt(o Overlay, x, y int) (key tea.KeyPressMsg, item bool) {
	d := a.term.drawn
	if d.o != o || x < d.x || x >= d.x+d.w || y < d.y || y >= d.y+len(d.from) || d.from[y-d.y] < 0 {
		return
	}
	x, y = x-d.x, d.from[y-d.y]
	if c, ok := o.(clicker); ok {
		if key, item = c.click(x-2, y-2); item || key.Code != 0 {
			return
		}
	}
	return hintKey(o, d.lines, x, y), false
}

// hintRe finds Esc and Enter among the keys a dialog names, each with its label: " Esc  cancel".
var hintRe = regexp.MustCompile(`\s(Esc|↵)(?: ?[^\s╯])*(?:  [^\s╯](?: ?[^\s╯])*)?`)

// hintKey is the key named at (x, y) of a dialog's keys: Esc, and in a form or a checklist Enter. In a list Enter is a
// double click on the item. The keys are in the bottom edge, or on the last lines when they do not fit there (boxEdge).
func hintKey(o Overlay, lines []string, x, y int) (key tea.KeyPressMsg) {
	blank := func(i int) bool { return strings.Trim(ansi.Strip(lines[i]), "│╰╯─ ") == "" }
	last := len(lines) - 1
	if y != last {
		if !blank(last) {
			return
		}
		for i := last - 2; i >= y; i-- { // last-1 is the blank line above the edge
			if blank(i) {
				return
			}
		}
	}
	line := ansi.Strip(lines[y])
	for _, m := range hintRe.FindAllStringSubmatchIndex(line, -1) {
		if from := width(line[:m[0]]); x < from || x >= from+width(line[m[0]:m[1]]) {
			continue
		}
		if line[m[2]:m[3]] == "Esc" {
			return tea.KeyPressMsg{Code: tea.KeyEscape}
		}
		switch o.(type) {
		case *formDlg, *checklistDlg:
			return tea.KeyPressMsg{Code: tea.KeyEnter}
		}
	}
	return
}

func (d *confirmDlg) click(x, y int) (key tea.KeyPressMsg, item bool) {
	for _, b := range d.btns {
		if y == b.y && x >= b.x && x < b.x+b.w {
			return b.key, false
		}
	}
	return
}

func (f *formDlg) click(x, y int) (key tea.KeyPressMsg, item bool) {
	s, ok := f.spots[f.top+y]
	if !ok || y < 0 || y >= f.vis || x < 0 {
		return
	}
	if s.field != f.idx { // as Tab
		f.idx, f.err, f.verNow = s.field, "", false
	}
	switch fl := f.fields[s.field]; fl.Kind {
	case fText, fSecret:
		if x >= s.x {
			fl.edit.clickAt(x - s.x)
		}
	case fBool:
		if x >= s.x && x < s.x+s.w {
			key = tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}
		}
	case fChoice: // the arrows beside the value
		switch {
		case x == s.x || x == s.x+1:
			key = tea.KeyPressMsg{Code: tea.KeyLeft}
		case x == s.x+s.w-1 || x == s.x+s.w-2:
			key = tea.KeyPressMsg{Code: tea.KeyRight}
		}
	}
	return
}

func (p *pickerDlg) click(x, y int) (key tea.KeyPressMsg, item bool) {
	items, i := p.shown(), p.top+y-p.listY
	if x < 0 || x >= p.listW || y < p.listY || y >= p.listY+p.listN || i >= len(items) {
		return
	}
	p.sel = i
	if p.onMove != nil {
		p.onMove(items[i])
	}
	return key, true
}

func (p *pickerDlg) hasMenu() bool { return p.keys["m"] != nil }

func (d *themeDlg) click(x, y int) (tea.KeyPressMsg, bool) { return d.list.click(x, y) }

func (c *checklistDlg) click(x, y int) (key tea.KeyPressMsg, item bool) {
	if x < 0 || y < 0 || y >= c.listN || c.top+y >= len(c.items) {
		return
	}
	c.sel = c.top + y
	if x >= 2 && x < 5 { // the box itself
		return tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}, false
	}
	return key, true
}

func (d *jobsDlg) click(x, y int) (key tea.KeyPressMsg, item bool) {
	if x < 0 || y < 0 || y >= len(d.at) || d.at[y] >= len(d.w.jobs) {
		return
	}
	d.sel = d.at[y]
	return key, true
}

func (d *jobsDlg) hasMenu() bool { return true }

func (h *helpDlg) click(x, y int) (key tea.KeyPressMsg, item bool) {
	switch {
	case x < 0 || y < 0:
	case y == 0:
		h.searching = true
	case y < len(h.at) && h.at[y] >= 0:
		h.sel = h.at[y]
		return key, true
	}
	return
}

func (s *settingsDlg) click(x, y int) (key tea.KeyPressMsg, item bool) {
	rows, i := s.rows(), s.top+y-s.listY
	switch {
	case x < 0 || y < 0:
	case y == s.listY-1 && s.q.Value() != "": // the search line
		s.find = true
	case y >= s.listY && y < s.listY+s.listN && i < len(rows) && rows[i].header == "":
		s.sel, s.find = i, false // the keys go to the rows
		return key, true
	}
	return
}

func (q *quickLookDlg) click(x, y int) (key tea.KeyPressMsg, item bool) {
	return key, !q.raw && x >= 0 && y < q.treeN && q.tree.clickAt(y)
}

func (d *paneDlg) click(x, y int) (key tea.KeyPressMsg, item bool) {
	if v := d.shown; d.pick == nil || x < 0 || x >= v.W || y < 0 || y >= v.vis || !d.pick(v.W, x+d.left, y+d.top) {
		return
	}
	d.shown.from, d.shown.to = d.focus(d.shown.W) // the window stays where it is: the panel under the pointer is on it
	return key, true
}

func (d *cellEditDlg) click(x, y int) (key tea.KeyPressMsg, item bool) {
	if x >= 0 && y >= 0 && y < d.ed.H {
		d.ed.ClickAt(x, y)
	}
	return
}

func (d *triggerEditDlg) click(x, y int) (key tea.KeyPressMsg, item bool) {
	switch {
	case x < 0 || y < 0:
	case y < 3:
		if d.focus = y; y == 0 && x >= 10 {
			d.name.clickAt(x - 10)
		}
	case y > 3 && y-4 < d.body.H:
		d.focus = 3
		d.body.ClickAt(x, y-4)
	}
	return
}

// clickWelcome is a click on the start page: on a connection it moves the cursor there, a double click connects and a
// right click opens its menu; on an engine it filters the list by it.
func (a *App) clickWelcome(m tea.Mouse) tea.Cmd {
	w, ms := a.welcome, &a.term.mouse
	a.touched++
	if a.machine.Pending() { // as a turn of the wheel: a click is not the key after the prefix
		a.machine = keymap.Machine{Map: a.d.Keys}
	}
	if a.w < 20 || a.h < 6 || m.Y > a.bodyH()-a.term.covered { // nothing is drawn, or a panel is over the list
		return nil
	}
	switch m.Button {
	case tea.MouseLeft:
		double := ms.double(m)
		if double && ms.opened {
			return nil
		}
		ms.opened = false
		if double && ms.item == any(w) {
			ms.opened = true
			return a.key(tea.KeyPressMsg{Code: tea.KeyEnter})
		}
		ms.item = nil
		if w.click(m.X, m.Y-1) { // the top bar
			ms.item = w
		}
	case tea.MouseRight:
		ms.item = nil
		if w.click(m.X, m.Y-1) {
			return a.key(tea.KeyPressMsg{Code: 'm', Text: "m"})
		}
	}
	return nil
}

// welcomeSpots is where the last view of the start page drew what a click can reach.
type welcomeSpots struct {
	tileY, tileN int      // the first line of the engine tiles, and how many there are
	listY, listW int      // the first line of the connections, and the width of their frame
	names        []string // the connection on each line, "" for a group
}

// tileW is the width of an engine tile; a blank column is before each.
const tileW = 13

// click puts the cursor on what is drawn at (x, y) and reports whether that is a connection.
func (w *welcome) click(x, y int) bool {
	s := w.spots
	if i := x / (tileW + 1); y >= s.tileY && y < s.tileY+7 && i < s.tileN && x%(tileW+1) > 0 {
		if i += w.tileTop; i <= len(config.Drivers) && i != w.engine {
			w.pick(i - w.engine)
		}
		return false
	}
	if y -= s.listY; y < 0 || y >= len(s.names) || x < 1 || x >= s.listW-1 || s.names[y] == "" {
		return false
	}
	if rows := w.follow(); w.top+y < len(rows) && rows[w.top+y].conn.Name == s.names[y] {
		w.put(rows, w.top+y)
	} else if w.selectConn(s.names[y]); w.on != s.names[y] { // the list has changed since it was drawn, and it is gone
		return false
	}
	w.searching = false // the keys go to the rows, the text goes on filtering them
	return true
}
