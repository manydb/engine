package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

type commitFails struct {
	err   error
	calls int
}

func (c *commitFails) Commit() error { c.calls++; return c.err }

func TestCommitError(t *testing.T) {
	refused := errors.New("deferred constraint")
	answered := func(err error) bool { return errors.Is(err, refused) }
	for _, c := range []struct {
		err     error
		unknown bool
	}{{nil, false}, {refused, false}, {sql.ErrTxDone, false}, {io.ErrUnexpectedEOF, true}, {context.DeadlineExceeded, true}} {
		err := CommitTx(context.Background(), &commitFails{err: c.err}, answered)
		if !errors.Is(err, c.err) || OutcomeUnknown(err) != c.unknown {
			t.Errorf("%v: %v, unknown %v", c.err, err, OutcomeUnknown(err))
		}
		if c.unknown && !strings.Contains(err.Error(), "may or may not be saved") {
			t.Errorf("%v does not say it", err)
		}
	}
	if err := CommitError(io.EOF, nil); OutcomeUnknown(err) {
		t.Errorf("an engine in this process always answers: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // database/sql rolls such a transaction back and sends no COMMIT
	if err := CommitTx(ctx, &commitFails{err: ctx.Err()}, answered); !errors.Is(err, context.Canceled) || OutcomeUnknown(err) {
		t.Errorf("cancelled before the commit: %v", err)
	}
}

func TestStatementErrorMarksOnlyCommits(t *testing.T) {
	never := func(error) bool { return false }
	for stmt, unknown := range map[string]bool{"COMMIT": true, "commit;": true, "/* x */ COMMIT WORK": true, "END": true,
		"ROLLBACK": false, "BEGIN": false, "UPDATE t SET a = 1": false, "ABORT": false} {
		if got := OutcomeUnknown(StatementError("postgres", stmt, io.EOF, never)); got != unknown {
			t.Errorf("%s: unknown %v", stmt, got)
		}
	}
}

// A file's COMMIT, ours and its own, breaks without an answer.
func TestScriptCommitUnanswered(t *testing.T) {
	for _, file := range [][]string{{"INSERT"}, {"BEGIN", "INSERT", "COMMIT"}} {
		var stmts []Statement
		for _, s := range file {
			stmts = append(stmts, Statement{Text: s})
		}
		run := func(text string) error {
			if text == "COMMIT" {
				return io.ErrUnexpectedEOF
			}
			return nil
		}
		s := &Script{}
		_, err := s.Run(context.Background(), stmts, ScriptConn{Begin: "BEGIN", Exec: func(_ context.Context, text string) error { return run(text) },
			Stmt: func(i int) error { return run(stmts[i].Text) }, Verb: func(st string) (int, bool) { return TxVerb("postgres", st), false },
			Answered: func(error) bool { return false }})
		if !OutcomeUnknown(err) || s.Kept != 0 {
			t.Errorf("%v: %v, %d kept", file, err, s.Kept)
		}
	}
}

func TestCancelNote(t *testing.T) {
	for _, c := range []struct {
		dialect, stmt string
		inTx          bool
		err           error
		want          string // part of it
	}{
		{"postgres", "COMMIT", false, nil, "transaction is saved"},
		{"postgres", "commit", true, nil, "transaction is saved"},
		{"postgres", "ROLLBACK", false, nil, ""},
		{"postgres", "UPDATE t SET a = 1", false, nil, "what it changed is saved"},
		{"postgres", "UPDATE t SET a = 1", true, nil, ""},
		{"mysql", "ALTER TABLE t ADD c int", true, nil, "what it changed is saved"},
		{"mysql", "SELECT 1", false, nil, ""},
		{"mysql", "COMMIT", true, Unconfirmed(errors.New("x")), "may have been saved"},
		{"mysql", "UPDATE t SET a = 1", false, errors.New("x"), ""},
	} {
		if got := CancelNote(c.dialect, c.stmt, c.inTx, c.err); (got == "") != (c.want == "") || !strings.Contains(got, c.want) {
			t.Errorf("%+v: %q", c, got)
		}
	}
}

type plainSession struct {
	Session
	tx bool
}

func (s plainSession) Caps() Capabilities { return Capabilities{Transactions: s.tx} }

func TestMayBePartialWithoutTheDriversWord(t *testing.T) {
	data, ddl := []Statement{{Text: `UPDATE "t" SET a = 1`}}, []Statement{{Text: "update t set a=1"}, {Text: " alter TABLE t ADD b int"}}
	boom := errors.New("boom")
	for _, c := range []struct {
		tx    bool
		stmts []Statement
		err   error
		want  bool
	}{{true, data, boom, false}, {true, ddl, boom, true}, {false, data, boom, true}, {true, ddl, fmt.Errorf("x: %w", NothingSaved(boom)), false}} {
		if got := MayBePartial(plainSession{tx: c.tx}, c.stmts, c.err); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}
