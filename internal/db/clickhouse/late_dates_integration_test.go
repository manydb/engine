package clickhouse

import (
	"context"
	"fmt"
	"testing"

	"manydb/internal/db"
)

// #1072: a DateTime64 after 11 April 2262 was shown as a time of 1677 to 1715, and its row could not be found by it.
func TestLateDateTime64(t *testing.T) {
	s, ctx := open(t), context.Background()
	for _, typ := range []string{"DateTime64(0)", "DateTime64(3)", "DateTime64(6, 'America/New_York')", "Nullable(DateTime64(8, 'Asia/Kolkata'))"} {
		name := tmpTable(t, s, "id Int64, d "+typ+", a Array("+typ+"), v String")
		for i, d := range []string{"1900-01-02 00:00:00", "1969-12-31 23:59:59", "2262-04-11 00:00:00", "2262-04-12 12:00:00", "2299-12-30 23:59:59"} {
			if _, err := s.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES (%d, '%s', ['%s'], 'old')", name, i, d, d), 0); err != nil {
				t.Fatal(err)
			}
		}
		ref := db.ObjRef{Name: name, Kind: db.KindTable}
		res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Sort: []db.Sort{{Column: "id"}}})
		if err != nil {
			t.Fatal(err)
		}
		want, err := s.Exec(ctx, "SELECT substring(toString(d), 1, 19) FROM "+name+" ORDER BY id", 0)
		if err != nil {
			t.Fatal(err)
		}
		var changes []db.Change
		for i, r := range res.Rows {
			if w := db.FormatValue(want.Rows[i][0]); db.FormatValue(r[1]) != w || r[2] != `["`+w+`"]` {
				t.Errorf("%s: shown as %s and %v, the server has %s", typ, db.FormatValue(r[1]), r[2], w)
			}
			changes = append(changes, db.Change{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: r[0]}, {Col: "d", Val: r[1]}, {Col: "a", Val: r[2]}, {Col: "v", Val: r[3]}}, Set: []db.KeyVal{{Col: "v", Val: "new"}}})
		}
		st, err := s.Plan(changes)
		if err == nil {
			err = s.Apply(ctx, st)
		}
		if err != nil {
			t.Errorf("%s: %v", typ, err)
		}
	}
}
