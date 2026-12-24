// vim.go: Vim mode of the editor.

package ui

import (
	"math"
	"strconv"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
)

type vimState struct {
	on, insert bool
	vmode      rune   // 0 normal, 'v' char-wise visual, 'V' line-wise visual
	va         pos    // the visual anchor
	pend       string // first key of a two-key command (g) or the operator waiting for its motion (d y c > <)
	count      int    // digits typed so far
	opN        int    // the count typed before the operator
	cmdOn      bool   // the ":" command line is open
	cmd        string
	reg        string // last yank / delete
	regLine    bool
	joined     bool // the command that began insert mode, or the first change in it, made the undo step the rest belongs to
}

func (e *Editor) vimBadge() string {
	switch {
	case !e.vim.on:
		return ""
	case e.vim.cmdOn:
		return " [:]"
	case e.vim.insert:
		return " [I]"
	case e.vim.vmode == 'v':
		return " [V]"
	case e.vim.vmode == 'V':
		return " [VL]"
	}
	return " [N]"
}

// vimClamp keeps the normal-mode cursor on a character, not past the end of the line.
func (e *Editor) vimClamp() {
	if e.vim.vmode == 0 {
		e.anchor = nil
	}
	e.cur.col = min(snap(e.runes(e.cur.row), e.cur.col), pos{row: e.cur.row}.endOf(e).col)
}

// vimInsert begins insert mode. changed: the command already changed the text, and what is typed now is undone with it.
func (e *Editor) vimInsert(changed bool) {
	e.vim.insert, e.vim.joined, e.lastKind = true, changed, ""
}

// vimEsc leaves insert mode (the cursor steps back one, like vim).
func (e *Editor) vimEsc() {
	if e.vim.on && e.vim.insert {
		e.vim.insert = false
		e.ac.open = false
		e.cur.col = prevChar(e.runes(e.cur.row), e.cur.col, 1)
		e.vimClamp()
	}
}

// vimSel is the visual selection as a half-open range: 'v' includes the character under the cursor,
// 'V' covers whole lines.
func (e *Editor) vimSel() (pos, pos, bool) {
	e.vim.va = e.inText(e.vim.va)
	a, b := e.vim.va, e.cur
	if b.row < a.row || b.row == a.row && b.col < a.col {
		a, b = b, a
	}
	if e.vim.vmode == 'V' {
		a.col, b.col = 0, runeLen(e.lines[b.row])
	} else {
		b.col = nextChar(e.runes(b.row), b.col, 1)
	}
	return a, b, true
}

func (e *Editor) vimVisual(mode rune) {
	if e.vim.vmode == mode {
		e.vimLeaveVisual()
		return
	}
	if e.vim.vmode == 0 {
		e.vim.va = e.cur
	}
	e.vim.vmode = mode
	e.anchor = &e.vim.va
}

func (e *Editor) vimLeaveVisual() {
	e.vim.vmode, e.anchor = 0, nil
	e.vimClamp()
}

// vmove moves the cursor; in visual mode the selection anchor stays put.
func (e *Editor) vmove(row, col int) {
	e.move(row, col, false)
	if e.vim.vmode != 0 {
		e.anchor = &e.vim.va
	}
}

// takeEx hands the owning tab the pending ":" command and message.
func (e *Editor) takeEx() (cmd, note string) {
	cmd, note, e.ex, e.note = e.ex, e.note, "", ""
	return
}

