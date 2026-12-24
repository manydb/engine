package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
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

// partlyApplied is the error of a commit that broke off on an engine that takes nothing back: the statements done, by their
// place in the commit, are saved.
type partlyApplied struct {
	err  error
	done []int
}

func (e *partlyApplied) Error() string { return e.err.Error() }

func (e *partlyApplied) Unwrap() error { return e.err }

// PartlyApplied marks err, the error of a commit, as leaving the statements done saved.
func PartlyApplied(err error, done []int) error {
	if err == nil || len(done) == 0 {
		return err
	}
	return &partlyApplied{err, done}
}

// StoppedAt is PartlyApplied for a commit whose statements ran in order up to stmts[i].
func StoppedAt(i int, err error) error {
	done := make([]int, i)
	for j := range done {
		done[j] = j
	}
	return PartlyApplied(err, done)
}

// FailedAt is StoppedAt when the driver knows what err, the error of stmts[i], means. answered: the server refused the statement
// and did nothing of it, so that nothing at all is saved when it was the first. Otherwise nobody knows whether it is saved.
func FailedAt(i int, err error, answered bool) error {
	switch {
	case !answered:
		return StoppedAt(i, Unconfirmed(err))
	case i == 0:
		return NothingSaved(err)
	}
	return StoppedAt(i, err)
}

// Done is the places of the statements that are saved after a commit that ended with err, as far as the driver knows them.
func Done(err error) map[int]bool {
	var p *partlyApplied
	if !errors.As(err, &p) {
		return nil
	}
	done := make(map[int]bool, len(p.done))
	for _, i := range p.done {
		done[i] = true
	}
	return done
}

// SavedChanges says for each change that stmts were planned from whether it is saved, after a commit that ended with err.
// nil: none is, or it is not known. A change is saved when all of its statements are.
func SavedChanges(stmts []Statement, err error) []bool {
	done := Done(err)
	if done == nil {
		return nil
	}
	n := 0
	for _, st := range stmts {
		if st.Change == 0 {
			return nil
		}
		n = max(n, st.Change)
	}
	saved, some := make([]bool, n), false
	for i := range saved {
		saved[i] = true
	}
	for i, st := range stmts {
		saved[st.Change-1] = saved[st.Change-1] && done[i]
	}
	for _, s := range saved {
		some = some || s
	}
	if !some {
		return nil
	}
	return saved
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

// AtomicSession is a session that knows which batches its Apply rolls back as a whole. The engine's own rules decide:
// a CREATE TABLE is undone with the rest on PostgreSQL and SQLite, and commits by itself on MySQL and Oracle.
type AtomicSession interface {
	Atomic(stmts []Statement) bool
}

// Atomic says whether stmts leave nothing behind on sess when one of them fails.
func Atomic(sess Session, stmts []Statement) bool {
	if a, ok := sess.(AtomicSession); ok {
		return a.Atomic(stmts)
	}
	return sess.Caps().Transactions && !ChangesSchema(stmts)
}

var schemaWords = []string{"CREATE", "ALTER", "DROP", "RENAME", "TRUNCATE", "VACUUM", "REFRESH", "CLUSTER"}

// ChangesSchema reports a batch with a statement that many engines run outside a transaction.
func ChangesSchema(stmts []Statement) bool {
	for _, st := range stmts {
		f := strings.Fields(strings.ToUpper(st.Text))
		if len(f) > 0 && slices.Contains(schemaWords, f[0]) {
			return true
		}
	}
	return false
}

type nothingSaved struct{ error }

func (e nothingSaved) Unwrap() error { return e.error }

// NothingSaved marks err, the error of a batch that is not atomic, as one that came before anything was changed.
func NothingSaved(err error) error { return nothingSaved{err} }

// MayBePartial says whether a part of stmts may be saved after sess.Apply answered err. Both UIs tell the user so.
// What the driver saw goes before what the engine can do: Redis runs a batch as one and goes on after a command that failed.
func MayBePartial(sess Session, stmts []Statement, err error) bool {
	return errors.As(err, new(*partlyApplied)) || !Atomic(sess, stmts) && !errors.As(err, new(nothingSaved))
}

// TakeBack ends a batch on an engine that commits each statement by itself: stmts[i] failed with err, and the ones before it are
// done. Those with an Undo are taken back, the last one first, so that a refused constraint does not cost the table the one it
// was to replace. The error says what stays, and how to put back what could not be. run nil: it is not known what the server
// did, so nothing is sent.
func TakeBack(stmts []Statement, i int, err error, run func(undo string) error) error {
	var stay []int
	var lost []string
	for j := i - 1; j >= 0; j-- {
		undo := stmts[j].Undo
		if undo != "" && run != nil {
			e := run(undo)
			if e == nil {
				continue
			}
			undo += ";  -- " + strings.Join(strings.Fields(e.Error()), " ")
		} else if undo != "" {
			undo += ";"
		}
		if stay = append(stay, j); undo != "" {
			lost = append(lost, undo)
		}
	}
	if i == 0 {
		return NothingSaved(fmt.Errorf("%w (nothing was changed)", err))
	}
	if len(stay) == 0 {
		return NothingSaved(fmt.Errorf("%w (what was done before it is taken back: nothing was changed)", err))
	}
	slices.Reverse(stay)
	text := fmt.Sprintf("%d of %d statements were already applied and stay applied", len(stay), len(stmts))
	if n := i - len(stay); n > 0 {
		text += fmt.Sprintf("; %d more taken back", n)
	}
	if len(lost) > 0 {
		text += "; to undo them, run:\n" + strings.Join(lost, "\n")
	}
	return PartlyApplied(fmt.Errorf("%w (%s)", err, text), stay)
}

// CanTakeBack says whether one of stmts has an Undo.
func CanTakeBack(stmts []Statement) bool {
	return slices.ContainsFunc(stmts, func(st Statement) bool { return st.Undo != "" })
}

// UndoTime is how long one Undo may take: a constraint that is put back reads the whole table.
const UndoTime = 5 * time.Minute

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
