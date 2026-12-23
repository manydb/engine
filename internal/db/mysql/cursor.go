package mysql

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

var _ db.CursorExecer = (*session)(nil)

// ExecCursor is Exec that leaves a cut SELECT open (see db.CursorExecer). The driver has no server-side cursors
// (COM_STMT_FETCH), so the unread rest of the result stays in the socket and the server waits to send it.
func (s *session) ExecCursor(ctx context.Context, stmt string, limit int) (*db.Result, db.Cursor, error) {
	if !s.cursors || s.pinned || limit <= 0 || !db.CursorStatement(s.Caps().Lexer(), stmt) {
		res, err := s.Exec(ctx, stmt, limit)
		return res, nil, err
	}
	start := time.Now()
	res, cur, err := sqlbase.QueryCursor(s.exactSelect(ctx, stmt), s.db(), db.CursorServer(s.conn), stmt, limit, normalize, s.mvccOnly)
	if err != nil {
		return nil, nil, fmt.Errorf("query: %w", err)
	}
	res.Duration = time.Since(start)
	return res, cur, nil
}

// mvccOnly reports a server whose user tables all read without blocking writers. An open read of a MyISAM, Aria or
// MEMORY table locks the whole table, and other people's writes would wait for our cursor.
// shortcut: asked once per session and database for the whole server (a statement may reach any schema or view), so
// a table created later is not seen; a server too slow to answer within a second gets no cursors.
func (s *session) mvccOnly(ctx context.Context) bool {
	name := s.CurrentDatabase()
	s.mu.RLock()
	locking, known := s.locking[name]
	s.mu.RUnlock()
	if known {
		return !locking
	}
	qctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var n int
	err := s.db().QueryRowContext(qctx, `SELECT COUNT(*) FROM (SELECT 1 FROM information_schema.tables WHERE table_type = 'BASE TABLE' AND engine <> 'InnoDB'
		AND table_schema NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys') LIMIT 1) t`).Scan(&n)
	if ctx.Err() != nil {
		return false
	}
	locking = err != nil || n > 0
	s.mu.Lock()
	if s.locking == nil {
		s.locking = map[string]bool{}
	}
	s.locking[name] = locking
	s.mu.Unlock()
	return !locking
}

// patientConnector raises net_write_timeout: the server drops a client that does not read for that long (60 s by
// default), which would end a cursor just before CursorIdle does. A server that refuses the setting still works.
type patientConnector struct{ driver.Connector }

func (p patientConnector) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := p.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if ex, ok := c.(driver.ExecerContext); ok {
		var refused *gomysql.MySQLError
		if _, err := ex.ExecContext(ctx, "SET SESSION net_write_timeout = 600", nil); err != nil && !errors.As(err, &refused) {
			c.Close()
			return nil, err
		}
	}
	return c, nil
}