// vimMotion resolves a motion key n times from the cursor, for the operator op ("" = only the cursor moves).
// kind: 'x' exclusive, 'i' inclusive, 'l' line-wise.
func (e *Editor) vimMotion(op, ch string, n int, counted bool) (to pos, kind byte, ok bool) {
	row, col := e.cur.row, e.cur.col
	r := e.runes(row)
	last := prevChar(r, len(r), 1)
	switch ch {
	case "h":
		return pos{row, prevChar(r, col, n)}, 'x', true
	case "l":
		if op != "" { // the last character is part of dl
			return pos{row, nextChar(r, col, n)}, 'x', true
		}
		return pos{row, min(last, nextChar(r, col, n))}, 'x', true
	case "j", "k":
		if op != "" && (ch == "j" && row == len(e.lines)-1 || ch == "k" && row == 0) { // nowhere to go: dj does nothing
			return pos{}, 0, false
		}
		if ch == "k" {
			return pos{max(0, row-n), col}, 'l', true
		}
		return pos{min(len(e.lines)-1, row+n), col}, 'l', true
	case "0":
		return pos{row, 0}, 'x', true
	case "^":
		c := 0
		for c < last && (r[c] == ' ' || r[c] == '\t') {
			c++
		}
		return pos{row, c}, 'x', true
	case "$":
		if n > 1 && row == len(e.lines)-1 {
			return pos{}, 0, false
		}
		return pos{min(len(e.lines)-1, row+n-1), 0}.endOf(e), 'i', true
	case "G":
		t := len(e.lines) - 1
		if counted {
			t = clamp(n-1, 0, t)
		}
		return pos{t, 0}, 'l', true
	case "gg":
		t := 0
		if counted {
			t = clamp(n-1, 0, len(e.lines)-1)
		}
		return pos{t, 0}, 'l', true
	case "w", "b", "e":
		k, stay := byte('x'), false
		if op == "c" && ch == "w" && col < len(r) && r[col] != ' ' && r[col] != '\t' { // cw on a word is ce
			ch, stay = "e", true
		}
		if ch == "e" {
			k = 'i'
		}
		p, ok := e.vimWord(ch, e.cur, n, op != "", stay)
		if op == "" {
			p.col, ok = min(p.col, p.endOf(e).col), true
		}
		return p, k, ok
	}
	return pos{}, 0, false
}

// endOf is the last character of p's line.
func (p pos) endOf(e *Editor) pos {
	return pos{p.row, prevChar(e.runes(p.row), runeLen(e.lines[p.row]), 1)}
}

// vimWalk steps through the text a character at a time, as Vim's own word motions do: the end of a line is a place of
// its own.
type vimWalk struct {
	pos
	e *Editor
	r []rune // the line of pos
}

// class is what Vim takes for one word: letters, digits and _ (2) or a run of other characters (1); 0 is a blank or a
// line end.
func (w *vimWalk) class() int {
	if w.col >= len(w.r) || w.r[w.col] == ' ' || w.r[w.col] == '\t' {
		return 0
	}
	if c := w.r[w.col]; c == '_' || unicode.IsLetter(c) || unicode.IsDigit(c) {
		return 2
	}
	return 1
}

func (w *vimWalk) emptyLine() bool { return len(w.r) == 0 }

// next goes one character on. line says that it went to the next line, ok that there was somewhere to go.
func (w *vimWalk) next() (line, ok bool) {
	if w.col < len(w.r) {
		w.col = nextChar(w.r, w.col, 1)
		return false, true
	}
	if w.row == len(w.e.lines)-1 {
		return false, false
	}
	w.pos, w.r = pos{w.row + 1, 0}, w.e.runes(w.row+1)
	return true, true
}

func (w *vimWalk) prev() bool {
	switch {
	case w.col > 0:
		w.col = prevChar(w.r, w.col, 1)
	case w.row > 0:
		w.r = w.e.runes(w.row - 1)
		w.pos = pos{w.row - 1, len(w.r)}
	default:
		return false
	}
	return true
}

