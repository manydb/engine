package importer

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	mdb "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/mongo"
	"manydb/internal/export"
)

// onMongo gives a session, a collection of the server's own driver, and the function that empties it but keeps it.
func onMongo(t *testing.T) (db.Session, *mdb.Collection, func()) {
	t.Helper()
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
	}
	url := os.Getenv("MANYDB_TEST_URL_MONGO")
	if url == "" {
		url = "mongodb://manydb:manydb@127.0.0.1:57017/manydb?authSource=admin"
	}
	conn, err := config.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	d, err := db.Lookup(conn.Driver)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := d.Open(ctx, conn, nil)
	if err != nil {
		t.Skipf("mongo: %v", err)
	}
	cl, err := mdb.Connect(options.Client().ApplyURI(url))
	if err != nil {
		t.Fatal(err)
	}
	dbn := cl.Database(conn.Database)
	c := dbn.Collection(fmt.Sprintf("trip_%d", rand.IntN(1e9)))
	empty := func() {
		if err := c.Drop(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := dbn.CreateCollection(context.Background(), c.Name()); err != nil {
			t.Fatal(err)
		}
	}
	empty()
	t.Cleanup(func() { c.Drop(context.Background()); cl.Disconnect(context.Background()); s.Close() })
	return s, c, empty
}

