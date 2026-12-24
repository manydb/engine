package web

import (
	"fmt"
	"manydb/internal/db"
	"net/http"
	"strings"
)

const summarizeOver = 100

// runSummary runs every statement and returns one item (how many ran, how many failed and the rows they touched) and
// the number that ran. Nothing is cached as editable: a summary shows no grid to edit.
func (ss *session) runSummary(r *http.Request, sess db.Session, stmts []db.Stmt, limit int, run execRun) (execItem, int) {
	run = execRun{pin: run.pin, late: run.late, secret: run.secret} // without the tab: no cursor stays open
	var failed, ran int
	var rows, got, ms int64
	var firstErrs []string
	for _, st := range stmts {
		it := ss.execOne(r, sess, st, limit, false, run)
		stop := it.after(ss, run, ran, len(stmts))
		ran, run.before = ran+1, st.Text
		ms += it.DurationMs
		rows += it.Affected
		if it.HasRows {
			got += int64(len(it.Cells))
		}
		if it.Error != "" {
			failed++
			if len(firstErrs) < 5 {
				firstErrs = append(firstErrs, fmt.Sprintf("statement %d: %s", ran, it.Error))
			}
		}
		if stop {
			break
		}
		if r.Context().Err() != nil {
			break
		}
	}
	msg := fmt.Sprintf("%d statements run, %d failed, %d rows affected, %d rows returned", ran, failed, rows, got)
	if len(stmts) > ran {
		msg += fmt.Sprintf(" (%d not run)", len(stmts)-ran)
	}
	if len(firstErrs) > 0 {
		msg += "\n" + strings.Join(firstErrs, "\n")
	}
	it := execItem{Stmt: fmt.Sprintf("%d statements", len(stmts)), Label: "Summary"}
	it.Message, it.Affected, it.DurationMs = msg, rows, ms
	return it, ran
}