// vimWord moves n words from p: w to the start of the next word, b back to the start of one, e to the end of one.
// With op, w stops behind the last word of a line instead of going to the next line. stay (cw) lets e stop at once
// when p is on the last character of a word. The result can be the end of a line, behind its last character. ok is
// false when there are no n words before p: db then does nothing.
func (e *Editor) vimWord(ch string, p pos, n int, op, stay bool) (to pos, ok bool) {
	w := &vimWalk{pos: p, e: e, r: e.runes(p.row)}
	for ; n > 0; n-- {
		c := w.class()
		switch ch {
		case "w":
			last := op && n == 1
			line, ok := w.next()
			if !ok || line && last {
				return w.pos, true
			}
			for c != 0 && w.class() == c {
				w.next()
			}
			for w.class() == 0 && !w.emptyLine() {
				if last && w.col >= len(w.r) {
					return w.pos, true
				}
				if _, ok := w.next(); !ok {
					return w.pos, true
				}
			}
		case "b":
			if !w.prev() {
				return w.pos, false
			}
			for w.class() == 0 && !w.emptyLine() {
				if !w.prev() {
					return w.pos, true
				}
			}
			for c := w.class(); c != 0 && w.col > 0; {
				back := prevChar(w.r, w.col, 1)
				if (&vimWalk{pos: pos{w.row, back}, r: w.r}).class() != c {
					break
				}
				w.col = back
			}
			if w.pos == (pos{}) && !w.emptyLine() { // the first word: more of them are not asked for
				return w.pos, true
			}
		case "e":
			if _, ok := w.next(); !ok {
				return w.pos, true
			}
			if stay && c != 0 && w.class() != c {
				w.prev()
				break
			}
			for w.class() == 0 {
				if _, ok := w.next(); !ok {
					return w.pos, true
				}
			}
			for c := w.class(); w.class() == c; {
				w.next()
			}
			w.prev()
		}
		stay = false
	}
	return w.pos, true
}

// vimOp applies an operator to [a, b) (or to whole rows a.row..b.row when linewise).
func (e *Editor) vimOp(op string, a, b pos, linewise bool) {
	v := &e.vim
	switch op {
	case "y":
		if linewise {
			v.reg, v.regLine = strings.Join(e.lines[a.row:b.row+1], "\n"), true
		} else {
			v.reg, v.regLine = e.textBetween(a, b), false
		}
		e.cur = a
		return
	case ">", "<":
		e.push("indent")
		for r := a.row; r <= b.row; r++ {
			if op == ">" && e.lines[r] != "" {
				e.lines[r] = e.tab() + e.lines[r]
			} else if op == "<" {
				e.lines[r] = e.outdent(e.lines[r])
			}
		}
		e.cur = pos{a.row, 0}
		e.markChanged()
		return
	}
	e.push("delete") // d and c
	if linewise {
		v.reg, v.regLine = strings.Join(e.lines[a.row:b.row+1], "\n"), true
		ind := e.indentOf(a.row)
		e.lines = append(e.lines[:a.row:a.row], e.lines[b.row+1:]...)
		if op == "c" {
			e.lines = append(e.lines[:a.row], append([]string{ind}, e.lines[a.row:]...)...)
			e.cur = pos{a.row, runeLen(ind)}
		} else {
			if len(e.lines) == 0 {
				e.lines = []string{""}
			}
			e.cur = pos{min(a.row, len(e.lines)-1), 0}
		}
	} else {
		v.reg, v.regLine = e.textBetween(a, b), false
		ra, rb := e.runes(a.row), e.runes(b.row)
		e.lines = append(append(e.lines[:a.row:a.row], string(ra[:a.col])+string(rb[b.col:])), e.lines[b.row+1:]...)
		e.cur = a
	}
	e.markChanged()
	if op == "c" {
		e.vimInsert(true)
	}
}

// vimFinish tidies up after an operator: leaves visual mode and keeps the cursor on a character.
func (e *Editor) vimFinish() {
	e.vim.vmode, e.anchor = 0, nil
	if !e.vim.insert {
		e.vimClamp()
	}
	e.scroll()
}

