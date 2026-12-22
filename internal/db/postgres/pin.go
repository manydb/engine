package postgres

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"manydb/internal/db"
)

var _ db.Pinner = (*session)(nil)

// pinned runs every Exec on one connection taken out of the pool; all other methods delegate to the parent.
type pinned struct {
	*session
	p  *pool
	mu sync.Mutex
	c  *conn // nil once closed
}

// Pin lends one connection for as long as the returned session is open (see db.Pinner).
func (s *session) Pin(ctx context.Context) (db.Session, error) {
	p := s.p()
	c, err := p.get(ctx)
	if err != nil {
		return nil, err
	}
	c.dirty, c.pinned = true, true // SET / temp tables must not leak into the pool: reset on return
	if db.IsForScript(ctx) {
		return s.script(ctx, p, c)
	}
	return &pinned{session: s, p: p, c: c}, nil
}

// script is the connection of a dump (see db.ForScript). What the dump sets, such as its search_path, holds for all
// of its batches and ends with it.
type script struct {
	*session
	parent *session
}

func (s *session) script(ctx context.Context, p *pool, c *conn) (db.Session, error) {
	if c.reused && c.Ping(ctx) != nil { // the server closed it while it was idle
		c.bad = true
		p.put(c)
		var err error
		if c, err = p.get(ctx); err != nil {
			return nil, err
		}
		c.dirty, c.pinned = true, true
	}
	if err := p.syncPath(ctx, c); err != nil { // only here: from now on the dump decides
		c.pinned = false
		p.put(c)
		return nil, err
	}
	return script{&session{c: s.c, caps: s.caps, counts: s.counts, crdb: s.crdb, pool: p, held: c, dbName: p.name, schema: s.CurrentSchema(), version: s.version, cols: map[string][]string{}}, s}, nil
}

// InTx is whether the dump left a transaction open: a batch that cannot run in one of ours does not end the dump's.
func (s script) InTx() bool { return s.held.PgConn().TxStatus() != 'I' }

func (s script) Close() error {
	s.held.pinned = false
	s.held.bad = s.held.bad || s.pool.resetSQL == "" // Vertica cannot undo what the dump set
	s.pool.put(s.held)
	s.parent.colMu.Lock()
	s.parent.cols = map[string][]string{} // the dump may have changed the tables
	s.parent.colMu.Unlock()
	return nil
}

func (s *pinned) Exec(ctx context.Context, stmt string, limit int) (*db.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.c == nil {
		return nil, errors.New("pinned session closed")
	}
	if s.session.c.ReadOnly && !db.IsReadOnly("postgres", stmt) {
		return nil, errReadOnly
	}
	if db.CopyFromStdin(stmt) {
		return nil, db.ErrCopyFromStdin
	}
	if err := s.p.syncPath(ctx, s.c); err != nil {
		return nil, err
	}
	db.YieldFor(db.CursorServer(s.session.c), "postgres", stmt)
	// fetch never cancels on a pinned connection (it drains the rest), but draining a huge result is slow:
	// let the server stop at limit+1 rows instead when the statement is a plain SELECT.
	sql, trim := stmt, 0
	if w, ok := db.PageStatement("postgres", stmt, limit+1, 0); ok && limit > 0 {
		sql, trim = w, limit
	}
	start := time.Now()
	if trim > 0 {
		limit = 0
	}
	res, err := s.c.fetch(ctx, s.p, sql, nil, limit)
	if err != nil {
		return nil, withPosition(err, sql, stmt)
	}
	if trim > 0 && len(res.Rows) > trim {
		res.Rows, res.Truncated = res.Rows[:trim], true
	}
	res.Duration = time.Since(start)
	return res, nil
}

// ExecCursor never leaves a result open: the connection holds the user's transaction and serves the next statement.
func (s *pinned) ExecCursor(ctx context.Context, stmt string, limit int) (*db.Result, db.Cursor, error) {
	res, err := s.Exec(ctx, stmt, limit)
	return res, nil, err
}

// InTx asks the connection whether a transaction is open (or failed and waiting for ROLLBACK).
func (s *pinned) InTx() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.c != nil && s.c.PgConn().TxStatus() != 'I'
}

func (s *pinned) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.c != nil {
		s.c.pinned = false
		s.p.put(s.c) // closes the connection if a transaction is still open, which rolls it back
		s.c = nil
	}
	return nil
}

// Apply runs the statements on the pinned connection. When the engine has transactions, no statement needs to
// run outside one and the pin holds none of its own, the batch gets its own BEGIN/COMMIT, so a failure midway
// does not leave the earlier statements committed. Inside the user's transaction they just join it.
func (s *pinned) Apply(ctx context.Context, stmts []db.Statement) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.c == nil {
		return errors.New("pinned session closed")
	}
	for _, st := range stmts {
		if s.session.c.ReadOnly && !st.ReadOnly && !db.IsReadOnly("postgres", st.Text) {
			return errReadOnly
		}
	}
	if err := noCopy(stmts); err != nil {
		return err
	}
	db.YieldCursors(db.CursorServer(s.session.c))
	s.session.colMu.Lock()
	s.session.cols = map[string][]string{} // structure may change
	s.session.colMu.Unlock()
	if err := s.p.syncPath(ctx, s.c); err != nil {
		return err
	}
	own := wantTx(s.session.caps.Transactions, stmts) && s.c.PgConn().TxStatus() == 'I'
	return s.session.applyOn(ctx, s.c.Conn, own, stmts)
}

// applyOn runs stmts on ex, wrapped in BEGIN/COMMIT (ROLLBACK on error) when own is set.
func (s *session) applyOn(ctx context.Context, ex execer, own bool, stmts []db.Statement) error {
	if own {
		if _, err := ex.Exec(ctx, "BEGIN"); err != nil {
			return fmt.Errorf("begin: %w", err)
		}
	}
	for i, st := range stmts {
		if err := s.applyStmt(ctx, ex, stmts, i); err != nil {
			if i > 0 && !own && errors.Is(err, db.ErrRowGone) {
				err = fmt.Errorf("%w (the %d before it were sent: roll back your transaction to undo them)", err, i)
			}
			if own {
				rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				ex.Exec(rctx, "ROLLBACK")
				cancel()
			}
			return fmt.Errorf("%w\nStatement: %s", err, firstLine(st.Shown()))
		}
	}
	if own {
		if _, err := ex.Exec(ctx, "COMMIT"); err != nil {
			return fmt.Errorf("commit: %w", err)
		}
	}
	return nil
}
