package ui

import (
	"testing"
	"time"

	"manydb/internal/db"
)

// #393: a procedure that answers with several results gives one result tab for each, and counts as one statement.
func TestEveryResultOfAStatement(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	q := h.queryTab()
	set := func(name string) *db.Result {
		return &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: name}}, Rows: [][]any{{"x"}}}
	}
	r := set("first_col")
	r.More = []*db.Result{set("second_col"), set("third_col")}
	q.running, q.started = true, time.Now()
	h.pump(q.Handle(queryDoneMsg{batch: q.batch, stmt: db.Stmt{Text: "CALL p()", Label: "calls"}, res: r}))
	if len(q.res) != 3 || q.rc != 0 || q.res[1].title != "calls (2)" || q.res[2].grid.Cols[0].Name != "third_col" || q.res[1].grid.Editable {
		t.Fatalf("%d results, %d shown", len(q.res), q.rc)
	}
	h.want("first_col")
	h.want("1 statement")
	q.focusResults = true
	h.press("]")
	h.want("second_col")
}
