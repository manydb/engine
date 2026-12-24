package mssql

import (
	"fmt"
	"testing"

	"manydb/internal/db"
)

// A binary column is filtered by the text its cells show: following a foreign key does that.
func TestIntegrationBinaryFilter(t *testing.T) {
	s := open(t, nil)
	for _, q := range []string{"CREATE TABLE bin (id int PRIMARY KEY, b binary(3), v varbinary(max))",
		"INSERT INTO bin VALUES (1, 0x0102ff, 0x0102ff), (2, 0x616263, 0x616263), (3, NULL, NULL)"} {
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ col, op, val, want string }{
		{"b", "=", `\x0102ff`, "[1]"},
		{"b", "<>", `\x0102ff`, "[2]"},
		{"b", "IN", `\x0102ff, \x616263`, "[1 2]"},
		{"b", "NOT IN", `\x0102ff`, "[2]"},
		{"b", ">", `\x0102ff`, "[2]"},
		{"b", "BETWEEN", `\x01 AND \x02`, "[1]"},
		{"b", "=", `\x0102`, "[]"},
		{"v", "=", `\x0102ff`, "[1]"},
		{"v", "<>", `\x0102ff`, "[2]"},
		{"v", "IN", `\x0102ff, \x616263`, "[1 2]"},
		{"v", "NOT IN", `\x0102ff`, "[2]"},
		{"v", ">", `\x0102ff`, "[2]"},
		{"v", "BETWEEN", `\x01 AND \x02`, "[1]"},
		{"v", "=", `\x0102`, "[]"},
	} {
		q := db.RowQuery{ObjRef: db.ObjRef{Schema: "dbo", Name: "bin"}, Sort: []db.Sort{{Column: "id"}}, Columns: []string{"id"}, Limit: 50, Filters: db.FilterSet{Filters: []db.Filter{{Column: c.col, Op: c.op, Value: c.val, Enabled: true}}}}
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