// vimKey handles a key in vim mode; false lets the normal editor see it (arrows, ctrl keys, insert typing).
func (e *Editor) vimKey(m tea.KeyPressMsg) bool {
	v := &e.vim
	k := tea.Key(m)
	if v.cmdOn {
		e.vimCmdKey(m)
		return true
	}
	if v.insert {
		if m.Keystroke() == "esc" {
			e.vimEsc()
			return true
		}
		switch strings.TrimPrefix(m.Keystroke(), "shift+") {
		case "up", "down":
			if e.ac.open { // they move in the list
				break
			}
			fallthrough
		case "left", "right", "home", "end", "pgup", "pgdown": // as in Vim: what is typed from here on is an undo step of its own
			v.joined, e.lastKind = false, ""
		}
		return false
	}
	if k.Text == "" || k.Mod&(tea.ModCtrl|tea.ModAlt) != 0 {
		switch m.Keystroke() {
		case "esc":
			v.pend, v.count, v.opN = "", 0, 0
			if v.vmode != 0 {
				e.vimLeaveVisual()
			}
			return true
		case "enter", "tab", "shift+tab", "backspace", "delete": // editing keys do nothing in normal mode
			e.ac.open = false
			return true
		}
		return false
	}
	ch := k.Text
	// counts: 1-9 start one, 0 continues one (otherwise 0 is the line-start motion)
	if len(ch) == 1 && ch[0] >= '1' && ch[0] <= '9' || ch == "0" && v.count > 0 {
		v.count = min(v.count*10+int(ch[0]-'0'), 100000)
		return true
	}
	counted := v.count > 0
	n := max(1, v.count)
	if v.opN > 0 {
		if n > 10000/v.opN { // count x opN is capped: 99999d99999w would loop ~1e10 times on the UI goroutine
			v.pend, v.count, v.opN = "", 0, 0
			e.note = "count too large (max 10000)"
			return true
		}
		n *= v.opN
		counted = true
	}
	n = min(n, 10000)
	op := ""
	if v.pend != "" && v.pend != "g" {
		op = v.pend
	}
	if v.pend == "g" {
		v.pend, v.count = "", 0
		if ch == "g" {
			if to, _, ok := e.vimMotion("", "gg", n, counted); ok {
				e.vmove(to.row, e.cur.col)
			}
		}
		return true
	}
	v.pend, v.count, v.opN = "", 0, 0

	if op != "" { // an operator is waiting for its motion
		if ch == op || ch == "d" && op == "d" { // dd yy cc >> <<
			a, b := pos{e.cur.row, 0}, pos{min(len(e.lines)-1, e.cur.row+n-1), 0}
			e.vimOp(op, a, b, true)
			e.vimFinish()
			return true
		}
		to, kind, ok := e.vimMotion(op, ch, n, counted)
		if !ok {
			return true
		}
		a, b := e.cur, to
		if b.row < a.row || b.row == a.row && b.col < a.col {
			a, b = b, a
		}
		switch kind {
		case 'l':
			e.vimOp(op, a, b, true)
		default:
			lines := false
			if kind == 'i' {
				b.col = nextChar(e.runes(b.row), b.col, 1)
			} else if b.col == 0 && b.row > a.row { // up to the start of a line is up to the end of the line before it,
				b = pos{b.row - 1, runeLen(e.lines[b.row-1])}
				lines = a.col <= runeLen(e.indentOf(a.row)) // and whole lines when nothing stands before the start (:help exclusive-linewise)
			}
			if op == "d" && b.row > a.row && a.col <= runeLen(e.indentOf(a.row)) && strings.TrimSpace(string(e.runes(b.row)[b.col:])) == "" {
				lines = true // only blanks are left of the lines (:help d-special)
			}
			e.vimOp(op, a, b, lines)
		}
		e.vimFinish()
		return true
	}

	row, col := e.cur.row, e.cur.col
	r := e.runes(row)
	// motions (extend the selection in visual mode)
	if to, _, ok := e.vimMotion("", ch, n, counted); ok {
		switch ch {
		case "j", "k":
			e.moveRow(to.row, false)
			if v.vmode != 0 {
				e.anchor = &v.va
			}
			e.vimClamp()
			e.setGoal(e.goal.x)
		case "$": // j and k go on along the line ends
			e.vmove(to.row, to.col)
			e.vimClamp()
			e.setGoal(math.MaxInt)
		default:
			e.vmove(to.row, to.col)
		}
		return true
	}
	if v.vmode != 0 {
		switch ch {
		case "g":
			v.pend = "g"
		case "v", "V":
			e.vimVisual(rune(ch[0]))
		case "d", "x", "y", "c", ">", "<":
			if ch == "x" {
				ch = "d"
			}
			a, b, _ := e.vimSel()
			e.vimOp(ch, a, b, v.vmode == 'V' || ch == ">" || ch == "<")
			e.vimFinish()
		case "o":
			v.va, e.cur = e.cur, e.inText(v.va)
			e.anchor = &v.va
		case ":":
			e.vimLeaveVisual()
			v.cmdOn, v.cmd = true, ""
		}
		return true
	}
	switch ch {
	case "g", "d", "y", "c", ">", "<":
		v.pend = ch
		if ch != "g" {
			v.opN = n
			if !counted {
				v.opN = 0
			}
		} else {
			v.count = 0
		}
	case "v", "V":
		e.vimVisual(rune(ch[0]))
	case "x":
		if len(r) > 0 {
			e.vimOp("d", e.cur, pos{row, nextChar(r, col, n)}, false)
			e.vimFinish()
		}
	case "D", "C":
		e.vimOp(strings.ToLower(ch), e.cur, pos{row, len(r)}, false)
		e.vimFinish()
	case "p":
		e.push("paste")
		for i := 0; i < n && v.reg != ""; i++ {
			if v.regLine {
				at := e.cur.row + 1
				e.lines = append(e.lines[:at], append(strings.Split(v.reg, "\n"), e.lines[at:]...)...)
				e.cur = pos{at, 0}
			} else {
				e.cur.col = nextChar(e.runes(e.cur.row), e.cur.col, 1)
				e.Insert(v.reg)
				e.cur.col = prevChar(e.runes(e.cur.row), e.cur.col, 1)
			}
		}
		e.markChanged()
		e.vimClamp()
		e.scroll()
	case "u":
		for i := 0; i < n; i++ {
			e.Undo()
		}
		e.vimClamp()
	case "i":
		e.vimInsert(false)
	case "I":
		e.vimInsert(false)
		e.move(row, 0, false)
	case "a":
		e.vimInsert(false)
		e.move(row, nextChar(r, col, 1), false)
	case "A":
		e.vimInsert(false)
		e.move(row, len(r), false)
	case "o", "O":
		e.push("enter")
		at := row + 1
		if ch == "O" {
			at = row
		}
		ind := e.indentOf(row)
		e.lines = append(e.lines[:at], append([]string{ind}, e.lines[at:]...)...)
		e.cur = pos{at, runeLen(ind)}
		e.markChanged()
		e.vimInsert(true)
		e.scroll()
	case ":":
		v.cmdOn, v.cmd = true, ""
	} // any other letter is swallowed: typing in normal mode must not insert text
	return true
}

