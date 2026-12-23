// roundtrip.go: A run that leaves the open database and comes back to it (USE b2; …; USE a1): the tabs stay.

package ui

import (
	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
)

// trip is what the workspace held when a run left the open database for a while.
type trip struct {
	q       *queryTab
	results map[*resultView]bool // the results from before: later ones were read elsewhere
	loads   map[*tableTab][2]int // the loads the rows and the structure on screen came from
}

// returns reports statements whose last switch of the database goes to home.
func returns(dialect, home string, stmts []db.Stmt) bool {
	for i := len(stmts) - 1; i >= 0; i-- {
		if db.SwitchesDatabase(dialect, stmts[i].Text) {
			name, ok := db.UseTarget(stmts[i].Text)
			return ok && name == home
		}
	}
	return false
}

// followRun is follow after a statement of tab's run: when a later statement of the run goes back, the tabs wait for it.
func (w *Workspace) followRun(tab int, m queryDoneMsg) tea.Cmd {
	if w.switching || w.sess.CurrentDatabase() == w.shown {
		return w.follow()
	}
	for _, t := range w.tabs {
		if q := queryOf(t); q != nil && q.ID() == tab && q.batch == m.batch && q.running && returns(w.caps.Dialect, w.shown, q.queue) {
			w.leave(q)
			return nil
		}
	}
	return w.follow()
}

func (w *Workspace) leave(q *queryTab) {
	if w.away != nil {
		return
	}
	a := &trip{q: q, results: map[*resultView]bool{}, loads: map[*tableTab][2]int{}}
	for _, t := range w.tabs {
		if tt, ok := t.(*tableTab); ok && !tt.loading && !tt.waitCols && tt.cols != nil { // a load under way may read the other database
			a.loads[tt] = [2]int{tt.seq, tt.structSeq}
		} else if o := queryOf(t); o != nil {
			for _, r := range o.res {
				a.results[r] = true
			}
		}
	}
	w.away = a
	w.forget(nil) // the columns of a table of the same name there are others
}

// endTrip follows the session when the run that wanted to come back is over without having done so.
func (w *Workspace) endTrip() tea.Cmd {
	if w.away == nil || w.away.q.running {
		return nil
	}
	return w.follow()
}

// back is called once the session is on the open database again. What was read meanwhile is of the other one: such results
// become read-only, such tables are read again.
func (w *Workspace) back() tea.Cmd {
	a := w.away
	if a == nil {
		return nil
	}
	w.away = nil
	w.forget(nil)
	cmds := []tea.Cmd{w.sb.load()}
	for _, t := range w.tabs {
		if q := queryOf(t); q != nil {
			q.freezeResults(a.results)
		}
		tt, ok := t.(*tableTab)
		if !ok || tt.creating || a.loads[tt] == [2]int{tt.seq, tt.structSeq} {
			continue
		}
		if tt.cols = nil; tt.view != viewData {
			cmds = append(cmds, tt.loadStructure())
		}
		tt.grid.DiscardPending() // they were made in rows of the other database
		cmds = append(cmds, tt.load())
	}
	return tea.Batch(cmds...)
}
