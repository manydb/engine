package mcp

import (
	"context"
	"fmt"

	"manydb/internal/db"
)

// refuseSideEffect is the error for a read that uses a function that changes state or reaches outside the database, in
// its text or inside a view or function it uses, or for which that cannot be known. where ends the message.
func refuseSideEffect(ctx context.Context, sess db.Session, stmt, where string) error {
	fn, err := db.SideEffectReached(ctx, sess, stmt)
	if err != nil {
		return fmt.Errorf("%w; that is not allowed in %s", err, where)
	}
	if fn != "" {
		return fmt.Errorf("%s is not allowed in %s", fn, where)
	}
	return nil
}

// PluginSideEffect is refuseSideEffect for the plugin hosts.
func PluginSideEffect(ctx context.Context, sess db.Session, stmt string) error {
	return refuseSideEffect(ctx, sess, stmt, "a plugin query")
}

// ReadOnlyTx returns the session read-only statements must run on, and a func that releases it. A connection
// marked read_only is already enforced by the server for the dialects in serverReadOnly; otherwise the session must be able to pin one connection
// (db.Pinner) and the dialect must have a read-only transaction. Without both it refuses: the keyword filter
// alone cannot stop a SELECT that calls a side-effecting function.
func ReadOnlyTx(ctx context.Context, sess db.Session, dialect string, connReadOnly bool) (db.Session, func(), error) {
	_, pins := sess.(db.Pinner)
	if connReadOnly && serverReadOnly[dialect] && (pins || dialect != "sqlite") { // libSQL and D1 speak SQLite over HTTP: no file to open read-only
		return sess, func() {}, nil
	}
	begin := readOnlyBegin[dialect]
	pn, ok := sess.(db.Pinner)
	// Vertica reports the postgres dialect but has no transactions, so BEGIN READ ONLY would fail there.
	if !ok || begin == "" || !sess.Caps().Transactions {
		return nil, nil, fmt.Errorf("read-only queries cannot be enforced read-only on this %s connection (no server-side read-only mode or transaction)", dialect)
	}
	p, err := pn.Pin(ctx)
	if err != nil {
		return nil, nil, err
	}
	if _, err := p.Exec(ctx, begin, 0); err != nil {
		p.Close()
		return nil, nil, err
	}
	end := readOnlyEnd[dialect]
	if end == "" {
		end = "ROLLBACK"
	}
	return p, func() {
		p.Exec(context.Background(), end, 0)
		p.Close()
	}, nil
}

// checkedReads checks each statement again as it is sent: a board's variables are in it only then.
type checkedReads struct {
	db.Session
	on db.Session // looks the definitions up, outside the transaction the reads run in
}

func (c checkedReads) Exec(ctx context.Context, stmt string, limit int) (*db.Result, error) {
	if err := refuseSideEffect(ctx, c.on, stmt, "a read-only query"); err != nil {
		return nil, err
	}
	return c.Session.Exec(ctx, stmt, limit)
}
