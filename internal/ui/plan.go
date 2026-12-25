// plan.go: Turning edits into statements off the UI loop. Some engines read from the server for it (ClickHouse, MongoDB,
// Redis, Cassandra), so the screen goes on while they do, and what comes back is only used if nothing changed meanwhile.

package ui

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
)

// draft is what a commit or a preview is made from: a copy of a tab's edits, and the call that turns it into statements.
// plan runs off the UI loop, so it reads nothing but the copy.
type draft struct {
	sess  db.Session
	edits any
	plan  func() ([]db.Statement, error)
}

// committer is a tab whose edits are sent by commit.
type committer interface {
	tabber
	draft() (*draft, error)                    // nil: no edits
	notNow() string                            // why its edits cannot be sent at this moment, "" when they can
	send(p *planJob, s []db.Statement) tea.Cmd // sends the statements of p, after the questions they need
}

// origin is where statements were prepared: they may only be sent there.
type origin struct {
	w         *Workspace
	sess      db.Session
	pinned    bool   // sess is a query tab's own connection
	db, shown string // the database of sess, and the one the tabs belong to
}

func (w *Workspace) origin(sess db.Session) origin {
	return origin{w: w, sess: sess, pinned: sess != w.sess, db: sess.CurrentDatabase(), shown: w.shown}
}

// moved says why the statements no longer belong where they would go now, "" when they do.
func (o origin) moved() string {
	switch {
	case !o.pinned && o.sess != o.w.sess || o.w.closed:
		return "the connection was opened again since this was prepared"
	case !o.pinned && o.w.reconnCancel != nil:
		return "the connection is being opened again"
	}
	was, now := o.db, o.sess.CurrentDatabase()
	if !o.pinned { // what the tabs show: a USE that ran meanwhile has moved them, a script may hold the session elsewhere
		if err := o.w.elsewhere(); err != nil {
			return err.Error()
		}
		was, now = o.shown, o.w.shown
	}
	if now != was {
		return fmt.Sprintf("this was prepared on %s, and the connection is on %s now", was, now)
	}
	return ""
}

// planJob is the one planning run of a workspace that is on its way (Workspace.plan) or that made the statements in hand.
type planJob struct {
	origin
	tab    committer // nil for statements that come from no tab
	commit bool
	draft  *draft
	began  time.Time
	use    func([]db.Statement) tea.Cmd
}

// stale says why the statements of p must not be sent any more, "" when they still are what its tab holds.
func (p *planJob) stale() string {
	why := p.changed()
	if why == "" && p.tab != nil {
		why = p.tab.notNow()
	}
	return why
}

// changed is stale without the reasons that pass by themselves: a preview may be read while the table loads.
func (p *planJob) changed() string {
	if why := p.moved(); why != "" || p.tab == nil {
		return why
	}
	open := false
	for _, t := range p.w.tabs {
		open = open || t.ID() == p.tab.ID() // not the tab itself: a builder tab hands on its query tab
	}
	if !open {
		return "its tab was closed"
	}
	d, err := p.tab.draft()
	if err != nil || d == nil || d.sess != p.sess || !sameEdits(d.edits, p.draft.edits) {
		return "the edits changed since the statements were prepared"
	}
	return ""
}

// sameEdits compares two copies of edits. A NaN is not equal to itself, so what differs is compared as text too.
func sameEdits(a, b any) bool {
	return reflect.DeepEqual(a, b) || fmt.Sprintf("%#v", a) == fmt.Sprintf("%#v", b)
}

type plannedMsg struct {
	p     *planJob
	stmts []db.Statement
	err   error
}

// planSlow is how long planning may take before the status line says what is going on.
const planSlow = 300 * time.Millisecond

