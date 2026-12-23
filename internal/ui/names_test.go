package ui

import (
	"strings"
	"testing"

	"manydb/internal/db"
)

// SET and SELECT in one run share a connection that is given back when the run ends. The edit goes to the table the server read, or the
// result cannot be edited when the server does not say which one that was.
func TestEditFollowsTheSearchPathOfItsRun(t *testing.T) {
	for _, from := range []*db.ObjRef{nil, {Schema: "s2", Name: "customers", Kind: db.KindTable}} {
		h := newHarness(t, nil)
		h.connect()
		h.fake.from = from
		h.prefix("e")
		q := h.queryTab()
		q.ed.SetText("set search_path to s2; select * from customers")
		h.prefix("alt+enter")
		rv := q.editableResult()
		if from == nil {
			if rv != nil {
				t.Errorf("editable as %v", rv.ref)
			}
			continue
		}
		if q.pin != nil || rv == nil || *rv.ref != *from {
			t.Fatalf("pin %v, result %+v", q.pin, rv)
		}
		if rv.stmt != `select * from "s2"."customers"` {
			t.Errorf("a refresh would run %s", rv.stmt)
		}
		rv.grid.col = 1
		rv.grid.SetCell("x")
		if st, err := q.Statements(); err != nil || !strings.HasPrefix(st[0].Text, `UPDATE "s2"."customers" SET`) {
			t.Errorf("%v: planned %+v", err, st)
		}
	}
}
