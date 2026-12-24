// place.go: Which connection, database and schema a workspace is on, and what happens when a statement or another workspace changes that.

package ui

import (
	"context"
	"fmt"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/db"
)

// where names the place a statement goes to: connection · database, with the schema when there is one.
func (w *Workspace) where(schema string) string { return w.whereOn(w.sess, schema) }

// whereOn is where for a query tab that has a connection of its own.
func (w *Workspace) whereOn(sess db.Session, schema string) string {
	s := w.conn.Name
	if d := sess.CurrentDatabase(); d != "" {
		s += " · " + d
		if schema != "" {
			s += "." + schema
		}
	}
	return s
}

// here is the place the status line names: where a statement of the focused query tab goes, else what the sidebar lists.
func (w *Workspace) here() string {
	sess, schema := w.sess, w.sb.schema
	if q := queryOf(w.tab()); q != nil && !w.focusSB {
		if sess, schema = q.sess(), w.sess.CurrentSchema(); q.pin != nil && q.moved {
			schema = "" // see place
		}
	}
	s := sess.CurrentDatabase()
	if w.caps.Schemas && schema != "" {
		s += "." + schema
	}
	return s
}

// onPlace is the start of a warning about ref: a table of the same name may exist elsewhere.
func (w *Workspace) onPlace(ref db.ObjRef) string { return "On " + w.where(ref.Schema) + ". " }

// follow makes the workspace show the database the session is on. A typed USE switches it below the tabs: a table tab would
// go on showing rows of the old database and send its edits to the table of the same name in the new one.
func (w *Workspace) follow() tea.Cmd {
	was, now := w.shown, w.sess.CurrentDatabase()
	if w.switching { // dbSwitchedMsg does it all for a switch made in the app
		return nil
	}
	if now == was {
		return w.back()
	}
	w.shown, w.away = now, nil
	keep := w.tab()
	n := 0
	for i := len(w.tabs) - 1; i >= 0; i-- {
		if _, ok := w.tabs[i].(*tableTab); ok {
			w.closeTab(i)
			n++
		} else if q := queryOf(w.tabs[i]); q != nil {
			q.freezeResults(nil)
		}
	}
	if i := indexOf(w.tabs, keep); i >= 0 {
		w.cur = i
	}
	w.panes.hist, w.panes.cur = nil, 0
	w.forget(nil)
	w.sb.reset()
	msg := "now using " + now
	if n > 0 {
		msg += fmt.Sprintf("; closed %s of %s", plural(n, "table tab"), was)
	}
	return tea.Batch(w.sb.load(), w.a.did("%s", msg))
}

// readOn is the database and the schema that a table name without one is looked up in by the statements of t.
func (t *queryTab) readOn() [2]string {
	return [2]string{t.sess().CurrentDatabase(), t.ws.sess.CurrentSchema()}
}

// again is the statement that reads rv once more. After a change of the schema a bare name in it would be another table:
// it is written out where the table is known, and refused where it is not.
func (t *queryTab) again(rv *resultView) (string, error) {
	now := t.readOn()
	if rv.on == now {
		return rv.stmt, nil
	}
	if rv.on[0] == now[0] && rv.ref != nil {
		stmt := db.NameWhatWasRead(rv.stmt, &db.Result{From: rv.ref}, t.ws.caps)
		if schema, _, ok := editableTable(stmt, t.ws.caps.NameDialect()); ok && schema != "" {
			return stmt, nil
		}
	}
	return "", fmt.Errorf("these rows were read on %s, and the tab is on %s now: run the statement again", dotted(rv.on), dotted(now))
}

func dotted(on [2]string) string {
	if on[1] == "" {
		return on[0]
	}
	return on[0] + "." + on[1]
}

// freezeResults makes the results of an earlier database read-only: an edit in them would go to the one that is open now.
// Those in keep stay as they are.
func (t *queryTab) freezeResults(keep map[*resultView]bool) {
	for _, r := range t.res {
		if !keep[r] && r.ref != nil && r.grid != nil {
			r.grid.DiscardPending()
			r.ref, r.grid.Editable = nil, false
		}
	}
}

