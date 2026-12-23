package oracle

import (
	"fmt"
	"strings"
	"testing"

	"manydb/internal/db"
)

// A CHAR is filled up with blanks: a filter finds it by the value that was put in, as SQL typed in the editor does.
func TestIntegrationCharFilter(t *testing.T) {
	s := open(t, nil)
	drop := func() { s.Exec(ctx, "DROP TABLE charf PURGE", 0) }
	drop()
	t.Cleanup(drop)
	long := strings.Repeat("x", 2000)
	for _, st := range []string{
		"CREATE TABLE charf (id NUMBER(10) PRIMARY KEY, c CHAR(5), u CHAR(5 CHAR), n NCHAR(5), v VARCHAR2(10), l CHAR(2000))",
		"INSERT INTO charf VALUES (1, 'ab', 'é', N'漢', 'ab', '" + long + "')",
		"INSERT INTO charf VALUES (2, 'abcde', 'bé', N'ab', 'ab   ', 'x')",
		"INSERT INTO charf VALUES (3, 'b', 'c', N'c', 'b', 'y')",
		"INSERT INTO charf VALUES (4, NULL, NULL, NULL, NULL, NULL)",
	} {
		if _, err := s.Exec(ctx, st, 0); err != nil {
			t.Fatal(err)
		}
	}
	tbl := db.ObjRef{Schema: "MANYDB", Name: "CHARF", Kind: db.KindTable}
	for _, c := range []struct{ col, op, val, want string }{
		{"C", "=", "ab", "[1]"},
		{"C", "=", "ab   ", "[1]"}, // as a cell shows it
		{"C", "=", "abcdef", "[]"},
		{"C", "<>", "ab", "[2 3]"},
		{"C", "IN", "ab, b", "[1 3]"},
		{"C", "NOT IN", "ab, b", "[2]"},
		{"C", "<=", "ab", "[1]"},
		{"C", ">", "ab", "[2 3]"},
		{"C", "BETWEEN", "ab AND b", "[1 2 3]"},
		{"C", "NOT BETWEEN", "ab AND abcde", "[3]"},
		{"C", "Contains", "b", "[1 2 3]"},
		{"C", "Has prefix", "ab", "[1 2]"},
		{"C", "Has suffix", "b", "[1 3]"},
		{"C", "Has suffix", "b   ", "[1]"}, // typed blanks are looked for as they are stored
		{"U", "=", "é", "[1]"},
		{"N", "=", "漢", "[1]"},
		{"N", "IN", "ab, 漢", "[1 2]"},
		{"N", "Has suffix", "b", "[2]"},
		{"L", "=", long, "[1]"},
		{"L", "=", long + "x", "[]"},
		{"L", "IN", long + "x, y", "[3]"},
		{"V", "=", "ab", "[1]"}, // a VARCHAR2 keeps its blanks, and they count
		{"V", "=", "ab   ", "[2]"},
		{"V", "<>", "ab", "[2 3]"},
		{"V", "Has suffix", "b", "[1 3]"},
		{db.AnyColumn, "=", "ab", "[1 2]"},
		{db.AnyColumn, "<>", "b", "[1 2 4]"},
	} {
		q := db.RowQuery{ObjRef: tbl, Limit: 50, Filters: db.FilterSet{Filters: []db.Filter{{Column: c.col, Op: c.op, Value: c.val, Enabled: true}}}}
		res, err := s.Rows(ctx, q)
		if err != nil {
			t.Errorf("%s %s %.10q: %v", c.col, c.op, c.val, err)
			continue
		}
		ids := []any{}
		for _, r := range res.Rows {
			ids = append(ids, r[0])
		}
		if got := fmt.Sprint(ids); got != c.want {
			t.Errorf("%s %s %.10q: rows %s, want %s", c.col, c.op, c.val, got, c.want)
		}
		if n, err := s.Count(ctx, q, false); err != nil || n.N != int64(len(ids)) {
			t.Errorf("%s %s %.10q: count %v %v, rows %v", c.col, c.op, c.val, n, err, ids)
		}
	}
	// a bulk update writes the rows the grid shows
	cols, err := s.Columns(ctx, tbl)
	if err != nil {
		t.Fatal(err)
	}
	fs := db.FilterSet{Filters: []db.Filter{{Column: "C", Op: "<>", Value: "ab", Enabled: true}}}
	st, err := db.BulkUpdate(dialect.WithColumns(cols), tbl, fs, []db.KeyVal{{Col: "V", Val: "hit"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, []db.Statement{st}); err != nil {
		t.Fatal(err)
	}
	res, err := s.Exec(ctx, "SELECT id FROM charf WHERE v = 'hit' ORDER BY id", 0)
	if err != nil || fmt.Sprint(res.Rows) != "[[2] [3]]" {
		t.Errorf("updated %v %v", res, err)
	}
}
