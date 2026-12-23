package postgres

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"manydb/internal/db"
)

func TestCommitOutcome(t *testing.T) {
	pe := func(code string) error { return &pgconn.PgError{Code: code, Message: "x"} }
	for _, c := range []struct {
		name    string
		err     error
		unknown bool
	}{
		{"deferred constraint", pe("23503"), false},
		{"serialization failure", pe("40001"), false},
		{"rolled back by the server", pgx.ErrTxCommitRollback, false},
		{"broken connection", io.ErrUnexpectedEOF, true},
		{"timeout", context.DeadlineExceeded, true},
		{"server shut down", pe("57P01"), true},
		{"CockroachDB's ambiguous result", pe("40003"), true},
	} {
		r := &recExec{failOn: "COMMIT", err: c.err}
		err := (&session{}).applyOn(context.Background(), r, true, []db.Statement{{Text: "UPDATE a"}})
		if !errors.Is(err, c.err) || db.OutcomeUnknown(err) != c.unknown {
			t.Errorf("%s: %v, unknown %v", c.name, err, db.OutcomeUnknown(err))
		}
		if c.unknown && retryable(err, time.Millisecond) {
			t.Errorf("%s: a batch that may be saved must not be sent again", c.name)
		}
	}
	// one statement commits itself
	for err, unknown := range map[error]bool{io.ErrUnexpectedEOF: true, pe("57P01"): true, pe("23505"): false} {
		if got := autocommitError(err, true); db.OutcomeUnknown(got) != unknown {
			t.Errorf("one statement, %v: %v", err, got)
		}
	}
	if err := autocommitError(db.ErrRowGone, false); db.OutcomeUnknown(err) {
		t.Error("the connection is fine and the row is gone: that is known")
	}
	// the mark survives the words for a cancelled context
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := ctxErr(ctx, db.Unconfirmed(io.EOF)); !db.OutcomeUnknown(err) || !errors.Is(err, context.Canceled) {
		t.Errorf("%v", err)
	}
}

// A connection that breaks after a statement was sent: whatever the server may have saved is not sent a second time.
func TestBrokenStatementIsNotSentAgain(t *testing.T) {
	ctx := context.Background()
	one, two := []db.Statement{{Text: "UPDATE a SET x = $1", Args: []any{"1"}}}, []db.Statement{{Text: "UPDATE a"}, {Text: "UPDATE b"}}
	for _, c := range []struct {
		name, on, ran string
		run           func(s *session) error
		unknown       bool
	}{
		{"COMMIT", "commit", "begin|UPDATE a|UPDATE b|commit", func(s *session) error { return s.Apply(ctx, two) }, true},
		{"one statement", "UPDATE a SET x = $1", "UPDATE a SET x = $1", func(s *session) error { return s.Apply(ctx, one) }, true},
		{"one statement without values", "UPDATE a", "UPDATE a", func(s *session) error { return s.Apply(ctx, two[:1]) }, true},
		{"a typed statement", "UPDATE a", "UPDATE a", func(s *session) error { _, err := s.Exec(ctx, "UPDATE a", 10); return err }, false},
	} {
		f, s := newFakeServer(t)
		f.breakOn(func(stmt string) bool { return stmt == c.on })
		err := c.run(s)
		ran := strings.TrimPrefix(f.statements(), "-- ping|")
		if err == nil || ran != c.ran || db.OutcomeUnknown(err) != c.unknown {
			t.Errorf("%s: %v, unknown %v, sent %s", c.name, err, db.OutcomeUnknown(err), ran)
		}
	}
}

// A connection the server closed while it was idle has run nothing: the change goes through on a new one.
func TestStaleConnectionIsReplaced(t *testing.T) {
	for _, stmts := range [][]db.Statement{{{Text: "UPDATE a"}}, {{Text: "UPDATE a"}, {Text: "UPDATE b"}}} {
		f, s := newFakeServer(t)
		first := true
		f.breakOn(func(string) bool { was := first; first = false; return was })
		if err := s.Apply(context.Background(), stmts); err != nil {
			t.Errorf("%d statements: %v, sent %s", len(stmts), err, f.statements())
		}
		if err := s.Ping(context.Background()); err != nil {
			t.Error(err)
		}
	}
}
