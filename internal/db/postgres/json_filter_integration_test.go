package postgres

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

// A JSON column is filtered by the text its cells show, and by a string without its quotes.
func TestIntegrationJSONFilter(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	name := tempName()
	exec := func(q string) { t.Helper(); must(s.Exec(ctx, q, 0)) }
	t.Cleanup(func() { s.Exec(ctx, "DROP TABLE IF EXISTS "+name, 0) })
	docs := []string{`{"a": 1}`, `{"a": 1, "b": "x, y"}`, `[1]`, `5`, `10`, `1.5`, `"abc"`, `"5"`, `"it's \\ é"`, `true`, `null`, `{}`} // ids 1 to 12
	for _, typ := range []string{"json", "jsonb"} {
		exec("DROP TABLE IF EXISTS " + name)
		exec("CREATE TABLE " + name + " (id int PRIMARY KEY, j " + typ + ")")
		for i, v := range docs {
			exec(fmt.Sprintf("INSERT INTO %s VALUES (%d, %s)", name, i+1, db.PG.Literal(v)))
		}
		exec("INSERT INTO " + name + " VALUES (99, NULL)")
		find := func(op, val string) []int64 {
			t.Helper()
			q := db.RowQuery{ObjRef: db.ObjRef{Schema: "public", Name: name, Kind: db.KindTable}, Sort: []db.Sort{{Column: "id"}}, Limit: 50, Filters: db.FilterSet{Filters: []db.Filter{{Column: "j", Op: op, Value: val, Enabled: true}}}}
			res, err := s.Rows(ctx, q)
			if err != nil {
				t.Errorf("%s %s %s: %v", typ, op, val, err)
				return nil
			}
			got := []int64{}
			for _, r := range res.Rows {
				got = append(got, r[0].(int64))
			}
			if n, err := s.Count(ctx, q, false); err != nil || int(n.N) != len(got) {
				t.Errorf("%s %s %s: counted %d of %v, %v", typ, op, val, n.N, got, err)
			}
			streamed := 0
			if err := s.(db.RowStreamer).StreamRows(ctx, q, func(r *db.Result) error { streamed += len(r.Rows); return nil }); err != nil || streamed != len(got) {
				t.Errorf("%s %s %s: streamed %d of %v, %v", typ, op, val, streamed, got, err)
			}
			return got
		}
		all, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Schema: "public", Name: name, Kind: db.KindTable}, Sort: []db.Sort{{Column: "id"}}, Limit: 50})
		if err != nil || len(all.Rows) != 13 {
			t.Fatal(all, err)
		}
		for i, r := range all.Rows[:12] {
			id, shown := int64(i+1), db.FormatValue(r[1])
			var others []int64
			for o := int64(1); o <= 12; o++ {
				if o != id {
					others = append(others, o)
				}
			}
			for op, want := range map[string][]int64{"=": {id}, "IN": {id}, "<>": others, "NOT IN": others} {
				val := shown
				if strings.HasSuffix(op, "IN") {
					val = db.ListItem(shown)
				}
				if got := find(op, val); !slices.Equal(got, want) {
					t.Errorf("%s %s %s: rows %v, want %v", typ, op, val, got, want)
				}
			}
		}
		for _, c := range []struct{ op, val, want string }{
			{"=", "abc", "[7]"}, {"=", "ABC", "[]"}, {"=", `{"a": 1`, "[]"}, {"=", `{"b":"x, y","a":1}`, "[2]"}, {"IN", "5, abc, zz", "[4 7]"},
			{"BETWEEN", "2 AND 9", "[4]"}, {"IS NULL", "", "[99]"}, {"Contains", "abc", "[7]"}, {"Has prefix", "[", "[3]"}, {"LIKE", "%1%", "[1 2 3 5 6]"},
		} {
			if got := fmt.Sprint(find(c.op, c.val)); got != c.want {
				t.Errorf("%s %s %s: rows %s, want %s", typ, c.op, c.val, got, c.want)
			}
		}
		cols, err := s.Columns(ctx, db.ObjRef{Schema: "public", Name: name, Kind: db.KindTable})
		if err != nil {
			t.Fatal(err)
		}
		fs := db.FilterSet{Filters: []db.Filter{{Column: "j", Op: "=", Value: `{"a": 1}`, Enabled: true}}}
		st, err := db.BulkUpdate(db.PG.WithColumns(cols), db.ObjRef{Schema: "public", Name: name, Kind: db.KindTable}, fs, []db.KeyVal{{Col: "id", Val: 100}}, nil)
		if err == nil {
			err = s.Apply(ctx, []db.Statement{st})
		}
		if got := fmt.Sprint(find("=", `{"a": 1}`), find("<>", "5")); err != nil || got != "[100] [2 3 5 6 7 8 9 10 11 12 100]" {
			t.Errorf("%s: update of the filtered rows: %s, %v", typ, got, err)
		}
	}
}
