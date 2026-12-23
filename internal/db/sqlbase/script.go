package sqlbase

import (
	"context"
	"database/sql"
	"fmt"

	"manydb/internal/db"
)

// script is what a pinned backend that runs a file (see db.ForScript) keeps between its batches.
type script struct {
	*db.Script
	was map[string]string // SQLite: the settings before the file, by PRAGMA name
}

// scriptPragmas are the settings of a dump (sqlite3 .dump writes the first two) that would change later saves.
var scriptPragmas = []string{"foreign_keys", "writable_schema", "ignore_check_constraints", "legacy_alter_table"}

// alone are statements SQLite refuses or ignores inside a transaction.
var alone = map[string]bool{"PRAGMA": true, "ATTACH": true, "DETACH": true, "VACUUM": true}

func newScript(ctx context.Context, sc *db.Script, dialect string, c *sql.Conn) (*script, error) {
	s := &script{Script: sc, was: map[string]string{}}
	if dialect != "sqlite" {
		return s, nil
	}
	for _, p := range scriptPragmas {
		var v string
		if err := c.QueryRowContext(ctx, "PRAGMA "+p).Scan(&v); err != nil {
			return nil, fmt.Errorf("read %s: %w", p, err)
		}
		s.was[p] = v
	}
	return s, nil
}

// restore puts the settings back. The connection is not closed instead: an in-memory database lives on it, and so
// does what the user attached.
func (s *script) restore(c *sql.Conn) {
	if s.was["writable_schema"] != "" { // a dump writes virtual tables into sqlite_schema: read it again, or they are "no such table"
		c.ExecContext(context.Background(), "PRAGMA writable_schema = RESET")
	}
	for p, v := range s.was {
		c.ExecContext(context.Background(), "PRAGMA "+p+" = "+v)
	}
}

// runScript runs a batch of the file; without atomic a statement in it cannot run in a transaction.
func (b *SQLBackend) runScript(ctx context.Context, stmts []db.Statement, atomic bool) (int, error) {
	c := db.ScriptConn{
		Exec: func(ctx context.Context, text string) error {
			_, err := b.conn.ExecContext(ctx, text)
			return err
		},
		Answered: b.Opts.Answered,

		Stmt: func(i int) error { return b.runOne(ctx, b.conn, stmts, i) },
		Verb: func(stmt string) (int, bool) {
			return db.TxVerb(b.Opts.Dialect, stmt), b.Opts.Dialect == "sqlite" && alone[FirstWord(stmt)]
		},
	}
	if atomic {
		c.Begin = "BEGIN TRANSACTION"
	}
	if b.Opts.OpenTx != nil { // no query: the file's next statement may read @@ROWCOUNT
		c.InTx = func() (bool, error) { return b.askTx(), nil }
	} else if sp := b.Opts.Savepoint; sp != nil && sp.Open != "" {
		c.InTx = func() (open bool, err error) {
			err = b.conn.QueryRowContext(ctx, sp.Open).Scan(&open)
			return open, err
		}
	}
	return b.script.Run(ctx, stmts, c)
}
