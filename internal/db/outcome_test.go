package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"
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

func TestSavedChanges(t *testing.T) {
	stmts := func(changes ...int) (out []Statement) {
		for _, c := range changes {
			out = append(out, Statement{Change: c})
		}
		return out
	}
	broke := errors.New("duplicate key")
	for name, c := range map[string]struct {
		stmts []Statement
		err   error
		want  []bool
	}{
		"in order":                {stmts(1, 2, 3), StoppedAt(1, broke), []bool{true, false, false}},
		"wrapped":                 {stmts(1, 2), fmt.Errorf("apply: %w", Unconfirmed(StoppedAt(1, broke))), []bool{true, false}},
		"any of a bulk request":   {stmts(1, 2, 3), PartlyApplied(broke, []int{0, 2}), []bool{true, false, true}},
		"half of a change":        {stmts(1, 2, 2), PartlyApplied(broke, []int{0, 1}), []bool{true, false}},
		"first one failed":        {stmts(1, 2), StoppedAt(0, broke), nil},
		"only half of the first":  {stmts(1, 1), StoppedAt(1, broke), nil},
		"rolled back as a whole":  {stmts(1, 2), broke, nil},
		"statements of no change": {stmts(1, 0), StoppedAt(1, broke), nil},
		"saved":                   {stmts(1), nil, nil},
	} {
		if got := SavedChanges(c.stmts, c.err); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
		if c.err != nil && !errors.Is(c.err, broke) {
			t.Errorf("%s: the cause is lost", name)
		}
	}
	st, err := PlanSQL(PG, []Change{{Kind: Delete, ObjRef: ObjRef{Name: "t"}, Key: []KeyVal{{Col: "id", Val: 1}}}, {Kind: Insert, ObjRef: ObjRef{Name: "t"}, Set: []KeyVal{{Col: "id", Val: 2}}}})
	if err != nil || st[0].Change != 1 || st[1].Change != 2 {
		t.Errorf("planned statements name their change: %+v %v", st, err)
	}
}

type plainSession struct {
	Session
	tx bool
}

func (s plainSession) Caps() Capabilities { return Capabilities{Transactions: s.tx} }

func TestFailedAt(t *testing.T) {
	boom, st := errors.New("boom"), []Statement{{Change: 1}, {Change: 2}}
	for _, c := range []struct {
		i                         int
		answered                  bool
		partial, unknown, savedIt bool
	}{{0, true, false, false, false}, {1, true, true, false, true}, {0, false, true, true, false}, {1, false, true, true, true}} {
		err := FailedAt(c.i, boom, c.answered)
		if MayBePartial(plainSession{}, st, err) != c.partial || OutcomeUnknown(err) != c.unknown || (SavedChanges(st, err) != nil) != c.savedIt || !errors.Is(err, boom) {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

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
	if !MayBePartial(plainSession{tx: true}, data, PartlyApplied(boom, []int{1})) { // Redis: EXEC goes on after a command that failed
		t.Error("the driver says that a part is saved, and it is not told")
	}
}

func TestTakeBack(t *testing.T) {
	boom := errors.New("boom")
	st := []Statement{{Text: "a", Undo: "-a"}, {Text: "b"}, {Text: "c", Undo: "-c"}, {Text: "d"}}
	var ran []string
	run := func(s string) error {
		ran = append(ran, s)
		if s == "-a" {
			return errors.New("no\nway")
		}
		return nil
	}
	for _, c := range []struct {
		i    int
		run  func(string) error
		want string
		ran  string
	}{
		{3, run, "boom (2 of 4 statements were already applied and stay applied; 1 more taken back; to undo them, run:\n-a;  -- no way)", "-c -a"},
		{3, nil, "boom (3 of 4 statements were already applied and stay applied; to undo them, run:\n-c;\n-a;)", ""},
		{1, func(string) error { return nil }, "boom (what was done before it is taken back: nothing was changed)", ""},
		{0, run, "boom (nothing was changed)", ""},
	} {
		ran = nil
		err := TakeBack(st, c.i, boom, c.run)
		if err.Error() != c.want || strings.Join(ran, " ") != c.ran || !errors.Is(err, boom) || MayBePartial(plainSession{}, st, err) != (c.i > 1) {
			t.Errorf("%d: %v\nran %v", c.i, err, ran)
		}
	}
}
