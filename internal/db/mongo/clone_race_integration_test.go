package mongo

import (
	"reflect"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"manydb/internal/db"
)

// $out replaces a collection, so one of the new name that was made between the preview and the commit was lost.
func TestIntegrationCloneKeepsACollectionMadeMeanwhile(t *testing.T) {
	s, ctx := open(t)
	d := s.client.Database(s.CurrentDatabase())
	from, to := "manydb_clone_race_a", "manydb_clone_race_b"
	drop := func() { d.Collection(from).Drop(ctx); d.Collection(to).Drop(ctx) }
	drop()
	t.Cleanup(drop)
	if _, err := d.Collection(from).InsertOne(ctx, bson.D{{Key: "_id", Value: 1}}); err != nil {
		t.Fatal(err)
	}
	plan := func() []db.Statement {
		st, err := s.PlanAdmin(db.OpClone, db.ObjRef{Name: from, Kind: db.KindTable}, map[string]string{"new_name": to, "with_data": "true"})
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	st := plan()
	if _, err := d.Collection(to).InsertOne(ctx, bson.D{{Key: "_id", Value: "theirs"}}); err != nil {
		t.Fatal(err)
	}
	err := s.Apply(ctx, st)
	if n, _ := d.Collection(to).CountDocuments(ctx, bson.D{{Key: "_id", Value: "theirs"}}); err == nil || n != 1 || db.MayBePartial(s, st, err) {
		t.Errorf("their document is there %d times: %v", n, err)
	}
	d.Collection(to).Drop(ctx)
	if err := s.Apply(ctx, plan()); err != nil {
		t.Fatal(err)
	}
	if n, _ := d.Collection(to).CountDocuments(ctx, bson.D{}); n != 1 {
		t.Errorf("the clone has %d documents", n)
	}
}

// The clone of a capped collection had the fields of every document sorted and a field "p.q" as a document p.
func TestIntegrationCloneOfACappedCollectionKeepsDocuments(t *testing.T) {
	s, ctx := open(t)
	from, to := tempColl(t, s, ctx), tempColl(t, s, ctx)
	d := s.client.Database(s.CurrentDatabase())
	if err := d.CreateCollection(ctx, from, options.CreateCollection().SetCapped(true).SetSizeInBytes(100000)); err != nil {
		t.Fatal(err)
	}
	for _, doc := range []bson.D{
		{{Key: "_id", Value: 1}, {Key: "z", Value: int32(1)}, {Key: "a", Value: int64(2)}, {Key: "p.q", Value: 5.0}, {Key: "$x", Value: bson.D{{Key: "z", Value: nil}, {Key: "b.c", Value: bson.A{1, "2"}}}}},
		{{Key: "_id", Value: bson.D{{Key: "y", Value: 1}, {Key: "b", Value: 2}}}, {Key: "", Value: ""}},
	} {
		if _, err := d.Collection(from).InsertOne(ctx, doc); err != nil {
			t.Fatal(err)
		}
	}
	runAdmin(t, s, ctx, db.OpClone, db.ObjRef{Name: from, Kind: db.KindTable}, map[string]string{"new_name": to, "with_data": "true"})
	raw := func(coll string) (out []bson.Raw) {
		cur, err := d.Collection(coll).Find(ctx, bson.D{})
		if err == nil {
			err = cur.All(ctx, &out)
		}
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if a, b := raw(from), raw(to); len(a) != 2 || !reflect.DeepEqual(a, b) {
		t.Errorf("the clone holds %v, want %v", b, a)
	}
}
