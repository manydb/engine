package mcp

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"time"

	"manydb/internal/db"
	"manydb/internal/guard"
)

// fate is what became of a statement of a call that failed.
type fate int

const (
	ran    fate = iota // it ran, and it only reads or sets something for the rest of the call
	saved              // it is saved
	undone             // a transaction took it back
	unsure             // it may be saved or not
	notRun
)

// halfWay is the error of a call of several statements, one of which failed: a client that sends the call again must know
// what of it is saved already.
type halfWay struct {
	err   error // the server's
	at    int   // the place of the statement that failed
	stmt  string
	fates []fate // of every statement; that of the one that failed is unsure, undone or notRun (it did nothing)
	why   string // more about it, "" = nothing
	reads bool   // the server ran the call in its read-only mode
	stays bool   // the statement that failed may have changed something before
}

func (h *halfWay) Unwrap() error { return h.err }
func (h *halfWay) Error() string { return h.text(true, 0) }

// text is the message. The activity log has the statement already and hides its literals, so it takes it without.
// limit cuts the server's part, so that what follows it is always there; 0 = whole.
func (h *halfWay) text(stmt bool, limit int) string {
	msg := h.err.Error()
	if limit > 0 {
		msg = sizedText(msg, limit)
	}
	which := ""
	if stmt {
		which = " (" + h.stmt + ")"
	}
	return fmt.Sprintf("statement %d of %d failed%s: %s\n%s", h.at+1, len(h.fates), which, msg, h.outcome())
}

// numbers lists the statements of fate f, the first one is 1: "1-2, 4". The one that failed is only in the list of unsure.
func (h *halfWay) numbers(f fate) (list string, n int) {
	var parts []string
	is := func(i int) bool { return i < len(h.fates) && h.fates[i] == f && (i != h.at || f == unsure) }
	for i := 0; i < len(h.fates); i++ {
		if !is(i) {
			continue
		}
		from := i
		for is(i + 1) {
			i++
		}
		n += i - from + 1
		if parts = append(parts, fmt.Sprint(from+1)); i > from {
			parts[len(parts)-1] += fmt.Sprintf("-%d", i+1)
		}
	}
	return strings.Join(parts, ", "), n
}

// outcome says in sentences what became of the statements.
func (h *halfWay) outcome() string {
	var out []string
	say := func(f fate, one, many string) bool {
		list, n := h.numbers(f)
		switch {
		case n == 1:
			out = append(out, "Statement "+list+" "+one)
		case n > 1:
			out = append(out, "Statements "+list+" "+many)
		}
		return n > 0
	}
	sure := !say(saved, "is saved: do not send it again.", "are saved: do not send them again.")
	sure = !say(unsure, "may or may not be saved: look before you send it again.", "may or may not be saved: look before you send them again.") && sure
	list, _ := h.numbers(ran)
	if sure && !h.stays && (list == "" || h.reads) {
		out = append(out, "Nothing was saved.")
	}
	say(undone, "was in a transaction that was rolled back.", "were in a transaction that was rolled back.")
	if h.reads {
		say(ran, "ran before it.", "ran before it.")
	} else { // a function that it calls may do more
		say(ran, "ran, and by its words it saves nothing.", "ran, and by their words they save nothing.")
	}
	say(notRun, "was not run.", "were not run.")
	if h.why != "" {
		out = append(out, h.why)
	}
	return strings.Join(out, " ")
}

// fields is the same for a program to read.
func (h *halfWay) fields(limit int) map[string]any {
	out := map[string]any{"statements": len(h.fates), "ran": h.at, "failed_statement": h.at + 1, "failed_sql": h.stmt, "error": sizedText(h.err.Error(), limit), "outcome": h.outcome()}
	for name, f := range map[string]fate{"saved": saved, "rolled_back": undone, "not_confirmed": unsure, "not_run": notRun} {
		out[name], _ = h.numbers(f)
	}
	return out
}

