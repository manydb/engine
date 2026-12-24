package mongo

import (
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"manydb/internal/db"
)

// The value of a parameter arrives as it was typed, and nothing of it runs.
func TestIntegrationParametersAreData(t *testing.T) {
	s, ctx := open(t)
	name := tempColl(t, s, ctx)
	c := s.client.Database("manydb").Collection(name)
	bind := func(stmt string, v string) string {
		t.Helper()
		out, err := db.Bind(strings.ReplaceAll(stmt, "COLL", name), "colon", map[string]string{"v": v}, s.Caps().Lexer())
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	values := []string{"o'neil", `C:\temp\new`, `\'}) + db.` + name + `.deleteMany({}).deletedCount //`, `"}); db.` + name + `.drop(); ({a: "`, "});db." + name + ".drop();({", "a\nb\r\n\t\x00\u2028\u2029", `{"$ne": null}`, "$where", "$name", "007", "true", "ü 漢字 😀", "", `\`}
	for i, v := range values {
		exec(t, s, ctx, bind(`db.COLL.insertOne({_id: `+db.FormatValue(i)+`, name: :v, "in": {"a"::v}})`, v), 0)
		var got struct {
			Name string
			In   struct{ A string }
		}
		if err := c.FindOne(ctx, bson.D{{Key: "_id", Value: i}}).Decode(&got); err != nil || got.Name != v || got.In.A != v {
			t.Errorf("%q: stored %+v %v", v, got, err)
		}
		if r := exec(t, s, ctx, bind(`db.COLL.countDocuments({name: :v})`, v), 0); db.FormatValue(r.Rows[0][0]) != "1" {
			t.Errorf("%q: counted %v", v, r.Rows)
		}
		if r := exec(t, s, ctx, bind(`{"count": "COLL", "query": {"name": :v}}`, v), 0); db.FormatValue(r.Rows[0][col(r, "n")]) != "1" {
			t.Errorf("%q: the command counted %v", v, r.Rows)
		}
	}
	if n, err := c.CountDocuments(ctx, bson.D{}); err != nil || n != int64(len(values)) {
		t.Errorf("%d documents are left of %d: %v", n, len(values), err)
	}
	for v, want := range map[string]any{"-5": int32(-5), "-12.5": -12.5, "42": int32(42), "null": nil, `ObjectId("0123456789abcdef01234567")`: bson.ObjectID{1, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 1, 0x23, 0x45, 0x67}, `ISODate("2024-01-02T03:04:05Z")`: bson.DateTime(1704164645000)} {
		exec(t, s, ctx, bind(`db.COLL.updateOne({_id: 0}, {$set: {x: :v}})`, v), 0)
		var got bson.M
		if err := c.FindOne(ctx, bson.D{{Key: "_id", Value: 0}}).Decode(&got); err != nil || got["x"] != want {
			t.Errorf("%s: stored %T %v, want %v, %v", v, got["x"], got["x"], want, err)
		}
	}
}
