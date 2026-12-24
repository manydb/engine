package mcp

import (
	"context"
	"errors"
	"fmt"
	"time"

	"manydb/internal/db"
)

const rolledBackNotice = "the call ended with a transaction still open, so it was rolled back: send BEGIN, the changes and COMMIT in one call to keep them"

// needsPin reports a call whose statements have to share one connection. With more than one statement they always do:
// what an earlier one left behind (a transaction, a setting, the last insert id) belongs to the later ones.
func needsPin(dialect string, stmts []db.Stmt) bool {
	return len(stmts) > 1 || db.OneConnection(dialect, stmts)
}

// poolOnly is a session that lends no connection.
type poolOnly struct{ db.Session }

// checkTx refuses, before anything is approved or run, a call that opens a transaction on a session that cannot keep
// one connection: each statement would be committed on its own and ROLLBACK would answer success.
func checkTx(sess db.Session, dialect string, stmts []db.Stmt) error {
	if _, ok := sess.(db.Pinner); ok {
		return nil
	}
	for _, st := range stmts {
		if db.TxVerb(dialect, st.Text) == 1 {
			return errors.New("this connection cannot hold a transaction open across statements, so nothing was run; send the statements without BEGIN and COMMIT, each is committed on its own")
		}
	}
	return nil
}

// runStatements runs the statements of one execute_query call and returns the last result. They share one connection
// when needsPin says so, and a transaction they leave open is rolled back: no later call can reach it. notice says that.
// Outside a transaction each statement is saved by itself, so an error says what became of the others (see halfWay).
func runStatements(ctx context.Context, sess db.Session, dialect string, stmts []db.Stmt, limit int) (last *db.Result, notice string, err error) {
	pn, ok := sess.(db.Pinner)
	if !ok || !needsPin(dialect, stmts) {
		last, at, err := runOn(ctx, sess, sess, dialect, stmts, limit)
		if err != nil {
			return nil, "", failedAt(sess, dialect, stmts, at, err, false, false)
		}
		return last, "", nil
	}
	p, err := pn.Pin(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("keep one connection for these statements: %w", err)
	}
	defer p.Close()
	last, at, err := runOn(ctx, sess, p, dialect, stmts, limit)
	ran := make([]string, 0, len(stmts))
	for _, st := range stmts[:min(at+1, len(stmts))] { // the one that failed too: a BEGIN that timed out may have reached the server
		ran = append(ran, st.Text)
	}
	// the call's own context may be over: that is one of the ways to get here
	bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	open := txOpen(bg, p, dialect, ran)
	stays := open && rollBack(bg, p, dialect)
	switch {
	case err != nil:
		return nil, "", failedAt(sess, dialect, stmts, at, err, open, stays)
	case stays:
		notice = rolledBackNotice + "; what it changed in a table without transactions (MyISAM) stays"
	case open:
		notice = rolledBackNotice
	}
	return last, notice, nil
}

// runOn runs stmts on on, which is sess or a connection lent by it. at is the place of the statement that failed, or their number.
func runOn(ctx context.Context, sess, on db.Session, dialect string, stmts []db.Stmt, limit int) (last *db.Result, at int, err error) {
	for i, st := range stmts {
		if last, err = on.Exec(ctx, st.Text, limit); err != nil {
			return nil, i, err
		}
		if on != sess && firstWord(dialect, st.Text) == "USE" && on.CurrentDatabase() != sess.CurrentDatabase() {
			// USE holds for the next calls, as it does when it is sent alone
			if err = sess.UseDatabase(ctx, on.CurrentDatabase()); err != nil {
				return nil, i, err
			}
		}
	}
	return last, len(stmts), nil
}

// implicitCommit are the statements before which MySQL and MariaDB commit the open transaction.
var implicitCommit = map[string]bool{"CREATE": true, "ALTER": true, "DROP": true, "TRUNCATE": true, "RENAME": true,
	"GRANT": true, "REVOKE": true, "LOCK": true, "ANALYZE": true, "OPTIMIZE": true, "REPAIR": true, "FLUSH": true}

// txOpen is whether the pinned session p holds an open transaction after ran: the server's answer where there is one,
// else what the statements say.
func txOpen(ctx context.Context, p db.Session, dialect string, ran []string) bool {
	if r, ok := p.(db.TxReporter); ok {
		return r.InTx()
	}
	if dialect == "mssql" { // BEGIN nests, and a procedure can leave a transaction open
		if r, err := p.Exec(ctx, "SELECT @@TRANCOUNT", 1); err == nil && len(r.Rows) == 1 && len(r.Rows[0]) == 1 {
			return fmt.Sprint(r.Rows[0][0]) != "0"
		}
	}
	open, always := false, false // always: autocommit is off, every statement opens a transaction
	for _, s := range ran {
		w, verb := firstWord(dialect, s), db.TxVerb(dialect, s)
		switch {
		case w == "SET" && verb != 0:
			always = verb == 1
			open = open && always // turning autocommit on commits
		case verb != 0:
			open = verb == 1
		case dialect == "sqlite" && w == "SAVEPOINT":
			open = true
		case dialect == "mysql" && implicitCommit[w]:
			open = false
		case always:
			open = true
		}
	}
	return open
}
