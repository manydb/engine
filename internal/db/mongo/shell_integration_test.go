package mongo

import (
	"reflect"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestIntegrationShellKeepsLongsAndFields(t *testing.T) {
	s, ctx := open(t)
	name := tempColl(t, s, ctx)
	c := s.client.Database("manydb").Collection(name)
	doc := bson.D{{Key: "_id", Value: int32(1)}, {Key: "n", Value: int64(9007199254740993)}, {Key: "in", Value: bson.D{{Key: "a", Value: bson.A{int64(-9007199254740995)}}}}, {Key: "m", Value: int32(2)}}
	if _, err := c.InsertOne(ctx, doc); err != nil {
		t.Fatal(err)
	}
	r := exec(t, s, ctx, `db.`+name+`.findOne()`, 0)
	if r.Rows[0][col(r, "n")] != int64(9007199254740993) || r.Rows[0][col(r, "in")] != `{"a":[-9007199254740995]}` {
		t.Errorf("findOne = %v", r.Rows)
	}
	if r = exec(t, s, ctx, `db.`+name+`.distinct("n")`, 0); r.Rows[0][0] != int64(9007199254740993) {
		t.Errorf("distinct = %v", r.Rows)
	}
	exec(t, s, ctx, `db.`+name+`.find().forEach(d => { d._id = 2; d.m = d.m + 1; db.`+name+`.insertOne(d); })`, 0)
	var got bson.D
	if err := c.FindOne(ctx, bson.D{{Key: "_id", Value: 2}}).Decode(&got); err != nil {
		t.Fatal(err)
	}
	doc[0].Value, doc[3].Value = int32(2), int32(3)
	if !reflect.DeepEqual(got, doc) {
		t.Errorf("copied document = %v, want %v", got, doc)
	}
	for _, st := range []string{`.updateOne({_id: 1}, {m: 5})`, `.updateMany({}, {m: 5})`, `.replaceOne({_id: 1}, {$set: {m: 5}})`} {
		if _, err := s.Exec(ctx, "db."+name+st, 0); err == nil {
			t.Errorf("%s ran", st)
		}
	}
	exec(t, s, ctx, `db.`+name+`.updateOne({_id: 1}, [{$set: {m: {$add: ["$m", 1]}}}])`, 0) // a pipeline
	exec(t, s, ctx, `db.`+name+`.updateOne({_id: 1}, {$set: {l: Long("5"), i: Int32(5), d: Double(5), x: Decimal128("5.0")}})`, 0)
	got = nil
	if err := c.FindOne(ctx, bson.D{{Key: "_id", Value: 1}}).Decode(&got); err != nil {
		t.Fatal(err)
	}
	dec, _ := bson.ParseDecimal128("5.0")
	if len(got) != 8 || !reflect.DeepEqual(got[3:], bson.D{{Key: "m", Value: int32(3)}, {Key: "d", Value: 5.0}, {Key: "i", Value: int32(5)}, {Key: "l", Value: int64(5)}, {Key: "x", Value: dec}}) {
		t.Errorf("after the updates: %v", got)
	}
}
