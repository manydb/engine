package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// unknownOutcome is the error of a COMMIT, or of a statement that commits itself, that was sent and not answered: the
// connection broke or the time ran out before the server said whether the change is saved.
type unknownOutcome struct{ err error }

func (e *unknownOutcome) Error() string {
	return "no confirmation from the server, the changes may or may not be saved: " + e.err.Error()
}

func (e *unknownOutcome) Unwrap() error { return e.err }

// Unconfirmed marks err, the error of a COMMIT, as saying nothing about whether the transaction is saved.
func Unconfirmed(err error) error {
	if err == nil || OutcomeUnknown(err) {
		return err
	}
	return &unknownOutcome{err}
}

// OutcomeUnknown says whether err leaves open what became of a transaction. An error without this mark that comes from a
// transaction means that it was rolled back.
func OutcomeUnknown(err error) bool {
	var u *unknownOutcome
	return errors.As(err, &u)
}

// CommitError is the error of a COMMIT. answered says whether an error is the server's own refusal, which rolls back (a
// deferred constraint); any other error leaves the outcome unknown. nil = the engine runs in this process and always answers.
func CommitError(err error, answered func(error) bool) error {
	if err == nil {
		return nil
	}
	return checked(fmt.Errorf("commit: %w", err), answered)
}

func checked(err error, answered func(error) bool) error {
	if answered == nil || answered(err) || errors.Is(err, sql.ErrTxDone) { // ErrTxDone: rolled back before the COMMIT was sent
		return err
	}
	return Unconfirmed(err)
}

// ErrPinGone is the answer to a statement on a pinned connection that was lost before: nothing was sent.
var ErrPinGone = errors.New("this was not run: the pinned connection was lost, and an open transaction on it was rolled back; if the tab is still pinned, unpin it to get a new connection")

// PinLost adds to err, on which a pinned connection broke, what went with the connection. inTx: a transaction was open.
// A COMMIT without an answer says that itself.
func PinLost(err error, inTx bool) error {
	switch {
	case err == nil || errors.Is(err, ErrPinGone) || OutcomeUnknown(err):
		return err
	case inTx:
		return fmt.Errorf("%w (the connection is lost, and the open transaction with it: it is rolled back)", err)
	}
	return fmt.Errorf("%w (the pinned connection is lost, and its settings and temporary tables with it)", err)
}

// StatementError is the error of a statement someone wrote: that of a COMMIT is marked like CommitError does.
func StatementError(dialect, stmt string, err error, answered func(error) bool) error {
	if err == nil || !IsCommit(dialect, stmt) {
		return err
	}
	return checked(err, answered)
}

// CommitTx commits tx, which was started with ctx.
func CommitTx(ctx context.Context, tx interface{ Commit() error }, answered func(error) bool) error {
	if err := ctx.Err(); err != nil { // database/sql rolls back and sends no COMMIT
		tx.Commit()
		return fmt.Errorf("commit: %w", err)
	}
	return CommitError(tx.Commit(), answered)
}

// IsCommit says whether stmt ends a transaction by saving it.
func IsCommit(dialect, stmt string) bool {
	w := upper(scan(dialect, stmt))
	return len(w) > 0 && (w[0] == "COMMIT" || w[0] == "END") && TxVerb(dialect, stmt) < 0
}

// CancelNote is what a page has to add to "cancelled" when the answer of the statement arrives after all: that a write is
// saved, or may be. inTx: an open transaction decides that later, unless the statement commits by itself. "" = nothing to add.
func CancelNote(dialect, stmt string, inTx bool, err error) string {
	switch {
	case OutcomeUnknown(err):
		return "The statement may have been saved all the same: " + err.Error()
	case err == nil && IsCommit(dialect, stmt):
		return "The COMMIT had finished before the cancel reached the server: the transaction is saved."
	case err == nil && (!inTx || CommitsItself(dialect, stmt)) && !IsReadOnly(dialect, stmt) && TxVerb(dialect, stmt) == 0:
		return "The statement had finished before the cancel reached the server: what it changed is saved."
	}
	return ""
}
