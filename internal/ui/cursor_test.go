package ui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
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

// The second run replaces the first one's rows: that is said when they come in another order, and a run that fails
// leaves the rows on screen.
func TestLoadMoreSaysWhenTheOrderChanged(t *testing.T) {
	h, cf := cursorHarness(t, 9)
	q := h.queryTab()
	q.ed.SetText("select * from customers group by id") // not editable, so the re-run replaces it
	h.run("run_current")
	q.focusResults = true
	q.res[0].closeCursor()
	h.run("load_more")
	if q.res[0].rows != 4 || strings.Contains(h.screen(), "another order") {
		t.Fatalf("%d rows", q.res[0].rows)
	}
	q.res[0].closeCursor()
	slices.Reverse(cf.fakeSession.rows)
	h.run("load_more")
	if q.res[0].rows != 8 || q.res[0].grid.Rows[0].Cur[0] != int64(9) {
		t.Fatalf("%d rows", q.res[0].rows)
	}
	h.want("came in another order")
	q.res[0].closeCursor()
	cf.failSelect = errors.New("timeout exceeded")
	h.run("load_more")
	h.want("timeout exceeded")
	if rv := q.res[0]; rv.isErr || rv.rows != 8 || !rv.trunc || q.running {
		t.Fatalf("%d rows, error %v", rv.rows, rv.isErr)
	}
	cf.failSelect = nil
	if h.run("load_more"); q.res[0].rows != 9 {
		t.Fatalf("%d rows", q.res[0].rows)
	}
}

func TestTablePageWithoutAnOrderSaysSo(t *testing.T) {
	h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.General.RowLimit = 2 })
	h.connect()
	h.openCustomers()
	h.wantNot("no fixed order")
	h.fake.unordered = true
	h.run("reload")
	h.want("no fixed order")
	h.wantNot("a row may be on two of them") // told with the first page that can hold a row again
	h.run("next_page")
	h.want("a row may be on two of them")
}

func TestTablePageSortedByItselfSaysSo(t *testing.T) {
	h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.General.RowLimit = 2 })
	h.fake.pageSort = "DynamoDB cannot sort by name"
	h.connect()
	h.openCustomers()
	h.wantNot("only this page sorted")
	h.press("s")
	h.want("only this page sorted")
	for _, w := range []int{100, 80} { // the warning is not what gives way
		h.size(w, 24)
		h.want("only this page sorted")
	}
	h.size(120, 36)
	h.want("DynamoDB cannot sort by name") // on the first page already: its rows look like the first of the table
	h.fake.pageSort = ""
	h.run("reload")
	h.wantNot("only this page sorted")
}

// editFirst changes the name in the first row and marks the second row for deletion.
func editFirst(h *harness) (rv *resultView) {
	h.t.Helper()
	rv = h.queryTab().curResult()
	if !rv.grid.Editable {
		h.t.Fatal("the result is not editable")
	}
	g := rv.grid
	g.row, g.col = 0, 1
	g.SetCell("X")
	g.row = 1
	g.DeleteRows()
	return rv
}

func (h *harness) wantEdits(rv *resultView, rows int) {
	h.t.Helper()
	if rv != h.queryTab().curResult() || len(rv.grid.Rows) != rows || rv.rows != rows || !rv.grid.Editable || !rv.grid.HasPending() {
		h.t.Fatalf("%d rows, %d in the grid, editable %v", rv.rows, len(rv.grid.Rows), rv.grid.Editable)
	}
	st, err := h.queryTab().Statements()
	if err != nil || len(st) != 2 || !strings.HasPrefix(st[0].Text, "DELETE") || st[0].Args[0] != int64(2) || st[1].Args[0] != "X" || st[1].Args[1] != int64(1) {
		h.t.Fatalf("%v %v", st, err)
	}
}

func TestLoadMoreKeepsPendingEdits(t *testing.T) {
	h, cf := cursorHarness(t, 9)
	rv := editFirst(h)
	h.run("load_more")
	h.wantEdits(rv, 4)
	cf.curs[0].gone = "a change was sent to the server"
	h.run("load_more") // runs again
	h.wantEdits(rv, 8)
	if len(cf.execs) != 2 || rv.cursor == nil || rv.grid.Rows[7].Cur[0] != int64(8) {
		t.Fatalf("%v, last row %v", cf.execs, rv.grid.Rows[7].Cur)
	}
	// undo and redo step through the edits, never through the loaded rows
	g := rv.grid
	g.Undo()
	if len(g.Rows) != 8 || g.Rows[1].State == rowDeleted {
		t.Fatalf("undo: %d rows, row 2 %v", len(g.Rows), g.Rows[1].State)
	}
	g.Undo()
	if len(g.Rows) != 8 || g.HasPending() {
		t.Fatalf("undo: %d rows, pending %v", len(g.Rows), g.HasPending())
	}
	g.Redo()
	g.Redo()
	h.wantEdits(rv, 8)
	g.row, g.col = 6, 1 // a loaded row is editable like the first ones
	g.SetCell("Y")
	if st, err := h.queryTab().Statements(); err != nil || len(st) != 3 || st[2].Args[1] != int64(7) {
		t.Fatalf("%v %v", st, err)
	}
}

