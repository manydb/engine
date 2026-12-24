package sqlbase

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"manydb/internal/db"
)

var _ db.RowStreamer = (*Session)(nil)

// walkCol is the row address StreamRows adds to its pages.
const walkCol = "manydb_row"

// StreamRows reads a table with one statement (see db.RowStreamer), or by its row address where the engine asks for that.
func (s *Session) StreamRows(ctx context.Context, q db.RowQuery, each func(*db.Result) error) error {
	q.Limit, q.Offset, q.Seek, q.Key, q.Tie = 0, 0, nil, []string{}, nil
	if s.E.WalkBy != nil {
		if addr := s.E.WalkBy(ctx, s, s.Full(q.ObjRef)); addr != "" {
			return s.walk(ctx, q, addr, each)
		}
	}
	if b, ok := s.B.(StreamBackend); ok {
		text, args, err := s.selectText(ctx, q)
		if err != nil {
			return err
		}
		return b.Stream(ctx, text, args, each)
	}
	b, ok := s.B.(*SQLBackend)
	if !ok || b.pinned || b.DB.Stats().MaxOpenConnections == 1 { // the one connection has others to serve
		return db.ErrNoStream
	}
	text, args, err := s.selectText(ctx, q)
	if err != nil {
		return err
	}
	return Stream(ctx, b.DB, text, b.args(args), b.Opts.Normalize, b.Opts.TypeName, func(res *db.Result) error {
		s.keepTypes(ctx, q, res)
		return each(res)
	})
}

// walk reads the rows in the order of an integer address, each page after the last row of the one before: rows that
// others add or remove move nothing, and between two pages nobody waits for this read.
func (s *Session) walk(ctx context.Context, q db.RowQuery, addr string, each func(*db.Result) error) error {
	q.Sort, q.Tie, q.Limit = nil, []string{addr}, db.StreamBatch
	for {
		text, args, err := s.selectText(ctx, q)
		if err != nil {
			return err
		}
		res, err := s.B.Query(ctx, "SELECT "+addr+" AS "+walkCol+", "+strings.TrimPrefix(text, "SELECT "), args, 0)
		if err != nil {
			return err
		}
		n := len(res.Rows)
		if n > 0 {
			q.Seek = &db.Seek{Column: addr, After: Int(res.Rows[n-1][0])}
		}
		if len(res.Columns) > 0 {
			res.Columns = res.Columns[1:]
		}
		for i, r := range res.Rows {
			res.Rows[i] = r[1:]
		}
		s.keepTypes(ctx, q, res)
		if err := each(res); err != nil {
			return err
		}
		if n < db.StreamBatch {
			return ctx.Err()
		}
	}
}

// Stream runs a SELECT on a connection of pool and hands its rows to each as db.RowStreamer says. typeName may be nil.
func Stream(ctx context.Context, pool *sql.DB, text string, args []any, norm func(v any, typ string) any, typeName func(string) string, each func(*db.Result) error) error {
	c, err := pool.Conn(ctx)
	if err != nil {
		return fmt.Errorf("get connection: %w", err)
	}
	defer c.Close()
	qctx, cancel := context.WithCancel(ctx)
	rows, err := c.QueryContext(qctx, text, args...)
	if err != nil {
		cancel()
		return err
	}
	defer rows.Close()
	defer cancel() // before Close, which would read the rest otherwise
	var types []*sql.ColumnType
	if types, err = rows.ColumnTypes(); err != nil {
		return fmt.Errorf("read columns: %w", err)
	}
	r := newReader(rows, types, norm)
	for {
		res, err := r.page(db.StreamBatch)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if typeName != nil {
			for i := range res.Columns {
				res.Columns[i].Type = typeName(res.Columns[i].Type)
			}
		}
		if err := each(res); err != nil || !res.Truncated {
			return err
		}
	}
}
