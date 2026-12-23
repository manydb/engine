package mysql

import (
	"context"
	"testing"

	"manydb/internal/db"
)

// #392: a FLOAT is shown as 1.1, not as the 64-bit number next to it, and a row keyed on one is still found.
func TestIntegrationFloatValues(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	name := tempTable(t, s) // values of six digits: the server's text protocol sends no more of a FLOAT
	exec(t, s, "CREATE TABLE "+name+" (f FLOAT NOT NULL, d DOUBLE, n INT, PRIMARY KEY (f))")
	exec(t, s, "INSERT INTO "+name+" VALUES (1.1, 1.1, 1), (1234.5, 1e300, 2), (-0.3, 0.1, 3)")
	ref := db.ObjRef{Name: name, Kind: db.KindTable}
	read := func() [][]any {
		t.Helper()
		r, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Sort: []db.Sort{{Column: "n"}}, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		return r.Rows
	}
	rows := read()
	if rows[0][0] != 1.1 || rows[0][1] != 1.1 || rows[1][0] != 1234.5 || rows[2][0] != -0.3 {
		t.Errorf("shown as %v", rows)
	}
	var changes []db.Change
	for _, r := range rows {
		changes = append(changes, db.Change{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "f", Val: r[0]}}, Set: []db.KeyVal{{Col: "n", Val: "7"}}})
	}
	st, err := s.Plan(changes)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	for _, r := range read() {
		if r[2] != int64(7) {
			t.Errorf("the row was not found by its key: %v", r)
		}
	}
}
