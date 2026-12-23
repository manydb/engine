package postgres

import (
	"context"
	"fmt"
	"testing"

	"manydb/internal/db"
)

// "Any column" with = and its relatives compares as text in every column: 'Bob' is not a number, and MySQL would take it
// for 0 and match (or, negated, leave out) every row with a 0 or a false.
func TestIntegrationAnyColumnEquality(t *testing.T) {
	s := openTest(t)
	name := tempName()
	run := func(q string) { must(s.Exec(context.Background(), q, 0)) }
	t.Cleanup(func() { s.Exec(context.Background(), "DROP TABLE IF EXISTS "+name, 0) })
	run("CREATE TABLE " + name + " (id int PRIMARY KEY, active boolean, n int, name varchar(20))")
	run("INSERT INTO " + name + " VALUES (1, false, 0, 'Al'), (2, true, 5, 'Bob'), (3, true, NULL, 'Cy'), (4, false, 7, NULL)")
	for _, c := range []struct{ op, value, want string }{
		{"<>", "Bob", "[1 3 4]"}, {"NOT IN", "Bob, Al", "[3 4]"}, {"=", "Bob", "[2]"}, {"IN", "Bob, 7", "[2 4]"}, {"<>", "0", "[2 3 4]"}, {"=", "0", "[1]"}, {"Not contains", "o", "[1 3 4]"},
	} {
		r, err := s.Rows(context.Background(), db.RowQuery{ObjRef: db.ObjRef{Schema: "public", Name: name, Kind: db.KindTable}, Sort: []db.Sort{{Column: "id"}},
			Filters: db.FilterSet{Filters: []db.Filter{{Column: db.AnyColumn, Op: c.op, Value: c.value, Enabled: true}}}})
		if err != nil {
			t.Errorf("%s %s: %v", c.op, c.value, err)
			continue
		}
		got := []any{}
		for _, row := range r.Rows {
			got = append(got, row[0])
		}
		if fmt.Sprint(got) != c.want {
			t.Errorf("any column %s %s: rows %v, want %s", c.op, c.value, got, c.want)
		}
	}
}
