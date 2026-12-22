package web

import (
	"manydb/internal/db"
	"net/http"
	"time"
)

// execPage fetches rows offset..offset+limit of a query result ("load more"). In order of preference: from the
// result's open cursor; as a page of one read-only SELECT (db.PageStatement); by running the statement again with a
// larger limit: that answers the new rows, or when a
// cursor was lost replace=true and the whole result. supported=false comes with the reason.
func (s *Server) execPage(ss *session, r *http.Request) (any, error) {
	var req struct {
		Text          string
		Limit, Offset int
		Pin, Tab      string
		Cursor        string // the result's open cursor, "" = it has none
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	if req.Offset < 0 {
		return nil, bad("offset must not be negative")
	}
	req.Limit = ss.clampLimit(req.Limit)
	dialect := ss.o.Sess.Caps().Dialect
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
			out := execItem{Stmt: req.Text, resultJSON: toJSON(res, nil)}
			if res.Truncated {
				out.Cursor = req.Cursor
			}
			return map[string]any{"supported": true, "result": out, "more": res.Truncated}, nil
		}
		notice, allowed = db.RerunNotice(why), known
	}
	if ss.o.Sess.Caps().NoSubquery { // CQL and PartiQL reject "SELECT * FROM (<stmt>)"; say so instead of sending it
		return map[string]any{"supported": false, "reason": "load more is not available for this engine"}, nil
	}
	if !db.IsReadOnly(dialect, req.Text) { // running an INSERT ... RETURNING again to get more rows would repeat its effect
		return map[string]any{"supported": false, "reason": "load more only re-runs read-only statements"}, nil
	}
	sess, err := ss.pinned(req.Pin)
	if err != nil {
		return nil, err
	}
	stmt, ok := db.PageStatement(dialect, req.Text, req.Limit, req.Offset)
	if !ok || req.Cursor != "" { // run it again from the start; a statement that had a cursor gets a new one this way
		if g := ss.gate([]db.Statement{{Text: req.Text}}); !allowed && (g.Confirm || g.Password) {
			return map[string]any{"supported": false, "reason": "this statement needs confirmation, so it cannot be re-run to load more"}, nil
		}
		item := ss.execOne(r, sess, db.Stmt{Text: req.Text}, req.Offset+req.Limit, true, req.Tab)
		if item.Error != "" {
			return nil, bad("%s", item.Error)
		}
		if _, sql := db.DialectFor(dialect); sql && req.Cursor == "" { // only the new rows, which are not editable
			ss.dropResult(item.ResultID)
			item.ResultID, item.Editable, item.Table = "", false, nil
			item.Cells = item.Cells[min(req.Offset, len(item.Cells)):]
			return map[string]any{"supported": true, "result": item, "more": item.Truncated}, nil
		}
		return map[string]any{"supported": true, "replace": true, "result": item, "more": item.Truncated, "notice": notice}, nil
	}
	start := time.Now()
	res, err := sess.Exec(ctx, stmt, 0)
	if err != nil {
		return nil, bad("%v", err)
	}
	ss.record(req.Text, "editor", time.Since(start), "") // what the user ran, not the paging wrapper
	out := toJSON(res, nil)
	// pages are never editable: editableResult would cache a result nobody uses and evict live ones
	return map[string]any{"supported": true, "result": out, "more": len(res.Rows) >= req.Limit}, nil
}
