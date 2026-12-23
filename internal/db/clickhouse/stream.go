package clickhouse

import (
	"context"
	"errors"
	"strings"

	ch "github.com/ClickHouse/clickhouse-go/v2"

	"manydb/internal/db"
)

var _ db.RowStreamer = (*session)(nil)

const codeSettingConstraint = 452

// StreamRows reads a table with one statement (see db.RowStreamer). Pages read everything before them again: the sorting
// key is not unique, so there is nothing to walk by.
func (s *session) StreamRows(ctx context.Context, q db.RowQuery, each func(*db.Result) error) error {
	cols, err := s.tableCols(ctx, q.ObjRef)
	if err != nil {
		return err
	}
	q.Limit, q.Offset, q.Seek, q.Key, q.Tie = 0, 0, nil, nil, nil
	sql, args, err := db.BuildSelect(dialect, q, cols)
	if err != nil {
		return err
	}
	tail, ok := s.streamTail(ctx, q)
	if !ok {
		return db.ErrNoStream
	}
	qctx, cancel := context.WithCancel(ctx)
	r, err := s.send(qctx, s.c(), s.finalize(q, sql)+tail, args...)
	if err != nil {
		cancel()
		var ex *ch.Exception
		if errors.As(err, &ex) && (ex.Code == codeReadonly || ex.Code == codeSettingConstraint) { // refused before the first row
			return db.ErrNoStream
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	defer r.rows.Close()
	defer cancel() // before Close, which would read the rest otherwise
	for {
		res, err := r.page(db.StreamBatch)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		more := res.Truncated
		res.Truncated = false
		if err := each(res); err != nil || !more {
			return err
		}
	}
}

// streamTail is what follows the SELECT of StreamRows. Without a sort the rows come in the order of the sorting key, in
// which a MergeTree table is stored: the server merges its parts as it reads them and sorts nothing. The other tables
// are read by one thread, as the blocks of several arrive in any order; a view may have work for all of them.
//
// Limits on the time and the size of one answer are meant for queries that get out of hand, and pages stay below them, so
// they are lifted. ok is false where the account may not do that: its limit would break the read off, or with an overflow
// mode of 'break' end it early without an error.
func (s *session) streamTail(ctx context.Context, q db.RowQuery) (tail string, ok bool) {
	var set []string
	oneThread := false
	if len(q.Sort) == 0 {
		rows, err := s.rows(ctx, "SELECT sorting_key, engine FROM system.tables WHERE database = ? AND name = ?", s.dbOf(q.ObjRef), q.Name)
		if err == nil && len(rows) == 1 {
			if key, engine := str(rows[0][0]), str(rows[0][1]); key != "" && strings.HasSuffix(engine, "MergeTree") {
				tail = " ORDER BY " + key
			} else {
				oneThread = engine != "View"
			}
		}
	}
	rows, err := s.rows(ctx, "SELECT name, value, readonly FROM system.settings WHERE name IN ('max_execution_time', 'max_result_rows', 'max_result_bytes', 'max_threads')")
	if err != nil {
		return tail, true
	}
	for _, r := range rows {
		name, fixed := str(r[0]), str(r[2]) != "0"
		switch {
		case name == "max_threads":
			if oneThread && !fixed {
				set = append(set, name+" = 1")
			}
		case str(r[1]) == "0":
		case fixed:
			return "", false
		default:
			set = append(set, name+" = 0")
		}
	}
	if len(set) > 0 {
		tail += " SETTINGS " + strings.Join(set, ", ")
	}
	return tail, true
}
