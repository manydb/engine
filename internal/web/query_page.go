package web

import (
	"manydb/internal/db"
	"net/http"
	"time"
)

// execPage fetches rows offset..offset+limit of one read-only SELECT (db.PageStatement) so "load more"
// does not re-run the statement with a doubled limit. A read-only statement that cannot be wrapped (a top-level
// ORDER BY or LIMIT) runs again from the start and only its new rows are returned: the /exec fallback cuts every limit
// to row_limit, so it could never get past the first page. supported=false: the caller falls back to /exec.
func (s *Server) execPage(ss *session, r *http.Request) (any, error) {
	var req struct {
		Text          string
		Limit, Offset int
		Pin           string
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	req.Limit = ss.clampLimit(req.Limit)
	if ss.o.Sess.Caps().NoSubquery { // CQL and PartiQL reject "SELECT * FROM (<stmt>)"; say so instead of sending it
		return map[string]any{"supported": false, "reason": "load more is not available for this engine"}, nil
	}
	dialect := ss.o.Sess.Caps().Dialect
	stmt, wrapped := db.PageStatement(dialect, req.Text, req.Limit, req.Offset)
	limit := 0
	if !wrapped {
		_, sql := db.DialectFor(dialect)
		g := ss.gate([]db.Statement{{Text: req.Text}})
		if !sql || req.Offset < 0 || !db.IsReadOnly(dialect, req.Text) || g.Confirm || g.Password { // /exec asks for the confirmation
			return map[string]any{"supported": false}, nil
		}
		stmt, limit = req.Text, req.Offset+req.Limit
	}
	sess, err := ss.pinned(req.Pin)
	if err != nil {
		return nil, err
	}
	ctx, cancel := ss.ctxNoTimeout(r)
	defer cancel()
	start := time.Now()
	res, err := sess.Exec(ctx, stmt, limit)
	if err != nil {
		return nil, bad("%v", err)
	}
	more := len(res.Rows) >= req.Limit
	if !wrapped {
		more = res.Truncated
		res.Rows = res.Rows[min(req.Offset, len(res.Rows)):]
	}
	ss.record(req.Text, "editor", time.Since(start), "") // what the user ran, not the paging wrapper
	out := toJSON(res, nil)
	// pages are never editable: editableResult would cache a result nobody uses and evict live ones
	return map[string]any{"supported": true, "result": out, "more": more}, nil
}
