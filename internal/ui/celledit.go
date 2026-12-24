package ui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
)

// cellEditDlg edits one cell in a multi-line popover: JSON documents and long text do not fit an
// inline field. Ctrl+s saves, Esc cancels. JSON opens pretty-printed; saving unchanged text is a no-op.
type cellEditDlg struct {
	title  string
	ed     *Editor
	start  string
	onSave func(text string) tea.Cmd
	// next, when set, makes Tab / Shift+Tab save a one-line value and move on to the neighbouring
	// cell's editor (a multi-line value keeps Tab as indentation).
	next func(dir int) tea.Cmd
}

// EditKey runs one key of the inline cell editor: Enter saves, Esc cancels, Tab / Shift+Tab save and
// carry on editing the next / previous cell.
func (g *Grid) EditKey(k tea.KeyPressMsg) {
	switch k.Keystroke() {
	case "enter":
		g.FinishEdit(true)
	case "tab":
		g.TabEdit(1)
	case "shift+tab":
		g.TabEdit(-1)
	case "esc":
		g.FinishEdit(false)
	default:
		g.edit.Handle(k)
	}
}

// TabEdit saves the open editor and opens the one on the next (dir 1) or previous (-1) cell, wrapping
// to the neighbouring row at the ends. It reports whether an editor is open afterwards.
func (g *Grid) TabEdit(dir int) bool {
	g.FinishEdit(true)
	c, r := g.col+dir, g.row
	switch {
	case c >= len(g.Cols):
		c, r = 0, r+1
	case c < 0:
		c, r = len(g.Cols)-1, r-1
	}
	if r < 0 || r >= len(g.Rows) {
		return false
	}
	g.setSelecting(false)
	g.row, g.col = r, c
	g.scroll()
	return g.StartEdit()
}

// keepBreaks gives edited text the line breaks of the value it came from: the editor turns every \r\n and \r into \n. The parts before
// and after the edit come from the original as they were; line breaks typed in between are of the kind it uses first.
func keepBreaks(orig, edited string) string {
	if !strings.Contains(orig, "\r") {
		return edited
	}
	o := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(orig)
	a, z := 0, 0
	for a < len(o) && a < len(edited) && o[a] == edited[a] {
		a++
	}
	for z < len(o)-a && z < len(edited)-a && o[len(o)-1-z] == edited[len(edited)-1-z] {
		z++
	}
	at := func(n int) int { // where byte n of o starts in orig
		i := 0
		for ; n > 0; n-- {
			if strings.HasPrefix(orig[i:], "\r\n") {
				i++
			}
			i++
		}
		return i
	}
	eol := "\n"
	switch i := strings.IndexAny(orig, "\r\n"); {
	case strings.HasPrefix(orig[i:], "\r\n"):
		eol = "\r\n"
	case orig[i] == '\r':
		eol = "\r"
	}
	return orig[:at(a)] + strings.ReplaceAll(edited[a:len(edited)-z], "\n", eol) + orig[at(len(o)-z):]
}

func newCellEdit(column string, v any, onSave func(string) tea.Cmd) *cellEditDlg {
	text := ""
	if !isSpecial(v) {
		text = db.FormatValue(v)
	}
	dialect := "text"
	if t := strings.TrimSpace(text); len(t) > 1 && (t[0] == '{' || t[0] == '[') && json.Valid([]byte(t)) {
		text, dialect = prettyValue(text), "mongo" // the mongo lexer colours JSON keys, strings and numbers
	}
	ed := NewEditor(dialect, EditorOpts{TabWidth: 2, CloseBraces: true, Autocomplete: false})
	ed.SetText(text)
	return &cellEditDlg{title: "Edit " + column, ed: ed, start: ed.Text(), onSave: func(s string) tea.Cmd { return onSave(keepBreaks(text, s)) }}
}

