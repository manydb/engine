package guard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"slices"
	"strings"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	gomysql "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	gomssql "github.com/microsoft/go-mssqldb"
	"github.com/sijms/go-ora/v2/network"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// said.go: what a server says besides its rows (PRINT, RAISE NOTICE, DBMS_OUTPUT, the text of an error) can hold any value that the
// statement has read, and does not say of which column. On a connection with masks it is shown only when the statement reads no
// masked column, or when the kind of the error is one that holds names and no values.

// reads is what of stmt may have read a masked column, "" for nothing. MongoDB, Redis and the other engines without SQL are not looked at.
func (s *session) reads(stmt string) string {
	if len(s.rules) == 0 || !slices.Contains([]string{"postgres", "mysql", "mssql", "sqlite", "duckdb", "oracle", "clickhouse", "snowflake", "bigquery", "athena"}, s.Session.Caps().Dialect) {
		return ""
	}
	return db.ReadsMasked(s.Session.Caps().Lexer(), stmt, func(n string) bool { return hides(s.rules, "", "", n, false) })
}

// maskPrinted takes what the server printed out of the message of a result.
func (s *session) maskPrinted(stmt string, res *db.Result) {
	if res == nil || res.Printed == "" {
		return
	}
	what := s.reads(stmt)
	if what == "" {
		return
	}
	own, ok := strings.CutSuffix(res.Message, res.Printed)
	if !ok {
		own = ""
	}
	res.Message = strings.TrimSpace(strings.TrimSpace(own) + "\nmessages are hidden: the statement reads " + what)
	res.Printed = ""
}

// hiddenError is an error without the server's text. What it is (a lost connection, a row that is gone) can still be asked.
type hiddenError struct {
	text string
	err  error
}

func (e *hiddenError) Error() string { return e.text }
func (e *hiddenError) Unwrap() error { return e.err }

// maskError hides the text of an error that may quote a masked value: a conversion that failed, RAISERROR, a duplicate key.
func (s *session) maskError(err error, stmts ...string) error {
	if err == nil || len(s.rules) == 0 {
		return err
	}
	for _, stmt := range stmts {
		what := s.reads(stmt)
		if what == "" {
			continue
		}
		code, plain := s.plainError(err, stmt)
		if plain {
			if text, _, printed := strings.Cut(err.Error(), sqlbase.PrintedBefore); printed {
				return &hiddenError{text + "\nmessages are hidden: the statement reads " + what, err}
			}
			return err
		}
		if code != "" {
			code = " (error " + code + ")"
		}
		text := "the statement failed" + code + "; the server's message is hidden, because it can quote a value: the statement reads " + what
		if db.OutcomeUnknown(err) {
			text = "no confirmation from the server, the changes may or may not be saved: " + text
		}
		return &hiddenError{text, err}
	}
	if dup := duplicateRe.ReplaceAllString(err.Error(), "${1}"+Masked+"${2}"); dup != err.Error() { // a key can hold a column that the statement does not name
		return &hiddenError{dup, err}
	}
	return err
}

// duplicateRe is the value in the message about a duplicate key of SQL Server and MySQL. PostgreSQL has it in the DETAIL, which is not shown.
var duplicateRe = regexp.MustCompile(`(?s)(The duplicate key value is \(|Duplicate entry ').*(\)|' for key)`)

// plainError says whether the text of err holds no value of a row: it comes from manydb or the connection, or its kind is about the
// statement and the names in it. code is the server's number for it. An error of an unknown kind is not plain.
func (s *session) plainError(err error, stmt string) (code string, plain bool) {
	var pg *pgconn.PgError
	var my *gomysql.MySQLError
	var ms gomssql.Error
	lexer := s.Session.Caps().Lexer()
	switch {
	case errors.As(err, &pg):
		class := pg.Code[:min(2, len(pg.Code))]
		if strings.HasPrefix(pg.Routine, "exec_stmt_raise") || pg.InternalQuery != "" || db.RunsText(lexer, stmt) { // RAISE takes any code
			return pg.Code, false
		}
		if slices.Contains([]string{"42", "3D", "3F"}, class) { // 'x'::regclass quotes a value, and has no position
			return pg.Code, pg.Position > 0
		}
		return pg.Code, pg.Code == "22012" || pg.Code == "22001" || slices.Contains([]string{"08", "0A", "21", "23", "25", "28", "40", "53", "55", "57"}, class)
	case errors.As(err, &my):
		return fmt.Sprint(my.Number), slices.Contains(mysqlPlain, my.Number) && !signalRe.MatchString(stmt)
	case errors.As(err, &ms):
		code, plain = fmt.Sprint(ms.Number), !db.RunsText(lexer, stmt) // EXEC('SELECT ' + @value) makes a name of a value
		for _, e := range append(slices.Clone(ms.All), ms) {
			plain = plain && slices.Contains(mssqlPlain, e.Number)
		}
		return code, plain
	}
	switch dialect := s.Session.Caps().Dialect; {
	case dialect == "clickhouse" && errors.As(err, new(*ch.Exception)), dialect == "oracle" && errors.As(err, new(*network.OracleError)):
	case slices.Contains([]string{"postgres", "mysql", "mssql", "clickhouse", "oracle"}, dialect): // the server did not answer: manydb's own words, or the network's
		return "", true
	}
	var ne net.Error
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, db.ErrRowGone) || errors.Is(err, db.ErrNoStream) || errors.Is(err, sqlbase.ErrReadOnly) || err.Error() == db.ReadOnlyRefusal {
		return "", true
	}
	return "", plainRe.MatchString(err.Error())
}

var (
	signalRe = regexp.MustCompile(`(?i)\bsignal\b`)
	// syntax, names that are not there or twice, rights, constraints by name, NULL, division by zero, locks and limits
	mysqlPlain = []uint16{1044, 1045, 1046, 1048, 1049, 1050, 1051, 1052, 1054, 1055, 1060, 1061, 1064, 1066, 1072, 1091, 1109, 1111, 1140, 1142, 1143, 1146, 1149, 1205, 1213, 1222, 1227, 1235, 1241, 1242, 1248, 1290, 1305, 1317, 1364, 1406, 1451, 1452, 1792, 1969, 3024, 3819, 4025}
	mssqlPlain = []int32{102, 105, 107, 116, 137, 134, 145, 147, 156, 174, 189, 195, 205, 207, 208, 209, 213, 229, 230, 262, 319, 512, 515, 547, 1011, 1013, 1033, 1205, 1222, 2705, 2714, 3701, 3902, 3903, 3621, 4104, 4902, 8117, 8120, 8134, 8152, 8155, 8156, 8158, 8159}
	// the same by the words an error starts with, for SQLite, DuckDB, ClickHouse and Oracle
	plainRe = regexp.MustCompile(`^(?:query: )?(?:(?:SQL logic error: )?(?:no such (?:column|table|function): |near "|ambiguous column name: )|(?:constraint failed: )?(?:UNIQUE|NOT NULL|FOREIGN KEY) constraint failed|(?:Parser|Binder|Catalog) Error: |code: (?:42|43|46|47|60|62|81|497), |ORA-(?:009\d\d|01476|01400|01031): )`)
)