// startPlan runs p's planning off the UI loop, one at a time: two answers on their way could send the same edits twice.
func (w *Workspace) startPlan(p *planJob) tea.Cmd {
	if w.plan != nil {
		return w.a.say("the last statements are still being prepared; wait for them or cancel (%s)", w.cancelKey())
	}
	if why := p.moved(); why != "" { // it would be made from what another database holds
		if p.tab != nil && !p.commit {
			return w.a.fail(errors.New("no preview: " + why))
		}
		return w.a.fail(errors.New("nothing was sent: " + why))
	}
	p.began, w.plan = time.Now(), p
	id, plan := w.id, p.draft.plan
	cmd := func() tea.Msg {
		var stmts []db.Statement
		err := safely(func() (err error) { stmts, err = plan(); return err })
		return wsMsg{ws: id, tab: -2, msg: plannedMsg{p: p, stmts: stmts, err: err}}
	}
	if w.a.d.NoTimers {
		return cmd
	}
	return tea.Batch(cmd, tea.Tick(planSlow, func(time.Time) tea.Msg {
		return liveMsg{func() tea.Cmd {
			if w.plan != p {
				return nil
			}
			return w.a.say("preparing the statements… (%s cancels)", w.cancelKey())
		}}
	}))
}

func (w *Workspace) cancelKey() string {
	return orDefault(boundKey(w.a.d.Keys, "global", "cancel_queries"), "cancel_queries")
}

// planEdits prepares the statements of t's edits for a commit, or for a preview.
func (w *Workspace) planEdits(t committer, commit bool, none string) tea.Cmd {
	d, err := t.draft()
	if err != nil {
		return w.a.fail(err)
	}
	if d == nil {
		return w.a.say("%s", none)
	}
	p := &planJob{origin: w.origin(d.sess), tab: t, commit: commit, draft: d}
	p.use = func(stmts []db.Statement) tea.Cmd {
		switch {
		case len(stmts) == 0:
			return w.a.say("%s", none)
		case commit:
			return t.send(p, stmts)
		}
		var lines []string
		for _, s := range stmts {
			lines = append(append(lines, sqlLines(s.Shown()+";")...), "")
		}
		w.a.push(&textViewDlg{title: fmt.Sprintf("Preview: %d statement(s)", len(stmts)), lines: lines, actions: []viewAction{{Key: "enter", Label: "Enter: commit", Do: func() tea.Cmd {
			if why := p.stale(); why != "" { // what is sent is what this preview showed, or nothing
				return w.a.fail(errors.New("nothing was sent: " + why))
			}
			return t.send(p, stmts)
		}}}})
		return nil
	}
	return w.startPlan(p)
}

// planThen prepares statements that come from no tab (a drop, a rename, a grant) and hands them to use.
func (w *Workspace) planThen(plan func(sess db.Session) ([]db.Statement, error), use func([]db.Statement) tea.Cmd) tea.Cmd {
	sess := w.sess
	return w.startPlan(&planJob{origin: w.origin(sess), draft: &draft{sess: sess, plan: func() ([]db.Statement, error) { return plan(sess) }}, use: use})
}

// planExec prepares statements that come from no tab and sends them.
func (w *Workspace) planExec(plan func(sess db.Session) ([]db.Statement, error), then func(err error) tea.Cmd) tea.Cmd {
	return w.planThen(plan, func(stmts []db.Statement) tea.Cmd {
		return w.askEmptied(stmts, func() tea.Cmd { return w.execute(stmts, then) })
	})
}

// askEmptied names the tables that a truncate empties besides the one that was asked for, unless safe mode is about to show the
// statements, which name them too. Its password form shows only the first few.
func (w *Workspace) askEmptied(stmts []db.Statement, run func() tea.Cmd) tea.Cmd {
	var also []string
	for _, st := range stmts {
		for _, t := range st.Empties {
			if !slices.Contains(also, t) {
				also = append(also, t)
			}
		}
	}
	if confirm, password := w.level.Gate(false); len(also) == 0 || confirm && !password || w.conn.ReadOnly {
		return run()
	}
	o := w.origin(w.sess)
	w.a.push(&confirmDlg{title: "Also empty " + plural(len(also), "table") + "?", lines: append([]string{"These are emptied too, because they refer to the truncated table or inherit from it:"}, also...), yes: "Truncate all", danger: true, onYes: func() tea.Cmd {
		if why := o.moved(); why != "" {
			return w.a.fail(errors.New("nothing was sent: " + why))
		}
		return run()
	}})
	return nil
}

