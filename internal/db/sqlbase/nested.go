package sqlbase

import (
	"context"
	"database/sql"
	"fmt"
)

// Savepoint is how a batch on a pinned connection joins the transaction the user opened there: BEGIN fails inside one,
// and the batch still has to be undone alone when one of its statements fails.
type Savepoint struct {
	Open     string // a query for 1 while a transaction is open; "" = Set works without one too, and then starts it
	Set      string
	Release  string // "" = nothing to do
	Rollback string
}

// batchTx is a *sql.Tx, or a savepoint inside the user's transaction.
type batchTx interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	Commit() error
	Rollback() error
}

type savepoint struct {
	*sql.Conn
	sp *Savepoint
}

func (s savepoint) Commit() error {
	if s.sp.Release == "" {
		return nil
	}
	_, err := s.ExecContext(context.Background(), s.sp.Release)
	if err != nil {
		s.Rollback() // SQLite: a busy database leaves the transaction open
	}
	return err
}

func (s savepoint) Rollback() error {
	_, err := s.ExecContext(context.Background(), s.sp.Rollback)
	return err
}

// begin starts the transaction of a batch; the caller holds b.mu when the backend is pinned.
func (b *SQLBackend) begin(ctx context.Context) (batchTx, error) {
	if !b.pinned {
		return b.DB.BeginTx(ctx, nil)
	}
	sp := b.Opts.Savepoint
	if sp == nil {
		return b.conn.BeginTx(ctx, nil)
	}
	if sp.Open != "" {
		var open bool
		if err := b.conn.QueryRowContext(ctx, sp.Open).Scan(&open); err != nil {
			return nil, fmt.Errorf("look for an open transaction: %w", err)
		}
		if !open {
			return b.conn.BeginTx(ctx, nil)
		}
	}
	if _, err := b.conn.ExecContext(ctx, sp.Set); err != nil {
		return nil, err
	}
	return savepoint{b.conn, sp}, nil
}
