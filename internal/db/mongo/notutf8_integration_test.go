package mongo

import (
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"manydb/internal/db"
)

// engine#1129: the server takes a string that is not UTF-8 from a driver. A cell and a document have its bytes as hex digits, never U+FFFD,
// and these are not stored as a text in its place. Binary data in a document is as it was.
func TestIntegrationTextThatIsNotUTF8(t *testing.T) {
	s, ctx := open(t)
	c := tempColl(t, s, ctx)
	doc := bson.D{{Key: "_id", Value: int32(1)}, {Key: "top", Value: "a\xffb"}, {Key: "n", Value: "old"},
		{Key: "o", Value: bson.D{{Key: "s", Value: "a\xffb"}, {Key: "looks", Value: `\x61ff62`}, {Key: "l", Value: bson.A{"\xfe", int64(5)}}, {Key: "b", Value: bson.Binary{Subtype: 5, Data: []byte{0, 255}}}}}}
	if _, err := s.client.Database("manydb").Collection(c).InsertOne(ctx, doc); err != nil {
		t.Fatal(err)
	}
	ref := db.ObjRef{Name: c, Kind: db.KindTable}
	res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	const cell = `{"s":"\u005c\u007861ff62","looks":"\\x61ff62","l":["\u005c\u0078fe",5],"b":{"$binary":{"base64":"AP8=","subType":"05"}}}`
	if got := res.Rows[0][col(res, "o")]; got != cell {
		t.Errorf("cell %v\nwant %s", got, cell)
	}
	if got := res.Rows[0][col(res, "top")]; got != "a\xffb" {
		t.Errorf("top %q", got)
	}
	if want := `"top":"\u005c\u007861ff62"`; !strings.Contains(res.Docs[0], want) || !strings.Contains(res.Docs[0], `"s":"\u005c\u007861ff62"`) || strings.Contains(res.Docs[0], "ufffd") {
		t.Errorf("document %s", res.Docs[0])
	}
	key := []db.KeyVal{{Col: "_id", Val: res.Rows[0][col(res, "_id")]}}
	plan := func(ch db.Change) error {
		ch.ObjRef = ref
		st, err := s.Plan([]db.Change{ch})
		if err != nil {
			return err
		}
		return s.Apply(ctx, st)
	}
	if err := plan(db.Change{Kind: db.Update, Key: key, Set: []db.KeyVal{{Col: "n", Val: "new"}}}); err != nil {
		t.Error(err)
	}
	for _, ch := range []db.Change{
		{Kind: db.Update, Key: key, Set: []db.KeyVal{{Col: "o", Val: strings.Replace(cell, ",5]", ",6]", 1)}}},
		{Kind: db.Insert, Set: []db.KeyVal{{Col: "o", Val: cell}}},
		{Kind: db.Insert, Set: []db.KeyVal{{Col: "o", Val: db.JSONValue(cell)}}},
		{Kind: db.Insert, Set: []db.KeyVal{{Col: "top", Val: db.DocValue(`"\u005c\u007861ff62"`)}}},
	} {
		if err := plan(ch); err == nil || !strings.Contains(err.Error(), "not valid UTF-8") {
			t.Errorf("%v is taken: %v", ch.Set, err)
		}
	}
	var got bson.D
	if err := s.client.Database("manydb").Collection(c).FindOne(ctx, bson.D{}).Decode(&got); err != nil {
		t.Fatal(err)
	}
	doc[2].Value = "new"
	a, _ := bson.Marshal(doc)
	b, _ := bson.Marshal(got)
	if string(a) != string(b) {
		t.Errorf("the document is %q\nwant %q", b, a)
	}
}
