package web

import (
	"fmt"
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/store"
)

// TestBigSaveIsOneHistoryEntry: thousands of generated rows pushed every typed query out of the history (#621).
func TestBigSaveIsOneHistoryEntry(t *testing.T) {
	e := newEnv(t, "")
	id := e.open()
	ss := e.s.sessions[id]
	e.hist.Append("c1", store.HistoryEntry{SQL: "select typed", Source: "editor"})
	stmts := make([]db.Statement, 3000)
	for i := range stmts {
		stmts[i].Text = fmt.Sprintf("INSERT INTO t VALUES (%d)", i)
	}
	p, err := ss.storePlan(stmts, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	e.ok("POST", "/api/sessions/"+id+"/apply", map[string]any{"planId": p.(map[string]any)["planId"], "confirmed": true})
	h, err := e.hist.List("c1", "", 0)
	if err != nil || len(h) != 2 || h[0].Source != "gui" || !strings.HasPrefix(h[0].SQL, "-- 3000 statements saved together") || h[1].SQL != "select typed" {
		t.Errorf("%v, %d entries", err, len(h))
	}
}
