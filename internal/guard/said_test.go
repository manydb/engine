package guard

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	gomysql "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	gomssql "github.com/microsoft/go-mssqldb"
	"github.com/sijms/go-ora/v2/network"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

func dialectStub(dialect string) *stub {
	return &stub{caps: db.Capabilities{Dialect: dialect, Editor: "sql"}}
}

// #961: what a statement prints is not shown when the statement reads a masked column.
func TestMaskPrintedMessages(t *testing.T) {
	const read = "DECLARE @e varchar(99); SELECT @e = email FROM u; PRINT @e"
	for _, c := range []struct{ dialect, stmt, reads string }{
		{"mssql", read, "masked column email"},
		{"mssql", "DECLARE @e varchar(99); SELECT @e = [Email] FROM u; PRINT @e", "masked column Email"},
		{"mssql", "EXEC('DECLARE @e varchar(99); SELECT @e = email FROM u; PRINT @e')", "masked column email"},
		{"mssql", "DECLARE c CURSOR FOR SELECT * FROM u; PRINT 'x'", "all columns (*), and a masked one may be among them"},
		{"mssql", "DECLARE @e varchar(99); SELECT @e = name FROM u; PRINT @e", ""},
		{"mssql", "PRINT 'the email is sent'", ""},
		{"mssql", "DECLARE @n int = 2 * 3; SELECT @n = count(*) * 2 FROM u; PRINT @n", ""},
		{"postgres", "DO $$ BEGIN RAISE NOTICE '%', (SELECT email FROM u); END $$", "masked column email"},
		{"postgres", "DO $$ DECLARE r record; BEGIN SELECT * INTO r FROM u; RAISE NOTICE '%', r; END $$", "all columns (*), and a masked one may be among them"},
		{"postgres", "DO $$ BEGIN RAISE NOTICE '%', (SELECT name FROM u); END $$", ""},
		{"oracle", "BEGIN FOR r IN (SELECT email FROM u) LOOP DBMS_OUTPUT.PUT_LINE(r.email); END LOOP; END;", "masked column email"},
	} {
		st := dialectStub(c.dialect)
		st.res = &db.Result{Message: "1 row affected\nann@x.io", Printed: "ann@x.io"}
		want := "1 row affected\nann@x.io"
		if c.reads != "" {
			want = "1 row affected\nmessages are hidden: the statement reads " + c.reads
		}
		if r, err := wrap(t, st, []string{"email"}).Exec(ctx, c.stmt, 0); err != nil || r.Message != want {
			t.Errorf("%s: %q %v, want %q", c.stmt, r.Message, err, want)
		}
		if r, _ := wrap(t, st, nil).Exec(ctx, c.stmt, 0); r.Message != "1 row affected\nann@x.io" {
			t.Errorf("%s: without a mask: %q", c.stmt, r.Message)
		}
	}
}

