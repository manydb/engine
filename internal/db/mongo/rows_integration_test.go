package mongo

import (
	"strconv"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"manydb/internal/db"
)

func TestIntegrationSortedPagesAndTextFilters(t *testing.T) {
	s, ctx := open(t)
	name := tempColl(t, s, ctx)
	c := s.client.Database("manydb").Collection(name)
	const n = 30000
	docs := make([]any, n)
	for i := range docs {
		docs[i] = bson.D{{Key: "_id", Value: i}, {Key: "g", Value: i % 3}, {Key: "t", Value: "line\n" + strconv.Itoa(i)}, {Key: "d", Value: float64(i) + 0.5}, {Key: "at", Value: time.Date(2020, 1, 1+i, 0, 0, 0, 0, time.UTC)}, {Key: "o", Value: bson.D{{Key: "k", Value: i}}}}
	}
	if _, err := c.InsertMany(ctx, docs); err != nil {
		t.Fatal(err)
	}
	ref := db.ObjRef{Name: name, Kind: db.KindTable}
	pages := func(what string) {
		t.Helper()
		seen := map[any]bool{}
		for off := 0; off < n; off += 3000 {
			r, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Sort: []db.Sort{{Column: "g"}}, Limit: 3000, Offset: off})
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range r.Rows {
				seen[row[0]] = true
			}
		}
		if len(seen) != n {
			t.Errorf("%s: the pages show %d of %d documents", what, len(seen), n)
		}
	}
	pages("no index")
	exec(t, s, ctx, `db.`+name+`.createIndex({g: -1, d: 1})`, 0)
	pages("index")
	count := func(col, op, v string) int64 {
		t.Helper()
		r, err := s.Count(ctx, db.RowQuery{ObjRef: ref, Filters: db.FilterSet{Filters: []db.Filter{{Column: col, Op: op, Value: v, Enabled: true}}}}, false)
		if err != nil {
			t.Fatalf("%s %s %s: %v", col, op, v, err)
		}
		return r.N
	}
	for _, f := range []struct {
		col, op, v string
		want       int64
	}{{"_id", "Contains", "2999", 13}, {"d", "Has suffix", "999.5", 30}, {"_id", "Not contains", "2999", n - 13}, {"at", "Has prefix", "2020-02", 29}, {"t", "LIKE", "line%99", 300}, {"o", "=", `{"k":7}`, 1}, {"", "Contains", "2020-01-05", 1}} {
		if got := count(f.col, f.op, f.v); got != f.want {
			t.Errorf("%s %s %s: %d documents, want %d", f.col, f.op, f.v, got, f.want)
		}
	}
	exec(t, s, ctx, `db.`+name+`.insertMany([{_id: "x2999", v: 42}, {_id: "a", v: "x42"}, {_id: "b", v: [1, "42"]}, {_id: "c", v: null}, {_id: "d", v: {k: 1}}])`, 0)
	s.cache[s.cur+"."+name].types["v"] = "mixed"
	if got := count("v", "Contains", "42"); got != 3 {
		t.Errorf("mixed field: %d documents, want 3", got)
	}
}