// The re-run sees other rows than the first page did: no edited row moves, none shows twice, none is skipped.
func TestLoadMoreMergesTheReRunByKey(t *testing.T) {
	h, cf := cursorHarness(t, 6)
	rv := editFirst(h)
	cf.curs[0].gone = "it was not used for a minute"
	h.fake.rows = append([][]any{{int64(100), "new", nil}, {int64(2), "Bob", nil}, {int64(1), "Ann", nil}}, h.fake.rows[2:]...)
	h.run("load_more")
	h.wantEdits(rv, 4)
	if a, b := rv.grid.Rows[2].Cur[0], rv.grid.Rows[3].Cur[0]; a != int64(100) || b != int64(3) {
		t.Fatalf("new rows %v %v", a, b)
	}
}

func TestLoadMoreFailureKeepsTheResult(t *testing.T) {
	h, cf := cursorHarness(t, 6)
	rv := editFirst(h)
	cf.curs[0].gone = "it was not used for a minute"
	rv.stmt += " where boom" // the re-run fails
	h.run("load_more")
	h.wantEdits(rv, 2)
	h.want("syntax error near boom")
	if h.queryTab().running || !rv.trunc {
		t.Fatal("load more cannot be tried again")
	}
}

func TestLoadMoreSortedResultStaysSorted(t *testing.T) {
	h, _ := cursorHarness(t, 4)
	rv := h.queryTab().curResult()
	rv.grid.SortLocal("id", -1)
	h.run("load_more")
	if a, b := rv.grid.Rows[0].Cur[0], rv.grid.Rows[3].Cur[0]; a != int64(4) || b != int64(1) {
		t.Fatalf("%v … %v", a, b)
	}
	rv.grid.SortLocal("id", 0)
	if a, b := rv.grid.Rows[0].Cur[0], rv.grid.Rows[3].Cur[0]; a != int64(1) || b != int64(4) {
		t.Fatalf("unsorted: %v … %v", a, b)
	}
}

func TestCommitRefreshesTheGrownResult(t *testing.T) {
	h, _ := cursorHarness(t, 9)
	h.run("load_more")
	editFirst(h)
	h.pump(h.queryTab().Commit())
	h.press("enter")
	if rv := h.queryTab().curResult(); rv.rows != 4 || rv.grid.HasPending() || rv.page != 2 || len(h.fake.applied) != 1 {
		t.Fatalf("%d rows, page %d, applied %d", rv.rows, rv.page, len(h.fake.applied))
	}
}

// The answer of a cancelled statement is dropped, but not that its write is saved.
func TestALateAnswerSaysThatItIsSaved(t *testing.T) {
	for _, c := range []struct {
		stmt string
		err  error
		want string
	}{{"UPDATE t SET a = 1", nil, "what it changed is saved"}, {"UPDATE t SET a = 1", db.Unconfirmed(context.Canceled), "may have been saved"}, {"SELECT 1", nil, ""}, {"UPDATE t SET a = 1", context.Canceled, ""}} {
		h := newHarness(t, nil)
		h.connect()
		h.prefix("e")
		q := h.queryTab()
		q.running = true
		batch := q.batch
		q.Cancel()
		q.Handle(queryDoneMsg{batch: batch, stmt: db.Stmt{Text: c.stmt}, res: &db.Result{}, err: c.err})
		if c.want == "" {
			h.wantNot("The cancel came too late")
		} else {
			h.want("The cancel came too late")
		}
	}
}

func TestPlural(t *testing.T) {
	for _, c := range []struct {
		n    int
		word string
		want string
	}{{1, "process", "1 process"}, {2, "process", "2 processes"}, {0, "row", "0 rows"}, {3, "new entry", "3 new entries"}, {2, "query", "2 queries"}, {2, "key", "2 keys"}, {2, "index", "2 indexes"}, {2, "DROP TABLE", "2 DROP TABLEs"}} {
		if got := plural(c.n, c.word); got != c.want {
			t.Errorf("%q, want %q", got, c.want)
		}
	}
}
