package mongo

import (
	"math"
	"reflect"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"manydb/internal/db"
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
	exec(t, s, ctx, `db.`+name+`.insertMany([{_id: 8, u: UUID()}, {_id: 9, u: UUID()}])`, 0) // #730
	if r := exec(t, s, ctx, `db.`+name+`.find({_id: {$gt: 7}})`, 0); len(r.Rows) != 2 || len(db.FormatValue(r.Rows[0][col(r, "u")])) != 36 || r.Rows[0][col(r, "u")] == r.Rows[1][col(r, "u")] {
		t.Errorf("new UUIDs: %v", r.Rows)
	}
	dec, _ := bson.ParseDecimal128("5.0")
	if len(got) != 8 || !reflect.DeepEqual(got[3:], bson.D{{Key: "m", Value: int32(3)}, {Key: "d", Value: 5.0}, {Key: "i", Value: int32(5)}, {Key: "l", Value: int64(5)}, {Key: "x", Value: dec}}) {
		t.Errorf("after the updates: %v", got)
	}
}

// JSON writes NaN and Infinity as null and leaves out undefined, so a statement changed other documents than it named.
func TestIntegrationShellKeepsOddValues(t *testing.T) {
	s, ctx := open(t)
	name := tempColl(t, s, ctx)
	seed := func() {
		_ = s.client.Database("manydb").Collection(name).Drop(ctx)
		exec(t, s, ctx, "db."+name+".insertMany([{_id: 1, x: 5}, {_id: 2}, {_id: 3, x: null}, {_id: 4, x: NaN}, {_id: 5, x: Infinity}, {_id: 6, x: -Infinity}])", 0)
	}
	ids := func(stmt string) string {
		var out []string
		for _, r := range exec(t, s, ctx, "db."+name+stmt, 0).Rows {
			out = append(out, db.FormatValue(r[0]))
		}
		return strings.Join(out, " ")
	}
	seed()
	for stmt, want := range map[string]string{
		".find({x: NaN})":                          "4",
		".find({x: new Number(NaN)})":              "4",
		".find({x: Infinity}).toArray()":           "5",
		".find({x: {$in: [-Infinity, 5]}})":        "1 6",
		".find({x: undefined})":                    "2 3",
		".aggregate([{$match: {x: NaN}}])":         "4",
		".find().toArray().filter(d => d._id < 3)": "1 2",
	} {
		if got := ids(stmt); got != want {
			t.Errorf("%s = %q, want %q", stmt, got, want)
		}
	}
	for stmt, left := range map[string]string{
		".deleteMany({x: NaN})":                                              "1 2 3 5 6",
		".deleteMany({_id: undefined})":                                      "1 2 3 4 5 6",
		".deleteMany({x: undefined})":                                        "1 4 5 6",
		".find({_id: 4}).forEach(d => db." + name + ".deleteMany({x: d.x}))": "1 2 3 5 6",
	} {
		seed()
		exec(t, s, ctx, "db."+name+stmt, 0)
		if got := ids(".find()"); got != left {
			t.Errorf("%s leaves %q, want %q", stmt, got, left)
		}
	}
	seed()
	for _, stmt := range []string{".deleteMany({x: function () {}})", ".deleteMany({x: db.other})", ".deleteMany({x: Symbol('x')})", ".deleteMany(new Map([['_id', 1]]))",
		".deleteMany({x: new Set([1])})", ".deleteMany({x: new Date('x')})", ".deleteMany({x: ISODate('x')})", ".deleteMany({x: NumberInt('x')})", ".find({x: () => 1})"} {
		if _, err := s.Exec(ctx, "db."+name+stmt, 0); err == nil {
			t.Errorf("%s ran", stmt)
		}
	}
	if got := ids(".find()"); got != "1 2 3 4 5 6" {
		t.Errorf("a refused statement left %q", got)
	}
	exec(t, s, ctx, "db."+name+".insertOne({_id: 7, a: -0, b: 0, c: NaN, d: -Infinity, e: 1e19, f: 3000000000, g: undefined, h: [undefined, Infinity], i: Double(-0)})", 0)
	var got bson.D
	if err := s.client.Database("manydb").Collection(name).FindOne(ctx, bson.D{{Key: "_id", Value: 7}}).Decode(&got); err != nil {
		t.Fatal(err)
	}
	a, _ := got[1].Value.(float64)
	c, _ := got[3].Value.(float64)
	i, ok := got[9].Value.(float64)
	if !math.Signbit(a) || !math.IsNaN(c) || !ok || !math.Signbit(i) {
		t.Errorf("stored %v", got)
	}
	got[1].Value, got[3].Value, got[9].Value = 0.0, 0.0, 0.0
	want := bson.D{{Key: "_id", Value: int32(7)}, {Key: "a", Value: 0.0}, {Key: "b", Value: int32(0)}, {Key: "c", Value: 0.0}, {Key: "d", Value: math.Inf(-1)}, {Key: "e", Value: 1e19},
		{Key: "f", Value: int64(3000000000)}, {Key: "g", Value: nil}, {Key: "h", Value: bson.A{nil, math.Inf(1)}}, {Key: "i", Value: 0.0}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("stored %#v, want %#v", got, want)
	}
	if r := exec(t, s, ctx, "print(NaN, 1, 'a')", 0); r.Message != "NaN 1 a" {
		t.Errorf("print: %q", r.Message)
	}
}
