package mongo

import (
	"math"
	"reflect"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"manydb/internal/db"
)

// A copied row brings its document: its text alone reads the same for 5, 5.0 and "5".
func TestCopyKeepsTypes(t *testing.T) {
	doc := bson.D{{Key: "_id", Value: int32(1)}, {Key: "s", Value: "5"}, {Key: "i", Value: int32(5)}, {Key: "l", Value: int64(5)}, {Key: "f", Value: 5.0}, {Key: "nan", Value: math.Inf(1)},
		{Key: "dec", Value: dec("5.0")}, {Key: "d", Value: bson.DateTime(1704164645678)}, {Key: "far", Value: bson.DateTime(253402300800000)}, {Key: "b", Value: bson.Binary{Subtype: 5, Data: []byte{1}}},
		{Key: "oid", Value: bson.NewObjectID()}, {Key: "text", Value: `{"a":1}`}, {Key: "yes", Value: "true"}, {Key: "null", Value: nil}, {Key: "e", Value: ""},
		{Key: "n", Value: bson.D{{Key: "l", Value: int64(1)}, {Key: "f", Value: 2.0}, {Key: "a", Value: bson.A{int64(3), "4", bson.Binary{Subtype: 5, Data: []byte{2}}}}}}}
	res := render([]bson.D{doc}, nil, nil)
	c := db.Change{Kind: db.Insert, ObjRef: db.ObjRef{Name: "t"}, Like: res.Docs[0]}
	for i, col := range res.Columns { // as the web sends them, all text
		v := any(db.FormatValue(res.Rows[0][i]))
		if res.Rows[0][i] == nil {
			v = db.Null
		}
		c.Set = append(c.Set, db.KeyVal{Col: col.Name, Val: v})
	}
	s := &session{cache: map[string]*colInfo{".t": {types: map[string]string{"s": "mixed", "f": "mixed", "l": "int32"}}}}
	set := func() bson.D {
		t.Helper()
		st, err := s.Plan([]db.Change{c})
		if err != nil {
			t.Fatal(err)
		}
		return st[0].Args[1].(planned).args[0].(bson.D)
	}
	if got := set(); !reflect.DeepEqual(got, doc) {
		t.Errorf("got  %v\nwant %v", got, doc)
	}
	c.Set = []db.KeyVal{{Col: "_id", Val: "2"}, {Col: "s", Val: "6"}, {Col: "l", Val: "6"}, {Col: "f", Val: "6"}, {Col: "n", Val: `{"l":7,"f":2}`}}
	want := bson.D{{Key: "_id", Value: int32(2)}, {Key: "s", Value: "6"}, {Key: "l", Value: int64(6)}, {Key: "f", Value: 6.0}, {Key: "n", Value: bson.D{{Key: "l", Value: int64(7)}, {Key: "f", Value: 2.0}}}}
	if got := set(); !reflect.DeepEqual(got, want) {
		t.Errorf("changed copy: got  %v\nwant %v", got, want)
	}
}

func dec(s string) bson.Decimal128 { d, _ := bson.ParseDecimal128(s); return d }
