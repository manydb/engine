package sqlbase

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"

	"webtuidb/internal/db"
)

// conn is what *sql.DB, *sql.Conn and *sql.Tx share.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// SQLOptions tunes the database/sql backend for an engine.
type SQLOptions struct {
	// Normalize converts a scanned value (typ is the driver's type name). Nil = Widen.
	Normalize func(v any, typ string) any
	// ReturnsRows says whether a statement answers a row set; the others run through Exec so the affected row
	// count is known. Nil = the first keyword decides (SELECT, WITH, SHOW, EXPLAIN, PRAGMA, ...).
	ReturnsRows func(stmt string) bool
	// Arg converts one bound value for the driver (after ConvertArg). Nil = as is.
	Arg func(v any) any
}

// SQLBackend is a Backend over database/sql.
type SQLBackend struct {
	DB   *sql.DB
	Opts SQLOptions

	mu     sync.Mutex
	pinned bool      // every statement runs on conn
	conn   *sql.Conn // nil once a pinned backend is closed
}

func NewSQL(pool *sql.DB, o SQLOptions) *SQLBackend { return &SQLBackend{DB: pool, Opts: o} }

func (b *SQLBackend) Ping(ctx context.Context) error {
	if b.pinned {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.conn == nil {
			return errors.New("pinned session closed")
		}
		return b.conn.PingContext(ctx)
	}
	return b.DB.PingContext(ctx)
}

func (b *SQLBackend) Close() error {
	if b.pinned { // a pinned backend returns its connection; an open transaction is rolled back first
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.conn == nil {
			return nil
		}
		b.conn.ExecContext(context.Background(), "ROLLBACK") // no transaction open: the error is the expected answer
		err := b.conn.Close()
		b.conn = nil
		return err
	}
	return b.DB.Close()
}

// Pin lends one connection out of the pool.
func (b *SQLBackend) Pin(ctx context.Context) (Backend, error) {
	c, err := b.DB.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("get connection: %w", err)
	}
	return &SQLBackend{DB: b.DB, Opts: b.Opts, conn: c, pinned: true}, nil
}

var rowWords = map[string]bool{"SELECT": true, "WITH": true, "SHOW": true, "EXPLAIN": true, "DESCRIBE": true, "DESC": true, "VALUES": true,
	"PRAGMA": true, "TABLE": true, "FROM": true, "SUMMARIZE": true, "EXEC": true, "EXECUTE": true, "CALL": true}

// FirstWord is the first keyword of a statement, upper-cased, after comments and opening parentheses.
func FirstWord(stmt string) string {
	s := stmt
	for {
		s = strings.TrimLeft(s, " \t\r\n(")
		switch {
		case strings.HasPrefix(s, "--"):
			if i := strings.IndexByte(s, '\n'); i >= 0 {
				s = s[i+1:]
				continue
			}
			return ""
		case strings.HasPrefix(s, "/*"):
			if i := strings.Index(s, "*/"); i >= 0 {
				s = s[i+2:]
				continue
			}
			return ""
		}
		break
	}
	end := 0
	for end < len(s) && (s[end] == '_' || s[end] >= 'a' && s[end] <= 'z' || s[end] >= 'A' && s[end] <= 'Z') {
		end++
	}
	return strings.ToUpper(s[:end])
}

// RowStatement is the default ReturnsRows: the first keyword, or a RETURNING / OUTPUT clause.
func RowStatement(stmt string) bool {
	if rowWords[FirstWord(stmt)] {
		return true
	}
	up := strings.ToUpper(stmt)
	return strings.Contains(up, "RETURNING") || strings.Contains(up, "OUTPUT ")
}

func (b *SQLBackend) args(in []any) []any {
	if b.Opts.Arg == nil || len(in) == 0 {
		return in
	}
	out := make([]any, len(in))
	for i, a := range in {
		out[i] = b.Opts.Arg(a)
	}
	return out
}

