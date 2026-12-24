package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	ch "github.com/ClickHouse/clickhouse-go/v2"

	"manydb/internal/db"
)

// Every INSERT writes at least one data part, whatever its number of rows, and the server has to merge them all: the
// planned rows of a commit go together, up to this many.
const (
	rowsPerInsert  = 10_000
	bytesPerInsert = 16 << 20 // of values
)

// sameInsert is how many of stmts, from the first one on, are rows that go into one INSERT.
func sameInsert(stmts []db.Statement) int {
	n, bytes := 1, db.ArgBytes(stmts[0])
	for n < min(len(stmts), rowsPerInsert) && db.JoinsRow(stmts[0], stmts[n]) {
		if bytes += db.ArgBytes(stmts[n]); bytes > bytesPerInsert {
			break
		}
		n++
	}
	return n
}

// insertRows sends planned rows, stmts[from:to], as one INSERT. The server reads all of them before it stores the first, so
// a row that does not fit leaves nothing of them behind.
func (s *session) insertRows(ctx context.Context, stmts []db.Statement, from, to int) error {
	rows := stmts[from:to]
	st := db.JoinRows(dialect, rows)
	// one row at a time may go to any number of partitions, so their rows together may too
	_, err := s.runWith(ctx, ch.Settings{"max_partitions_per_insert_block": 0}, st.Text, st.Args...)
	if err == nil {
		return nil
	}
	var ex *ch.Exception
	if ctx.Err() == nil && errors.As(err, &ex) {
		if i, why := s.badRow(ctx, rows, ex); i >= 0 {
			return fmt.Errorf("statement %d of %d (%s): %w (nothing of the %d rows sent together with it is saved)", from+i+1, len(stmts), rows[i].Shown(), why, len(rows))
		}
	}
	return fmt.Errorf("statements %d-%d of %d, sent as one INSERT of %d rows: %w (look into the table before you send them again: ClickHouse may have kept rows of a failed INSERT)", from+1, to, len(stmts), len(rows), stopped(ctx, err))
}

var violated = regexp.MustCompile("^Constraint `.*` for table (\\S+) .*is violated at row (\\d+)\\.")

// badRow finds the first of rows that the server refuses, and its error; -1 when it is not one of the rows that is wrong, or
// cannot be told. The server does not name the row whose value it could not read, so the rows are tried on a table that
// keeps nothing.
func (s *session) badRow(ctx context.Context, rows []db.Statement, ex *ch.Exception) (int, error) {
	ref := rows[0].Row.Ref
	if m := violated.FindStringSubmatch(ex.Message); m != nil {
		if n, err := strconv.Atoi(m[2]); err == nil && n >= 1 && n <= len(rows) && strings.ReplaceAll(m[1], "`", "") == s.dbOf(ref)+"."+ref.Name { // not a view's table
			return n - 1, ex
		}
		return -1, nil
	}
	cols, err := s.matchCols(ref)
	if err != nil {
		return -1, nil
	}
	var def []string
	for _, kv := range rows[0].Row.Vals {
		i := slices.IndexFunc(cols, func(c rowCol) bool { return c.name == kv.Col })
		if i < 0 {
			return -1, nil
		}
		def = append(def, dialect.Quote(kv.Col)+" "+cols[i].typ)
	}
	into := "INSERT INTO FUNCTION null(" + dialect.Literal(strings.Join(def, ", ")) + ") VALUES "
	try := func(rows []db.Statement) error {
		st := db.JoinValues(dialect, into, rows)
		_, err := s.run(ctx, st.Text, st.Args...)
		return err
	}
	if len(rows) > 1 && try(rows) == nil {
		return -1, nil
	}
	at := 0
	for len(rows) > 1 {
		half := len(rows) / 2
		if try(rows[:half]) != nil {
			rows = rows[:half]
		} else {
			rows, at = rows[half:], at+half
		}
	}
	err = try(rows)
	var why *ch.Exception
	if !errors.As(err, &why) || why.Code == codeDenied || ctx.Err() != nil { // the account may not use null()
		return -1, nil
	}
	return at, err
}
