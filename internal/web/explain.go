package web

import (
	"context"
	"net/http"

	"manydb/internal/db"
	"manydb/internal/tools"
)

// explain plans (never runs) one statement: ExplainStatement is plan-only, so no safe-mode gate is
// needed, but the text must be a single statement and the engine must have an EXPLAIN.
func (s *Server) explain(ss *session, r *http.Request) (any, error) {
	var req struct {
		Text    string
		Current bool // explain the statement at Offset (a byte offset, like /exec) instead of requiring one statement
		Offset  int

		Vars        map[string]string // query parameter values, as for /exec
		VarTypes    map[string]db.ValueType
		ParamFormat string
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	caps := ss.o.Sess.Caps()
	st := db.Split(caps.Lexer(), req.Text)
	if req.Current {
		cur, ok := db.StatementAt(st, req.Offset)
		if !ok {
			return nil, bad("no statement at the cursor")
		}
		st = []db.Stmt{cur}
	}
	if len(st) != 1 {
		return nil, bad("explain needs exactly one statement")
	}
	if !db.Explainable(st[0].Text) {
		return nil, bad("%v", db.ErrNotExplainable)
	}
	typed := st
	if req.Vars != nil || s.o.Cfg.Editor.QueryParams { // a format alone does not ask: it is the one of the last run
		var err error
		if st, err = s.bindParams(r.Context(), caps, ss.o.Sess, typed, req.Vars, req.VarTypes, req.ParamFormat); err != nil {
			return nil, err
		}
	}
	mode := caps.ExplainMode()
	stmt := db.ExplainStatement(mode, st[0].Text)
	if stmt == "" {
		return nil, bad("EXPLAIN is not supported by %s", ss.conn.Driver)
	}
	ctx, cancel := ss.ctx(r)
	defer cancel()
	res, err := ss.o.Sess.Exec(ctx, stmt, 0)
	if err != nil {
		if req.Vars == nil && ctx.Err() == nil { // query_params is off: a :name may be the engine's own, so the server was asked first
			if pf := s.paramFormat(req.ParamFormat); len(db.RunParams(typed, pf, caps.Lexer())) > 0 {
				out := paramsJSON(typed, pf, caps.Lexer())
				out["refused"] = true // the message is the server's
				return nil, &apiErr{Code: http.StatusUnprocessableEntity, Msg: err.Error(), Extra: out}
			}
		}
		return nil, bad("%v", err)
	}
	nodes, err := db.ExplainTree(mode, res)
	if err != nil {
		return nil, bad("%v", err)
	}
	type nodeJSON struct {
		Depth int    `json:"depth"`
		Label string `json:"label"`
		Cost  string `json:"cost,omitempty"`
		Rows  string `json:"rows,omitempty"`
	}
	out := make([]nodeJSON, len(nodes))
	for i, n := range nodes {
		out[i] = nodeJSON{n.Depth, n.Label, n.Cost, n.Rows}
	}
	resp := map[string]any{"statement": stmt, "nodes": out}
	if tools.SuggestsIndexes(ss.conn.Driver) {
		sctx, stop := context.WithTimeout(ctx, tools.SuggestTimeout)
		defer stop()
		l, err := tools.SuggestIndexes(sctx, ss.o.Sess, ss.conn.Driver, st[0].Text, res)
		if err != nil { // the plan is still worth showing
			resp["suggestError"] = err.Error()
		}
		resp["suggestions"], resp["indexNote"], resp["noSuggestion"] = append([]tools.IndexSuggestion{}, l...), tools.IndexNote(ss.conn.Driver), tools.NoSuggestion
	}
	return resp, nil
}
