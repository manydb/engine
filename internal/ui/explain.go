// explain.go: EXPLAIN: running it and showing the plan.

package ui

import (
	"context"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
	"manydb/internal/tools"
)

type explainMsg struct {
	of   db.Stmt // the statement, its parameters as typed
	sql  string  // the EXPLAIN that was sent, with the parameters as typed: history and the console never see their values
	ask  bool    // when it failed and has parameters, ask for their values
	res  *db.Result
	err  error
	took time.Duration

	suggest    []tools.IndexSuggestion
	suggestErr error
}

// explain runs the plan-only EXPLAIN of the selection or current statement and shows it as a tree.
func (t *queryTab) explain() tea.Cmd {
	if no, ok := t.ws.refused("explain"); ok {
		return no
	}
	st := t.currentStmts()
	if len(st) == 0 {
		return t.ws.a.say("nothing to explain")
	}
	if len(st) != 1 { // a second selected statement would run, not be explained
		return t.ws.a.say("explain needs exactly one statement")
	}
	st[0].Text = strings.TrimRight(strings.TrimSpace(st[0].Text), "; \n")
	if !db.Explainable(st[0].Text) {
		return t.ws.a.fail(db.ErrNotExplainable)
	}
	if t.ws.a.d.Cfg.Editor.QueryParams && len(t.paramNamesAs(st, t.lastRun(st[0]).format)) > 0 {
		return t.askExplain(st, nil)
	}
	return t.explainAs(st[0], st[0].Text, true)
}

// lastRun is how st was last run, else the format of the settings.
func (t *queryTab) lastRun(st db.Stmt) varRun {
	if r, ok := t.ws.varRuns[db.StmtKey(st.Text)]; ok {
		return r
	}
	return varRun{format: t.paramFormat()}
}

// askExplain asks for the values of the parameters of st, one statement, as a run does, and explains it with them.
func (t *queryTab) askExplain(st []db.Stmt, cancel func() tea.Cmd) tea.Cmd {
	last := t.lastRun(st[0])
	return t.askVarsTo("explain", st, last.format, last.vals, cancel, func(vals map[string]string, format string) tea.Cmd {
		return t.withTypes(st, vals, format, func(types db.ParamTypes) tea.Cmd {
			bound, err := db.BindRun(st, db.ParamFormat(format), vals, t.lexer(), types)
			if err != nil {
				return t.ws.a.fail(err)
			}
			return t.explainAs(st[0], bound[0].Text, false)
		})
	})
}

// explainAs explains text, which is the statement of with values in it.
func (t *queryTab) explainAs(of db.Stmt, text string, ask bool) tea.Cmd {
	q, typed := db.ExplainStatement(t.ws.caps.ExplainMode(), text), db.ExplainStatement(t.ws.caps.ExplainMode(), of.Text)
	if err := t.ws.elsewhere(); t.pin == nil && err != nil {
		return t.ws.a.fail(err)
	}
	sess, driver := t.sess(), t.ws.conn.Driver
	return t.ws.async(t.id, func(ctx context.Context, pool db.Session) tea.Msg {
		start := time.Now()
		res, err := sess.Exec(ctx, q, 0)
		m := explainMsg{of: of, sql: typed, ask: ask, res: res, err: err, took: time.Since(start)}
		if err == nil { // on the pool, not on a pinned connection: a statement that fails there would break an open transaction
			ctx, cancel := context.WithTimeout(ctx, tools.SuggestTimeout)
			defer cancel()
			m.suggest, m.suggestErr = tools.SuggestIndexes(ctx, pool, driver, text, res)
		}
		return m
	})
}

func (t *queryTab) showExplain(m explainMsg) tea.Cmd {
	if t.sensitive() {
		t.ws.log(m.sql, m.took, m.err)
	} else {
		t.ws.record(m.sql, "editor", m.took, m.err)
	}
	if m.err != nil {
		// with [editor] query_params off a :name may be the engine's own, so the server is asked first
		if st := []db.Stmt{m.of}; m.ask && !t.closed && len(t.paramNamesAs(st, t.lastRun(m.of).format)) > 0 {
			return t.askExplain(st, func() tea.Cmd { return t.ws.a.fail(m.err) })
		}
		return t.ws.a.fail(m.err)
	}
	nodes, err := db.ExplainTree(t.ws.caps.ExplainMode(), m.res)
	if err != nil {
		return t.ws.a.fail(err)
	}
	var lines []string
	for _, n := range nodes {
		l := strings.Repeat("   ", n.Depth) + "└ " + n.Label
		if n.Cost != "" {
			l += "   cost " + n.Cost
		}
		if n.Rows != "" {
			l += "   rows " + n.Rows
		}
		lines = append(lines, l)
	}
	dlg := &textViewDlg{title: "Explain"}
	if tools.SuggestsIndexes(t.ws.conn.Driver) {
		lines = append(lines, "", "Index suggestions")
		switch {
		case m.suggestErr != nil:
			lines = append(lines, "could not be checked: "+m.suggestErr.Error())
		case len(m.suggest) == 0:
			lines = append(lines, "none: "+tools.NoSuggestion)
		}
		for _, s := range m.suggest {
			lines = append(lines, "", s.Reason, "  "+s.SQL)
		}
		if len(m.suggest) > 0 {
			sql := tools.SuggestionScript(m.suggest)
			lines = append(lines, "", tools.IndexNote(t.ws.conn.Driver))
			dlg.actions = []viewAction{ // never run from here: it opens as text, or is copied
				{Key: "c", Label: "c: copy CREATE INDEX", Do: func() tea.Cmd { return t.ws.a.copyText(sql, "CREATE INDEX") }},
				{Key: "o", Label: "o: open in an editor tab", Do: func() tea.Cmd { return t.ws.newQueryTab(sql) }},
			}
		}
	}
	dlg.lines = lines
	t.ws.a.push(dlg)
	return nil
}
