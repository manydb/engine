package mongo

import (
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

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
