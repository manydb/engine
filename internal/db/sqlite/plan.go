package sqlite

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// arg writes a time the way SQLite's own functions do; the driver would store Go's "2024-01-02 03:04:05 +0000 UTC".
func arg(v any) any {
	if t, ok := v.(time.Time); ok {
		return timeText(t, "")
	}
	return v
}

func timeText(t time.Time, typ string) string {
	layout := "2006-01-02 15:04:05.999999999"
	if _, off := t.Zone(); off != 0 {
		layout += "-07:00"
	} else if strings.EqualFold(typ, "DATE") && t.Equal(t.Truncate(24*time.Hour)) {
		layout = "2006-01-02"
	}
	return t.Format(layout)
}

// countsRows: the changes of an INSTEAD OF trigger on a view are not counted, and a BEFORE trigger may have done
// something else with the row.
func countsRows(ctx context.Context, q sqlbase.Queryer, ref db.ObjRef) (bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT count(*) FROM (SELECT tbl_name, sql FROM sqlite_schema WHERE type = 'trigger'
		UNION ALL SELECT tbl_name, sql FROM sqlite_temp_schema WHERE type = 'trigger') WHERE tbl_name = ? COLLATE NOCASE AND upper(sql) NOT GLOB '*[^A-Z]AFTER[^A-Z]*'`, ref.Name)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var n int64
	for rows.Next() {
		if err := rows.Scan(&n); err != nil {
			return false, err
		}
	}
	return n == 0, rows.Err()
}

// plan gives the values the form their column needs before the shared planner runs: true for a BOOLEAN column, and a
// time read by an editor query, which the driver parsed, as the text the table holds.
func plan(s *sqlbase.Session, changes []db.Change) ([]db.Statement, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out := slices.Clone(changes)
	typed := func(kv db.KeyVal) bool {
		switch v := kv.Val.(type) {
		case time.Time:
			return true
		case string:
			return strings.EqualFold(v, "true") || strings.EqualFold(v, "false")
		}
		return false
	}
	for i := range out {
		c := &out[i]
		if !slices.ContainsFunc(c.Set, typed) && !slices.ContainsFunc(c.Key, typed) {
			continue
		}
		cols, err := s.CachedColumns(ctx, c.ObjRef)
		if err != nil {
			return nil, err
		}
		types := db.ColumnTypes(cols)
		if c.Set, err = db.TypeValues("sqlite", types, c.Set); err != nil {
			return nil, err
		}
		for j, kv := range c.Set {
			if t, ok := kv.Val.(time.Time); ok {
				c.Set[j].Val = timeText(t, types[kv.Col])
			}
		}
		c.Key = slices.Clone(c.Key)
		for j, kv := range c.Key[:c.Held()] {
			if t, ok := kv.Val.(time.Time); ok {
				if c.Key[j].Val, err = stored(ctx, s, c.ObjRef, kv.Col, types[kv.Col], t); err != nil {
					return nil, err
				}
			}
		}
	}
	for i := range out {
		if err := heldText(ctx, s, &out[i]); err != nil {
			return nil, err
		}
	}
	return db.PlanSQL(dialect, out)
}

// heldText gives the loaded times that c compares (db.Change.Seen) the text that the row holds for them: a query of the editor shows
// 2024-01-02T03:04:05Z and 2024-01-02 03:04:05 alike. A row that shows another time by now keeps the loaded one, and is not found.
func heldText(ctx context.Context, s *sqlbase.Session, c *db.Change) error {
	at := c.Held()
	for j, kv := range c.Key[at:] {
		t, parsed := kv.Val.(time.Time)
		text, _ := kv.Val.(string)
		if day := len(text) == len(time.DateOnly) && dateType.MatchString(c.Seen[j].Type); !parsed && !day {
			continue
		}
		where, args := db.KeyWhere(dialect, c.Key[:at])
		col := dialect.Quote(kv.Col)
		res, err := s.Q(ctx, "SELECT "+col+", +"+col+" FROM "+dialect.QualifiedName(c.ObjRef)+where, args...) // as a query shows it, and as it is stored
		if err != nil {
			return fmt.Errorf("look for the row: %w", err)
		}
		c.Key = slices.Clone(c.Key)
		if parsed {
			c.Key[at+j].Val = timeText(t, c.Seen[j].Type)
		}
		if len(res.Rows) == 1 && db.SameShown(res.Rows[0][0], kv.Val) {
			c.Key[at+j].Val = res.Rows[0][1]
		}
	}
	return nil
}

// dateType: the declared types whose text the driver parses.
var dateType = regexp.MustCompile(`(?i)^(date|datetime|timestamp)$`)

// stored finds the text a column holds for a time the driver parsed. SQLite compares dates as text, and one moment has
// many spellings: 2024-01-02, 2024-01-02 00:00, 2024-01-02T00:00:00Z.
func stored(ctx context.Context, s *sqlbase.Session, ref db.ObjRef, col, typ string, t time.Time) (string, error) {
	in := spellings(t)
	args := make([]any, len(in))
	for i, x := range in {
		args[i] = x
	}
	c := dialect.Quote(col)
	where := c + " IN (?" + strings.Repeat(", ?", len(in)-1) + ")"
	if _, off := t.Zone(); off != 0 { // Go's own form ends in the name of the zone, which normalize dropped
		where += " OR " + c + " GLOB ?"
		args = append(args, t.Format("2006-01-02 15:04:05.999999999 -0700 ")+"*")
	}
	res, err := s.Q(ctx, "SELECT DISTINCT +"+c+" FROM "+dialect.QualifiedName(ref)+" WHERE "+where+" LIMIT 2", args...)
	if err != nil {
		return "", fmt.Errorf("look for the row: %w", err)
	}
	switch len(res.Rows) {
	case 0:
		return timeText(t, typ), nil
	case 1:
		return sqlbase.Str(res.Rows[0][0]), nil
	}
	return "", fmt.Errorf("%s holds the time %s in more than one spelling: open the table and change the row there", col, timeText(t, typ))
}

// spellings are the texts the driver parses into t.
func spellings(t time.Time) []string {
	out := []string{t.String()}
	zones := []string{"-07:00"}
	if _, off := t.Zone(); off == 0 {
		zones = []string{"", "Z", "+00:00"}
		if t.Equal(t.Truncate(24 * time.Hour)) {
			out = append(out, t.Format("2006-01-02"), t.Format("2006-01-02")+"Z")
		}
	}
	for _, sep := range []string{" ", "T"} {
		clock := []string{t.Format("2006-01-02" + sep + "15:04:05")}
		if t.Second() == 0 && t.Nanosecond() == 0 {
			clock = append(clock, t.Format("2006-01-02"+sep+"15:04"))
		}
		if t.Nanosecond() != 0 {
			clock = nil
		}
		frac := fmt.Sprintf("%09d", t.Nanosecond())
		for n := 1; n <= 9; n++ {
			if strings.Trim(frac[n:], "0") == "" {
				clock = append(clock, t.Format("2006-01-02"+sep+"15:04:05")+"."+frac[:n])
			}
		}
		for _, c := range clock {
			for _, z := range zones {
				out = append(out, c+t.Format(z))
			}
		}
	}
	return out
}