func (d *cellEditDlg) Update(msg tea.Msg) (Overlay, tea.Cmd) {
	if k, ok := msg.(tea.KeyPressMsg); ok {
		switch k.Keystroke() {
		case "esc":
			return nil, nil
		case "tab", "shift+tab":
			if d.next == nil || strings.Contains(d.ed.Text(), "\n") {
				break
			}
			var saved tea.Cmd
			if text := d.ed.Text(); text != d.start {
				saved = d.onSave(text) // its toast ("staged …") shows as it does after C-s
			}
			dir := 1
			if k.Keystroke() == "shift+tab" {
				dir = -1
			}
			return nil, tea.Batch(saved, d.next(dir))
		case "ctrl+s":
			text := d.ed.Text()
			if text == d.start {
				return nil, nil
			}
			return nil, d.onSave(text)
		}
	}
	d.ed.Handle(msg)
	return d, nil
}

func (d *cellEditDlg) View(th Theme, maxW, maxH int) string {
	w := min(maxW-4, 110)
	d.ed.W, d.ed.H = w-4, max(5, maxH-9)
	return box(th, d.title, strings.Split(d.ed.View(th, true), "\n"), "C-s: save   Esc: cancel   Enter: new line   (e in the grid edits inline)", w)
}

// editCellInPopover opens the popover for the grid's cursor cell.
func editCellInPopover(ws *Workspace, g *Grid) tea.Cmd {
	if _, ok := g.CursorValue(); !ok || g.col >= len(g.Cols) {
		return nil
	}
	dlg := newCellEdit(g.Cols[g.col].Name, g.shown(g.cur(), g.col), func(text string) tea.Cmd {
		g.SetCell(text)
		return nil
	})
	dlg.next = func(dir int) tea.Cmd { // Tab: the neighbouring cell's popover, wrapping to the next row like the inline editor
		c, r := g.col+dir, g.row
		switch {
		case c >= len(g.Cols):
			c, r = 0, r+1
		case c < 0:
			c, r = len(g.Cols)-1, r-1
		}
		if !g.Editable || r < 0 || r >= len(g.Rows) || g.Rows[r].State == rowDeleted {
			return nil // the cursor stays where the edit was
		}
		g.setSelecting(false)
		g.row, g.col = r, c
		g.scroll()
		return editCellInPopover(ws, g)
	}
	ws.a.push(dlg)
	return nil
}

// editFieldInPopover is the row detail pane's edit: the text lands in the field of every selected row,
// one pending change per row.
func editFieldInPopover(ws *Workspace, g *Grid) tea.Cmd {
	if _, ok := g.CursorValue(); !ok || g.col >= len(g.Cols) {
		return nil
	}
	col, rows := g.Cols[g.col].Name, len(g.selectedRows())
	title := col
	if rows > 1 {
		title += fmt.Sprintf(" in %d rows", rows)
	}
	ws.a.push(newCellEdit(title, g.shown(g.cur(), g.col), func(text string) tea.Cmd {
		n := g.SetColumn(text) // rows that really changed (not deleted ones, not ones already holding the text)
		if n == 0 {
			return nil
		}
		return ws.a.did("staged %s in %d row(s); commit to apply", col, n)
	}))
	return nil
}

// reformatJSON is PRETTY (indent=true) or MINIFY for a JSON text; ok is false for anything that is not a
// JSON object or array, so other cells are left alone.
func reformatJSON(v any, indent bool) (any, bool) {
	if isSpecial(v) {
		return nil, false
	}
	s := db.FormatValue(v)
	t := strings.TrimSpace(s)
	if len(t) < 2 || (t[0] != '{' && t[0] != '[') || !json.Valid([]byte(t)) {
		return nil, false
	}
	out := ""
	if indent {
		out = prettyValue(t)
	} else {
		var b bytes.Buffer
		if json.Compact(&b, []byte(t)) != nil {
			return nil, false
		}
		out = b.String()
	}
	return out, out != s
}
