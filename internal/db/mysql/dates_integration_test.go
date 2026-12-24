package mysql

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

// #1034: 0001-01-01 was sent as 0000-00-00, so an edit or a delete of that row went to the row 0000-00-00. Every date that
// the server holds has to find its own row and to be stored again as it was.
func TestIntegrationExtremeDates(t *testing.T) {
	ctx := context.Background()
	const lax = "SET SESSION sql_mode = 'ALLOW_INVALID_DATES'" // zero dates may be stored, as on MariaDB by default
	days := []string{"0000-00-00", "0001-01-01", "0001-01-02", "1000-01-01", "1582-10-10", "1969-12-31", "2024-02-29", "2024-05-00", "2026-03-08", "9999-12-31"}
	var clocks []string
	for _, d := range days {
		clocks = append(clocks, d+" 00:00:00.000000")
	}
	clocks = append(clocks, "0001-01-01 00:00:00.000001", "1969-12-31 23:59:59.999999", "2026-03-08 02:30:00.000000", "9999-12-31 23:59:59.999999") // 02:30 is not there in New York
	slices.Sort(clocks)
	stamps := []string{"0000-00-00 00:00:00.000000", "1970-01-01 00:00:01.000000", "2026-03-08 02:30:00.000000", "2038-01-19 03:14:07.999999"}
	for _, c := range []struct {
		typ    string
		values []string
	}{
		{"date", days}, {"datetime(6)", clocks}, {"timestamp(6)", stamps},
		{"time(6)", []string{"-838:59:59.000000", "00:00:00.000000", "00:00:00.000001", "838:59:59.000000"}},
		{"year", []string{"0000", "1901", "2155"}},
	} {
		for _, more := range []string{"", ", f float"} { // a table with a FLOAT is read by prepared statements
			t.Run(c.typ+more, func(t *testing.T) {
				s := open(t, lax, "SET SESSION time_zone = '+00:00'")
				name := tempTable(t, s)
				exec(t, s, "CREATE TABLE "+name+" (k "+c.typ+" NOT NULL PRIMARY KEY, c "+c.typ+" NULL, v varchar(20)"+more+")")
				for _, v := range c.values {
					exec(t, s, fmt.Sprintf("INSERT INTO %s (k, c, v) VALUES ('%s', '%[2]s', 'old')", name, v))
				}
				text := func() string { // as the server writes them
					var out []string
					for _, r := range exec(t, s, "SELECT CONCAT_WS('|', CAST(k AS CHAR), CAST(c AS CHAR), v) FROM "+name+" ORDER BY k").Rows {
						out = append(out, fmt.Sprint(r[0]))
					}
					return strings.Join(out, "\n")
				}
				want := func(edit func(i int, v string) string) string {
					var out []string
					for i, v := range c.values {
						if l := edit(i, v); l != "" {
							out = append(out, l)
						}
					}
					return strings.Join(out, "\n")
				}
				send := func(c ...db.Change) {
					t.Helper()
					st, err := s.Plan(c)
					if err != nil {
						t.Fatal(err)
					}
					if err := s.Apply(ctx, st); err != nil {
						t.Fatal(err)
					}
				}
				before := text()
				if w := want(func(_ int, v string) string { return v + "|" + v + "|old" }); before != w {
					t.Fatalf("the table holds\n%s\nwant\n%s", before, w)
				}
				res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref(name), Sort: []db.Sort{{Column: "k"}}})
				if err != nil {
					t.Fatal(err)
				}
				for i, r := range res.Rows {
					key := []db.KeyVal{{Col: "k", Val: r[0]}}
					send(db.Change{Kind: db.Update, ObjRef: ref(name), Key: key, Set: []db.KeyVal{{Col: "v", Val: "new"}}})
					if got, w := text(), want(func(j int, v string) string {
						if i == j {
							return v + "|" + v + "|new"
						}
						return v + "|" + v + "|old"
					}); got != w {
						t.Fatalf("an edit of %v:\n%s\nwant\n%s", r[0], got, w)
					}
					send(db.Change{Kind: db.Delete, ObjRef: ref(name), Key: key})
					if got, w := text(), want(func(j int, v string) string {
						if i == j {
							return ""
						}
						return v + "|" + v + "|old"
					}); got != w {
						t.Fatalf("after deleting %v:\n%s\nwant\n%s", r[0], got, w)
					}
					send(db.Change{Kind: db.Insert, ObjRef: ref(name), Set: []db.KeyVal{{Col: "k", Val: r[0]}, {Col: "c", Val: r[1]}, {Col: "v", Val: "old"}}})
					if got := text(); got != before {
						t.Fatalf("%v put back:\n%s\nwant\n%s", r[0], got, before)
					}
				}
			})
		}
	}
}