func stored(t *testing.T, c *mdb.Collection) []bson.D {
	t.Helper()
	cur, err := c.Find(context.Background(), bson.D{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		t.Fatal(err)
	}
	var out []bson.D
	if err := cur.All(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestMongoIDsRoundTrip: a collection's own export goes into an empty one, and every _id has its type again.
func TestMongoIDsRoundTrip(t *testing.T) {
	s, c, empty := onMongo(t)
	ctx, ref := context.Background(), db.ObjRef{Name: c.Name(), Kind: db.KindTable}
	oid, _ := bson.ObjectIDFromHex("65f0c0ffee65f0c0ffee65f0")
	sets := map[string][]any{
		"objectIds": {oid, bson.NewObjectID()},
		"texts":     {"SKU-1", "a b", "é", " x ", "=1+1"},
		"hex texts": {"65f0c0ffee65f0c0ffee65f0", "65F0C0FFEE65F0C0FFEE65F1"},
		"odd texts": {"", "5", "true", "null", `{"a":1}`, "[1]", `"quoted"`, `\N`, " 7 ", "1e5", "65f0c0ffee65f0c0ffee65f0 "},
		"integers":  {int32(1), int32(-5), int64(1) << 40},
		"documents": {bson.D{{Key: "b", Value: int32(1)}, {Key: "a", Value: "x"}}, bson.D{{Key: "o", Value: oid}}},
		"mixed":     {oid, "65f0c0ffee65f0c0ffee65f0", int32(5), "5", true, "true", "text", bson.D{{Key: "a", Value: int32(1)}}, `{"a":1}`},
	}
	for name, ids := range sets {
		for _, f := range []string{"csv", "json", "parquet"} {
			empty()
			for _, id := range ids {
				if _, err := c.InsertOne(ctx, bson.D{{Key: "_id", Value: id}, {Key: "name", Value: "Pen"}}); err != nil {
					t.Fatal(err)
				}
			}
			before := stored(t, c)
			var b bytes.Buffer
			if err := export.Table(ctx, s, ref, db.FilterSet{}, export.Options{Format: export.Format(f), CSV: config.CSV{NullAs: `\N`}, Dialect: s.Caps().Lexer()}, &b, nil); err != nil {
				t.Fatal(err)
			}
			for _, gone := range []bool{false, true} { // an empty collection, and one that is not there
				if empty(); gone {
					c.Drop(ctx)
				}
				if err := Run(ctx, s, bytes.NewReader(b.Bytes()), Options{Source: Source(f), CSV: config.CSV{NullAs: `\N`}, Header: true, Table: ref, CreateTable: gone}, nil); err != nil {
					t.Errorf("%s, %s: %v", name, f, err)
				} else if after := stored(t, c); !reflect.DeepEqual(after, before) {
					t.Errorf("%s, %s:\n got %#v\nwant %#v", name, f, after, before)
				}
			}
		}
	}
}

// TestMongoIDsOfAnotherFile: what the _id of a file that is not ours becomes in an empty collection.
func TestMongoIDsOfAnotherFile(t *testing.T) {
	s, c, empty := onMongo(t)
	oid, _ := bson.ObjectIDFromHex("65f0c0ffee65f0c0ffee65f0")
	for _, x := range []struct {
		source Source
		in     string
		want   any
	}{
		{"csv", "_id\nSKU-1\n", "SKU-1"}, {"csv", "_id\n5\n", int32(5)}, {"csv", "_id\n65f0c0ffee65f0c0ffee65f0\n", oid},
		{"json", `[{"_id":"65f0c0ffee65f0c0ffee65f0"}]`, "65f0c0ffee65f0c0ffee65f0"}, {"json", `[{"_id":{"$oid":"65f0c0ffee65f0c0ffee65f0"}}]`, oid}, {"json", `[{"_id":"5"}]`, "5"},
	} {
		empty()
		if err := Run(context.Background(), s, strings.NewReader(x.in), Options{Source: x.source, Header: true, Table: db.ObjRef{Name: c.Name()}}, nil); err != nil {
			t.Errorf("%s: %v", x.in, err)
		} else if got := stored(t, c); len(got) != 1 || !reflect.DeepEqual(got[0][0].Value, x.want) {
			t.Errorf("%s: %#v, want %#v", x.in, got, x.want)
		}
	}
	// a collection that has documents says what its _ids are
	empty()
	c.InsertOne(context.Background(), bson.D{{Key: "_id", Value: oid}})
	if err := Run(context.Background(), s, strings.NewReader("_id\nSKU-1\n"), Options{Source: "csv", Header: true, Table: db.ObjRef{Name: c.Name()}}, nil); err == nil || !strings.Contains(err.Error(), "cannot convert") {
		t.Errorf("a text among ObjectIds: %v", err)
	}
}

// TestMongoBinaryStaysBinary (#1038): the bytes of a Parquet file are binary data, also in a field that nothing is known of.
func TestMongoBinaryStaysBinary(t *testing.T) {
	s, c, empty := onMongo(t)
	ctx, ref := context.Background(), db.ObjRef{Name: c.Name(), Kind: db.KindTable}
	bin := func(b ...byte) bson.Binary { return bson.Binary{Data: append([]byte{}, b...)} }
	docs := []any{bson.D{{Key: "_id", Value: int32(1)}, {Key: "b", Value: bin(0, 1, 2, 0xff)}}, bson.D{{Key: "_id", Value: int32(2)}, {Key: "b", Value: bin()}}, bson.D{{Key: "_id", Value: int32(3)}}, bson.D{{Key: "_id", Value: int32(4)}, {Key: "b", Value: bin('a')}}}
	for _, f := range []string{"parquet", "json"} {
		empty()
		if _, err := c.InsertMany(ctx, docs); err != nil {
			t.Fatal(err)
		}
		before := stored(t, c)
		var b bytes.Buffer
		if err := export.Table(ctx, s, ref, db.FilterSet{}, export.Options{Format: export.Format(f), Dialect: s.Caps().Lexer()}, &b, nil); err != nil {
			t.Fatal(err)
		}
		empty()
		if err := Run(ctx, s, bytes.NewReader(b.Bytes()), Options{Source: Source(f), Table: ref}, nil); err != nil {
			t.Errorf("%s: %v", f, err)
		} else if after := stored(t, c); !reflect.DeepEqual(after, before) {
			t.Errorf("%s:\n got %#v\nwant %#v", f, after, before)
		}
	}
	empty()
	err := Run(ctx, s, strings.NewReader("_id,t\n1,a\n2,caf\xe9\n"), Options{Source: "csv", Header: true, Table: ref}, nil)
	if err == nil || !strings.Contains(err.Error(), "line 3: field t") || len(stored(t, c)) != 0 {
		t.Errorf("a CSV file in Latin-1 read as UTF-8: %v", err)
	}
}
