// tab_close.go: Closing a tab: overlays, the slow-query prompt, unsaved file and the ask-to-save prompts.

package ui

import (
	"cmp"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
)

// removeOverlay takes o off the dialog stack wherever it is, and replays the results that waited behind it.
func (a *App) removeOverlay(o Overlay) tea.Cmd {
	i := slices.Index(a.overlays, o)
	if i < 0 {
		return nil
	}
	a.overlays = slices.Delete(a.overlays, i, i+1)
	if len(a.overlays) > 0 || len(a.deferred) == 0 {
		return nil
	}
	q := a.deferred
	a.deferred = nil
	var cmds []tea.Cmd
	for _, m := range q {
		cmds = append(cmds, func() tea.Msg { return m })
	}
	return tea.Batch(cmds...)
}

// closeSlowPrompt closes the tab's "taking too long" prompt: the batch finished or was cancelled.
func (t *queryTab) closeSlowPrompt() tea.Cmd {
	if t.slowDlg == nil {
		return nil
	}
	d := t.slowDlg
	t.slowDlg = nil
	return t.ws.a.removeOverlay(d)
}

// passesSlowPrompt: a statement result for the tab whose "taking too long" prompt is on top is handled at once
// instead of waiting behind the prompt, so the batch goes on, the time is the statement's own and the prompt
// closes when the batch is done.
func (a *App) passesSlowPrompt(m wsMsg) bool {
	switch m.msg.(type) {
	case queryDoneMsg, pageDoneMsg:
	default:
		return false
	}
	if len(a.overlays) == 0 {
		return false
	}
	top, ok := a.overlays[len(a.overlays)-1].(*pickerDlg)
	w := a.wsByID(m.ws)
	if !ok || w == nil {
		return false
	}
	for _, t := range w.tabs {
		if q := queryOf(t); q != nil && q.ID() == m.tab {
			return q.slowDlg == top
		}
	}
	return false
}

// fileDirty: the tab was opened from a .sql file and its text differs from the file.
func (t *queryTab) fileDirty() bool { return t.file != "" && t.fileEditor().Text() != t.fileText }

// fileEditor is the pane holding the file's text: after split_down the focused pane is a scratch editor.
func (t *queryTab) fileEditor() *Editor {
	if t.fileEd != nil {
		return t.fileEd
	}
	return t.ed
}

// writeBack saves the file's editor (not the focused scratch pane) to the file the tab came from.
func (t *queryTab) writeBack(force bool, done func(error) tea.Cmd) tea.Cmd {
	return t.writeFrom(t.fileEditor(), force, done)
}

var errFileChanged = errors.New("it changed on disk since it was opened")

// writeFrom saves ed to the file the tab came from. When the file no longer holds what was read or written last, it
// asks first, unless force is set; done runs once it is written or could not be.
func (t *queryTab) writeFrom(ed *Editor, force bool, done func(error) tea.Cmd) tea.Cmd {
	path, text := t.file, ed.Text()
	return t.ws.a.offWrite(path, path, func() error {
		was := *t.fileRaw.Load() // here, not before: a save of the same file may just have ended
		out := likeFile(was, text)
		if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() && !force {
			now, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if string(now) != was && string(now) != out {
				return errFileChanged
			}
		}
		err := writeFile(path, out)
		if err == nil {
			t.fileRaw.Store(&out)
		}
		return err
	}, func(err error) tea.Cmd {
		if errors.Is(err, errFileChanged) {
			t.ws.a.push(&confirmDlg{title: filepath.Base(path) + " changed on disk since it was opened. Overwrite it?",
				lines: []string{"Another program wrote " + path + ". Overwriting it replaces that text with the text of this tab."},
				yes:   "Overwrite", danger: true, onYes: func() tea.Cmd { return t.writeFrom(ed, true, done) }})
			return nil
		}
		if err == nil {
			t.fileText, t.fileEd = text, ed
		}
		return done(err)
	})
}

// likeFile is text, which has \n line ends, with the byte order mark and the line ends of raw, the file it was read from. The unchanged lines
// at the start and at the end keep the ones they have, the lines between get the one raw uses most.
func likeFile(raw, text string) string {
	if rest, ok := strings.CutPrefix(raw, db.BOM); ok {
		return db.BOM + likeFile(rest, text)
	}
	if !strings.Contains(raw, "\r") {
		return text
	}
	var lines, ends []string
	seen, usual := map[string]int{}, ""
	for rest := raw; ; {
		i := strings.IndexAny(rest, "\r\n")
		if i < 0 {
			lines, ends = append(lines, rest), append(ends, "")
			break
		}
		end := rest[i : i+1]
		if strings.HasPrefix(rest[i:], "\r\n") {
			end = "\r\n"
		}
		lines, ends, rest = append(lines, rest[:i]), append(ends, end), rest[i+len(end):]
		if seen[end]++; seen[end] > seen[usual] {
			usual = end
		}
	}
	now := strings.Split(text, "\n")
	short, head, tail := min(len(lines), len(now)), 0, 0
	for head < short && lines[head] == now[head] {
		head++
	}
	for tail < short-head && lines[len(lines)-1-tail] == now[len(now)-1-tail] {
		tail++
	}
	var b strings.Builder
	for i, l := range now {
		b.WriteString(l)
		if i == len(now)-1 {
			break
		}
		end := ""
		if i < head {
			end = ends[i]
		} else if i >= len(now)-tail {
			end = ends[len(lines)-len(now)+i]
		}
		b.WriteString(cmp.Or(end, usual))
	}
	return b.String()
}

// secondLost is said of a tab that is split down: only the text of the focused editor is saved with it.
const secondLost = "The text of its second editor will be lost."