// vimCmdKey edits the ":" command line.
func (e *Editor) vimCmdKey(m tea.KeyPressMsg) {
	v := &e.vim
	switch ks := m.Keystroke(); {
	case ks == "esc":
		v.cmdOn = false
	case ks == "backspace":
		if v.cmd == "" {
			v.cmdOn = false
		} else {
			v.cmd = string([]rune(v.cmd)[:runeLen(v.cmd)-1])
		}
	case ks == "enter":
		v.cmdOn = false
		e.vimEx(v.cmd)
	default:
		if t := tea.Key(m).Text; t != "" && tea.Key(m).Mod&(tea.ModCtrl|tea.ModAlt) == 0 {
			v.cmd += t
		}
	}
}

// vimEx runs one ":" command. Editor-only ones (:<n>, :noh) are done here; :w :wq :x :q :q! are left in
// e.ex for the tab, which owns saving and closing.
func (e *Editor) vimEx(cmd string) {
	cmd = strings.TrimSpace(cmd)
	if n, err := strconv.Atoi(cmd); err == nil {
		e.vmove(clamp(n-1, 0, len(e.lines)-1), 0)
		e.vimClamp()
		return
	}
	switch cmd {
	case "":
	case "$":
		e.vmove(len(e.lines)-1, 0)
		e.vimClamp()
	case "noh", "nohlsearch":
		e.marks = ""
		e.note = "highlights cleared"
	case "w", "w!", "wq", "x", "q", "q!":
		e.ex = cmd
	default:
		e.note = "not an editor command: " + cmd
	}
}

