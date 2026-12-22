package ui

import (
	"context"
	"testing"

	_ "manydb/internal/db/mongo"
)

// _id 1 and _id "1" look the same in the grid: an edit of the second must not reach the first.
func TestE2EMongoMixedIDs(t *testing.T) {
	h := newRealHarness(t, "MANYDB_TEST_URL_MONGODB", "mongodb://manydb:manydb@127.0.0.1:57017/manydb?authSource=admin")
	h.press("enter")
	if h.a.ws() == nil {
		t.Fatalf("connect failed:\n%s", h.screen())
	}
	sess := h.a.ws().sess
	const coll = "manydb_e2e_ids"
	t.Cleanup(func() { sess.Exec(context.Background(), "db."+coll+".drop()", 0) })
	if _, err := sess.Exec(context.Background(), "db."+coll+".drop()", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.Exec(context.Background(), "db."+coll+`.insertMany([{_id: 1, v: "num"}, {_id: "1", v: "text"}])`, 0); err != nil {
		t.Fatal(err)
	}
	h.prefix("r")
	h.prefix("alt+h")
	h.press("/")
	h.typeText(coll)
	h.press("enter", "enter")
	h.want("│text")
	goTo(h.a.ws().tab().(*tableTab).grid, "1", "v") // compares with the string, so the row of _id "1"
	h.press("e")
	h.typeText("Z")
	h.press("enter")
	h.prefix("s")
	h.want("committed 1 statement")
	r, err := sess.Exec(context.Background(), "db."+coll+".find()", 0)
	if err != nil || len(r.Rows) != 2 || r.Rows[0][1] != "num" || r.Rows[1][1] != "textZ" {
		t.Fatalf("documents after the commit: %+v, %v\n%s", r, err, h.screen())
	}
}
