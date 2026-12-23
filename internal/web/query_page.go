package web

import (
	"net/http"
	"slices"
	"time"

	"manydb/internal/db"
)

// pageReq is POST .../exec/page: more rows of the result of Text, of which the browser has Offset.
type pageReq struct {
	Text          string
	Limit, Offset int
	Pin, Tab      string
	Cursor        string // the result's open cursor, "" = it has none
	ResultID      string // the cached copy an editable result is committed from: it grows by the same rows
}

// execPage fetches the rows after offset ("load more"). In order of preference: from the result's open cursor; as a
// page of one read-only SELECT (db.PageStatement); by running the statement again with a larger limit. That answers
// the rows after offset, for an editable result those it does not have yet, and replace=true with the whole result
// when a cursor or the copy was lost. supported=false comes with the reason.
func (s *Server) execPage(ss *session, r *http.Request) (any, error) {
	var req pageReq
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	if req.Offset < 0 {
		return nil, bad("offset must not be negative")
	}
	req.Limit = ss.clampLimit(req.Limit)
	dialect := ss.o.Sess.Caps().Dialect
	var c *cached
	if req.ResultID != "" { // evicted = nil: the rows still come, and a commit says that the result is gone
		if c, _ = ss.result(req.ResultID); c != nil && (c.stmt != req.Text || len(c.res.Rows) < req.Offset) {
			return nil, bad("this is not the result the server has; run the statement again")
		}
	}
	if c != nil && len(c.res.Rows) > req.Offset { // an earlier answer got lost: its rows are in the copy
		rest := &db.Result{HasRows: true, Columns: c.res.Columns, Rows: c.res.Rows[req.Offset:]}
		return pageAnswer(toJSON(rest, ss.o.Sess.Caps().Dialect, c.cols), c.res.Truncated, ss.openCursor(req.Cursor, len(c.res.Rows)), ""), nil
	}
	ctx, cancel := ss.ctxNoTimeout(r)
	defer cancel()
	notice, allowed := "", false
	if req.Cursor != "" {
		start := time.Now()
		res, known, why, err := ss.nextPage(ctx, req.Cursor, req.Text, req.Offset, req.Limit)
		if err != nil {
			return nil, bad("%v", err)
		}
		if res != nil {
			res.Duration = time.Since(start)
			out, err := ss.addPage(req, c, res, false)
			if err != nil {
				return nil, err
			}
			cursor := ss.openCursor(req.Cursor, req.Offset+len(res.Rows))
			ss.movePos(cursor, req.Offset+len(out.Cells))
			return pageAnswer(out, res.Truncated, cursor, ""), nil
		}
		notice, allowed = db.RerunNotice(why), known
	}
	if ss.o.Sess.Caps().NoSubquery { // CQL and PartiQL reject "SELECT * FROM (<stmt>)"; say so instead of sending it
		return map[string]any{"supported": false, "reason": "load more is not available for this engine"}, nil
	}
	if !db.IsReadOnly(ss.o.Sess.Caps().Lexer(), req.Text) { // running an INSERT ... RETURNING again to get more rows would repeat its effect
		return map[string]any{"supported": false, "reason": "load more only re-runs read-only statements"}, nil
	}
	if err := ss.lostTx(req.Pin); err != nil {
		return nil, err
	}
	sess, release, err := ss.usePin(req.Pin)
	if err != nil {
		return nil, err
	}
	defer release()
	if stmt, ok := db.PageStatement(dialect, req.Text, req.Limit, req.Offset); ok && req.Cursor == "" { // a result that had a cursor gets a new one below
		start := time.Now()
		res, err := sess.Exec(ctx, stmt, 0)
		if err != nil {
			return nil, bad("%v", err)
		}
		ss.recordOn(sess, req.Text, "editor", time.Since(start), "", "") // what the user ran, not the paging wrapper
		more := len(res.Rows) >= req.Limit
		res.Truncated = more
		out, err := ss.addPage(req, c, res, false)
		if err != nil {
			return nil, err
		}
		if len(out.Cells) > 0 || !more { // else the rows moved: every one of the page is there already
			return pageAnswer(out, more, "", ""), nil
		}
		notice = db.RerunNotice("its rows moved")
	}
	if g := ss.gate([]db.Statement{{Text: req.Text}}); !allowed && (g.Confirm || g.Password) {
		return map[string]any{"supported": false, "reason": "this statement needs confirmation, so it cannot be re-run to load more"}, nil
	}
	if c == nil {
		item := ss.execOne(r, sess, db.Stmt{Text: req.Text}, req.Offset+req.Limit, true, execRun{tab: req.Tab, pin: req.Pin})
		if item.Error != "" {
			return nil, bad("%s", item.Error)
		}
		if _, sql := db.DialectFor(dialect); sql && req.Cursor == "" && req.ResultID == "" { // only the new rows, which are not editable
			ss.dropResult(item.ResultID)
			item.ResultID, item.Editable, item.Table = "", false, nil
			item.Cells = item.Cells[min(req.Offset, len(item.Cells)):]
			return map[string]any{"supported": true, "result": item, "more": item.Truncated}, nil
		}
		ss.forgetCursor(req.Cursor)
		return map[string]any{"supported": true, "replace": true, "result": item, "more": item.Truncated, "notice": notice}, nil
	}
	start := time.Now()
	res, cur, err := ss.query(r, sess, req.Text, req.Offset+req.Limit, req.Tab)
	if err != nil {
		return nil, bad("%v", err)
	}
	ss.recordOn(sess, req.Text, "editor", time.Since(start), "", "")
	out, err := ss.addPage(req, c, res, true)
	if err != nil {
		if cur != nil {
			cur.Close()
		}
		return nil, err
	}
	ss.forgetCursor(req.Cursor)
	cursor := ""
	if cur != nil {
		cursor = ss.keepCursor(req.Tab, req.Text, cur, req.Offset+len(out.Cells))
	}
	return pageAnswer(out, res.Truncated, cursor, notice), nil
}

func pageAnswer(out resultJSON, more bool, cursor, notice string) map[string]any {
	return map[string]any{"supported": true, "result": execItem{resultJSON: out, Cursor: cursor}, "more": more, "notice": notice}
}

// addPage puts what a later read brought below the copy of an editable result and returns those rows. Rows the
// browser has keep their numbers, which its pending edits are made of. rerun: res starts at row 1 again.
func (ss *session) addPage(req pageReq, c *cached, res *db.Result, rerun bool) (resultJSON, error) {
	if c == nil {
		return toJSON(res, "", nil), nil
	}
	if !slices.EqualFunc(res.Columns, c.res.Columns, func(a, b db.ResultColumn) bool { return a.Name == b.Name }) {
		return resultJSON{}, bad("the columns of the table changed; run the statement again")
	}
	var key []int
	for _, col := range c.cols {
		if col.RowKey() {
			key = append(key, slices.IndexFunc(c.res.Columns, func(x db.ResultColumn) bool { return x.Name == col.Name }))
		}
	}
	add := *res
	add.Rows = db.NewRows(c.res.Rows, res.Rows, key, rerun)
	add.Docs = db.NewDocs(res, add.Rows)
	if err := ss.grow(req.ResultID, c, add.Rows, res.Truncated); err != nil {
		return resultJSON{}, err
	}
	return toJSON(&add, ss.o.Sess.Caps().Dialect, c.cols), nil
}
