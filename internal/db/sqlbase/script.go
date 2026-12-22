package sqlbase

import (
	"context"
	"database/sql"
	"fmt"

	"manydb/internal/db"
)

// script is what a pinned backend that runs a file (see db.ForScript) keeps between its batches.
type script struct {
	open bool              // the file's own BEGIN is open
	was  map[string]string // SQLite: the settings before the file, by PRAGMA name
}

// scriptPragmas are the settings of a dump (sqlite3 .dump writes the first two) that would change later saves.
var scriptPragmas = []string{"foreign_keys", "writable_schema", "ignore_check_constraints", "legacy_alter_table"}

// alone are statements SQLite refuses or ignores inside a transaction.
var alone = map[string]bool{"PRAGMA": true, "ATTACH": true, "DETACH": true, "VACUUM": true}

func newScript(ctx context.Context, dialect string, c *sql.Conn) (*script, error) {
	s := &script{was: map[string]string{}}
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

// runScript runs a batch of a file. Statements outside the file's own transaction share one of ours, which ends at
// the file's BEGIN and around statements that need to be alone; the file's transaction can span batches.
func (b *SQLBackend) runScript(ctx context.Context, stmts []db.Statement) (int, error) {
	own := false
	for i, st := range stmts {
		verb := db.TxVerb(b.Opts.Dialect, st.Text)
		out := verb != 0 || alone[FirstWord(st.Text)]
		if own && out {
			if _, err := b.conn.ExecContext(ctx, "COMMIT"); err != nil {
				b.conn.ExecContext(context.Background(), "ROLLBACK")
				return i, fmt.Errorf("commit: %w", err)
			}
			own = false
		}
		if !own && !out && !b.script.open {
			if _, err := b.conn.ExecContext(ctx, "BEGIN"); err != nil {
				return i, fmt.Errorf("begin: %w", err)
			}
			own = true
		}
		if err := b.runOne(ctx, b.conn, stmts, i); err != nil {
			if own {
				b.conn.ExecContext(context.Background(), "ROLLBACK")
			}
			return i, err
		}
		if verb != 0 {
			b.script.open = verb == 1
		}
	}
	if own {
		if _, err := b.conn.ExecContext(ctx, "COMMIT"); err != nil {
			b.conn.ExecContext(context.Background(), "ROLLBACK")
			return len(stmts) - 1, fmt.Errorf("commit: %w", err)
		}
	}
	return len(stmts), nil
}

// scriptSession says whether the file's own transaction is open (db.TxReporter).
type scriptSession struct {
	*Session
	b *SQLBackend
}

func (s scriptSession) InTx() bool {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	return s.b.script.open
}
