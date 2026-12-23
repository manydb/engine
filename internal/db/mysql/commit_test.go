package mysql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"testing"

	gomysql "github.com/go-sql-driver/mysql"

	"manydb/internal/db"
)

// breaking is a server whose COMMIT fails with err.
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

func TestCommitOutcome(t *testing.T) {
	for _, c := range []struct {
		err     error
		unknown bool
	}{
		{&gomysql.MySQLError{Number: 1213, Message: "Deadlock found"}, false},
		{&gomysql.MySQLError{Number: 1053, Message: "Server shutdown in progress"}, true},
		{gomysql.ErrInvalidConn, true}, {io.ErrUnexpectedEOF, true}, {context.DeadlineExceeded, true},
	} {
		s := &session{pool: sql.OpenDB(breaking{c.err}), cols: map[string][]string{}}
		err := s.Apply(context.Background(), []db.Statement{{Text: "UPDATE t SET a = 1"}})
		if !errors.Is(err, c.err) || db.OutcomeUnknown(err) != c.unknown {
			t.Errorf("%v: %v, unknown %v", c.err, err, db.OutcomeUnknown(err))
		}
	}
}
