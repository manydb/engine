package mssql

import (
	"testing"

	"manydb/internal/db"
)

// #392: a time came with the year 1 and a real with digits it does not have; a row keyed on either must still be found.
func TestIntegrationTimeAndRealValues(t *testing.T) {
	s := open(t, nil)
	run := func(q string) *db.Result {
		t.Helper()
		r, err := s.Exec(ctx, q, 0)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}
	run("CREATE TABLE v (r real, t time, d date, f float, n int, PRIMARY KEY (r, t))")
	run("INSERT INTO v VALUES (0.1, '12:34:56.1234567', '2024-02-29', 0.1, 1), (16777216, '00:00:00', NULL, 1e300, 2), (1.17549435E-38, '23:59:59.9999999', NULL, NULL, 3)")
	ref := db.ObjRef{Schema: "dbo", Name: "v", Kind: db.KindTable}
	read := func() *db.Result {
		t.Helper()
		r, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Sort: []db.Sort{{Column: "n"}}, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := read()
	for i, want := range []string{"0.1", "12:34:56.1234567", "2024-02-29", "0.1"} {
		if got := db.FormatValue(r.Rows[0][i]); got != want {
			t.Errorf("%s = %s, want %s", r.Columns[i].Name, got, want)
		}
	}
	var changes []db.Change
	for _, row := range r.Rows {
		changes = append(changes, db.Change{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "r", Val: row[0]}, {Col: "t", Val: row[1]}}, Set: []db.KeyVal{{Col: "n", Val: "7"}}})
	}
	st, err := s.Plan(changes)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	for _, row := range read().Rows {
		if row[4] != int64(7) {
			t.Errorf("the row was not found by its key: %v", row)
		}
	}
}
