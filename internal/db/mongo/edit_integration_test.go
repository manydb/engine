package mongo

import (
	"context"
	"net"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"manydb/internal/config"
	"manydb/internal/db"
)

// The grid shows 1 and "1", or an ObjectId and its hex text, the same way: an edit must reach the document that was
// opened, and must not change the type of a value.
func TestIntegrationEditKeepsDocumentAndTypes(t *testing.T) {
	s, ctx := open(t)
	name := tempColl(t, s, ctx)
	c := s.client.Database("manydb").Collection(name)
	oid := bson.NewObjectID()
	uuid := bson.Binary{Subtype: 4, Data: []byte("0123456789abcdef")}
	ids := []any{int32(1), "1", oid, "text", uuid, bson.D{{Key: "a", Value: int32(1)}}, 2.5, "true", bson.Binary{Subtype: 5, Data: []byte("0123456789abcdef")}, "2.50", `{"$gt":1}`, `{"$regularExpression":{"pattern":"a","options":""}}`, "[1]", bson.Binary{Subtype: 0, Data: []byte{1, 2, 3}}}
	for _, id := range ids {
		if _, err := c.InsertOne(ctx, bson.D{{Key: "_id", Value: id}, {Key: "v", Value: "7"}, {Key: "n", Value: int64(5)}, {Key: "u", Value: uuid},
			{Key: "b", Value: bson.Binary{Subtype: 0x80, Data: []byte("x")}}, {Key: "a.b", Value: "dot"}, {Key: "$d", Value: int32(1)}, {Key: "big", Value: 1e20},
			{Key: "doc", Value: bson.D{{Key: "l", Value: int64(1)}, {Key: "f", Value: 1.0}}}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.InsertOne(ctx, bson.D{{Key: "_id", Value: "other"}, {Key: "v", Value: int32(7)}, {Key: "n", Value: "text"}}); err != nil { // v and n are now mixed
		t.Fatal(err)
	}
	ref := db.ObjRef{Name: name, Kind: db.KindTable}
	res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref})
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		stmts, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "_id", Val: res.Rows[i][col(res, "_id")]}}, Set: []db.KeyVal{
			{Col: "v", Val: "8"}, {Col: "n", Val: "6"}, {Col: "u", Val: "00112233-4455-6677-8899-aabbccddeeff"}, {Col: "b", Val: `\x79`},
			{Col: "a.b", Val: "DOT"}, {Col: "$d", Val: db.Default}, {Col: "big", Val: "2e20"}, {Col: "doc", Val: `{"l":2,"f":3}`}}}})
		if err != nil {
			t.Fatalf("%v: %v", id, err)
		}
		if err := s.Apply(ctx, stmts); err != nil {
			t.Fatalf("%v: %v", id, err)
		}
		var d bson.D
		if err := c.FindOne(ctx, bson.D{{Key: "_id", Value: id}}).Decode(&d); err != nil {
			t.Fatal(err)
		}
		want := bson.D{{Key: "_id", Value: id}, {Key: "v", Value: "8"}, {Key: "n", Value: int64(6)}, {Key: "u", Value: bson.Binary{Subtype: 4, Data: []byte("\x00\x11\x22\x33\x44\x55\x66\x77\x88\x99\xaa\xbb\xcc\xdd\xee\xff")}},
			{Key: "b", Value: bson.Binary{Subtype: 0x80, Data: []byte("y")}}, {Key: "a.b", Value: "DOT"}, {Key: "big", Value: 2e20},
			{Key: "doc", Value: bson.D{{Key: "l", Value: int64(2)}, {Key: "f", Value: 3.0}}}}
		if !reflect.DeepEqual(d, want) {
			t.Errorf("edit of _id %v (%T)\n got %v\nwant %v", id, id, d, want)
		}
	}
	del, err := s.Plan([]db.Change{{Kind: db.Delete, ObjRef: ref, Key: []db.KeyVal{{Col: "_id", Val: "1"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, del); err != nil {
		t.Fatal(err)
	}
	if n, _ := c.CountDocuments(ctx, bson.D{{Key: "_id", Value: int32(1)}}); n != 1 {
		t.Error(`deleting _id "1" deleted _id 1`)
	}
	if _, err := s.Plan([]db.Change{{Kind: db.Delete, ObjRef: ref, Key: []db.KeyVal{{Col: "_id", Val: "1"}}}}); err == nil {
		t.Error("a delete of a document that is gone was planned")
	}
	if _, err := c.InsertOne(ctx, bson.D{{Key: "_id", Value: oid.Hex()}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Plan([]db.Change{{Kind: db.Delete, ObjRef: ref, Key: []db.KeyVal{{Col: "_id", Val: oid.Hex()}}}}); err == nil {
		t.Error("an _id that names two documents was planned")
	}
	if n, err := s.Count(ctx, db.RowQuery{ObjRef: ref, Filters: db.FilterSet{Filters: []db.Filter{{Column: "u", Op: "=", Value: "00112233-4455-6677-8899-aabbccddeeff", Enabled: true}}}}, false); err != nil || n.N != int64(len(ids)-1) {
		t.Errorf("filter on a UUID: %v %v", n, err)
	}
}

// Plan runs on the terminal UI's event loop: with a server that stopped answering it must give up in seconds.
func TestIntegrationPlanGivesUpOnASilentServer(t *testing.T) {
	c, err := config.ParseURL(testURL(t))
	if err != nil {
		t.Fatal(err)
	}
	var silent atomic.Bool
	d := func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		return &mutableConn{conn, &silent}, err
	}
	sess, err := driver{}.Open(context.Background(), c, d)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { silent.Store(false); sess.Close() }()
	silent.Store(true)
	start := time.Now()
	_, err = sess.Plan([]db.Change{{Kind: db.Delete, ObjRef: db.ObjRef{Name: "customers"}, Key: []db.KeyVal{{Col: "_id", Val: int64(1)}}}})
	if took := time.Since(start); err == nil || took > planTimeout+3*time.Second {
		t.Errorf("after %s: %v", took, err)
	}
}

// mutableConn swallows what is written while silent is set, like a network that drops the packets.
type mutableConn struct {
	net.Conn
	silent *atomic.Bool
}

func (c *mutableConn) Write(b []byte) (int, error) {
	if c.silent.Load() {
		return len(b), nil
	}
	return c.Conn.Write(b)
}

// One document with a string in the field makes it mixed, which let a typing mistake in the others through as a string.
func TestIntegrationTypoInNestedDocumentOfMixedField(t *testing.T) {
	s, ctx := open(t)
	name := tempColl(t, s, ctx)
	c := s.client.Database("manydb").Collection(name)
	doc := bson.D{{Key: "x", Value: int64(1)}, {Key: "y", Value: "q"}}
	if _, err := c.InsertMany(ctx, []any{bson.D{{Key: "_id", Value: int32(1)}, {Key: "n", Value: doc}}, bson.D{{Key: "_id", Value: int32(2)}, {Key: "n", Value: "a string"}}}); err != nil {
		t.Fatal(err)
	}
	ref := db.ObjRef{Name: name, Kind: db.KindTable}
	if _, err := s.Rows(ctx, db.RowQuery{ObjRef: ref}); err != nil {
		t.Fatal(err)
	}
	set := func(id int64, text string) error {
		st, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "_id", Val: id}}, Set: []db.KeyVal{{Col: "n", Val: text}}}})
		if err != nil {
			return err
		}
		return s.Apply(ctx, st)
	}
	for _, text := range []string{`{"x": 1, "y": "q",}`, `"x": 1, "y": "q"}`, `{"x": 1}}, "y": "q"}`} {
		if err := set(1, text); err == nil || !strings.Contains(err.Error(), "field n: not valid JSON: ") {
			t.Errorf("%s: %v", text, err)
		}
	}
	for _, e := range []struct {
		id   int64
		text string
		want any
	}{{1, `{"x": 2, "y": "q"}`, bson.D{{Key: "x", Value: int64(2)}, {Key: "y", Value: "q"}}}, {1, `"now a text"`, "now a text"}, {2, "[draft] text", "[draft] text"}} {
		if err := set(e.id, e.text); err != nil {
			t.Errorf("%s: %v", e.text, err)
		}
		var d bson.D
		if err := c.FindOne(ctx, bson.D{{Key: "_id", Value: e.id}}).Decode(&d); err != nil || !reflect.DeepEqual(d[1].Value, e.want) {
			t.Errorf("%s stored as %#v, %v", e.text, d, err)
		}
	}
}
