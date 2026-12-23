package mongo

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"manydb/internal/db"
	"manydb/internal/export"
	"manydb/internal/importer"
)

func e(k string, v any) bson.E { return bson.E{Key: k, Value: v} }

// A JavaScript object moves number-like names to the front and has no field __proto__: neither may happen to a document
// that is imported or edited.
func TestIntegrationFieldNamesSurvive(t *testing.T) {
	s, ctx := open(t)
	from, to := tempColl(t, s, ctx), tempColl(t, s, ctx)
	d := s.client.Database("manydb")
	doc := bson.D{e("_id", bson.D{e("b", int32(1)), e("2", int32(2))}), e("n", bson.D{e("z", int32(1)), e("10", int64(2)), e("2", 3.0), e("__proto__", bson.D{e("a", int32(1))})}),
		e("7", "seven"), e("1", "one"), e("__proto__", "x"), e("", "no name"), e("a.b", int32(1)), e("$d", int32(1))}
	if _, err := d.Collection(from).InsertOne(ctx, doc); err != nil {
		t.Fatal(err)
	}
	want, err := d.Collection(from).FindOne(ctx, bson.D{}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	var file bytes.Buffer
	ref := db.ObjRef{Name: from, Kind: db.KindTable}
	if err := export.Table(ctx, s, ref, db.FilterSet{}, export.Options{Format: "json", Table: from, Dialect: "mongo"}, &file, nil); err != nil {
		t.Fatal(err)
	}
	if err := importer.Run(ctx, s, bytes.NewReader(file.Bytes()), importer.Options{Source: "json", Table: db.ObjRef{Name: to, Kind: db.KindTable}, Driver: "mongodb"}, func(importer.Progress) {}); err != nil {
		t.Fatal(err)
	}
	if got, _ := d.Collection(to).FindOne(ctx, bson.D{}).Raw(); !bytes.Equal(got, want) {
		t.Errorf("imported %s\nwant %s", got, want)
	}
	res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref})
	if err != nil {
		t.Fatal(err)
	}
	id := []db.KeyVal{{Col: "_id", Val: res.Rows[0][col(res, "_id")]}}
	for _, name := range []string{"n", ""} { // sent back as it is shown
		commit(t, s, ctx, db.Change{Kind: db.Update, ObjRef: ref, Key: id, Set: []db.KeyVal{{Col: name, Val: res.Rows[0][col(res, name)]}}})
		if got, _ := d.Collection(from).FindOne(ctx, bson.D{}).Raw(); !bytes.Equal(got, want) {
			t.Errorf("edited %q: %s\nwant %s", name, got, want)
		}
	}
	commit(t, s, ctx, db.Change{Kind: db.Delete, ObjRef: ref, Key: id})
	if n, _ := d.Collection(from).CountDocuments(ctx, bson.D{}); n != 0 {
		t.Error("the document with a number-like name in its _id was not deleted")
	}
}

func commit(t *testing.T, s *session, ctx context.Context, c ...db.Change) {
	t.Helper()
	stmts, err := s.Plan(c)
	if err == nil {
		err = s.Apply(ctx, stmts)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationCommitOfADeletedDocument(t *testing.T) {
	s, ctx := open(t)
	name := tempColl(t, s, ctx)
	ref := db.ObjRef{Name: name, Kind: db.KindTable}
	key := []db.KeyVal{{Col: "_id", Val: int64(1)}}
	for _, c := range []db.Change{
		{Kind: db.Update, ObjRef: ref, Key: key, Set: []db.KeyVal{{Col: "v", Val: "2"}}},
		{Kind: db.Update, ObjRef: ref, Key: key, Set: []db.KeyVal{{Col: "v", Val: db.Expr("NOW()")}}},
		{Kind: db.Delete, ObjRef: ref, Key: key},
	} {
		exec(t, s, ctx, "db."+name+".insertOne({_id: 1, v: 1})", 0)
		stmts, err := s.Plan([]db.Change{c})
		if err != nil {
			t.Fatal(err)
		}
		exec(t, s, ctx, "db."+name+".deleteMany({})", 0)
		if err := s.Apply(ctx, stmts); !errors.Is(err, db.ErrRowGone) {
			t.Errorf("%s: %v", stmts[0].Text, err)
		}
	}
	// emptying an empty collection is no such case
	stmts, err := s.PlanAdmin(db.OpTruncate, ref, nil)
	if err == nil {
		err = s.Apply(ctx, stmts)
	}
	if err != nil {
		t.Error(err)
	}
}
