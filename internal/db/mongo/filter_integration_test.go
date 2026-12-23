package mongo

import (
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"manydb/internal/db"
)

func TestIntegrationFiltersMeanWhatTheGridShows(t *testing.T) {
	s, ctx := open(t)
	name := tempColl(t, s, ctx)
	oid := bson.NewObjectID()
	var docs []any
	for i := range int32(150) { // the sample is 100 documents
		d := bson.D{e("_id", i), e("i", i), e("c", "a,b"+string(rune('0'+i%3))), e("bin", bson.Binary{Subtype: 5, Data: []byte{1, 2}}), e("x.y", i%7)}
		switch {
		case i == 3:
			d = append(d, e("arr", bson.A{int32(1), nil}))
		case i == 4:
			d = append(d, e("arr", nil))
		case i >= 120:
			d = append(d, e("late", i), e("day", bson.DateTime(1700000000000)), e("ref", oid))
		case i >= 110:
			d = append(d, e("mixed", []any{oid, oid.Hex(), bson.DateTime(1704067200000), true, "x"}[i%5]))
		}
		docs = append(docs, d)
	}
	if _, err := s.client.Database("manydb").Collection(name).InsertMany(ctx, docs); err != nil {
		t.Fatal(err)
	}
	ref := db.ObjRef{Name: name, Kind: db.KindTable}
	for _, c := range []struct {
		col, op, val string
		want         int
	}{
		{"i", ">", "2.5", 147}, {"i", "<", "3000000000", 150}, {"i", "=", "5.0", 1}, {"i", "BETWEEN", "0.5 AND 1e1", 10}, {"i", "=", "x", 0},
		{"c", "IN", "'a,b0','a,b1'", 100}, {"c", "NOT IN", `"a,b0"`, 100}, {"bin", "=", `\x0102`, 150}, {"bin", "<>", `\x0102`, 0},
		{"late", "=", "130", 1}, {"late", ">", "130", 19}, {"late", "Contains", "13", 10}, {"late", "IN", "130,131", 2}, {"late", "IS NULL", "", 120},
		{"day", ">", "2023-11-14", 30}, {"day", "Contains", "2023-11-14", 30}, {"ref", "=", oid.Hex(), 30}, {"nowhere", "=", "1", 0},
		{"mixed", "=", oid.Hex(), 4}, {"mixed", "=", "2024-01-01 00:00:00", 2}, {"mixed", "=", "true", 2}, {"mixed", "=", "x", 2},
		{"arr", "IS NULL", "", 149}, {"arr", "IS NOT NULL", "", 1}, {"arr", "=", "1", 1},
	} {
		q := db.RowQuery{ObjRef: ref, Filters: db.FilterSet{Filters: []db.Filter{{Column: c.col, Op: c.op, Value: c.val, Enabled: true}}}}
		res, err := s.Rows(ctx, q)
		if err != nil {
			t.Errorf("%s %s %s: %v", c.col, c.op, c.val, err)
			continue
		}
		n, err := s.Count(ctx, q, false)
		if len(res.Rows) != c.want || n.N != int64(c.want) || err != nil {
			t.Errorf("%s %s %s: %d rows, count %d %v, want %d", c.col, c.op, c.val, len(res.Rows), n.N, err, c.want)
		}
	}
	// a sort by a field with a dot in its name
	last, seen := int64(-1), map[any]bool{}
	for off := 0; off < 150; off += 50 {
		res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Sort: []db.Sort{{Column: "x.y"}}, Limit: 50, Offset: off})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range res.Rows {
			if v := r[col(res, "x.y")].(int64); v < last {
				t.Fatalf("%d after %d", v, last)
			} else {
				last = v
			}
			seen[r[col(res, "_id")]] = true
		}
	}
	if len(seen) != 150 {
		t.Errorf("%d of 150 documents in the sorted pages", len(seen))
	}
}
