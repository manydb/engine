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
func runStatements(ctx context.Context, sess db.Session, dialect string, stmts []db.Stmt, limit int) (last *db.Result, notice string, err error) {
	on := sess
	var ran []string
	if pn, ok := sess.(db.Pinner); ok && needsPin(dialect, stmts) {
		p, perr := pn.Pin(ctx)
		if perr != nil {
			return nil, "", fmt.Errorf("keep one connection for these statements: %w", perr)
		}
		on = p
		defer func() {
			defer p.Close()
			// the call's own context may be over: that is one of the ways to get here
			bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if !txOpen(bg, p, dialect, ran) {
				return
			}
			p.Exec(bg, "ROLLBACK", 0) // Close ends the transaction too when this fails
			if err != nil {
				err = fmt.Errorf("%w (the call's open transaction was rolled back)", err)
				return
			}
			notice = rolledBackNotice
		}()
	}
	for _, st := range stmts {
		ran = append(ran, st.Text) // before it runs: a BEGIN that timed out may have reached the server
		if last, err = on.Exec(ctx, st.Text, limit); err != nil {
			return nil, "", err
		}
		if on != sess && firstWord(dialect, st.Text) == "USE" && on.CurrentDatabase() != sess.CurrentDatabase() {
			// USE holds for the next calls, as it does when it is sent alone
			if err = sess.UseDatabase(ctx, on.CurrentDatabase()); err != nil {
				return nil, "", err
			}
		}
	}
	return last, "", nil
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
