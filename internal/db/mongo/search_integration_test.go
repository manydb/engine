package mongo

import (
	"testing"

	"manydb/internal/db"
)

// #595: values inside documents and lists were not found, nor those of a field that the sample of 100 documents does not have.
func TestSearchInsideDocuments(t *testing.T) {
	s, ctx := open(t)
	const coll = "it_search_docs"
	drop := func() { s.Exec(ctx, "db."+coll+".drop()", 0) }
	drop()
	defer drop()
	if _, err := s.Exec(ctx, `db.`+coll+`.insertMany([
		{_id:1, address:{city:"Oslo", geo:{lat:59.9, at:ISODate("2024-05-06T07:08:09Z")}}, tags:["a", 42], lines:[{sku:"AB-1", n:NumberLong(7)}, {sku:"AB-2", more:[[{x:"deep"}]]}]},
		{_id:2, address:{city:"Bergen", "p.q":{"$d":"dotted"}}, tags:[], lines:null, by:ObjectId("507f1f77bcf86cd799439011"), raw:BinData(0,"AAEC")},
		{_id:3, address:"Oslogate 4"}]);
		for (let i = 4; i < 150; i++) db.`+coll+`.insertOne(i < 121 ? {_id:i} : {_id:i, late:"needle" + i})`, 0); err != nil {
		t.Fatal(err)
	}
	ref := db.ObjRef{Name: coll, Kind: db.KindTable}
	for _, c := range []struct {
		col, op, val string
		want         int64
	}{
		{db.AnyColumn, "Contains", "oslo", 2}, {db.AnyColumn, "=", "Oslo", 1}, {db.AnyColumn, "Contains", "deep", 1}, {db.AnyColumn, "Contains", "dotted", 1},
		{db.AnyColumn, "Contains", "2024-05-06", 1}, {db.AnyColumn, "Contains", "59.9", 1}, {db.AnyColumn, "=", "59.9", 1}, {db.AnyColumn, "Has prefix", "ab-", 1}, {db.AnyColumn, "Has suffix", "-2", 1},
		{db.AnyColumn, "Contains", "507f1f77", 1}, {db.AnyColumn, "Contains", "needle130", 1}, {db.AnyColumn, "=", "needle130", 1}, {db.AnyColumn, "Not contains", "needle", 120}, {db.AnyColumn, "<>", "needle130", 148},
		{db.AnyColumn, "Contains", "city", 0}, {db.AnyColumn, "Contains", "o.lo", 0}, // names are not values, and the value is no pattern
		{"address", "Contains", "oslo", 2}, {"address", "Not contains", "oslo", 147}, {"lines", "Contains", "ab-2", 1}, {"tags", "Contains", "42", 1}, {"tags", "Contains", "A", 1}, {"late", "Contains", "needle130", 1},
	} {
		q := db.RowQuery{ObjRef: ref, Limit: 200, Filters: db.FilterSet{Filters: []db.Filter{{Column: c.col, Op: c.op, Value: c.val, Enabled: true}}}}
		n, err := s.Count(ctx, q, false)
		r, err2 := s.Rows(ctx, q)
		if err != nil || err2 != nil || n.N != c.want || int64(len(r.Rows)) != c.want {
			t.Errorf("%q %s %s: %d (%v %v), want %d", c.col, c.op, c.val, n.N, err, err2, c.want)
		}
	}
}
