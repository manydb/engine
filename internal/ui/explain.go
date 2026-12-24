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
	stmt string
	res  *db.Result
	err  error
	took time.Duration

	suggest    []tools.IndexSuggestion
	suggestErr error
}

// explain runs the plan-only EXPLAIN of the selection or current statement and shows it as a tree.
func (t *queryTab) explain() tea.Cmd {
	text := strings.TrimSpace(t.ed.Selection())
	if text == "" {
		s, ok := t.ed.CurrentStatement()
		if !ok {
			return t.ws.a.say("nothing to explain")
		}
		text = strings.TrimSpace(s.Text)
	}
	if st := db.Split(t.ws.caps.Dialect, text); len(st) != 1 { // a second selected statement would run, not be explained
		return t.ws.a.say("explain needs exactly one statement")
	}
	if !db.Explainable(text) {
		return t.ws.a.fail(db.ErrNotExplainable)
	}
	q := db.ExplainStatement(t.ws.caps.ExplainMode(), strings.TrimRight(text, "; \n"))
	if q == "" {
		return t.ws.a.say("explain is not available for %s", t.ws.conn.Driver)
	}
	if err := t.ws.elsewhere(); t.pin == nil && err != nil {
		return t.ws.a.fail(err)
	}
	sess, driver := t.sess(), t.ws.conn.Driver
	return t.ws.async(t.id, func(ctx context.Context, pool db.Session) tea.Msg {
		start := time.Now()
		res, err := sess.Exec(ctx, q, 0)
		m := explainMsg{stmt: q, res: res, err: err, took: time.Since(start)}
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
		t.ws.log(m.stmt, m.took, m.err)
	} else {
		t.ws.record(m.stmt, "editor", m.took, m.err)
	}
	if m.err != nil {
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
