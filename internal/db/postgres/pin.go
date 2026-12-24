package postgres

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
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

	escapes atomic.Bool // backslashEscapes after the last statement
	inTx    atomic.Bool // InTx after the last statement
}

func (s *pinned) Caps() db.Capabilities { return s.capsAs(&s.escapes) }

// Pin lends one connection for as long as the returned session is open (see db.Pinner).
func (s *session) Pin(ctx context.Context) (db.Session, error) {
	p := s.p()
	c, err := p.get(ctx)
	if err != nil {
		return nil, err
	}
	c.dirty, c.pinned, c.moved = true, true, false // SET / temp tables must not leak into the pool: reset on return
	if sc := db.ScriptOf(ctx); sc != nil {
		return s.script(ctx, sc, p, c)
	}
	pin := &pinned{session: s, p: p, c: c}
	pin.escapes.Store(c.backslashEscapes())
	return pin, nil
}

// script is the connection of a dump (see db.ForScript). What the dump sets, such as its search_path, holds for all
// of its batches and ends with it.
type script struct {
	*session
	parent *session
	sc     *db.Script
}

func (s *session) script(ctx context.Context, sc *db.Script, p *pool, c *conn) (db.Session, error) {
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
	on := &session{c: s.c, caps: s.caps, counts: s.counts, crdb: s.crdb, pool: p, held: c, dbName: p.name, schema: s.CurrentSchema(), version: s.version, cols: map[string][]string{}}
	on.escapes.Store(c.backslashEscapes())
	return script{on, s, sc}, nil
}

// crdbStructureApart cuts a batch of a file where structure and data meet: a table that is made with a foreign key takes no
// rows before the transaction that made it has ended. What follows each other stays together, so a DROP TABLE is only done
// with the CREATE TABLE behind it.
func crdbStructureApart(stmts []db.Statement) (parts [][]db.Statement) {
	from, was := 0, false
	for i, st := range stmts {
		text := st.Text
		for _, t := range db.TextTokens("postgres", text) { // db.ChangesSchema looks at the first word
			if t.Kind != 'c' {
				text = text[t.Start:]
				break
			}
		}
		is := db.ChangesSchema([]db.Statement{{Text: text}})
		if i > 0 && is != was {
			parts, from = append(parts, stmts[from:i]), i
		}
		was = is
	}
	return append(parts, stmts[from:])
}

func (s script) Apply(ctx context.Context, stmts []db.Statement) error {
	plain := s.crdb && !s.sc.Open
	for _, st := range stmts {
		if s.c.ReadOnly && !st.ReadOnly && !db.IsReadOnly(s.Caps().Lexer(), st.Text) {
			return errReadOnly
		}
		plain = plain && db.TxVerb("postgres", st.Text) == 0
	}
	if plain { // CockroachDB: a batch that lost a conflict runs again
		for _, part := range crdbStructureApart(stmts) {
			if err := s.session.Apply(ctx, part); err != nil {
				return err
			}
			s.sc.Kept += int64(len(part))
		}
		return nil
	}
	if err := noCopy(stmts); err != nil {
		return err
	}
	db.YieldCursors(db.CursorServer(s.c))
	c := db.ScriptConn{
		Exec: func(ctx context.Context, text string) error {
			_, err := s.held.Exec(ctx, text)
			return err
		},
		Stmt: func(i int) error { return s.applyStmt(ctx, s.held.Conn, stmts, i) },
		Verb: func(stmt string) (int, bool) { return db.TxVerb("postgres", stmt), noTx(stmt) },
		InTx: func() (bool, error) { return s.held.PgConn().TxStatus() != 'I', nil },

		Answered: answered,
	}
	if s.caps.Transactions {
		c.Begin = "BEGIN"
	}
	if i, err := s.sc.Run(ctx, stmts, c); err != nil {
		return ctxErr(ctx, fmt.Errorf("%w\nStatement: %s", err, firstLine(stmts[min(i, len(stmts)-1)].Shown())))
	}
	return nil
}

