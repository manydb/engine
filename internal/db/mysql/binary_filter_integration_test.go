package mysql

import (
	"context"
	"fmt"
	"testing"

	"manydb/internal/db"
)

// A binary column is filtered by the text its cells show: following a foreign key does that.
func TestIntegrationBinaryFilter(t *testing.T) {
	s, ctx := open(t), context.Background()
	name := tempTable(t, s)
	exec(t, s, "CREATE TABLE "+name+" (id int PRIMARY KEY, b BINARY(3), v VARBINARY(20), s VARCHAR(20))")
	exec(t, s, "INSERT INTO "+name+" VALUES (1, X'0102ff', X'0102ff', '\\\\x616263'), (2, 'abc', 'abc', 'abc'), (3, NULL, NULL, NULL)")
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
		{"v", "=", `abc`, "[2]"},
		{"v", "=", `\xzz`, "[]"},
		{"s", "=", `\x616263`, "[1]"},
	} {
		q := db.RowQuery{ObjRef: ref(name), Sort: []db.Sort{{Column: "id"}}, Columns: []string{"id"}, Limit: 50, Filters: db.FilterSet{Filters: []db.Filter{{Column: c.col, Op: c.op, Value: c.val, Enabled: true}}}}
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
		streamed := []any{}
		if err := s.StreamRows(ctx, q, func(r *db.Result) error {
			for _, row := range r.Rows {
				streamed = append(streamed, row[0])
			}
			return nil
		}); err != nil || fmt.Sprint(streamed) != c.want {
			t.Errorf("%s %s %s: streamed %v, want %s, %v", c.col, c.op, c.val, streamed, c.want, err)
		}
	}
}
