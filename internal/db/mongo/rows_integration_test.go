package mongo

import (
	"context"
	"strconv"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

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

// With an index on the sort field the server must be able to use it, with or without a filter; and the names and values
// that need more than a plain query document.
func TestIntegrationSortUsesIndexAndOddFilters(t *testing.T) {
	s, ctx := open(t)
	name := tempColl(t, s, ctx)
	c := s.client.Database("manydb").Collection(name)
	docs := make([]any, 3000)
	for i := range docs {
		docs[i] = bson.D{{Key: "_id", Value: i}, {Key: "g", Value: i % 3}, {Key: "st", Value: i % 2}, {Key: "tags", Value: bson.A{"007", strconv.Itoa(i)}}, {Key: "nums", Value: bson.A{i}}, {Key: "a.b", Value: i}, {Key: "$d", Value: "x" + strconv.Itoa(i)}}
	}
	if _, err := c.InsertMany(ctx, docs); err != nil {
		t.Fatal(err)
	}
	ref := db.ObjRef{Name: name, Kind: db.KindTable}
	half := db.FilterSet{Filters: []db.Filter{{Column: "st", Op: "=", Value: "1", Enabled: true}}}
	sortOf := func(fs db.FilterSet) string { // the sort the server got, from its own log of slow operations
		t.Helper()
		if err := s.client.Database("manydb").RunCommand(ctx, bson.D{{Key: "profile", Value: 2}}).Err(); err != nil {
			t.Fatal(err)
		}
		_, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Filters: fs, Sort: []db.Sort{{Column: "g"}}, Limit: 10})
		s.client.Database("manydb").RunCommand(ctx, bson.D{{Key: "profile", Value: 0}})
		if err != nil {
			t.Fatal(err)
		}
		cur, err := s.client.Database("manydb").Collection("system.profile").Find(ctx, bson.D{{Key: "command.find", Value: name}, {Key: "command.sort", Value: bson.D{{Key: "$exists", Value: true}}}}, options.Find().SetSort(bson.D{{Key: "$natural", Value: -1}}).SetLimit(1))
		if err != nil {
			t.Fatal(err)
		}
		var got []struct {
			Command struct{ Sort bson.D }
			Plan    string `bson:"planSummary"`
			InMem   bool   `bson:"hasSortStage"`
		}
		if err := cur.All(ctx, &got); err != nil || len(got) != 1 {
			t.Fatalf("profile: %v %v", got, err)
		}
		return extJSON(got[0].Command.Sort) + " in memory: " + strconv.FormatBool(got[0].InMem)
	}
	t.Cleanup(func() { s.client.Database("manydb").Collection("system.profile").Drop(context.Background()) })
	for _, fs := range []db.FilterSet{{}, half} {
		if got := sortOf(fs); got != `{"g":1,"_id":1} in memory: true` {
			t.Errorf("no index, %d filters: %s", len(fs.Filters), got)
		}
	}
	exec(t, s, ctx, `db.`+name+`.createIndex({g: 1})`, 0)
	for _, fs := range []db.FilterSet{{}, half} {
		if got := sortOf(fs); got != `{"g":1} in memory: false` {
			t.Errorf("indexed, %d filters: %s", len(fs.Filters), got)
		}
	}
	for _, f := range []struct {
		col, op, v string
		want       int64
	}{{"tags", "=", "007", 3000}, {"tags", "=", "123", 1}, {"nums", "=", "123", 1}, {"tags", "=", `["007","5"]`, 1}, {"g", "Has suffix", "", 3000}, {"a.b", "=", "5", 1}, {"a.b", "<", "5", 5}, {"a.b", "BETWEEN", "3 AND 5", 3},
		{"a.b", "Contains", "2999", 1}, {"a.b", "NOT IN", "1,2", 2998}, {"$d", "=", "x5", 1}, {"$d", "Has prefix", "x299", 11}, {"$d", "IS NULL", "", 0}, {"$d", "IS NOT NULL", "", 3000}, {"", "Contains", "x2999", 1}} {
		r, err := s.Count(ctx, db.RowQuery{ObjRef: ref, Filters: db.FilterSet{Filters: []db.Filter{{Column: f.col, Op: f.op, Value: f.v, Enabled: true}}}}, false)
		if err != nil || r.N != f.want {
			t.Errorf("%s %s %q: %d documents (%v), want %d", f.col, f.op, f.v, r.N, err, f.want)
		}
	}
}