func (s script) Close() error {
	s.held.pinned = false
	s.held.bad = s.held.bad || s.pool.resetSQL == "" // Vertica cannot undo what the dump set
	s.pool.put(s.held)
	s.parent.colMu.Lock()
	s.parent.cols = map[string][]string{} // the dump may have changed the tables
	s.parent.colMu.Unlock()
	s.parent.forgetAllDefinitions()
	return nil
}

func (s *pinned) Exec(ctx context.Context, stmt string, limit int) (*db.Result, error) {
	if res := db.NothingToRun(s.Caps().Lexer(), stmt); res != nil {
		return res, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.c == nil {
		return nil, errors.New("pinned session closed")
	}
	if s.session.c.ReadOnly && !db.IsReadOnly(s.Caps().Lexer(), stmt) {
		return nil, errReadOnly
	}
	if db.CopyFromStdin(stmt) {
		return nil, db.ErrCopyFromStdin
	}
	if s.c.IsClosed() {
		s.inTx.Store(false)
		return nil, db.ErrPinGone
	}
	if err := s.p.syncPath(ctx, s.c); err != nil {
		return nil, s.lost(err)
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
	s.escapes.Store(s.c.backslashEscapes())
	s.forgetDefinitions(stmt)
	if err != nil {
		err = s.lost(db.StatementError("postgres", stmt, withPosition(err, sql, stmt), answered))
	}
	s.inTx.Store(!s.c.IsClosed() && s.c.PgConn().TxStatus() != 'I') // pgx keeps the last status of a closed connection
	if err != nil {
		return nil, err
	}
	s.c.moved = s.c.moved || db.MovesNames("postgres", stmt)
	if trim > 0 && len(res.Rows) > trim {
		res.Rows, res.Truncated = res.Rows[:trim], true
		res.Affected = int64(trim) // the tag counted the wrapped statement, which asked for one row more
	}
	res.Duration = time.Since(start)
	return res, nil
}

// lost completes err when the connection broke on it. No other one takes its place: what was meant for the transaction
// would be saved on its own there.
func (s *pinned) lost(err error) error {
	if err == nil || !s.c.IsClosed() {
		return err
	}
	return db.PinLost(err, s.inTx.Swap(false))
}

// ExecCursor never leaves a result open: the connection holds the user's transaction and serves the next statement.
func (s *pinned) ExecCursor(ctx context.Context, stmt string, limit int) (*db.Result, db.Cursor, error) {
	res, err := s.Exec(ctx, stmt, limit)
	return res, nil, err
}

// InTx says whether the last statement left a transaction open (or failed and waiting for ROLLBACK). It does not wait for
// a statement that runs: the terminal asks on its UI loop.
func (s *pinned) InTx() bool { return s.inTx.Load() }

func (s *pinned) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.c != nil {
		s.c.pinned = false
		s.p.put(s.c) // closes the connection if a transaction is still open, which rolls it back
		s.c = nil
		s.inTx.Store(false)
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
		if s.session.c.ReadOnly && !st.ReadOnly && !db.IsReadOnly(s.Caps().Lexer(), st.Text) {
			return errReadOnly
		}
	}
	if err := noCopy(stmts); err != nil {
		return err
	}
	if s.c.IsClosed() {
		s.inTx.Store(false)
		return db.ErrPinGone
	}
	db.YieldCursors(db.CursorServer(s.session.c))
	defer s.forgetAllDefinitions()
	s.session.colMu.Lock()
	s.session.cols = map[string][]string{} // structure may change
	s.session.colMu.Unlock()
	if err := s.p.syncPath(ctx, s.c); err != nil {
		return s.lost(err)
	}
	idle := s.c.PgConn().TxStatus() == 'I'
	own := idle && wantTx(s.session.caps.Transactions, stmts)
	err := s.session.applyOn(ctx, s.c.Conn, own, stmts)
	return s.lost(autocommitError(err, idle && !own && s.c.IsClosed()))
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
		_, err := ex.Exec(ctx, "COMMIT")
		return db.CommitError(withHint(err), answered)
	}
	return nil
}
