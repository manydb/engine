package web

import (
	"fmt"
	"net/http"
	"regexp"

	"manydb/internal/db"
)

// A page of photos or files is mostly hex digits that nobody sees: a cell of the grid shows the first few. A page that asks
// for it (rowsReq.CutCells) gets a binary value over largeCell as its first cutBytes and its size, and reads the whole of it
// from the kept result (resultCells) when it is opened or copied. The text of a cut cell says that it is one, so that it is never
// taken for the value: buildChanges refuses it. The web's twin is utils/cutcell.ts.
const (
	largeCell = 8 << 10
	cutBytes  = 1 << 10
)

var cutRe = regexp.MustCompile(`^\\x[0-9a-f]+… \([0-9]+ bytes\)$`)

func cutText(b []byte) string { return fmt.Sprintf(`\x%x… (%d bytes)`, b[:cutBytes], len(b)) }

func isCut(s string) bool {
	return len(s) > 2*cutBytes && len(s) < 2*cutBytes+40 && cutRe.MatchString(s)
}

// cutCells is rows with the large binary values cut, and whether there was one. rows is left as it is. Never cut: the columns keep
// names, and a geometry, which the grid shows decoded.
func cutCells(rows [][]any, keep []bool) ([][]any, bool) {
	var out [][]any
	for i, row := range rows {
		own := false
		for j, v := range row {
			b, ok := v.([]byte)
			if !ok || len(b) <= largeCell || j < len(keep) && keep[j] {
				continue
			}
			if _, geometry := db.WKT(b); geometry {
				continue
			}
			if out == nil {
				out = append([][]any{}, rows...)
			}
			if !own {
				out[i], own = append([]any{}, row...), true
			}
			out[i][j] = cutText(b)
		}
	}
	if out == nil {
		return rows, false
	}
	return out, true
}

// resultCells answers whole values of a kept result: {"cells": [[row, column], …]} gives one row of one cell for each.
func (s *Server) resultCells(ss *session, r *http.Request) (any, error) {
	var req struct{ Cells [][2]int }
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	c, err := ss.result(r.PathValue("rid"))
	if err != nil {
		return nil, err
	}
	out := resultJSON{Columns: []colJSON{}, HasRows: true, rows: make([][]any, len(req.Cells))}
	for i, at := range req.Cells {
		if at[0] < 0 || at[0] >= len(c.res.Rows) || at[1] < 0 || at[1] >= len(c.res.Rows[at[0]]) {
			return nil, bad("no cell %d of row %d in this result", at[1], at[0])
		}
		out.rows[i] = []any{c.res.Rows[at[0]][at[1]]}
	}
	return out, nil
}
