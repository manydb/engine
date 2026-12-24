package web

import (
	"cmp"
	"context"
	"manydb/internal/db"
	"manydb/internal/keymap"
	"manydb/internal/sqlfmt"
	"net/http"
)

func (s *Server) format(r *http.Request) (any, error) {
	var req struct{ Text, Mode, Dialect, IndentType, Session string } // Session: read strings as that session does
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	if req.Dialect == "mongo" || req.Dialect == "redis" { // as the terminal
		return nil, bad("beautify works on SQL editors only")
	}
	s.mu.Lock()
	ss := s.sessions[req.Session]
	s.mu.Unlock()
	if ss != nil {
		if caps := ss.o.Sess.Caps(); caps.Dialect == req.Dialect {
			req.Dialect = caps.Lexer()
		}
	}
	switch req.Mode {
	case "beautify":
		e := s.o.Cfg.Editor
		if req.IndentType == "" {
			req.IndentType = e.IndentType
		}
		return map[string]string{"text": sqlfmt.Beautify(req.Text, sqlfmt.Options{Indent: e.Indent, Width: e.IndentWidth, Uppercase: e.UppercaseKeywords, Dialect: req.Dialect, IndentType: req.IndentType})}, nil
	case "uglify":
		return map[string]string{"text": sqlfmt.Uglify(req.Text, req.Dialect)}, nil
	}
	return nil, bad("mode must be beautify or uglify")
}

// paramsJSON is what a page needs to ask for the parameters of statements that run together: every name, and which
// statement it belongs to when that matters (positional ones of several statements).
// statements has the text of each statement with parameters, and of a single one without: the page remembers by it what each was run with.
func paramsJSON(stmts []db.Stmt, f db.ParamFormat, dialect string) map[string]any {
	type group struct {
		Statement string   `json:"statement"`
		Params    []string `json:"params"`
	}
	groups, all := db.RunParams(stmts, f, dialect), []group{}
	for _, s := range db.StmtParams(stmts, f, dialect) {
		if len(s.Names) > 0 || len(stmts) == 1 {
			all = append(all, group{s.Statement, append([]string{}, s.Names...)})
		}
	}
	out := map[string]any{"params": db.ParamNames(groups), "statements": all, "types": db.AsksValueType(dialect)}
	if len(groups) > 0 && groups[0].Statement != "" {
		by := make([]group, len(groups))
		for i, g := range groups {
			by[i] = group{g.Statement, g.Names}
		}
		out["byStatement"] = by
	}
	return out
}

// paramFormat is the format a request names, else that of the settings.
func (s *Server) paramFormat(asked string) db.ParamFormat {
	return db.ParamFormat(cmp.Or(asked, s.o.Cfg.Editor.ParamFormat))
}

// bindParams puts vars into the parameters of stmts, which run together. A 422 lists the parameters when one has no value.
// types are the types that were picked in the dialog. Without values and a format nothing is looked for when [editor] query_params is off.
func (s *Server) bindParams(ctx context.Context, caps db.Capabilities, sess db.Session, stmts []db.Stmt, vars map[string]string, types map[string]db.ValueType, format string) ([]db.Stmt, error) {
	if vars == nil && !s.o.Cfg.Editor.QueryParams && format == "" {
		return stmts, nil
	}
	pf := s.paramFormat(format)
	names := db.ParamNames(db.RunParams(stmts, pf, caps.Lexer()))
	for _, n := range names {
		if _, ok := vars[n]; !ok { // a nil map (no "vars") and {} both land here
			return nil, &apiErr{Code: http.StatusUnprocessableEntity, Msg: "the statements have query parameters", Extra: paramsJSON(stmts, pf, caps.Lexer())}
		}
	}
	if pf == "question" && len(vars) > len(names) { // every name has a value, so one is left over
		return nil, bad("%d values were given for %d positional parameters, so nothing ran", len(vars), len(names))
	}
	out, err := db.BindRun(stmts, pf, vars, caps.BindLexer(stmts), db.ParamTypesFor(ctx, sess, stmts, pf, types))
	if err != nil {
		return nil, bad("%v", err)
	}
	return out, nil
}

// paramsHint is what the error msg of a refused statement says about running it with values, in the words of the terminal.
func (s *Server) paramsHint(dialect, stmt, msg string) string {
	c := s.cfg()
	return db.ParamsHint(dialect, stmt, msg, db.ParamFormat(c.Editor.ParamFormat), c.Editor.QueryParams, func() string {
		km, _, err := c.KeymapChecked(pluginBindings())
		if err != nil {
			return ""
		}
		return km.Shown(keymap.Editor, "variables")
	})
}

func (s *Server) params(r *http.Request) (any, error) {
	var req struct {
		Text, Dialect, ParamFormat string
		Current                    bool // only the statement at Offset (a byte offset), like /exec
		Offset                     int
		Session, Tab               string // read strings as that session, or the connection of its query tab, does
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	s.mu.Lock()
	ss := s.sessions[req.Session]
	s.mu.Unlock()
	if ss != nil {
		req.Dialect = ss.capsOf(req.Tab).Lexer()
	}
	stmts := db.Split(req.Dialect, req.Text)
	if req.Current {
		st, ok := db.StatementAt(stmts, req.Offset)
		if !ok {
			return nil, bad("no statement at the cursor")
		}
		stmts = []db.Stmt{st}
	}
	return paramsJSON(stmts, s.paramFormat(req.ParamFormat), req.Dialect), nil
}

// chart draws a result the browser already holds: cells arrive as the strings the grid shows.
func (s *Server) chart(r *http.Request) (any, error) {
	var req struct {
		Stmt, Kind string
		Columns    []string
		Cells      [][]*string
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	res := &db.Result{}
	for _, c := range req.Columns {
		res.Columns = append(res.Columns, db.ResultColumn{Name: c})
	}
	for _, row := range req.Cells {
		if len(row) != len(req.Columns) {
			return nil, bad("every row needs %d cells", len(req.Columns))
		}
		out := make([]any, len(row))
		for i, c := range row {
			if c != nil {
				out[i] = *c
			}
		}
		res.Rows = append(res.Rows, out)
	}
	spec, _ := db.ParseChart(req.Stmt) // no "-- barchart" comment: infer the columns
	if spec.Kind == "" {
		spec.Kind = "bar"
	}
	if req.Kind != "" {
		spec.Kind = req.Kind
	}
	ser, err := db.Chart(res, spec)
	if err != nil {
		return nil, bad("%v", err)
	}
	if ser.Labels == nil {
		ser.Labels, ser.Values = []string{}, []float64{}
	}
	return map[string]any{"kind": spec.Kind, "labels": ser.Labels, "values": ser.Values, "series": jsonSeries(ser.Series)}, nil
}
