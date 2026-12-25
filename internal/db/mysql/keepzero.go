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
		if c.Kind == db.Insert && c.KeepIdentity {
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

// numberWord finds the words that make a column AUTO_INCREMENT; what is in quotes matches as a whole.
var numberWord = regexp.MustCompile(`(?i)'(?:[^'\\]|\\.|'')*'|"(?:[^"\\]|\\.|"")*"|` + "`(?:[^`]|``)*`" + `|\b(?:AUTO_INCREMENT|SERIAL)\b`)

func numbers(c db.Column) bool {
	return slices.ContainsFunc(numberWord.FindAllString(c.Type+" "+c.Extra, -1), func(w string) bool { return !strings.ContainsAny(w[:1], "'\"`") })
}

// keepNumbers puts db.KeepZero around the ALTER of out that gives a column AUTO_INCREMENT, for which the server numbers the rows with a
// 0 there. A column that has it already keeps its 0 whatever changes, also when the table is written anew.
func (s *session) keepNumbers(old, new *db.TableDef, out []db.Statement) ([]db.Statement, error) {
	if !s.caps.KeepZero || old == nil {
		return out, nil
	}
	for _, c := range new.Columns {
		o := slices.IndexFunc(old.Columns, func(o db.Column) bool { return c.OrigName != "" && o.Name == c.OrigName })
		if o < 0 || !numbers(c) || numbers(old.Columns[o]) {
			continue
		}
		i := slices.IndexFunc(out, func(st db.Statement) bool {
			return strings.Contains(st.Text, "\n  MODIFY COLUMN "+q(c.Name)+" ") || strings.Contains(st.Text, "\n  CHANGE COLUMN "+q(c.OrigName)+" ")
		})
		if i < 0 { // the column stays as it is (TableDef.Keep)
			continue
		}
		if s.maria && old.Columns[o].Nullable && !old.Offline {
			nulls, zeros := s.unnumbered(old, c.OrigName)
			if nulls && zeros {
				return nil, db.LeftOut{{Part: "column " + c.Name, Why: fmt.Sprintf("column %q does not become AUTO_INCREMENT: it has rows with NULL and rows with 0, and MariaDB can number the first only together with the others; give the rows with NULL a number first", c.Name)}}
			}
			if nulls {
				continue
			}
		}
		return slices.Concat(out[:i], []db.Statement{{Text: db.KeepZero}, out[i], {Text: db.KeepZeroEnd}}, out[i+1:]), nil // a table has one such column
	}
	return out, nil
}

// unnumbered looks for rows with NULL and with 0 in a column that is to number them: with NO_AUTO_VALUE_ON_ZERO, MariaDB makes a 0 of a
// NULL or refuses it, while MySQL numbers it. When the server does not say, there are none.
func (s *session) unnumbered(t *db.TableDef, col string) (nulls, zeros bool) {
	if s.db() == nil {
		return false, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	from := "EXISTS (SELECT 1 FROM " + qualified(t.Schema, t.Name) + " WHERE " + q(col)
	if s.db().QueryRowContext(ctx, "SELECT "+from+" IS NULL), "+from+" = 0)").Scan(&nulls, &zeros) != nil {
		return false, false
	}
	return nulls, zeros
}

// modes are the settings around a statement, each with the line that ends it.
var modes = [][2]string{{db.KeysOff, db.KeysOn}, {db.KeepZero, db.KeepZeroEnd}}

// withModes are the statements of an Undo, which is one with the lines of modes around it or without.
func withModes(undo string) []string {
	var before, after []string
	for _, m := range modes {
		if rest, ok := strings.CutPrefix(undo, m[0]+";\n"); ok {
			before, after, undo = append(before, m[0]), append([]string{m[1]}, after...), strings.TrimSuffix(rest, ";\n"+m[1])
		}
	}
	return slices.Concat(before, []string{undo}, after)
}

// withoutModes is a batch without the lines of modes, which change no table, and the place of stmts[i] in it.
func withoutModes(stmts []db.Statement, i int) ([]db.Statement, int) {
	mode := func(st db.Statement) bool {
		return slices.ContainsFunc(modes, func(m [2]string) bool { return st.Text == m[0] || st.Text == m[1] })
	}
	return slices.DeleteFunc(slices.Clone(stmts), mode), len(slices.DeleteFunc(slices.Clone(stmts[:i]), mode))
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
