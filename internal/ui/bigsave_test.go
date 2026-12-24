package ui

import (
	"fmt"
	"strings"
	"testing"

	"manydb/internal/commitlog"
	"manydb/internal/db"
	"manydb/internal/store"
)

func TestBigSaveIsOneHistoryEntry(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	w := h.a.ws()
	w.record("select typed", "editor", 0, nil)
	stmts := make([]db.Statement, 3000)
	for i := range stmts {
		stmts[i].Text = fmt.Sprintf("INSERT INTO t VALUES (%d)", i)
	}
	h.pump(w.handle(wsMsg{ws: w.id, tab: -2, gen: w.gen, msg: applyDoneMsg{stmts: stmts, history: commitlog.Entries("postgres", stmts, 0, store.HistoryEntry{Original: "{}"})}}))
	hist, err := h.a.d.Hist.List("shop", "", 0)
	if err != nil || len(hist) != 2 || hist[0].Original != "{}" || !strings.HasPrefix(hist[0].SQL, "-- 3000 statements saved together") {
		t.Errorf("%v, %d entries", err, len(hist))
	}
	h.pump(w.handle(wsMsg{ws: w.id, tab: -2, gen: w.gen, msg: applyDoneMsg{stmts: stmts, err: fmt.Errorf("refused"), atomic: true}}))
	if hist, _ := h.a.d.Hist.List("shop", "", 0); len(hist) != 2 {
		t.Errorf("a failed save is in the history: %d entries", len(hist))
	}
}
