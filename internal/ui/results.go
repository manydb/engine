// results.go: The result pane of a query tab: loading more rows, result-only view, saving a result, summaries.

package ui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
)

func (t *queryTab) resultOnly(name string) tea.Cmd {
	rv := t.curResult()
	if rv == nil || !t.focusResults {
		return t.ws.a.say("focus the results first")
	}
	tbl := "result"
	if rv.ref != nil {
		tbl = rv.ref.Name
	} else if _, table, ok := editableTable(rv.stmt, t.ws.caps.Dialect); ok { // a single-table SELECT without its key (T-P3-19)
		tbl = table
	}
	switch name {
	case "chart":
		if rv.raw == nil {
			return t.ws.a.say("nothing to chart: this result has no rows")
		}
		rv.chart, rv.msgView = !rv.chart, false
	case "load_more":
		return t.loadMore(rv)
	case "column_menu":
		return t.resultColumnMenu(rv)
	case "quick_look":
		if rv.grid == nil || rv.grid.empty() {
			return t.ws.a.say("nothing to look at: this result has no rows")
		}
		if v, ok := rv.grid.CursorValue(); ok {
			if _, text := v.(string); text { // as in quickLook of a table
				v = rv.grid.shown(rv.grid.cur(), rv.grid.col)
			}
			t.ws.a.push(t.ws.a.newQuickLookValue(rv.grid.Cols[rv.grid.col].Name, v, nil))
		}
	case "copy_rows", "copy_cells", "copy_rows_as", "copy_cells_as", "copy_column":
		g := rv.grid
		if g == nil {
			return t.ws.a.say("nothing to copy: this result has no rows")
		}
		switch name {
		case "copy_column":
			return t.copyColumn(rv)
		case "copy_cells_as":
			t.ws.a.pushCopyAs("Copy selected cells as", CopyFormats, func(f CopyFormat) tea.Cmd { return t.copyOut(g.CopyCells(f, tbl), "cells") })
			return nil
		case "copy_rows":
			return t.copyOut(g.CopyRows(FmtPlain, tbl), "rows")
		case "copy_cells":
			return t.copyOut(g.CopyCells(FmtPlain, tbl), "cells")
		}
		t.ws.a.pushCopyAs("Copy rows as", CopyFormats, func(f CopyFormat) tea.Cmd { return t.copyOut(g.CopyRows(f, tbl), "rows") })
	}
	return nil
}

// loadMore reads on in the result's open cursor; without one it re-runs the statement with a doubled limit and
// swaps the result in place. An editable result is not swapped but gets the rows it does not have (regrown), so
// pending edits stay.
// shortcut: the re-run reads from row 1; read-only statements only, because running an INSERT or UPDATE again to
// get more rows would repeat its effect.
func (t *queryTab) loadMore(rv *resultView) tea.Cmd {
	cur := max(rv.limit, t.limit, rv.rows)
	switch {
	case !rv.trunc:
		return t.ws.a.say("this result is complete")
	case t.running:
		return t.ws.a.say("a query is already running; cancel it first")
	case rv.cursor != nil:
		return t.nextPage(rv)
	case !db.IsReadOnly(t.lexer(), rv.stmt):
		return t.ws.a.say("load more only re-runs read-only statements")
	case db.SeveralReads(t.lexer(), rv.stmt):
		return t.ws.a.say("load more only re-runs a statement with one result")
	}
	if err := t.ws.elsewhere(); t.pin == nil && err != nil {
		return t.ws.a.fail(err)
	}
	stmt, err := t.again(rv)
	if err != nil {
		return t.ws.a.fail(err)
	}
	t.override, t.replace, t.more, t.grow = cur*2, t.rc, true, rv.grid != nil && rv.grid.Editable
	t.running, t.queue, t.batch, t.started = true, []db.Stmt{{Text: stmt}}, t.batch+1, time.Now()
	return tea.Batch(t.next(), t.timeoutTick())
}

// pageDoneMsg is the next page of rv, read from its open cursor.
type pageDoneMsg struct {
	batch  int
	rv     *resultView
	cursor db.Cursor
	res    *db.Result
	err    error
}

// drop: a page nobody shows leaves the cursor past rows the result does not have, so the next load more re-runs.
func (m pageDoneMsg) drop() { go m.cursor.Close() }

func (t *queryTab) nextPage(rv *resultView) tea.Cmd {
	ctx, cancel := context.WithCancel(context.Background())
	t.running, t.queue, t.cancel, t.batch, t.started = true, nil, cancel, t.batch+1, time.Now()
	app, ws, tab, gen, m, page := t.ws.a, t.ws.id, t.id, t.ws.gen, pageDoneMsg{batch: t.batch, rv: rv, cursor: rv.cursor}, rv.page
	rv.cursor = nil // with the message until the page is in
	return tea.Batch(func() tea.Msg {
		defer app.working()()
		m.res, m.err = m.cursor.Next(ctx, page)
		return wsMsg{ws: ws, tab: tab, gen: gen, msg: m}
	}, t.timeoutTick())
}

// pageDone adds a page to its result; when the cursor was gone the statement runs again, and the user is told.
func (t *queryTab) pageDone(m pageDoneMsg) tea.Cmd {
	at := slices.Index(t.res, m.rv)
	if m.batch != t.batch || at < 0 { // cancelled, or the result was closed
		m.drop()
		if m.batch == t.batch {
			return t.next()
		}
		return nil
	}
	t.running = false
	t.cancel()
	done := t.closeSlowPrompt()
	rv, r := m.rv, m.res
	var gone *db.CursorGone
	switch {
	case errors.As(m.err, &gone):
		t.rc = at
		return tea.Batch(done, t.loadMore(rv), t.ws.a.say("%s", db.RerunNotice(gone.Why)))
	case m.err != nil:
		m.drop()
		return tea.Batch(done, t.ws.a.fail(m.err))
	}
	rv.append(r, false)
	if r.Truncated { // else it closed itself after the last row
		rv.cursor = m.cursor
	}
	if !rv.grid.Editable { // the column lookup of the first page may have been overtaken by this one
		done = tea.Batch(done, t.makeEditable(at))
	}
	return done
}