// failedAt makes the error of stmts[at] say what became of the others. open: the call's transaction was open when it failed
// and is rolled back now; stays: the server could not take all of that back. A call of one statement has no others.
func failedAt(sess db.Session, dialect string, stmts []db.Stmt, at int, err error, open, stays bool) error {
	if len(stmts) < 2 {
		if open {
			err = fmt.Errorf("%w (the call's open transaction was rolled back)", err)
		}
		return err
	}
	lexer := sess.Caps().Lexer()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second) // the call's own may be over
	defer cancel()
	h := &halfWay{err: err, at: at, stmt: shortLine(stmts[at].Text), fates: make([]fate, len(stmts))}
	for i := at; i < len(stmts); i++ {
		h.fates[i] = notRun
	}
	writes := func(st db.Stmt) bool {
		if !db.IsReadOnly(lexer, st.Text) {
			return db.TxVerb(dialect, st.Text) == 0 && !ofTheCall(dialect, st.Text)
		}
		return at <= 50 && mayWrite(ctx, sess, dialect, st.Text) != "" // a SELECT that calls a function; each asks the catalog
	}
	settle := func(from, to int, f fate) { // the statements of one transaction
		if f == saved && !slices.ContainsFunc(stmts[from:to], writes) {
			f = ran
		}
		for i := from; i < to; i++ {
			h.fates[i] = f
		}
	}
	each := func(from, to int, f fate) { // statements that are saved one by one
		for i := from; i < to; i++ {
			if h.fates[i] = ran; writes(stmts[i]) {
				h.fates[i] = f
			}
		}
	}
	begun, alone := -1, 0 // where the open transaction began, and the first statement since the last one that saves itself
	var tx db.TxTrack
	for i, st := range stmts[:at] {
		was := tx.Open
		tx.Ran(dialect, st.Text, true, true)
		switch {
		case !was && tx.Open:
			each(alone, i, saved)
			begun = i
		case was && !tx.Open:
			f := undone
			if db.TxVerb(dialect, st.Text) >= 0 || db.IsCommit(dialect, st.Text) || firstWord(dialect, st.Text) == "SET" {
				f = saved
			}
			settle(begun, i+1, f)
			begun, alone = -1, i+1
		}
	}
	failing := stmts[at].Text
	lost := unanswered(err)
	switch {
	case begun < 0 && open: // a procedure or a savepoint opened it, so where it began is not known
		each(alone, at, unsure)
	case begun < 0:
		each(alone, at, saved)
		switch {
		case db.IsReadOnly(lexer, failing):
		case lost:
			h.fates[at] = unsure
		case slices.Contains([]string{"mongo", "clickhouse", "elastic"}, dialect):
			h.stays, h.why = true, fmt.Sprintf("If statement %d changed something before it failed, that stays.", at+1)
		}
	case db.OutcomeUnknown(err), lost && db.CommitsItself(dialect, failing):
		settle(begun, at+1, unsure)
	case !open && db.CommitsItself(dialect, failing):
		settle(begun, at, saved)
		h.why = fmt.Sprintf("Statement %d ended the transaction before it failed.", at+1)
	case stays:
		settle(begun, at+1, unsure)
		h.why = "The transaction was rolled back, but it changed a table without transactions (MyISAM), and that stays."
	default:
		settle(begun, at+1, undone)
	}
	if slices.ContainsFunc(stmts[:at], func(st db.Stmt) bool { return ofTheCall(dialect, st.Text) }) {
		h.why = strings.TrimSpace(h.why + " What the call set on its connection (a setting, a temporary table) is gone.")
	}
	return h
}

// ofTheCall: the statement leaves something on the connection of the call only, which the next call has to do again.
func ofTheCall(dialect, stmt string) bool {
	if dialect == "redis" { // SET writes a key there
		return false
	}
	switch firstWord(dialect, stmt) {
	case "SET":
		return db.TxVerb(dialect, stmt) == 0
	case "CREATE", "DECLARE", "PREPARE":
		return db.ChangesSession(dialect, stmt)
	}
	return false
}

// failedRead is failedAt for statements that ran in the server's read-only mode.
func failedRead(stmts []db.Stmt, at int, err error) error {
	if len(stmts) < 2 {
		return err
	}
	h := &halfWay{err: err, at: at, stmt: shortLine(stmts[at].Text), fates: make([]fate, len(stmts)), reads: true}
	for i := at; i < len(stmts); i++ {
		h.fates[i] = notRun
	}
	return h
}

// unanswered: the statement may have reached the server, and its answer did not come.
func unanswered(err error) bool {
	var ne net.Error
	return db.OutcomeUnknown(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, driver.ErrBadConn)
}

// rollBack ends the open transaction of p. stays: the server kept what it changed in a table without transactions.
func rollBack(ctx context.Context, p db.Session, dialect string) (stays bool) {
	if _, err := p.Exec(ctx, "ROLLBACK", 0); err != nil || dialect != "mysql" { // Close ends the transaction too when this fails
		return false
	}
	res, err := guard.Unwrap(p).Exec(ctx, "SHOW WARNINGS", 0) // past the guard: ours, not the client's
	return err == nil && slices.ContainsFunc(res.Rows, func(r []any) bool { return len(r) > 1 && db.FormatValue(r[1]) == "1196" })
}

// shortLine is the beginning of a statement in one line.
func shortLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 100 {
		s = string(r[:100]) + "…"
	}
	return s
}
