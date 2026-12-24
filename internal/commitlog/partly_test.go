package commitlog

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/store"
)

// A commit that broke off half way: the history has the statements that are saved, marked, and undo takes back exactly those.
func TestHistoryOfAPartlySavedCommit(t *testing.T) {
	sess := open(t, nil, "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)", "INSERT INTO t VALUES (1,'a'),(2,'b'),(3,'c')")
	changes := []db.Change{change(db.Delete, "t", key("id", int64(1)), nil), change(db.Update, "t", key("id", int64(2)), key("v", "B")), change(db.Insert, "t", nil, key("id", int64(4), "v", "d"))}
	stmts, err := sess.Plan(changes)
	if err != nil {
		t.Fatal(err)
	}
	rows := Before(bg, sess, changes, false)
	for _, st := range []db.Statement{stmts[0], stmts[2]} { // an engine without transactions that goes on after an error
		if err := sess.Apply(bg, []db.Statement{st}); err != nil {
			t.Fatal(err)
		}
	}
	broke := db.PartlyApplied(errors.New("refused"), []int{0, 2})
	h := History(bg, sess, stmts, 0, rows, broke)
	if len(h) != 2 || !h[0].Partial || !h[1].Partial || h[0].Unknown || h[0].SQL != stmts[0].Shown() || h[1].SQL != stmts[2].Shown() || h[0].Commit == "" || h[0].Commit != h[1].Commit {
		t.Fatalf("%+v", h)
	}
	undo, _, err := Undo(bg, sess, h[0])
	if err != nil || len(undo) != 2 || undo[0].Kind != db.Delete || undo[1].Kind != db.Insert || !slices.Contains(undo[1].Set, db.KeyVal{Col: "v", Val: "a"}) {
		t.Errorf("undo: %+v, %v", undo, err)
	}

	h = History(bg, sess, stmts, 0, rows, db.Unconfirmed(db.StoppedAt(1, errors.New("lost")))) // the first is saved, of the others nobody knows
	if len(h) != 3 || !h[0].Partial || h[0].Unknown || !h[1].Unknown || h[1].Partial || !h[2].Unknown || h[0].Commit == h[1].Commit || !strings.Contains(h[1].Original, `"op":"update"`) {
		t.Errorf("%+v", h)
	}
	if h = History(bg, sess, stmts, 0, rows, errors.New("rolled back")); len(h) != 0 {
		t.Errorf("nothing was saved: %+v", h)
	}
	if h = History(bg, sess, stmts, 0, nil, db.StoppedAt(1, broke)); len(h) != 1 || h[0].Original != "" || h[0].Commit != "" {
		t.Errorf("without log_original_values: %+v", h)
	}
	half := []db.Statement{{Text: "x", Change: 1}, {Text: "y", Change: 1}}
	if h = History(bg, sess, half, 0, Before(bg, sess, changes[:1], false), db.StoppedAt(1, broke)); len(h) != 1 || h[0].Original != "" {
		t.Errorf("half of a change is no row to take back: %+v", h)
	}
	if h = History(bg, sess, stmts, 0, nil, nil); len(h) != 3 || h[0] != (store.HistoryEntry{Database: sess.CurrentDatabase(), SQL: stmts[0].Shown(), Source: "gui"}) {
		t.Errorf("%+v", h)
	}
}
