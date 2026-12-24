package postgres

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"manydb/internal/db"
)

var _ db.CursorExecer = (*session)(nil)

// rowReader reads a row set page by page. It reads one row ahead, so a page knows whether more follow.
type rowReader struct {
	c     *conn
	rows  pgx.Rows
	cols  []db.ResultColumn
	oids  []uint32
	ahead []any
}

func newReader(c *conn, rows pgx.Rows) *rowReader {
	r := &rowReader{c: c, rows: rows}
	for _, fd := range rows.FieldDescriptions() {
		r.oids = append(r.oids, fd.DataTypeOID)
		r.cols = append(r.cols, db.ResultColumn{Name: fd.Name})
	}
	return r
}

// page reads up to limit rows (<= 0: all of them). An error shows in rows.Err once Truncated is false.
func (r *rowReader) page(limit int) *db.Result {
	res := &db.Result{HasRows: len(r.cols) > 0, Columns: append([]db.ResultColumn(nil), r.cols...)}
	if r.ahead != nil {
		res.Rows, r.ahead = append(res.Rows, r.ahead), nil
	}
	tm := r.c.TypeMap()
	for r.rows.Next() {
		raw := r.rows.RawValues()
		row := make([]any, len(raw))
		for i, b := range raw {
			row[i] = normalize(tm, r.oids[i], b)
		}
		if limit > 0 && len(res.Rows) == limit {
			r.ahead, res.Truncated = row, true
			break
		}
		res.Rows = append(res.Rows, row)
	}
	return res
}

// ExecCursor is Exec that leaves a cut SELECT open (see db.CursorExecer). It keeps the row stream of the statement
// as it was sent, instead of a DECLAREd cursor: the first page then costs, plans and fails exactly as Exec does.
// The server waits with the rest until it is read; meanwhile the statement keeps its snapshot and ACCESS SHARE lock.
func (s *session) ExecCursor(ctx context.Context, stmt string, limit int) (*db.Result, db.Cursor, error) {
	if !s.cursors || limit <= 0 || !db.CursorStatement(s.Caps().Lexer(), stmt) {
		res, err := s.Exec(ctx, stmt, limit)
		return res, nil, err
	}
	start := time.Now()
	p := s.p()
	var res *db.Result
	var raw db.RawCursor
	var held *conn
	var r *rowReader
	err := usePool(ctx, p, func(c *conn) error {
		c.dirty = true
		c.takeNotices()
		qctx, cancel, keep := db.CursorContext(ctx)
		rows, err := c.Query(qctx, stmt)
		if err != nil {
			cancel()
			return err
		}
		r = newReader(c, rows)
		res = r.page(limit)
		if !res.Truncated {
			rows.Close()
			cancel()
			if err := rows.Err(); err != nil {
				return err
			}
			res = c.finish(ctx, p, r, res)
			return nil
		}
		for i, oid := range r.oids { // the connection is busy: custom types are named below, and later pages repeat these
			r.cols[i].Type = knownTypeName(c.TypeMap(), oid)
			res.Columns[i].Type = r.cols[i].Type
		}
		res.Printed = c.takeNotices()
		res.Message = res.Printed
		if !keep() {
			cancel()
			rows.Close()
			c.bad = true
			return ctx.Err()
		}
		c.kept, held = true, c
		whole := false
		var over atomic.Bool  // the rows ended, by themselves or with the server's error: nothing is left to stop
		var tried atomic.Bool // the statement was stopped, one way or the other
		var stopping sync.Once
		var giveUp *time.Timer
		raw = db.RawCursor{
			Next: func(limit int) (*db.Result, error) {
				res := r.page(limit)
				if !res.Truncated {
					over.Store(true)
					rows.Close()
					if err := rows.Err(); err != nil {
						return nil, err
					}
					whole = true
				}
				res.Printed = c.takeNotices()
				res.Message = res.Printed
				return res, nil
			},
			// The statement is stopped as fetch stops a cut result (pool.stop): closing an open result then costs
			// neither pgx's 100 ms nor the connection. Where that cannot be done it is stopped through its context,
			// as it always was. A statement that is over is not stopped at all: there is nothing to stop, and a
			// cancel request would stop whatever runs next.
			Cancel: func() {
				stopping.Do(func() {
					if over.Load() {
						return
					}
					tried.Store(true)
					if giveUp = p.stop(c, stmt); giveUp == nil {
						cancel()
					}
				})
			},
			Close: func() {
				rows.Close()
				cancel()
				// As in fetch: used again when the server said that it has stopped the statement and the rest then
				// ended in time. Else only when every row was read and nothing was sent to stop it.
				stopped := giveUp != nil && giveUp.Stop()
				c.bad = c.bad || !stopped && (!whole || tried.Load())
				p.put(c)
			},
		}
		return nil
	})
	if err != nil {
		return nil, nil, withPosition(err, stmt, stmt)
	}
	res.Duration = time.Since(start)
	if held == nil {
		return res, nil, nil
	}
	held.kept = false // use has seen it; from here the cursor owns the connection
	p.nameTypes(ctx, res.Columns, r.cols)
	return res, db.HoldCursor(db.CursorServer(s.c), p, raw), nil
}
