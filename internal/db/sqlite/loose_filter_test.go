package sqlite

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"manydb/internal/db"
)

// A computed column of a view and a column without a type are filtered as SQL typed in the editor does.
func TestFilterWithoutColumnType(t *testing.T) {
	s, _ := open(t, nil)
	ctx := context.Background()
	for _, q := range []string{"CREATE TABLE o (id INTEGER PRIMARY KEY, c TEXT, amt REAL)", "INSERT INTO o (c, amt) VALUES ('a', 1), ('a', 2), ('b', 10), ('c', 5), ('c', 6), ('c', 7)",
		"CREATE VIEW lv AS SELECT c, count(*) AS n, sum(amt) AS total FROM o GROUP BY c",
		"CREATE VIEW lu AS SELECT 'a' AS c, 2 AS n UNION SELECT 'b', 1 UNION SELECT 'c', count(*) / 2 FROM o",
		"CREATE TABLE lt (c, x)", "INSERT INTO lt VALUES ('int', 5), ('text', '5'), ('real', 5.5), ('big', 10), ('word', 'abc'), ('null', NULL), ('bytes', X'35')"} {
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	filter := func(col, op, val string) db.FilterSet {
		return db.FilterSet{Filters: []db.Filter{{Column: col, Op: op, Value: val, Enabled: true}}}
	}
	for _, c := range []struct{ table, col, op, val, want string }{
		{"lv", "n", "=", "3", "c"}, {"lv", "n", ">", "1", "a c"}, {"lv", "n", "<", "2", "b"}, {"lv", "n", ">=", "2", "a c"}, {"lv", "n", "<=", "2", "a b"},
		{"lv", "n", "<>", "3", "a b"}, {"lv", "n", "IN", "1, 3", "b c"}, {"lv", "n", "NOT IN", "1, 3", "a"}, {"lv", "total", "=", "3", "a"},
		{"lv", "total", "BETWEEN", "2 AND 11", "a b"}, {"lv", "total", "NOT BETWEEN", "2 AND 11", "c"}, {"lv", "total", ">", "1e1", "c"},
		{"lu", "n", "<", "3", "a b"}, {"lu", "n", "=", "3", "c"},
		{"lt", "x", "=", "5", "int text"}, {"lt", "x", "<>", "5", "big bytes real word"}, {"lt", "x", "=", "5.0", "int"}, {"lt", "x", "=", "abc", "word"},
		{"lt", "x", "<", "6", "int real text"}, {"lt", "x", ">", "5", "big bytes real word"}, {"lt", "x", "=", `\x35`, "bytes"}, {"lt", "x", "IS NULL", "", "null"},
	} {
		q := db.RowQuery{ObjRef: db.ObjRef{Name: c.table}, Filters: filter(c.col, c.op, c.val), Sort: []db.Sort{{Column: "c"}}}
		res, err := s.Rows(ctx, q)
		if err != nil {
			t.Errorf("%s %s %s: %v", c.col, c.op, c.val, err)
			continue
		}
		var got []string
		for _, r := range res.Rows {
			got = append(got, fmt.Sprint(r[0]))
		}
		n, err := s.Count(ctx, q, false)
		if strings.Join(got, " ") != c.want || err != nil || int(n.N) != len(got) {
			t.Errorf("%s: %s %s %s: %v, want %s; counted %d %v", c.table, c.col, c.op, c.val, got, c.want, n.N, err)
		}
	}
	cols, err := s.Columns(ctx, db.ObjRef{Name: "lt"})
	if err != nil {
		t.Fatal(err)
	}
	d, _ := db.DialectFor("sqlite")
	st, err := db.BulkUpdate(d.WithColumns(cols), db.ObjRef{Name: "lt"}, filter("x", "<", "6"), []db.KeyVal{{Col: "x", Val: "hit"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, []db.Statement{st}); err != nil {
		t.Fatal(err)
	}
	if r, err := s.Exec(ctx, "SELECT group_concat(c, ' ' ORDER BY c) FROM lt WHERE x = 'hit'", 0); err != nil || r.Rows[0][0] != "int real text" {
		t.Errorf("updated %v %v", r, err)
	}
}
