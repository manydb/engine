package clickhouse

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"reflect"
	"sync/atomic"
	"syscall"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"manydb/internal/db"
)

var _ db.CursorExecer = (*session)(nil)

// rowReader reads a row set page by page. It reads one row ahead, so a page knows whether more follow.
type rowReader struct {
	rows  chdriver.Rows
	types []chdriver.ColumnType
	cols  []db.ResultColumn
	ahead []any
	whole func() error // asked at the end of the rows: were these all?
}

const (
	codeTooManyQueries = 202
	codeMemoryLimit    = 241
)

// untimed hides the deadline of a context, which still ends with it. The client turns a deadline into the setting
// max_execution_time, and the server refuses every statement with a setting from an account with readonly = 1.
type untimed struct{ context.Context }

func (untimed) Deadline() (time.Time, bool) { return time.Time{}, false }

func noRoom(err error) bool {
	var ex *ch.Exception
	return errors.As(err, &ex) && (ex.Code == codeTooManyQueries || ex.Code == codeMemoryLimit)
}

// send starts a query on conn. Open results are running queries to the server: they count against the account's
// max_concurrent_queries_for_user and hold memory, so they go when a query is refused for want of either.
func (s *session) send(ctx context.Context, conn chdriver.Conn, sql string, args ...any) (*rowReader, error) {
	ctx = untimed{ctx}
	rows, e, err := s.queryNoted(ctx, conn, sql, args...)
	if noRoom(err) && db.SpareCursors(s.server) {
		for wait := 50 * time.Millisecond; noRoom(err) && wait < 2*time.Second && ctx.Err() == nil; wait *= 2 { // the server takes a moment to end them
			time.Sleep(wait)
			rows, e, err = s.queryNoted(ctx, conn, sql, args...)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	r := &rowReader{rows: rows, types: rows.ColumnTypes(), whole: func() error { return s.whole(ctx, conn, e) }}
	for _, ct := range r.types {
		r.cols = append(r.cols, db.ResultColumn{Name: ct.Name(), Type: ct.DatabaseTypeName()})
	}
	return r, nil
}

// page reads up to limit rows (<= 0: all of them).
func (r *rowReader) page(limit int) (*db.Result, error) {
	res := &db.Result{HasRows: len(r.cols) > 0, Columns: append([]db.ResultColumn(nil), r.cols...)}
	if r.ahead != nil {
		res.Rows, r.ahead = append(res.Rows, r.ahead), nil
	}
	for r.rows.Next() {
		dest := make([]any, len(r.types))
		for i, ct := range r.types {
			dest[i] = reflect.New(ct.ScanType()).Interface()
		}
		if err := r.scan(dest); err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		row := make([]any, len(dest))
		for i, d := range dest {
			row[i] = normalize(d, r.cols[i].Type)
		}
		if limit > 0 && len(res.Rows) == limit {
			r.ahead, res.Truncated = row, true
			return res, nil
		}
		res.Rows = append(res.Rows, row)
	}
	if err := r.rows.Err(); err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	if err := r.whole(); err != nil {
		return nil, err
	}
	return res, nil
}

// scan has an error for a value that makes the client panic. readable keeps the types that do so away from it, but the type
// of what a Dynamic or a JSON holds is only known here.
func (r *rowReader) scan(dest []any) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = errors.New("the client fails on a value in a Dynamic or JSON column: select it with toString()")
		}
	}()
	return r.rows.Scan(dest...)
}

// ExecCursor is Exec that leaves a cut SELECT open (see db.CursorExecer). Here it is more than a saving: the server
// reads with many threads and answers in another order each time, so a statement that runs again for its next page
// repeats some rows and leaves others out. The rest waits in the server, whose query stands still until it is read.
func (s *session) ExecCursor(ctx context.Context, stmt string, limit int) (*db.Result, db.Cursor, error) {
	if limit <= 0 || !db.CursorStatement("clickhouse", stmt) {
		res, err := s.Exec(ctx, stmt, limit)
		return res, nil, err
	}
	start := time.Now()
	if err := s.checkReadable(ctx, stmt); err != nil {
		return nil, nil, err
	}
	conn := s.c()
	qctx, cancel, keep := db.CursorContext(ctx)
	r, err := s.send(qctx, conn, stmt)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	end := func() { r.rows.Close(); cancel() }
	res, err := r.page(limit)
	if err != nil || !res.Truncated || !keep() {
		cancel()
		end()
		if err == nil && res.Truncated {
			err = ctx.Err()
		}
		if err != nil {
			return nil, nil, err
		}
		res.Duration = time.Since(start)
		return res, nil, nil
	}
	res.Duration = time.Since(start)
	return res, db.HoldCursor(s.server, conn, db.RawCursor{Next: r.page, Cancel: cancel, Close: end}), nil
}

// wire is the network connection under the client, which was not made for a result that is read slowly.
type wire struct {
	net.Conn
	patience atomic.Int64 // how long one Read may wait, 0 = as the deadline of Conn says
}

// newWire keeps what the client looks for in an idle connection before it uses it again: the socket, to see whether the
// server has closed it.
func newWire(c net.Conn) net.Conn {
	w := &wire{Conn: c}
	if t, ok := c.(*tls.Conn); ok {
		c = t.NetConn()
	}
	if sock, ok := c.(syscall.Conn); ok {
		return struct {
			*wire
			syscall.Conn
		}{w, sock}
	}
	return w
}

// SetReadDeadline: the client allows its ReadTimeout once for a whole answer, so a result that stays open for longer
// broke off however often it was read. Here each Read gets that time.
func (w *wire) SetReadDeadline(t time.Time) error {
	if t.IsZero() {
		w.patience.Store(0)
	} else {
		w.patience.Store(int64(time.Until(t)))
	}
	return w.Conn.SetReadDeadline(t)
}

// SetDeadline is the one of a context, which holds for the whole answer.
func (w *wire) SetDeadline(t time.Time) error {
	w.patience.Store(0)
	return w.Conn.SetDeadline(t)
}

func (w *wire) Read(b []byte) (int, error) {
	if d := w.patience.Load(); d > 0 {
		w.Conn.SetReadDeadline(time.Now().Add(time.Duration(d)))
	}
	return w.Conn.Read(b)
}

// Close has no error: after one the client goes on without waiting for the goroutine that reads the answer, and that
// one then sends a block into a closed channel, which ends the program.
func (w *wire) Close() error {
	w.Conn.Close()
	return nil
}
