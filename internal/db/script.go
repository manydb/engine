package db

import (
	"context"
	"strings"
)

// Script is what a file of statements did so far on the one connection it runs on. The file's own BEGIN … COMMIT can
// span the batches it is sent in; around the statements outside of it each batch has a transaction of ours.
type Script struct {
	Open  bool  // the file's own transaction is open
	Kept  int64 // statements that stay, whatever comes next
	Since int64 // statements in the open transaction, its BEGIN included

	implicit bool // SET IMPLICIT_TRANSACTIONS ON: the server opens the file's transactions, ours would nest in them
}

type scriptKey struct{}

// ForScript asks Pin for a connection that runs a whole script, such as a SQL dump, and not the statements of a user
// who may have a transaction open there: Apply then takes structure changes too, and keeps sc up to date.
func ForScript(ctx context.Context, sc *Script) context.Context {
	return context.WithValue(ctx, scriptKey{}, sc)
}

// ScriptOf is for the drivers' Pin; nil = the connection is for a user.
func ScriptOf(ctx context.Context) *Script {
	sc, _ := ctx.Value(scriptKey{}).(*Script)
	return sc
}

// ScriptConn is what Script.Run needs from a driver.
type ScriptConn struct {
	Begin string                                       // starts a transaction of ours, "" = the batch runs without one
	Exec  func(ctx context.Context, text string) error // Begin, COMMIT, ROLLBACK
	Stmt  func(i int) error                            // runs stmts[i]
	// Verb is TxVerb, and whether a statement must not run in a transaction of ours.
	Verb func(stmt string) (verb int, alone bool)
	InTx func() (bool, error) // asks the server for an open transaction; nil = Verb tells
	// Answered is for CommitError.
	Answered func(err error) bool
}

// Run runs a batch of the file. It returns how many statements ran before an error.
func (s *Script) Run(ctx context.Context, stmts []Statement, c ScriptConn) (int, error) {
	ours, n := false, int64(0)
	undo := func() {
		if ours {
			c.Exec(context.Background(), "ROLLBACK")
		}
	}
	commit := func() error {
		if !ours {
			return nil
		}
		if err := c.Exec(ctx, "COMMIT"); err != nil {
			undo()
			return CommitError(err, c.Answered)
		}
		s.Kept += n
		ours, n = false, 0
		return nil
	}
	for i, st := range stmts {
		verb, alone := c.Verb(st.Text)
		if verb != 0 || alone {
			if err := commit(); err != nil {
				return i, err
			}
		} else if !ours && !s.Open && !s.implicit && c.Begin != "" {
			if err := c.Exec(ctx, c.Begin); err != nil {
				return i, err
			}
			ours = true
		}
		if err := c.Stmt(i); err != nil {
			undo()
			return i, StatementError("", st.Text, err, c.Answered)
		}
		if ours {
			n++
			continue
		}
		word := ""
		if w := scan("", st.Text); verb != 0 && len(w) > 0 {
			word = strings.ToUpper(w[0].s)
		}
		s.implicit = s.implicit || verb == 1 && word == "SET"
		open := s.Open
		if verb != 0 {
			open = verb == 1
		}
		if c.InTx != nil && (verb != 0 || s.implicit) {
			var err error
			if open, err = c.InTx(); err != nil {
				return i, err
			}
		}
		switch {
		case open:
			s.Since++
		case word == "ROLLBACK" || word == "ABORT":
			s.Since = 0
		default:
			s.Kept += s.Since + 1
			s.Since = 0
		}
		s.Open = open
	}
	return len(stmts), commit()
}