// #961: the server quotes values in the text of an error.
func TestMaskErrors(t *testing.T) {
	ms := func(n int32, text string) error { return gomssql.Error{Number: n, Message: text} }
	pg := func(code, text string, at int32) error {
		return &pgconn.PgError{Code: code, Message: text, Position: at}
	}
	for _, c := range []struct {
		dialect, stmt string
		err           error
		shown         bool
	}{
		{"mssql", "DECLARE @e varchar(99); SELECT @e = email FROM u; RAISERROR(@e, 16, 1)", ms(50000, "ann@x.io"), false},
		{"mssql", "DECLARE @e varchar(99); SELECT @e = name FROM u; RAISERROR(@e, 16, 1)", ms(50000, "ann@x.io"), true},
		{"mssql", "SELECT CAST(email AS int) FROM u", ms(245, "Conversion failed when converting the varchar value 'ann@x.io' to data type int."), false},
		{"mssql", "SELECT emial, email FROM u", ms(207, "Invalid column name 'emial'."), true},
		{"mssql", "SELECT emial, email FROM u", gomssql.Error{Number: 207, Message: "Invalid column name 'emial'.", All: []gomssql.Error{{Number: 50000, Message: "ann@x.io"}, {Number: 207}}}, false},
		{"mssql", "DECLARE @e varchar(99); SELECT @e = email FROM u; EXEC('SELECT ' + @e)", ms(207, "Invalid column name 'ann@x.io'."), false},
		{"mssql", "UPDATE u SET id = 1", ms(2627, "Violation of UNIQUE KEY constraint 'k'. The duplicate key value is (1, ann@x.io)."), false},
		{"postgres", "SELECT email::int FROM u", pg("22P02", `invalid input syntax for type integer: "ann@x.io"`, 0), false},
		{"postgres", "SELECT email::regclass FROM u", pg("42P01", `relation "ann@x.io" does not exist`, 0), false},
		{"postgres", "SELECT emial, email FROM u", pg("42703", `column "emial" does not exist`, 8), true},
		{"postgres", "ALTER TABLE u ADD UNIQUE (email)", pg("23505", `could not create unique index "k"`, 0), true},
		{"mysql", "SELECT EXTRACTVALUE('<a/>', concat('~', email)) FROM u", &gomysql.MySQLError{Number: 1105, Message: "XPATH syntax error: '~ann@x.io'"}, false},
		{"mysql", "SELECT emial, email FROM u", &gomysql.MySQLError{Number: 1054, Message: "Unknown column 'emial'"}, true},
		{"mysql", "UPDATE u SET id = 1", &gomysql.MySQLError{Number: 1062, Message: "Duplicate entry '1-ann@x.io' for key 'u.k'"}, false},
		{"duckdb", "SELECT email::int FROM u", errors.New("Conversion Error: Could not convert string 'ann@x.io' to INT32"), false},
		{"duckdb", "SELECT emial, email FROM u", errors.New(`Binder Error: Referenced column "emial" not found`), true},
		{"sqlite", "SELECT json_extract('{}', email) FROM u", errors.New("SQL logic error: bad JSON path: 'ann@x.io' (1)"), false},
		{"sqlite", "SELECT emial, email FROM u", errors.New("SQL logic error: no such column: emial (1)"), true},
		{"mssql", "SELECT email FROM u", fmt.Errorf("get connection: %w", errors.New("broken pipe")), true},
		{"duckdb", "SELECT email FROM u", context.Canceled, true},
		{"clickhouse", "SELECT toInt32(email) FROM u", &ch.Exception{Code: 6, Message: "Cannot parse string 'ann@x.io' as Int32"}, false},
		{"clickhouse", "ALTER TABLE u MODIFY COLUMN email Int32", errors.New("a value of the column does not fit Int32"), true}, // manydb's own words
		{"oracle", "SELECT to_dsinterval(email) FROM u", &network.OracleError{ErrCode: 20001, ErrMsg: "ORA-20001: ann@x.io"}, false},
		{"mongo", "db.u.find({email: 1})", errors.New("some text"), true},
	} {
		st := dialectStub(c.dialect)
		st.err = fmt.Errorf("line 1: %w", c.err)
		if c.dialect == "duckdb" || c.dialect == "sqlite" {
			st.err = c.err
		}
		_, err := wrap(t, st, []string{"email"}).Exec(ctx, c.stmt, 0)
		if err == nil || !errors.Is(err, st.err) || (err.Error() == st.err.Error()) != c.shown || !c.shown && strings.Contains(err.Error(), "ann@x.io") {
			t.Errorf("%s: %s: %v, want shown %v", c.dialect, c.stmt, err, c.shown)
		}
		if _, err := wrap(t, st, nil).Exec(ctx, c.stmt, 0); err == nil || err.Error() != st.err.Error() {
			t.Errorf("%s: without a mask: %v", c.stmt, err)
		}
	}
	// an error that can be shown, behind something printed that cannot
	st := dialectStub("mssql")
	st.err = fmt.Errorf("%w%sann@x.io", ms(207, "Invalid column name 'x'."), sqlbase.PrintedBefore)
	if _, err := wrap(t, st, []string{"email"}).Exec(ctx, "DECLARE @e varchar(99); SELECT @e = email FROM u; PRINT @e; SELECT x FROM u", 0); err == nil || strings.Contains(err.Error(), "ann@") || !strings.Contains(err.Error(), "Invalid column name 'x'.") {
		t.Errorf("%v", err)
	}
	// the other ways to the server: a filter, a change
	st.err = ms(245, "Conversion failed when converting the varchar value 'ann@x.io' to data type int.")
	s := wrap(t, st, []string{"email"})
	raw := db.RowQuery{ObjRef: db.ObjRef{Name: "u"}, Filters: db.FilterSet{Filters: []db.Filter{{Column: db.RawColumn, Value: "email > 1", Enabled: true}}}}
	if _, err := s.Rows(ctx, raw); err == nil || strings.Contains(err.Error(), "ann@") {
		t.Errorf("a filter: %v", err)
	}
	if err := s.Apply(ctx, []db.Statement{{Text: "ALTER TABLE u ALTER COLUMN email int"}}); err == nil || strings.Contains(err.Error(), "ann@") {
		t.Errorf("a change: %v", err)
	}
	if err := s.Apply(ctx, []db.Statement{{Text: "ALTER TABLE u ALTER COLUMN name int"}}); err == nil || err.Error() != st.err.Error() {
		t.Errorf("a change of another column: %v", err)
	}
	st.err = db.Unconfirmed(ms(50000, "ann@x.io"))
	if err := s.Apply(ctx, []db.Statement{{Text: "UPDATE u SET email = 1"}}); !db.OutcomeUnknown(err) || strings.Contains(err.Error(), "ann@") || !strings.Contains(err.Error(), "may or may not be saved") {
		t.Errorf("an unknown outcome: %v", err)
	}
}
