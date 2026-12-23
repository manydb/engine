package ui

import (
	"testing"
	"time"

	"manydb/internal/db"
)

func TestM5PinnedTabRunsOnItsOwnConnection(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	h.run("pin_connection")
	h.want("[pinned]")
	h.typeText("select 1")
	h.prefix("enter")
	if len(h.fake.pins) != 1 || len(h.fake.pins[0].execs) != 1 || h.fake.pins[0].execs[0] != "select 1" {
		t.Fatalf("pinned execs: %+v", h.fake.pins)
	}
	h.run("pin_connection")
	if !h.fake.pins[0].closed.Load() {
		t.Fatal("unpinning must release the connection")
	}
	h.wantNot("[pinned]")
}

// T-P1-03 / T-P2-05: BEGIN on an unpinned tab keeps one connection until COMMIT, the tab shows [tx], and closing it
// with the transaction open asks first.
func TestFlowBeginPinsUntilCommitAndCloseAsks(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	q := h.queryTab()
	runSQL(h, "begin")
	if len(h.fake.pins) != 1 || q.pin == nil || !q.autoPin || !q.inTx {
		t.Fatalf("begin must pin: pins=%d pin=%v auto=%v tx=%v", len(h.fake.pins), q.pin, q.autoPin, q.inTx)
	}
	h.want("[tx]")
	h.want("until COMMIT or ROLLBACK")
	runSQL(h, "update customers set name = 'x' where id = 1")
	if p := h.fake.pins[0]; len(p.execs) != 2 || p.execs[1] != "update customers set name = 'x' where id = 1" {
		t.Fatalf("the update must run on the pinned connection: %v", p.execs)
	}
	runSQL(h, "commit")
	if q.pin != nil || q.inTx || !h.fake.pins[0].closed.Load() {
		t.Fatalf("commit must release the automatic pin: pin=%v tx=%v", q.pin, q.inTx)
	}
	h.wantNot("[tx]")
	runSQL(h, "begin")
	h.prefix("w")
	h.want("open transaction. Close it and roll back?")
	h.press("y")
	h.waitClosed(&h.fake.pins[1].closed) // which rolls back
	if len(h.a.ws().tabs) != 0 {
		t.Fatalf("tabs=%d", len(h.a.ws().tabs))
	}
}

// #70: SET and what relies on it run on one connection, which is given back after the batch.
func TestFlowBatchWithSetRunsOnOneConnection(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	q := h.queryTab()
	h.typeText("set search_path = x; select 1; select 2")
	h.prefix("alt+enter")
	if len(h.fake.pins) != 1 || len(h.fake.pins[0].execs) != 3 || !h.fake.pins[0].closed.Load() || q.pin != nil {
		t.Fatalf("pins %+v, still pinned %v", h.fake.pins, q.pin != nil)
	}
	h.wantNot("until COMMIT or ROLLBACK")
}

// Edits of a tab's results are saved on its own connection, unless a statement there made the name mean another table.
func TestResultEditsOnAPinKeepToTheTable(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	q := h.queryTab()
	runSQL(h, "select * from customers")
	before := q.curResult()
	runSQL(h, "begin")
	runSQL(h, "select * from customers")
	rv := q.editableResult()
	if rv == nil || q.pin == nil {
		t.Fatal("a result read inside a transaction can be edited")
	}
	rv.grid.col = 1
	rv.grid.SetCell("x")
	if st, err := q.Statements(); err != nil || len(st) != 1 {
		t.Fatalf("%v %v", st, err)
	}
	rv.grid.DiscardPending()
	runSQL(h, "create temp table customers (id int primary key, name text)")
	q.res = append(q.res, before)
	q.rc = len(q.res) - 1
	before.grid.col = 1
	before.grid.SetCell("x")
	if st, err := q.Statements(); err != nil || len(st) != 1 {
		t.Errorf("the edit names its schema, which no temporary table hides: %v %v", st, err)
	}
	before.ref.Schema = "" // an engine without schemas
	if st, err := q.Statements(); err != db.ErrOtherNames {
		t.Errorf("an edit from before: %v %v", st, err)
	}
	before.grid.DiscardPending()
	runSQL(h, "select * from customers")
	if q.editableResult() != nil {
		t.Error("the rows of a temporary table are not those of the table it hides")
	}
	runSQL(h, "rollback")
	runSQL(h, "select * from customers")
	if q.editableResult() == nil {
		t.Error("without the pin it can be edited again")
	}
}

// The connection of a closed tab may take seconds to end, with a statement stuck on a lock: the UI goes on.
func TestClosingAPinnedTabDoesNotWait(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	h.run("pin_connection")
	p := h.fake.pins[0]
	p.stuck = make(chan struct{})
	gone := make(chan bool)
	go func() { h.a.ws().closeTab(0); close(gone) }()
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Error("closing the tab waits for its connection")
	}
	close(p.stuck)
	h.waitClosed(&p.closed)
}