// leaves asks before statements that switch the database run in t: the table tabs close with it.
func (t *queryTab) leaves(stmts []db.Stmt, run func() tea.Cmd) tea.Cmd {
	w, d := t.ws, t.ws.caps.Dialect
	_, pinnable := w.sess.(db.Pinner)
	if t.pin != nil || pinnable && db.OneConnection(d, stmts) { // it changes that connection only
		return run()
	}
	for _, s := range stmts {
		if !db.SwitchesDatabase(d, s.Text) {
			continue
		}
		if name, ok := db.UseTarget(s.Text); ok && name == w.sess.CurrentDatabase() {
			continue
		}
		if w.busy() || w.applying {
			return w.a.say("something is still running on %s; wait for it or cancel it before switching database", w.sess.CurrentDatabase())
		}
		n := 0
		for _, x := range w.tabs {
			if tt, ok := x.(*tableTab); ok && tt.Dirty() {
				n++
			} else if q := queryOf(x); q != nil && q != t && q.pendingResults() {
				n++
			}
		}
		if n == 0 {
			return run()
		}
		line := fmt.Sprintf("Pending edits in %s belong to %s. They are lost when the statement switches the database.", plural(n, "tab"), w.sess.CurrentDatabase())
		if returns(d, w.sess.CurrentDatabase(), stmts) {
			line = fmt.Sprintf("Pending edits in %s belong to %s. The statements go back there at the end; if they stop before that, the edits are lost.", plural(n, "tab"), w.sess.CurrentDatabase())
		}
		w.a.push(&confirmDlg{title: "Switch database with unsaved changes?", lines: []string{line},
			yes: "Switch", danger: true, onYes: run})
		return nil
	}
	return run()
}

// place is where the statements of t go. After SET search_path on its own connection only the server knows the schema.
func (t *queryTab) place() string {
	if t.pin != nil && t.moved {
		return t.ws.whereOn(t.pin, "")
	}
	return t.ws.whereOn(t.sess(), t.ws.sess.CurrentSchema())
}

func (t *queryTab) pendingResults() bool {
	for _, r := range t.res {
		if r.grid != nil && r.grid.HasPending() {
			return true
		}
	}
	return false
}

// reopen connects again and goes back to schema: a new session starts in the connection's own one, where a bare table
// name means another table. It fails rather than land there.
func reopen(ctx context.Context, connect func(context.Context, config.Connection) (*Opened, error), c config.Connection, schema string) (*Opened, error) {
	o, err := connect(ctx, c)
	if err != nil {
		return nil, err
	}
	if set, ok := o.Sess.(db.SchemaSetter); ok && schema != "" && schema != o.Sess.CurrentSchema() {
		if err := set.SetSchema(ctx, schema); err != nil {
			o.Close()
			return nil, fmt.Errorf("go back to the schema %s: %w", schema, err)
		}
	}
	return o, nil
}

// late runs f, the answer to something w asked for. When another workspace is on screen by then its toast says which one
// it is about, and a dialog waits until w is shown again: answered there, it would seem to be about the wrong connection.
func (a *App) late(w *Workspace, f func() tea.Cmd) tea.Cmd {
	if w == a.ws() || a.locked() {
		return f()
	}
	n, seq := len(a.overlays), a.toastSeq
	cmd := f()
	if w == a.ws() {
		return cmd
	}
	if a.toastSeq != seq {
		a.toast = w.where("") + ": " + a.toast
	}
	if len(a.overlays) > n {
		w.held = append(w.held, a.overlays[n:]...)
		a.overlays = a.overlays[:n:n]
		return tea.Batch(cmd, a.say("%s has an answer waiting; it opens when you go back there", w.where("")))
	}
	return cmd
}

// showHeld opens what waited for the workspace on screen.
func (a *App) showHeld() {
	if w := a.ws(); w != nil && len(w.held) > 0 && len(a.overlays) == 0 {
		held := w.held
		w.held = nil
		for _, o := range held {
			a.push(o)
		}
	}
}