func (b *SQLBackend) Query(ctx context.Context, text string, args []any, limit int) (*db.Result, error) {
	var q queryer = b.DB
	if b.pinned {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.conn == nil {
			return nil, errors.New("pinned session closed")
		}
		q = b.conn
	}
	args = b.args(args)
	rowsBack := RowStatement
	if b.Opts.ReturnsRows != nil {
		rowsBack = b.Opts.ReturnsRows
	}
	if !rowsBack(text) {
		r, err := q.ExecContext(ctx, text, args...)
		if err != nil {
			return nil, err
		}
		n, _ := r.RowsAffected() // some drivers cannot tell: 0 then
		if n < 0 {
			n = 0
		}
		return &db.Result{Affected: n, Message: AffectedMessage(n)}, nil
	}
	qctx, cancel := context.WithCancel(ctx)
	defer cancel()
	rows, err := q.QueryContext(qctx, text, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	types, err := rows.ColumnTypes()
	if err != nil {
		return nil, fmt.Errorf("read columns: %w", err)
	}
	res := &db.Result{}
	if len(types) == 0 { // a statement the keyword check took for a query (EXEC of a procedure without a result)
		for rows.Next() {
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		res.Message = "OK"
		return res, nil
	}
	names := make([]string, len(types))
	for i, t := range types {
		names[i] = t.DatabaseTypeName()
		res.Columns = append(res.Columns, db.ResultColumn{Name: t.Name(), Type: names[i]})
	}
	res.HasRows = true
	norm := b.Opts.Normalize
	vals := make([]any, len(types))
	ptrs := make([]any, len(types))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if limit > 0 && len(res.Rows) == limit {
			res.Truncated = true
			if !b.pinned { // a pinned connection is drained by rows.Close, not cancelled: cancelling could end its transaction
				cancel()
			}
			return res, nil
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		row := make([]any, len(vals))
		for i, v := range vals {
			if norm != nil {
				row[i] = norm(v, names[i])
			} else {
				row[i] = Widen(v)
			}
		}
		res.Rows = append(res.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read rows: %w", err)
	}
	return res, nil
}

func (b *SQLBackend) Run(ctx context.Context, stmts []db.Statement, atomic bool) (int, error) {
	if b.pinned {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.conn == nil {
			return 0, errors.New("pinned session closed")
		}
	}
	if !atomic {
		var q queryer = b.DB
		if b.pinned {
			q = b.conn
		}
		for i, st := range stmts {
			if _, err := q.ExecContext(ctx, st.Text, b.args(st.Args)...); err != nil {
				return i, err
			}
		}
		return len(stmts), nil
	}
	var tx *sql.Tx
	var err error
	if b.pinned {
		tx, err = b.conn.BeginTx(ctx, nil)
	} else {
		tx, err = b.DB.BeginTx(ctx, nil)
	}
	if err != nil {
		return 0, fmt.Errorf("begin: %w", err)
	}
	for i, st := range stmts {
		if _, err := tx.ExecContext(ctx, st.Text, b.args(st.Args)...); err != nil {
			tx.Rollback()
			return i, err
		}
	}
	if err := tx.Commit(); err != nil {
		return len(stmts) - 1, fmt.Errorf("commit: %w", err)
	}
	return len(stmts), nil
}

// BootConnector runs the bootstrap statements on every new physical connection.
type BootConnector struct {
	driver.Connector
	Stmts []string
}

func (b BootConnector) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := b.Connector.Connect(ctx)
	if err != nil || len(b.Stmts) == 0 {
		return c, err
	}
	for _, st := range b.Stmts {
		if err := execOn(ctx, c, st); err != nil {
			c.Close()
			return nil, fmt.Errorf("bootstrap (%s): %w", st, err)
		}
	}
	return c, nil
}

func execOn(ctx context.Context, c driver.Conn, st string) error {
	if ex, ok := c.(driver.ExecerContext); ok {
		_, err := ex.ExecContext(ctx, st, nil)
		if err != driver.ErrSkip {
			return err
		}
	}
	var ps driver.Stmt
	var err error
	if pc, ok := c.(driver.ConnPrepareContext); ok {
		ps, err = pc.PrepareContext(ctx, st)
	} else {
		ps, err = c.Prepare(st)
	}
	if err != nil {
		return err
	}
	defer ps.Close()
	if se, ok := ps.(driver.StmtExecContext); ok {
		_, err = se.ExecContext(ctx, nil)
		return err
	}
	_, err = ps.Exec(nil) //nolint:staticcheck // the only path left for a driver without the context interfaces
	return err
}

var (
	_ Backend    = (*SQLBackend)(nil)
	_ PinBackend = (*SQLBackend)(nil)
)
