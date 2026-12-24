// tabs.go: The tab bar: titles, rename, close many, saving and restoring open tabs.

package ui

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/store"
)

// tabTitle is the name in the tab bar; a tab renamed with rename_tab keeps its name.
func (w *Workspace) tabTitle(t tabber) string {
	if n := w.names[t.ID()]; n != "" {
		return n
	}
	return t.Title()
}

// tabPlace names tab i by its number in the tab bar, which starts again in the second of two panes.
func (w *Workspace) tabPlace(i int) string {
	g, n := w.pane(w.tabs[i]), 0
	for _, t := range w.tabs[:i+1] {
		if w.pane(t) == g {
			n++
		}
	}
	if !w.panes.split {
		return fmt.Sprintf("tab %d", n)
	}
	return fmt.Sprintf("tab %d on the %s", n, [2]string{"left", "right"}[g])
}

func (w *Workspace) tabAction(name string) tea.Cmd {
	switch name {
	case "clear_console":
		w.console.Clear()
		return w.a.did("console cleared")
	case "rename_tab":
		t := w.tab()
		if t == nil {
			return w.a.say("no tab to rename")
		}
		f := newForm("Rename tab", []formField{{Key: "name", Label: "Name (empty restores it)", Kind: fText, Value: w.tabTitle(t)}}, func(v map[string]string) tea.Cmd {
			if w.names == nil {
				w.names = map[int]string{}
			}
			if n := strings.TrimSpace(v["name"]); n != "" {
				w.names[t.ID()] = n
			} else {
				delete(w.names, t.ID())
			}
			return nil
		})
		w.a.push(f)
		return nil
	}
	cur := w.tab()
	if cur == nil {
		return w.a.say("no tabs open")
	}
	grp := w.pane(cur)
	switch name {
	case "close_other_tabs":
		return w.closeMany(func(i int) bool { return w.tabs[i] == cur || w.pane(w.tabs[i]) != grp })
	case "close_tabs_right":
		return w.closeMany(func(i int) bool { return i <= w.cur || w.pane(w.tabs[i]) != grp })
	}
	return w.closeMany(func(int) bool { return false }) // close_all_tabs
}

// closeMany closes every tab keep rejects, asking first when some of them have unsaved changes.
func (w *Workspace) closeMany(keep func(i int) bool) tea.Cmd {
	var drop []tabber
	dirty, edits, texts := 0, 0, 0 // tabs with anything to lose; with pending edits; with text in a second editor
	for i, t := range w.tabs {
		if !keep(i) {
			if w.sends(t) {
				return w.a.say("%s", w.sending())
			}
			drop = append(drop, t)
			if t.Dirty() {
				dirty++
				q, _ := t.(*queryTab)
				if q == nil || q.pendingEdits() || q.fileDirty() || q.inTx {
					edits++
				}
				if q != nil && q.otherText() {
					texts++
				}
			}
		}
	}
	if len(drop) == 0 {
		return w.a.say("no tabs to close")
	}
	cur := w.tab()
	do := func() tea.Cmd {
		for _, t := range drop {
			w.closeTab(indexOf(w.tabs, t))
		}
		if i := indexOf(w.tabs, cur); i >= 0 {
			w.cur = i
		}
		return w.a.did("closed %s", plural(len(drop), "tab"))
	}
	if dirty > 0 {
		var lines []string
		if edits > 0 {
			lines = append(lines, "Pending edits in them will be lost.")
		}
		if texts > 0 {
			lines = append(lines, "The text of the second editor of "+plural(texts, "tab")+" will be lost.")
		}
		w.a.push(&confirmDlg{title: "Close " + plural(dirty, "tab") + " with unsaved changes?", lines: lines, yes: "Close", danger: true, onYes: do})
		return nil
	}
	return do()
}

// sensitive reports whether the tab asks not to be kept: an editor of it begins with "-- sensitive".
func (t *queryTab) sensitive() bool {
	return store.Sensitive(t.ed.Text()) || t.other != nil && store.Sensitive(t.other.Text())
}

