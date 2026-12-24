// stale.go: A commit that was refused because someone else changed the row since it was loaded (table.check_changed).

package ui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
)

// reloader is a tab whose rows can be read again under its pending edits.
type reloader interface {
	rowGrid() *Grid // the one whose edits Commit sends
	reloadKeeping() tea.Cmd
}

// offerReload shows the refusal err of a commit of tab with the ways on: the edits on top of the new values, or without the one that
// was refused. Closing it leaves everything as it is. began is when the commit was asked for. It reports false when err is another error, or the tab is gone.
func (w *Workspace) offerReload(tab tabber, title string, err error, began time.Time) bool {
	st := db.Stale(err)
	if st == nil || tab == nil || !slices.ContainsFunc(w.tabs, func(t tabber) bool { return t.ID() == tab.ID() }) {
		return false
	}
	t, ok := tab.(reloader)
	if !ok || t.rowGrid() == nil {
		return false
	}
	what, key := "", ""
	if rows := t.rowGrid().changed(); st.Change > 0 && st.Change <= len(rows) && rows[st.Change-1].State != rowNew { // the changes were made from them in this order
		if what = "change"; rows[st.Change-1].State == rowDeleted {
			what = "delete"
		}
		key = t.rowGrid().rowKey(rows[st.Change-1])
	}
	d := &textViewDlg{title: "✗ " + title, danger: true, lines: []string{st.Error() + "."}}
	if what != "" {
		d.actions = append(d.actions, viewAction{Key: "x", Label: "x: drop my " + what + " of this row, reload", Do: func() tea.Cmd {
			if g := t.rowGrid(); g != nil {
				g.dropRow(key)
			}
			return t.reloadKeeping()
		}})
	}
	d.actions = append(d.actions, viewAction{Key: "r", Label: "r: reload, keep my changes", Do: t.reloadKeeping}) // the last one is shown first
	// what is left of the error is the statement
	if rest := strings.Trim(strings.Replace(err.Error(), st.Error(), "", 1), ": \n"); rest != "" {
		d.lines = append(append(d.lines, ""), strings.Split(marks(rest), "\n")...)
	}
	if w.a.term.lastKey.After(began) { // as lateDialog does: what was typed meanwhile must not answer it
		d.arm(time.Now().Add(stray))
	}
	w.a.push(d)
	return true
}

// dropRow takes the marks off the row with this key (rowKey). There is no undo of it: the rows are read again.
func (g *Grid) dropRow(key string) {
	for i, r := range g.Rows {
		if r.State != rowNew && (r.State == rowDeleted || len(r.Dirty) > 0) && g.rowKey(r) == key {
			r = g.own(i)
			r.State, r.Cur, r.Dirty = rowClean, r.Orig, nil
			g.undo, g.redo = nil, nil
			return
		}
	}
}

func (t *tableTab) rowGrid() *Grid { return t.grid }

func (t *queryTab) rowGrid() *Grid {
	if rv := t.editableResult(); rv != nil {
		return rv.grid
	}
	return nil
}

func (t *tableTab) reloadKeeping() tea.Cmd {
	if t.loading && t.carry { // a commit that saved a part reads them already
		t.tellChanged = true
		return nil
	}
	if why := t.notNow(); why != "" {
		return t.ws.a.say("%s; wait before reloading", why)
	}
	t.carry, t.tellChanged = true, true
	return t.load()
}

func (t *queryTab) reloadKeeping() tea.Cmd {
	rv := t.editableResult()
	if why := t.notNow(); why != "" || rv == nil {
		return t.ws.a.say("%s; wait before reloading", orDefault(why, "the result is not there"))
	}
	stmt, err := t.again(rv)
	if err != nil {
		return t.ws.a.fail(err)
	}
	t.replace, t.keep, t.running, t.queue, t.batch = t.rc, true, true, []db.Stmt{{Text: stmt}}, t.batch+1
	if t.limit > 0 && rv.rows > t.limit { // grown by load more: refresh all of it
		t.override = rv.rows
	}
	t.started = time.Now()
	return t.next()
}

// newerValues says which of the edits ps, put back on rows that were read again, stand on another value than they were made on.
func (g *Grid) newerValues(ps []pendingRow) string {
	at := map[string]*gridRow{}
	for _, r := range g.Rows {
		if r.State != rowNew {
			at[g.rowKey(r)] = r
		}
	}
	var out []string
	for _, p := range ps {
		r := at[p.key]
		if p.state == rowNew || r == nil {
			continue
		}
		for i, c := range g.Cols {
			was, ok := p.was[c.Name]
			if !ok || db.SameShown(was, r.Orig[i]) || db.HoldsMasked(r.Orig[i]) {
				continue
			}
			s := fmt.Sprintf("%s of %s is %s now (it was %s)", c.Name, g.rowName(r), short(r.Orig[i]), short(was))
			if v, mine := p.set[c.Name]; mine {
				s += ", yours is " + short(v)
			} else if p.state == rowDeleted {
				s += ", and the row is still marked to be deleted"
			}
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return ""
	}
	more := ""
	if len(out) > 1 {
		more = fmt.Sprintf(" (and %d more)", len(out)-1)
	}
	return "Reloaded: " + out[0] + more
}

// afterReload is what a reload that kept the edits ps says about them.
func (g *Grid) afterReload(ps []pendingRow) string {
	if len(ps) == 0 {
		return "reloaded"
	}
	return orDefault(g.newerValues(ps), "reloaded; your changes are still to be sent")
}

// rowName names a row by its key.
func (g *Grid) rowName(r *gridRow) string {
	var parts []string
	for i, c := range g.Cols {
		if c.PK && i < len(r.Orig) {
			parts = append(parts, c.Name+"="+short(r.Orig[i]))
		}
	}
	return strings.Join(parts, ", ")
}

// short is a value in a message.
func short(v any) string {
	s := oneLine(db.FormatValue(v))
	if r := []rune(s); len(r) > 40 {
		return string(r[:39]) + "…"
	}
	return s
}
