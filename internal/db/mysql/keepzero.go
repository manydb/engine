package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"manydb/internal/db"
)

// keepZeros puts db.KeepZero around each planned insert of an existing row (Change.KeepIdentity) that has a 0 in the AUTO_INCREMENT
// column. stmts has one statement for each of changes.
func (s *session) keepZeros(ctx context.Context, changes []db.Change, stmts []db.Statement) ([]db.Statement, error) {
	if !s.caps.KeepZero {
		return stmts, nil
	}
	var out []db.Statement
	for i, st := range stmts {
		c := changes[i]
		zero := false
		if c.Kind == db.Insert && c.KeepIdentity && slices.ContainsFunc(c.Set, isZero) {
			auto, err := s.autoColumn(ctx, c.ObjRef)
			if err != nil {
				return nil, err
			}
			zero = slices.ContainsFunc(c.Set, func(kv db.KeyVal) bool { return strings.EqualFold(kv.Col, auto) && isZero(kv) })
		}
		if zero {
			out = append(out, db.Statement{Text: db.KeepZero, Change: st.Change}, st, db.Statement{Text: db.KeepZeroEnd, Change: st.Change})
		} else {
			out = append(out, st)
		}
	}
	return out, nil
}

func isZero(kv db.KeyVal) bool {
	if db.IsNull(kv.Val) {
		return false
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(db.FormatValue(kv.Val)), 64)
	return err == nil && n == 0
}

// autoColumn is the AUTO_INCREMENT column of a table, "" without one (cached with the filter columns, so DDL clears it).
func (s *session) autoColumn(ctx context.Context, ref db.ObjRef) (string, error) {
	key := "auto\x00" + ref.Schema + "." + ref.Name
	s.mu.RLock()
	names, ok := s.cols[key]
	s.mu.RUnlock()
	if !ok {
		var name string
		err := s.db().QueryRowContext(ctx, "SELECT COLUMN_NAME FROM information_schema.columns WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND EXTRA LIKE '%auto_increment%'", s.schemaOf(ref), ref.Name).Scan(&name)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("the AUTO_INCREMENT column of %s: %w", ref.Name, err)
		}
		names = []string{name}
		s.mu.Lock()
		s.cols[key] = names
		s.mu.Unlock()
	}
	return names[0], nil
}

// putBackMode ends a db.KeepZero that ran, or may have, and whose end did not, on a connection that stays in use.
func (s *session) putBackMode(ctx context.Context, ran []db.Statement) {
	for i, st := range slices.Backward(ran) {
		if st.Text == db.KeepZeroEnd && i < len(ran)-1 { // the last one failed
			return
		}
		if st.Text == db.KeepZero {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second) // the failure may be a cancel
			defer cancel()
			s.db().ExecContext(ctx, db.KeepZeroEnd)
			return
		}
	}
}

// startsAt finds the counter among the options of a table, whose line begins with the bracket; a comment is in quotes and comes later.
var startsAt = regexp.MustCompile(`(?m)^\) ENGINE=\w+ (?:[^'=\n]* )?AUTO_INCREMENT=(\d+)`)

// firstNumber is the AUTO_INCREMENT start of an empty table, "" when it is 1. CREATE TABLE ... LIKE does not copy it. A table with
// rows has only its next number, which says nothing about where it began.
func (s *session) firstNumber(ctx context.Context, ref db.ObjRef) (string, error) {
	ddl, err := s.DDL(ctx, ref) // information_schema may answer from day-old statistics
	if err != nil {
		return "", err
	}
	m := startsAt.FindStringSubmatch(ddl)
	if m == nil {
		return "", nil
	}
	var rows bool
	if err := s.db().QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM "+db.MySQL.QualifiedName(ref)+")").Scan(&rows); err != nil {
		return "", fmt.Errorf("look for rows in %s: %w", ref.Name, err)
	}
	if rows {
		return "", nil
	}
	return m[1], nil
}
