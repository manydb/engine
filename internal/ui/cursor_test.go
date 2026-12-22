package ui

import (
	"strings"
	"testing"
)

func TestLoadMoreReadsOnInTheOpenCursor(t *testing.T) {
	h, cf := cursorHarness(t, 5)
	rv := h.queryTab().res[0]
	if rv.rows != 2 || !rv.trunc || rv.cursor == nil {
		t.Fatalf("%d rows, cut %v", rv.rows, rv.trunc)
	}
	h.run("load_more")
	h.run("load_more")
	if len(cf.execs) != 1 || len(cf.curs[0].pages) != 2 || cf.curs[0].pages[0] != 2 {
		t.Fatalf("the statement must run once: %v, pages %v", cf.execs, cf.curs[0].pages)
	}
	if rv != h.queryTab().res[0] || rv.rows != 5 || len(rv.grid.Rows) != 5 || len(rv.raw.Rows) != 5 || rv.trunc || rv.cursor != nil {
		t.Fatalf("%d rows, %d in the grid, cut %v", rv.rows, len(rv.grid.Rows), rv.trunc)
	}
	for i, r := range rv.grid.Rows {
		if r.Cur[0] != int64(i+1) {
			t.Fatalf("row %d holds id %v", i, r.Cur[0])
		}
	}
	h.run("load_more")
	h.want("this result is complete")
}

func TestLoadMoreRunsAgainWhenTheCursorIsGone(t *testing.T) {
	h, cf := cursorHarness(t, 9)
	cf.curs[0].gone = "it was idle for a minute"
	h.run("load_more")
	rv := h.queryTab().res[0]
	if len(cf.execs) != 2 || rv.rows != 4 || rv.cursor == nil || rv.page != 2 {
		t.Fatalf("%v: %d rows, page %d", cf.execs, rv.rows, rv.page)
	}
	h.want("The statement ran again (it was idle for a minute)")
	h.run("load_more") // the re-run opened a new cursor
	if len(cf.execs) != 2 || h.queryTab().res[0].rows != 6 {
		t.Fatalf("%v: %d rows", cf.execs, h.queryTab().res[0].rows)
	}
}

func TestCursorsCloseWithTheRunAndTheTab(t *testing.T) {
	h, cf := cursorHarness(t, 5)
	h.queryTab().res[0].pinned = true // a pinned result stays on screen, its cursor does not stay on the server
	h.run("run_current")
	h.wantClosed(cf.curs[0])
	if cf.curs[1].closed.Load() {
		t.Fatal("the new result's cursor is closed")
	}
	h.queryTab().Close()
	h.wantClosed(cf.curs[1])
}

// A page that arrives after a cancel is not shown, so the cursor stands past rows the result does not have.
func TestCancelledPageEndsTheCursor(t *testing.T) {
	h, cf := cursorHarness(t, 5)
	q := h.queryTab()
	cmd := q.loadMore(q.res[0])
	h.pump(q.Cancel())
	h.pump(cmd)
	h.wantClosed(cf.curs[0])
	if q.res[0].rows != 2 || q.running {
		t.Fatalf("%d rows, running %v", q.res[0].rows, q.running)
	}
	h.run("load_more")
	if rv := q.res[0]; rv.rows != 4 || len(cf.execs) != 2 || rv.grid.Rows[2].Cur[0] != int64(3) {
		t.Fatalf("%d rows, %v", rv.rows, cf.execs)
	}
}

func TestLoadMoreWithoutCursorsRunsAgain(t *testing.T) {
	h, cf := cursorHarness(t, 5)
	q := h.queryTab()
	q.res[0].cursor = nil // what an engine without cursors gives
	h.run("load_more")
	if len(cf.execs) != 2 || q.res[0].rows != 4 || strings.Contains(h.screen(), "ran again") {
		t.Fatalf("%v: %d rows", cf.execs, q.res[0].rows)
	}
}
