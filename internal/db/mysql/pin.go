package mysql

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

var _ db.Pinner = (*session)(nil)

// Pin returns a session on a pool of exactly one connection, so BEGIN, SET and temp tables carry over
// between Exec calls (see db.Pinner). Close closes that connection, which rolls back an open transaction.
func (s *session) Pin(ctx context.Context) (db.Session, error) {
	s.mu.RLock()
	name := s.dbname
	p := &session{conn: s.conn, dial: s.dial, caps: s.caps, dbname: name, info: s.info, maria: s.maria,
		cols: map[string][]string{}, versioned: map[string]bool{}, pinned: true}
	s.mu.RUnlock()
	pool, err := p.openPool(ctx, name) // on p, so the pinned flag installs the single-connection guard
	if err != nil {
		return nil, err
	}
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(1)
	pool.SetConnMaxIdleTime(0) // never recycle: the connection holds the session state
	p.pool, p.opened = pool, p.Caps().Strings
	if sc := db.ScriptOf(ctx); sc != nil {
		return script{pinned{p}, s, sc}, nil
	}
	return pinned{p}, nil
}

// script is the connection of a dump (see db.ForScript). What the dump sets, its USE included, holds for all of its
// batches and ends with the connection.
type script struct {
	pinned
	parent *session
	sc     *db.Script
}

// conditional is the start of a comment whose text the server runs: /*!40101 SET … */
var conditional = regexp.MustCompile(`/\*M?!\d*`)

// verb is db.TxVerb for a dump. DDL and LOCK TABLES commit what is open. SET autocommit = 0 does not count as a BEGIN:
// shortcut: each batch is still committed, so a later ROLLBACK in such a file undoes its own batch only.
func verb(stmt string) (int, bool) {
	switch text := conditional.ReplaceAllString(stmt, ""); sqlbase.FirstWord(text) {
	case "SET":
		return 0, false
	case "CREATE", "ALTER", "DROP", "RENAME", "TRUNCATE", "LOCK":
		return -1, true
	}
	return db.TxVerb("mysql", stmt), false
}

func (s script) Apply(ctx context.Context, stmts []db.Statement) error {
	for _, st := range stmts {
		if s.conn.ReadOnly && !st.ReadOnly && !db.IsReadOnly(s.Caps().Lexer(), st.Text) {
			return errReadOnly
		}
	}
	db.YieldCursors(db.CursorServer(s.conn))
	i, err := s.sc.Run(ctx, stmts, db.ScriptConn{
		Begin: "BEGIN",
		Exec: func(ctx context.Context, text string) error {
			_, err := s.db().ExecContext(ctx, text)
			return err
		},
		Stmt: func(i int) error { return applyOne(ctx, s.db(), stmts, i) },
		Verb: verb,

		Answered: answered,
	})
	if err != nil {
		i = min(i, len(stmts)-1)
		return fmt.Errorf("statement %d (%s): %w", i+1, stmts[i].Shown(), err)
	}
	return nil
}

func (s script) Close() error {
	s.parent.mu.Lock()
	s.parent.cols, s.parent.versioned = map[string][]string{}, map[string]bool{} // the dump may have changed the tables
	s.parent.mu.Unlock()
	return s.pinned.Close()
}

type pinned struct{ *session }

func (s pinned) InTx() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.tx.Open
}

// UseDatabase runs USE on the one connection; reopening the pool would drop the pinned state.
func (s pinned) UseDatabase(ctx context.Context, name string) error {
	if _, err := s.query(ctx, "USE `"+strings.ReplaceAll(name, "`", "``")+"`", nil, 0); err != nil {
		return err
	}
	s.mu.Lock()
	s.dbname, s.cols, s.versioned = name, map[string][]string{}, map[string]bool{}
	s.mu.Unlock()
	return nil
}

// Exec answers USE on the pinned connection; session.Exec would call the unpinned UseDatabase and swap the pool.
func (s pinned) Exec(ctx context.Context, stmt string, limit int) (*db.Result, error) {
	if name, ok := db.UseTarget(stmt); ok {
		start := time.Now()
		if err := s.UseDatabase(ctx, name); err != nil {
			return nil, err
		}
		return &db.Result{Message: "Database changed", Duration: time.Since(start)}, nil
	}
	res, err := s.session.Exec(ctx, stmt, limit)
	if db.ChangesObjects("mysql", stmt) {
		s.forgetCols()
	}
	return res, err
}

func (s pinned) forgetCols() {
	s.mu.Lock()
	s.cols = map[string][]string{}
	s.mu.Unlock()
}

// ExecCursor never leaves a result open: the connection holds the user's transaction and serves the next statement.
func (s pinned) ExecCursor(ctx context.Context, stmt string, limit int) (*db.Result, db.Cursor, error) {
	res, err := s.Exec(ctx, stmt, limit)
	return res, nil, err
}

// Atomic is db.AtomicSession, see Apply.
func (s pinned) Atomic([]db.Statement) bool { return false }

// Apply runs the statements on the pinned connection as they are.
// shortcut: no BEGIN of its own (it would implicitly commit the user's open transaction), so a failure
// midway leaves the earlier statements to the user's transaction, or applied under autocommit.
func (s pinned) Apply(ctx context.Context, stmts []db.Statement) error {
	for _, st := range stmts {
		if isDDL(st.Text) {
			return errors.New("structure changes are DDL, which MySQL commits implicitly together with your open transaction: release the pin first")
		}
	}
	db.YieldCursors(db.CursorServer(s.conn))
	if s.multibyte() && !strings.Contains(s.opened, db.LexMultibyte) {
		return errMultibyte
	}
	for i, st := range stmts {
		if s.conn.ReadOnly && !st.ReadOnly && !db.IsReadOnly(s.Caps().Lexer(), st.Text) {
			return errReadOnly
		}
		if err := applyOne(ctx, s.db(), stmts, i); err != nil {
			s.putBackMode(ctx, stmts[:i+1])
			if i > 0 && errors.Is(err, db.ErrRowGone) {
				err = fmt.Errorf("%w (the %d before it were sent: roll back your transaction to undo them)", err, i)
			}
			var me *gomysql.MySQLError
			gone := s.InTx() && errors.As(err, &me) && me.Number == 1213 || !errors.Is(err, db.ErrRowGone) && !answered(err) // a deadlock or a lost connection takes the open transaction with it
			err = s.lost(fmt.Errorf("statement %d (%s): %w", i+1, st.Shown(), err), st.Text)
			if gone {
				return err
			}
			return db.StoppedAt(i, err)
		}
	}
	// An open transaction keeps others from changing the tables it wrote to, so the next batch of an import need not ask
	// for their columns again.
	if !s.InTx() || slices.ContainsFunc(stmts, func(st db.Statement) bool { return db.ChangesObjects("mysql", st.Text) }) {
		s.forgetCols()
	}
	return nil
}
