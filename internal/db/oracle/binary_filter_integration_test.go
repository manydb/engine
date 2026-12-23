package oracle

import (
	"fmt"
	"testing"

	"manydb/internal/db"
)

// A RAW column is filtered by the text its cells show: following a foreign key does that.
func TestIntegrationBinaryFilter(t *testing.T) {
	s := open(t, nil)
	drop := func() { s.Exec(ctx, "DROP TABLE binf PURGE", 0) }
	drop()
	t.Cleanup(drop)
	for _, q := range []string{"CREATE TABLE binf (id NUMBER(10) PRIMARY KEY, b RAW(16))",
		"INSERT INTO binf VALUES (1, HEXTORAW('0102ff'))", "INSERT INTO binf VALUES (2, HEXTORAW('616263'))", "INSERT INTO binf VALUES (3, NULL)"} {
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ col, op, val, want string }{
		{"B", "=", `\x0102ff`, "[1]"},
		{"B", "<>", `\x0102ff`, "[2]"},
		{"B", "IN", `\x0102ff, \x616263`, "[1 2]"},
		{"B", "NOT IN", `\x0102ff`, "[2]"},
		{"B", ">", `\x0102ff`, "[2]"},
		{"B", "BETWEEN", `\x01 AND \x02`, "[1]"},
		{"B", "=", `\x0102`, "[]"},
	} {
		q := db.RowQuery{ObjRef: db.ObjRef{Schema: "MANYDB", Name: "BINF", Kind: db.KindTable}, Sort: []db.Sort{{Column: "ID"}}, Columns: []string{"ID"}, Limit: 50, Filters: db.FilterSet{Filters: []db.Filter{{Column: c.col, Op: c.op, Value: c.val, Enabled: true}}}}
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
