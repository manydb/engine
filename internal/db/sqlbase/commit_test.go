package sqlbase

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

// breaking is a database whose COMMIT fails with err.
type breaking struct{ err error }

func (b breaking) Connect(context.Context) (driver.Conn, error) { return b, nil }
func (b breaking) Driver() driver.Driver                        { return nil }
func (b breaking) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("not used") }
func (b breaking) Close() error                                 { return nil }
func (b breaking) Begin() (driver.Tx, error)                    { return b, nil }
func (b breaking) Commit() error                                { return b.err }
func (b breaking) Rollback() error                              { return nil }
func (b breaking) Exec(string, []driver.Value) (driver.Result, error) {
	return driver.RowsAffected(1), nil
}

func TestApplySaysWhenTheCommitIsUnanswered(t *testing.T) {
	refused := errors.New("constraint")
	for _, c := range []struct {
		err     error
		unknown bool
	}{{refused, false}, {io.ErrUnexpectedEOF, true}, {driver.ErrBadConn, true}, {context.DeadlineExceeded, true}} {
		be := NewSQL(sql.OpenDB(breaking{c.err}), SQLOptions{Dialect: "postgres", Answered: func(err error) bool { return errors.Is(err, refused) }})
		s := session(engine(), be, func(*config.Connection) {})
		err := s.Apply(context.Background(), []db.Statement{{Text: "UPDATE t SET a = 1"}, {Text: "UPDATE t SET a = 2"}})
		if !errors.Is(err, c.err) || db.OutcomeUnknown(err) != c.unknown {
			t.Errorf("%v: %v, unknown %v", c.err, err, db.OutcomeUnknown(err))
		}
	}
}

// SQL Server answers a USE with success, but the next statement gets another pooled connection: the session moves as a whole.
func TestTypedUseMovesTheSession(t *testing.T) {
	e := engine()
	e.Dialect.Name = "mssql"
	var to []string
	e.Use = func(_ context.Context, s *Session, name string) error {
		if name == "gone" {
			return errors.New("no such database")
		}
		to = append(to, name)
		s.SetCurrent(name, "dbo")
		return nil
	}
	s := session(e, NewSQL(sql.OpenDB(breaking{}), SQLOptions{Dialect: "mssql"}), func(c *config.Connection) { c.ReadOnly = true })
	if _, err := s.Exec(context.Background(), "-- go\nUSE [beta];", 0); err != nil || s.CurrentDatabase() != "beta" || len(to) != 1 {
		t.Fatalf("on %s after %v: %v", s.CurrentDatabase(), to, err)
	}
	if _, err := s.Exec(context.Background(), "USE gone", 0); err == nil || s.CurrentDatabase() != "beta" {
		t.Fatalf("a USE that failed: on %s, %v", s.CurrentDatabase(), err)
	}
}

// late is a server that commits a statement by itself before the cancel reaches it, and answers the cancel.
type late struct {
	breaking
	inTx, saved *bool
}

func (l late) Connect(context.Context) (driver.Conn, error) { return l, nil }
func (l late) Begin() (driver.Tx, error)                    { *l.inTx = true; return l, nil }
func (l late) Exec(string, []driver.Value) (driver.Result, error) {
	*l.saved = !*l.inTx
	return nil, errors.New("ORA-01013: user requested cancel")
}

func TestACancelledWriteIsNotSaved(t *testing.T) {
	for _, own := range []bool{true, false} {
		var inTx, saved bool
		s := session(engine(), NewSQL(sql.OpenDB(late{inTx: &inTx, saved: &saved}), SQLOptions{Dialect: "oracle", OwnTx: own}), func(*config.Connection) {})
		if _, err := s.Exec(context.Background(), "UPDATE t SET a = 1", 0); err == nil || saved == own {
			t.Errorf("own transaction %v: saved %v, %v", own, saved, err)
		}
	}
}

func TestAtomicFollowsTheEngine(t *testing.T) {
	e := engine()
	ddl := []db.Statement{{Text: "UPDATE t SET a = 1"}, {Text: "CREATE TABLE x (a int)"}}
	s := session(e, NewSQL(sql.OpenDB(breaking{}), SQLOptions{Dialect: "postgres"}), nil)
	if !db.Atomic(s, ddl) {
		t.Error("DDL is rolled back with the rest")
	}
	e.Autocommit = IsDDL
	if db.Atomic(s, ddl) || !db.Atomic(s, ddl[:1]) {
		t.Error("DDL commits by itself")
	}
	e.Caps.Transactions = false
	if db.Atomic(s, ddl[:1]) {
		t.Error("the engine has no transactions")
	}
}
