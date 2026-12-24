package ui

import (
	"context"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/commitlog"
	"manydb/internal/db"
	"manydb/internal/store"
	"manydb/internal/tools"
)

// undoCommit previews the statements that reverse the commit h belongs to; Enter sends them like any other commit
// (safe mode, history), so an undo can itself be undone.
func (w *Workspace) undoCommit(h store.HistoryEntry) tea.Cmd {
	if err := w.elsewhere(); err != nil {
		return w.a.fail(err)
	}
	sess, hist, conn := w.sess, w.a.d.Hist, w.conn.Name
	return w.liveCmd(func() func() tea.Cmd {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var changes []db.Change
		var warnings []string
		var stmts []db.Statement
		e, err := hist.CommitOf(conn, h.ID)
		if err == nil {
			changes, warnings, err = commitlog.Undo(ctx, sess, e)
		}
		if err == nil {
			stmts, err = sess.Plan(changes)
		}
		return func() tea.Cmd {
			if err != nil {
				return w.a.fail(err)
			}
			var lines []string
			for _, s := range warnings {
				lines = append(lines, "Warning: "+s)
			}
			if len(lines) > 0 {
				lines = append(lines, "")
			}
			for _, s := range stmts {
				lines = append(lines, sqlLines(s.Shown())...)
			}
			send := w.sender()
			w.a.push(&textViewDlg{title: "Undo commit (" + plural(len(stmts), "statement") + ") on " + w.where(""), lines: lines, actions: []viewAction{
				{Key: "enter", Label: "Enter: undo", Do: func() tea.Cmd {
					return w.confirmBulk("Undo commit", len(stmts), tools.Confirm(changes, len(stmts), true), func() tea.Cmd {
						return send(changes, stmts, func(err error) tea.Cmd {
							if err != nil {
								return nil
							}
							return tea.Batch(w.a.did("commit undone: %s sent", plural(len(stmts), "statement")), w.reloadTab())
						})
					})
				}},
			}})
			return nil
		}
	})
}