// vimEx runs the tab-level ":" commands: :w saves the saved query (or asks where to save a new one),
// :q closes the tab (refused when dirty; :q! forces), :wq / :x do both.
func (t *queryTab) vimEx(cmd, note string) tea.Cmd {
	if cmd == "" {
		return t.ws.a.say("%s", note)
	}
	if strings.HasPrefix(cmd, "w") || cmd == "x" {
		saved := func(what string, dirty func() bool) func(error) tea.Cmd {
			return func(err error) tea.Cmd {
				switch {
				case err != nil:
					return t.ws.a.fail(err)
				case cmd == "w" || cmd == "w!":
					return t.ws.a.did("saved %s", what)
				case dirty() || t.closed: // typed on while it was being written
					return t.ws.a.did("saved %s; it changed since, so the tab stays open", what)
				}
				return tea.Batch(t.ws.a.did("saved %s", what), t.vimEx("q!", ""))
			}
		}
		switch {
		case t.file != "": // a tab opened from a .sql file writes back to it
			return t.writeBack(cmd == "w!", saved(t.file, t.fileDirty))
		case t.savedAs != "":
			text := t.ed.Text()
			return t.updateSaved(text, cmd == "w!", saved(t.savedAs, func() bool { return t.ed.Text() != text }))
		}
		// shortcut: :wq on a never-saved buffer only opens Save As; the tab stays open, run :q after saving
		return t.saveAs()
	}
	if cmd == "q" || cmd == "q!" {
		if t.ws.sends(t) {
			return t.ws.a.say("%s", t.ws.sending())
		}
		closeIt := func() tea.Cmd {
			if i := indexOf(t.ws.tabs, tabber(t)); i >= 0 {
				t.ws.closeTab(i)
			}
			return nil
		}
		if cmd == "q" && (t.fileDirty() || t.inTx) { // :q! closes without asking
			t.ws.askClose(t, closeIt)
			return nil
		}
		if cmd == "q" && t.Dirty() {
			return t.ws.a.say("unsaved changes (:q! discards them, :wq saves)")
		}
		closeIt()
	}
	return nil
}

// SelectAll selects the whole buffer.
func (e *Editor) SelectAll() {
	e.blk = nil
	last := len(e.lines) - 1
	e.anchor, e.cur = &pos{}, pos{last, runeLen(e.lines[last])}
	e.scroll()
}

// ClickAt puts the cursor under the screen cell (x, y) relative to the editor's top-left corner.
func (e *Editor) ClickAt(x, y int) {
	e.anchor, e.blk = nil, nil
	hid, folded := e.foldInfo()
	row, seen := e.top, 0
	for ; row < len(e.lines); row++ {
		if hid[row] {
			continue
		}
		h := 1
		if e.Opts.Wrap {
			h = len(e.wrapped(row, folded))
		}
		if y < seen+h {
			break
		}
		seen += h
	}
	row = min(row, len(e.lines)-1)
	r := e.text(row)
	from, end := snap(r, e.left), len(r)
	if e.Opts.Wrap {
		rs := e.wrapped(row, folded)
		s := rs[clamp(y-seen, 0, len(rs)-1)]
		from, end = min(s[0], len(r)), min(s[1], len(r)) // without the note about folded lines
	}
	e.cur = pos{row, from + charAt(r[from:end], max(0, x-e.gutterW()))}
	if e.vim.on && !e.vim.insert {
		e.vimClamp()
	}
	e.lastKind, e.vim.joined, e.goal.on = "", false, false
	e.scroll()
}