// askClose asks before a tab with something to lose closes: a modified file offers to save, an open transaction
// warns that it is rolled back, anything else is the generic unsaved-changes question. done closes the tab.
func (w *Workspace) askClose(t tabber, done func() tea.Cmd) {
	q, _ := t.(*queryTab)
	if q != nil && q.fileDirty() {
		q.askSave(func() tea.Cmd {
			if q.inTx || q.unsaved() {
				w.askClose(t, done)
				return nil
			}
			return done()
		})
		return
	}
	if q != nil && q.inTx {
		lines := []string{"Everything since BEGIN is rolled back. COMMIT first to keep it."}
		if q.otherText() {
			lines = append(lines, secondLost)
		}
		w.a.push(&confirmDlg{title: "This tab has an open transaction. Close it and roll back?", lines: lines,
			yes: "Roll back and close", danger: true, onYes: done})
		return
	}
	var lines []string
	if q == nil || q.pendingEdits() {
		lines = append(lines, "Pending edits in this tab will be lost.")
	}
	if q != nil && q.otherText() {
		lines = append(lines, secondLost)
	}
	if w.commitWaits(t) {
		lines = append(lines, notSentYet)
	}
	w.a.push(&confirmDlg{title: "Close " + t.Title() + " with unsaved changes?", lines: lines, yes: "Close", danger: true, onYes: done})
}

// openTx names the workspace's tabs with an open transaction.
func (w *Workspace) openTx() (names []string) {
	for _, t := range w.tabs {
		if q, ok := t.(*queryTab); ok && q.inTx {
			names = append(names, q.name)
		}
	}
	return names
}

// unsaved counts the tabs with pending edits; an open transaction alone is openTx's, and nobody can say yet whether edits
// that are being sent are lost.
func (w *Workspace) unsaved() (n int) {
	for _, t := range w.tabs {
		if w.sends(t) {
			continue
		}
		if q, ok := t.(*queryTab); ok && !q.unsaved() && !q.fileDirty() || !t.Dirty() {
			continue
		}
		n++
	}
	return n
}

func txLost(names []string) string {
	return "Open transaction in " + strings.Join(names, ", ") + ": everything since BEGIN is rolled back. COMMIT first to keep it."
}

// runs counts the query tabs with a statement on its way.
func (w *Workspace) runs() (n int) {
	for _, t := range w.tabs {
		if q := queryOf(t); q != nil && q.running {
			n++
		}
	}
	return n
}

func runsLost(tabs int, conn string) string {
	return "What still runs in " + plural(tabs, "query tab") + " of " + conn + " is cancelled; the statements after it are not run."
}

func editsLost(tabs int, conn string) string {
	return "Pending edits in " + plural(tabs, "tab") + " of " + conn + " will be lost."
}

// dirtyTables counts the open tabs of refs that hold pending edits.
func (w *Workspace) dirtyTables(refs ...db.ObjRef) (n int) {
	for _, t := range w.tabs {
		if tt, ok := t.(*tableTab); ok && slices.Contains(refs, tt.ref) && tt.Dirty() {
			n++
		}
	}
	return n
}

// tableRefs are the tables that are open in a tab.
func (w *Workspace) tableRefs() (refs []db.ObjRef) {
	for _, t := range w.tabs {
		if tt, ok := t.(*tableTab); ok {
			refs = append(refs, tt.ref)
		}
	}
	return refs
}

// refsIn are the tables of schema that are open in a tab.
func (w *Workspace) refsIn(schema string) []db.ObjRef {
	return slices.DeleteFunc(w.tableRefs(), func(r db.ObjRef) bool { return r.Schema != schema })
}

// lostNote is the warning a drop or truncate form shows when it takes unsaved edits with it.
func (w *Workspace) lostNote(refs ...db.ObjRef) string {
	if n := w.dirtyTables(refs...); n > 0 {
		return "Pending edits in " + plural(n, "tab") + " will be lost. "
	}
	return ""
}

// askSave offers Save / Don't save / Cancel for a modified file tab; then runs after Save or Don't save.
func (t *queryTab) askSave(then func() tea.Cmd) {
	name := filepath.Base(t.file)
	t.ws.a.push(&pickerDlg{title: "Save changes to " + name + "?", hint: "Enter: choose   Esc: cancel",
		items: []pickItem{{Label: "Save", Value: "save"}, {Label: "Don't save", Value: "discard"}, {Label: "Cancel", Value: "cancel"}},
		onPick: func(it pickItem, _ bool) tea.Cmd {
			switch it.Value.(string) {
			case "save":
				return t.writeBack(false, func(err error) tea.Cmd {
					switch {
					case err != nil:
						return t.ws.a.fail(err)
					case t.closed: // saved and closed twice, or its connection is gone
						return nil
					case t.fileDirty(): // typed on while it was being written
						t.askSave(then)
						return nil
					}
					return then()
				})
			case "discard":
				t.fileText = t.fileEditor().Text() // asked once: quitting does not ask again
			default:
				return nil
			}
			return then()
		}})
}

// paletteAction runs the actions that belong to no tab: palette entries and the ones with a hint.
func (w *Workspace) paletteAction(name string) (tea.Cmd, bool) {
	switch name {
	case "pin_connection":
		if q, ok := w.tab().(*queryTab); ok {
			return q.togglePin(), true
		}
		return w.a.say("open an SQL editor to pin its connection"), true
	case "explain":
		return w.a.say("explain works in an SQL editor"), true
	case "bulk_update":
		return w.a.say("bulk update works on a filtered table grid"), true
	case "connection_details":
		return w.connectionDetails(), true
	case "schema_diff":
		return w.schemaDiff(), true
	case "data_diff":
		return w.dataDiff(), true
	case "fake_rows":
		return w.fakeRows(), true
	}
	return nil, false
}
