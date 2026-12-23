package web

import (
	"manydb/internal/db"
	"testing"
)

func TestNegativeLimitIsClamped(t *testing.T) {
	e := newEnv(t, "")
	id := e.open()
	ss := e.s.sessions[id]
	if got := ss.clampLimit(-1); got != ss.rowLimit() {
		t.Fatalf("clampLimit(-1) = %d, want %d", got, ss.rowLimit())
	}
	if got := ss.clampLimit(1 << 30); ss.rowLimit() > 0 && got != ss.rowLimit() {
		t.Fatalf("clampLimit(huge) = %d", got)
	}
}

func TestReapSkipsBusyAndJobs(t *testing.T) {
	e := newEnv(t, "")
	id := e.open()
	ss := e.s.sessions[id]
	ss.mu.Lock()
	ss.busy = 1
	ss.mu.Unlock()
	e.s.reapOnce(-1)
	if e.s.sessions[id] == nil {
		t.Fatal("a session with a running handler was reaped")
	}
	ss.mu.Lock()
	ss.busy = 0
	ss.mu.Unlock()
	e.s.reapOnce(-1)
	if e.s.sessions[id] != nil {
		t.Fatal("an idle session should be reaped")
	}
}

func TestCachedResultsAreBoundedInBytes(t *testing.T) {
	e := newEnv(t, "")
	ss := e.s.sessions[e.open()]
	blob := make([]byte, 30<<20)
	page := func(n int) *cached {
		return &cached{res: &db.Result{HasRows: true, Rows: [][]any{{int64(1), blob[:n]}}}}
	}
	small := ss.put(page(1000)) // a page somebody edits
	var ids []string
	for range 20 {
		ids = append(ids, ss.put(page(30<<20)))
	}
	var held int64
	for _, c := range ss.results {
		held += c.size
	}
	if held > maxCachedBytes || len(ss.results) != 9 || len(ss.order) != 9 { // 8 of 30 MB and the small one
		t.Fatalf("%d results of %d bytes are kept", len(ss.results), held)
	}
	if _, err := ss.result(small); err != nil {
		t.Errorf("dropping a small page frees nothing: %v", err)
	}
	if _, err := ss.result(ids[19]); err != nil {
		t.Errorf("the newest page: %v", err)
	}
	_, err := ss.result(ids[0])
	if ae, ok := err.(*apiErr); !ok || ae.Extra["evicted"] != true {
		t.Errorf("a dropped page has to say so: %v", err)
	}
	defer func() {
		ss.resetCaches() // another database: its rows are not the ones the changes were made on
		if _, err := ss.result(small); err == nil || err.(*apiErr).Extra["evicted"] != nil {
			t.Errorf("a page of the database before: %v", err)
		}
	}()

	// Load more counts too, and never drops the result that it grows
	c, _ := ss.result(ids[12])
	if err := ss.grow(ids[12], c, [][]any{{int64(2), make([]byte, maxCachedBytes)}}, false, db.Grown{}); err != nil {
		t.Fatal(err)
	}
	if c, err := ss.result(ids[12]); err != nil || len(c.res.Rows) != 2 || len(ss.results) != 2 {
		t.Errorf("after Load more: %v, %d results", err, len(ss.results))
	}
	huge := ss.put(page(30 << 20))
	if _, err := ss.result(huge); err != nil || len(ss.results) != 2 {
		t.Errorf("after the next page: %v, %d results", err, len(ss.results))
	}
}

func TestCachedResultsAreBoundedInNumber(t *testing.T) {
	e := newEnv(t, "")
	ss := e.s.sessions[e.open()]
	first := ss.put(&cached{res: &db.Result{}})
	for range maxCachedResults {
		ss.put(&cached{res: &db.Result{}})
	}
	if _, err := ss.result(first); err == nil || len(ss.results) != maxCachedResults || len(ss.order) != maxCachedResults {
		t.Errorf("%d results are kept, the first: %v", len(ss.results), err)
	}
}

// Reloading a table drops the old page, which may be just when a change of it is being planned.
func TestPlanKeepsTheTabOfADroppedResult(t *testing.T) {
	e := newEnv(t, "")
	ss := e.s.sessions[e.open()]
	c := &cached{ref: db.ObjRef{Name: "t1"}, tab: "q1", res: &db.Result{}}
	rid := ss.put(c)
	ss.dropResult(rid)
	out, err := ss.storePlanOf(c, []db.Statement{{Text: "UPDATE t1 SET a = 1"}}, rid, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p := ss.plans[out.(map[string]any)["planId"].(string)]; p.tab != "q1" || p.ref.Name != "t1" {
		t.Errorf("the plan is for tab %q, table %q", p.tab, p.ref.Name)
	}
}