// planAdmin is planExec for one operation on a database, a schema or an object.
func (w *Workspace) planAdmin(op db.AdminOp, ref db.ObjRef, opts map[string]string, then func(err error) tea.Cmd) tea.Cmd {
	return w.planExec(func(sess db.Session) ([]db.Statement, error) { return sess.PlanAdmin(op, ref, opts) }, then)
}

// sender is executeWith bound to where the workspace is now: for statements that a dialog shows before they are sent.
func (w *Workspace) sender() func([]db.Change, []db.Statement, func(err error) tea.Cmd) tea.Cmd {
	o := w.origin(w.sess)
	return func(changes []db.Change, stmts []db.Statement, then func(err error) tea.Cmd) tea.Cmd {
		return w.executeOn(nil, o.sess, o.moved, changes, stmts, then)
	}
}

func (w *Workspace) planned(m plannedMsg) tea.Cmd {
	p := m.p
	if w.plan != p { // cancelled, or its edits were discarded
		return nil
	}
	w.plan = nil
	if preview := p.tab != nil && !p.commit; preview {
		if why := p.changed(); why != "" {
			return w.a.fail(errors.New("no preview: " + why))
		}
	} else if why := p.stale(); why != "" {
		return w.a.fail(errors.New("nothing was sent: " + why))
	}
	if m.err != nil && p.tab != nil && w.offerReload(p.tab, "Not sent: the row is not as it was loaded", m.err, p.began) {
		return nil
	}
	var moved *tableMoved
	if m.err != nil && !errors.As(m.err, &moved) {
		return w.a.fail(m.err)
	}
	if strings.HasPrefix(w.a.toast, "preparing the statements…") {
		w.a.toast = ""
	}
	if t, ok := p.tab.(*tableTab); ok && moved != nil {
		return w.a.lateDialog(p.began, func() tea.Cmd { return t.askCarry(moved.now) })
	}
	return w.a.lateDialog(p.began, func() tea.Cmd { return p.use(m.stmts) })
}

// lateDialog runs f, the end of something that began at began. A dialog that f opens ignores keys for a moment when there
// were any since: they were meant for the screen below and must not answer it.
func (a *App) lateDialog(began time.Time, f func() tea.Cmd) tea.Cmd {
	top := func() Overlay {
		if len(a.overlays) == 0 {
			return nil
		}
		return a.overlays[len(a.overlays)-1]
	}
	was := top()
	cmd := f()
	if d, ok := top().(interface{ arm(time.Time) }); ok && top() != was && a.term.lastKey.After(began) {
		d.arm(time.Now().Add(stray))
	}
	return cmd
}

func (d *confirmDlg) arm(t time.Time)  { d.armed = t }
func (d *textViewDlg) arm(t time.Time) { d.armed = t }
func (d *pickerDlg) arm(t time.Time)   { d.armed = t }
func (d *formDlg) arm(t time.Time)     { d.armed = t }

// stray is how long a dialog that pops up by itself ignores keys.
const stray = 700 * time.Millisecond

// dropPlan forgets the planning on its way for t (nil: whichever it is) and reports whether a commit was given up with it.
func (w *Workspace) dropPlan(t tabber) (commit bool) {
	p := w.plan
	if p == nil || t != nil && (p.tab == nil || p.tab.ID() != t.ID()) {
		return false
	}
	w.plan = nil
	return p.commit || p.tab == nil
}

// commitWaits: a commit of t (nil: of any tab) is still being prepared.
func (w *Workspace) commitWaits(t tabber) bool {
	return w.plan != nil && w.plan.commit && (t == nil || w.plan.tab.ID() == t.ID())
}

// unsent says what is lost when w goes away now: something was confirmed, and its statements are still being prepared.
func (w *Workspace) unsent() string {
	switch {
	case w.commitWaits(nil):
		return notSentYet
	case w.plan != nil && w.plan.tab == nil:
		return "The change you asked for in " + w.conn.Name + " has not been sent yet: its statements are still being prepared."
	}
	return ""
}

const notSentYet = "The commit you asked for has not been sent yet: its statements are still being prepared."

// notNow is committer.notNow as far as the workspace goes; the database it is on is asked by moved.
func (w *Workspace) notNow() string {
	switch {
	case w.applying:
		return "a change is still being sent"
	case w.switching:
		return "the database is being switched"
	}
	return ""
}