// regrown takes the re-run of an editable result: rows it already shows keep their place and their edits.
func (t *queryTab) regrown(m queryDoneMsg) tea.Cmd {
	rv, done := t.res[t.replace], t.closeSlowPrompt()
	limit := t.override
	t.cancel()
	t.running, t.queue, t.rc, t.override, t.replace, t.more, t.grow = false, nil, t.replace, 0, -1, false, false
	err := m.err
	if err == nil && !slices.EqualFunc(m.res.Columns, rv.raw.Columns, func(a, b db.ResultColumn) bool { return a.Name == b.Name }) {
		err = errors.New("the columns of the table changed; run the statement again")
	}
	if err != nil {
		m.drop()
		return tea.Batch(done, t.ws.a.fail(err))
	}
	m.res.Duration = m.took
	rv.append(m.res, true)
	rv.limit, rv.cursor = limit, m.cursor
	return done
}

// append puts what is new in the later read r (rerun: the statement from row 1 again) below the result.
func (rv *resultView) append(r *db.Result, rerun bool) {
	var rows [][]any
	rows, rv.grown = rv.grown.NewRows(rv.raw.Rows, r.Rows, rv.key(), rerun)
	docs := db.NewDocs(r, rows)
	rv.grid.Append(rows, docs...)
	rv.raw.Docs = append(rv.raw.Docs, docs...)
	rv.raw.Rows = append(rv.raw.Rows, rows...)
	rv.rows, rv.took, rv.trunc = len(rv.raw.Rows), rv.took+r.Duration, r.Truncated
}

// key is the columns that identify a row of an editable result.
func (rv *resultView) key() (key []int) {
	for i, c := range rv.grid.Cols {
		if c.PK && rv.grid.Editable {
			key = append(key, i)
		}
	}
	return key
}

// closeCursor ends the result's open cursor off the UI loop: the server may take a moment to stop the statement.
func (rv *resultView) closeCursor() {
	if rv.cursor != nil {
		go rv.cursor.Close()
		rv.cursor = nil
	}
}

func (t *queryTab) closeCursors() {
	for _, r := range t.res {
		r.closeCursor()
	}
}

// saveMessage writes the Message view (notices and status lines) to a text file.
func (t *queryTab) saveMessage(rv *resultView) tea.Cmd {
	t.ws.a.push(newForm("Save message as text", []formField{{Key: "path", Label: "File", Kind: fText, Value: "message.txt"}}, func(v map[string]string) tea.Cmd {
		path := strings.TrimSpace(v["path"])
		if path == "" {
			return t.ws.a.fail(fmt.Errorf("file name required"))
		}
		return t.ws.a.ifFree(func() tea.Cmd {
			return t.ws.a.saveFile(path, textOf(rv.msg+"\n"), "saved "+path)
		}, path)
	}))
	return nil
}

// sortOrSave is S: the order of saved queries, or Save As… on the history tab.
func (s *sidebar) sortOrSave() tea.Cmd {
	switch s.tab {
	case 1:
		var items []pickItem
		for _, by := range []string{"name", "created", "modified"} {
			items = append(items, pickItem{Label: by, Value: by})
		}
		s.w.a.push(&pickerDlg{title: "Sort saved queries by", items: items, sel: itemAt(items, s.qsort), onPick: func(it pickItem, _ bool) tea.Cmd {
			s.qsort, s.sel, s.top = it.Value.(string), 0, 0
			return nil
		}})
	case 2:
		return s.saveHistory()
	}
	return nil
}

// summaryOver: a run of more than this many statements keeps a summary instead of a tab per statement.
const summaryOver = 100

type batchSummary struct {
	total, done, fail int
	rows, affected    int64
	firstErr          string
}

// summaryStep counts one finished statement of a summarised run; the last one produces the "Summary" tab.
func (t *queryTab) summaryStep(m queryDoneMsg, left string) tea.Cmd {
	s := t.sum
	s.done++
	switch {
	case m.err != nil:
		s.fail++
		if s.firstErr == "" {
			s.firstErr = strings.TrimSpace(fmt.Sprintf("statement %d: %v\n%s", s.done, m.err, t.paramsHint(m)))
		}
	case m.res != nil:
		s.rows += int64(len(m.res.Rows))
		s.affected += m.res.Affected
	}
	if m.err != nil && t.ws.a.d.Cfg.Editor.ReturnOnError {
		t.queue = nil
	}
	t.status = tookStr(time.Since(t.started))
	if len(t.queue) == 0 { // the last one: now the tab
		lines := []string{fmt.Sprintf("Statements run: %d of %d", s.done, s.total), fmt.Sprintf("Failed: %d", s.fail),
			fmt.Sprintf("Rows returned: %d", s.rows), fmt.Sprintf("Rows affected: %d", s.affected)}
		if s.firstErr != "" {
			lines = append(lines, "First failure: "+s.firstErr)
		}
		if left != "" {
			lines = append(lines, left)
		}
		t.res = append(t.res, &resultView{title: "Summary", msg: strings.Join(lines, "\n"), took: time.Since(t.started)})
		t.rc = len(t.res) - 1
	}
	return t.next()
}