// saveTabs stores the editor tabs for the next connect ([editor] auto_save_tabs = none | first | all), beside what another
// terminal or the browser stored since this workspace opened.
func (w *Workspace) saveTabs() {
	mode := w.a.d.Cfg.Editor.AutoSaveTabs
	if mode != "first" && mode != "all" {
		return
	}
	var out []store.OpenTab
	first := true
	for _, t := range w.tabs {
		q, ok := t.(*queryTab)
		if !ok || strings.TrimSpace(q.ed.Text()) == "" || q.sensitive() {
			continue
		}
		if mode == "all" || first || q.restored {
			out = append(out, store.OpenTab{Kind: "sql", Name: w.names[q.id], Text: q.ed.Text(), SavedAs: q.savedAs})
		}
		first = false
	}
	if err := w.a.d.State.MergeOpenTabs(w.conn.Name, w.kept, out); err != nil {
		w.a.toast, w.a.toastErr = "could not remember the open tabs: "+err.Error(), true
		w.a.toastSeq++ // an older clear timer must not wipe this; it stays until the next toast (no cmd to return from close)
		return
	}
	w.kept = append([]store.OpenTab{}, out...)
}

// tabsRest is how long the typing has to stop before the editors are stored, and tabsWait how long they go unstored while it does
// not: what a kill or a power cut takes away.
const (
	tabsRest = time.Second
	tabsWait = 10 * time.Second
)

// keepTabs stores the editor tabs soon: text was typed, or a tab with text was closed.
func (w *Workspace) keepTabs() tea.Cmd {
	if w.closed || w.saved == nil || w.a.d.NoTimers { // without its connection nobody would find them
		return nil
	}
	w.tabsSeq++
	if w.tabsSince.IsZero() {
		w.tabsSince = time.Now()
	}
	seq := w.tabsSeq
	return tea.Tick(tabsRest, func(time.Time) tea.Msg {
		return liveMsg{func() tea.Cmd {
			if w.closed || w.saved == nil || w.tabsSince.IsZero() || seq != w.tabsSeq && time.Since(w.tabsSince) < tabsWait {
				return nil
			}
			w.tabsSince = time.Time{}
			w.saveTabs()
			return nil
		}}
	})
}

// restoreTabs reopens what saveTabs stored.
func (w *Workspace) restoreTabs() tea.Cmd {
	if m := w.a.d.Cfg.Editor.AutoSaveTabs; m != "first" && m != "all" {
		return nil
	}
	var cmds []tea.Cmd
	w.kept = []store.OpenTab{}
	for _, ot := range w.a.d.State.OpenTabs(w.conn.Name) {
		if ot.Kind != "sql" {
			continue
		}
		w.kept = append(w.kept, ot)
		cmds = append(cmds, w.newQueryTab(ot.Text))
		if t, ok := w.tab().(*queryTab); ok {
			t.restored = true
		}
		if ot.SavedAs != "" { // keep auto-saving into the saved query, unless it is gone or shared (read-only)
			if t, ok := w.tab().(*queryTab); ok {
				var q store.Query
				cmds = append(cmds, w.a.offLoop("queries", func() (err error) { q, err = w.a.d.Queries.Read(ot.SavedAs); return err }, func(err error) tea.Cmd {
					if err != nil || q.Shared || t.closed || t.savedAs != "" {
						return nil
					}
					t.edits(q.Path, ot.Text, ot.Text) // not q.SQL: another text in the file is a change made meanwhile
					return t.autoSave()               // typed meanwhile
				}))
			}
		}
		if ot.Name != "" {
			if w.names == nil {
				w.names = map[int]string{}
			}
			w.names[w.tab().ID()] = ot.Name
		}
	}
	return tea.Batch(cmds...)
}

// moveTab swaps the active tab with its neighbour inside its pane group (d is -1 or 1).
func (w *Workspace) moveTab(d int) tea.Cmd {
	idx := w.groupIdx(w.panes.pane)
	for p, i := range idx {
		if i != w.cur {
			continue
		}
		q := p + d
		if q < 0 || q >= len(idx) {
			return w.a.say("this tab is already the %s one", map[int]string{-1: "first", 1: "last"}[d])
		}
		j := idx[q]
		w.tabs[i], w.tabs[j] = w.tabs[j], w.tabs[i]
		w.cur = j
		return nil
	}
	return w.a.say("no tab to move")
}
