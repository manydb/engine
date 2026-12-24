package sqlite

import (
	"context"
	"fmt"
	"testing"

	"manydb/internal/db"
)

// Bytes are found by the text a cell shows, in a column of any type; text that is spelled alike is found with them.
func TestBinaryFilter(t *testing.T) {
	s, _ := open(t, nil)
	ctx := context.Background()
	for _, q := range []string{"CREATE TABLE bin (id INTEGER PRIMARY KEY, b BLOB, t TEXT)",
		`INSERT INTO bin VALUES (1, X'0102ff', X'0102ff'), (2, X'616263', 'abc'), (3, NULL, NULL), (4, 'abc', '\x0102ff')`} {
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ col, op, val, want string }{
		{"b", "=", `\x0102ff`, "[1]"},
		{"b", "<>", `\x0102ff`, "[2 4]"},
		{"b", "IN", `\x0102ff, \x616263`, "[1 2]"},
		{"b", "NOT IN", `\x0102ff`, "[2 4]"},
		{"b", ">", `\x0102ff`, "[2]"},
		{"b", "BETWEEN", `\x01 AND \x02`, "[1]"},
		{"b", "=", `\x0102`, "[]"},
		{"t", "=", `\x0102ff`, "[1 4]"},
		{"t", "<>", `\x0102ff`, "[2]"},
		{"t", "NOT IN", `\x0102ff, x`, "[2]"},
		{"t", "=", `abc`, "[2]"},
		{"b", "=", `abc`, "[4]"},
		{"t", "IS NULL", ``, "[3]"},
	} {
		q := db.RowQuery{ObjRef: db.ObjRef{Name: "bin"}, Sort: []db.Sort{{Column: "id"}}, Columns: []string{"id"}, Limit: 50, Filters: db.FilterSet{Filters: []db.Filter{{Column: c.col, Op: c.op, Value: c.val, Enabled: true}}}}
		res, err := s.Rows(ctx, q)
		if err != nil {
			t.Errorf("%s %s %s: %v", c.col, c.op, c.val, err)
			continue
		}
		got := []any{}
		for _, r := range res.Rows {
			got = append(got, r[0])
		}
		n, err := s.Count(ctx, q, false)
		if fmt.Sprint(got) != c.want || err != nil || int(n.N) != len(got) {
			t.Errorf("%s %s %s: rows %v, want %s; counted %d %v", c.col, c.op, c.val, got, c.want, n.N, err)
		}
	}
}
