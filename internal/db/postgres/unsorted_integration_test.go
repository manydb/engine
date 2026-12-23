package postgres

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"manydb/internal/db"
)

// PostgreSQL has no order for json, xml, point and the like: such a column is sorted by its text, and each row is on one page.
func TestIntegrationSortByText(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	name := tempName()
	t.Cleanup(func() { s.Exec(ctx, "DROP TABLE IF EXISTS "+name, 0) })
	me := fmt.Sprint(must(s.Exec(ctx, "SELECT current_user::text", 0)).Rows[0][0])
	vals := map[string][3]string{"point": {"(1,2)", "(3,4)", "(5,6)"}, "line": {"{1,2,3}", "{4,5,6}", "{7,8,9}"}, "lseg": {"[(1,2),(3,4)]", "[(3,4),(5,6)]", "[(5,6),(7,8)]"}, "box": {"(3,4),(1,2)", "(5,6),(3,4)", "(7,8),(5,6)"},
		"path": {"((1,2))", "((3,4))", "((5,6))"}, "polygon": {"((1,2))", "((3,4))", "((5,6))"}, "circle": {"<(1,2),3>", "<(3,4),5>", "<(5,6),7>"}, "xml": {"<a/>", "<b/>", "<c/>"}, "jsonpath": {`$."a"`, `$."b"`, `$."c"`},
		"cid": {"1", "2", "3"}, "xid": {"1", "2", "3"}, "pg_snapshot": {"1:1:", "2:2:", "3:3:"}, "txid_snapshot": {"1:1:", "2:2:", "3:3:"}, "aclitem": {"=a/" + me, "=r/" + me, "=w/" + me}, "json[]": {`{1}`, `{2}`, `{3}`}}
	for _, typ := range db.Unsortable["postgres"] {
		if _, ok := vals[typ]; !ok {
			vals[typ] = [3]string{`"a"`, `"b"`, `"c"`}
		}
	}
	for typ, v := range vals {
		for _, key := range []string{"int PRIMARY KEY", "int"} {
			must(s.Exec(ctx, "DROP TABLE IF EXISTS "+name, 0))
			must(s.Exec(ctx, "CREATE TABLE "+name+" (id "+key+", v "+typ+")", 0))
			lit := func(i int) string { return db.PG.Literal(v[i]) + "::" + typ }
			must(s.Exec(ctx, fmt.Sprintf("INSERT INTO %s SELECT i, CASE i %% 3 WHEN 0 THEN %s WHEN 1 THEN %s ELSE %s END FROM generate_series(1, 25) i", name, lit(2), lit(0), lit(1)), 0))
			for _, desc := range []bool{false, true} {
				q := db.RowQuery{ObjRef: db.ObjRef{Schema: "public", Name: name, Kind: db.KindTable}, Sort: []db.Sort{{Column: "v", Desc: desc}}, Limit: 4}
				var ids []int64
				for ; q.Offset < 28; q.Offset += 4 {
					r, err := s.Rows(ctx, q)
					if err != nil {
						t.Fatalf("%s: %v", typ, err)
					}
					for _, row := range r.Rows {
						ids = append(ids, row[0].(int64))
					}
				}
				var streamed []int64
				if err := s.(db.RowStreamer).StreamRows(ctx, q, func(r *db.Result) error {
					for _, row := range r.Rows {
						streamed = append(streamed, row[0].(int64))
					}
					return nil
				}); err != nil {
					t.Fatalf("%s: %v", typ, err)
				}
				rank := func(id int64) int64 { return (id + 2) % 3 } // which of the three values the row has
				for what, got := range map[string][]int64{"pages": ids, "stream": streamed} {
					ordered := slices.IsSortedFunc(got, func(a, b int64) int {
						if desc {
							a, b = b, a
						}
						return int(rank(a) - rank(b))
					})
					all := slices.Compact(slices.Sorted(slices.Values(got)))
					if !ordered || len(got) != 25 || len(all) != 25 {
						t.Errorf("%s %s, id %s, desc %v: %v", typ, what, key, desc, got)
					}
				}
			}
		}
	}
}
