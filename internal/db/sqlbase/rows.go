package sqlbase

import (
	"context"
	"database/sql"
	"fmt"

	"manydb/internal/db"
)

// rowReader reads a row set page by page. It scans one row ahead, so a page knows whether more follow.
type rowReader struct {
	rows  *sql.Rows
	cols  []db.ResultColumn
	norm  func(v any, typ string) any
	ahead []any
}

func newReader(rows *sql.Rows, types []*sql.ColumnType, norm func(v any, typ string) any) *rowReader {
	r := &rowReader{rows: rows, norm: norm}
	for _, t := range types {
		r.cols = append(r.cols, db.ResultColumn{Name: t.Name(), Type: t.DatabaseTypeName()})
	}
	if norm == nil {
		r.norm = func(v any, _ string) any { return Widen(v) }
	}
	return r
}

// page reads up to limit rows (0 = all of them).
func (r *rowReader) page(limit int) (*db.Result, error) {
	res := &db.Result{HasRows: true, Columns: append([]db.ResultColumn(nil), r.cols...)}
	if r.ahead != nil {
		res.Rows, r.ahead = append(res.Rows, r.ahead), nil
	}
	vals := make([]any, len(r.cols))
	ptrs := make([]any, len(r.cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for r.rows.Next() {
		if err := r.rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		row := make([]any, len(vals))
		for i, v := range vals {
			row[i] = r.norm(v, r.cols[i].Type)
		}
		if limit > 0 && len(res.Rows) == limit {
			r.ahead, res.Truncated = row, true
			return res, nil
		}
		res.Rows = append(res.Rows, row)
	}
	if err := r.rows.Err(); err != nil {
		return nil, fmt.Errorf("read rows: %w", err)
	}
	return res, nil
}

// ReadRows reads up to limit rows of a result (0 = all of them).
func ReadRows(rows *sql.Rows, types []*sql.ColumnType, limit int, norm func(v any, typ string) any) (*db.Result, error) {
	return newReader(rows, types, norm).page(limit)
}

// QueryCursor runs a SELECT on its own connection of pool and leaves it open when more than limit rows follow and
// may (asked only then, on another connection) agrees.
func QueryCursor(ctx context.Context, pool *sql.DB, server, stmt string, limit int, norm func(v any, typ string) any, may func(context.Context) bool) (*db.Result, db.Cursor, error) {
	c, err := pool.Conn(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("get connection: %w", err)
	}
	qctx, cancel, keep := db.CursorContext(ctx)
	end := func() { cancel(); c.Close() }
	rows, err := c.QueryContext(qctx, stmt)
	if err != nil {
		end()
		return nil, nil, err
	}
	end = func() { rows.Close(); c.Close(); cancel() }
	types, err := rows.ColumnTypes()
	if err != nil {
		cancel()
		end()
		return nil, nil, fmt.Errorf("read columns: %w", err)
	}
	r := newReader(rows, types, norm)
	res, err := r.page(limit)
	if err != nil || !res.Truncated {
		end()
		return res, nil, err
	}
	if !may(ctx) || !keep() {
		cancel() // closing the statement beats draining the rest of a huge result
		end()
		return res, nil, ctx.Err()
	}
	return res, db.HoldCursor(server, pool, db.RawCursor{Next: r.page, Cancel: cancel, Close: end}), nil
}
