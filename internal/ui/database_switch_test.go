package ui

import "testing"

// SELECT 3 (Redis) or use db (MongoDB) in the editor moves the whole session: an edit staged before it was sent to the
// key or collection of the same name in the other database.
func TestCommitAfterTheDatabaseChanged(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.curDB = "one"
	h.connect()
	h.openCustomers()
	h.a.ws().tab().(*tableTab).grid.SetCell("x")
	h.fake.curDB = "two"
	h.prefix("s")
	h.want("these rows are from one")
	if len(h.fake.applied) != 0 {
		t.Fatalf("sent to the other database: %v", h.fake.applied)
	}
	h.fake.curDB = "one"
	h.press("esc")
	h.prefix("s")
	h.want("committed 1 statement")
}
