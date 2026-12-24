package importer

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	mdb "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/dynamodb"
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

// TestMongoTypesThroughAFile (#1039): the own Parquet or JSON file of a collection gives its values back with their types.
func TestMongoTypesThroughAFile(t *testing.T) {
	s, c, empty := onMongo(t)
	ctx, ref := context.Background(), db.ObjRef{Name: c.Name(), Kind: db.KindTable}
	oid, _ := bson.ObjectIDFromHex("65f0c0ffee65f0c0ffee65f0")
	dec := func(s string) bson.Decimal128 { d, _ := bson.ParseDecimal128(s); return d }
	doc := bson.D{{Key: "l", Value: int64(5)}, {Key: "a", Value: bson.A{int32(1), "1", oid}}}
	for name, vals := range map[string][]any{
		"text": {"true", "null", `{"a":1}`, "1e5", "01234", "65f0c0ffee65f0c0ffee65f0", "", "2026-01-02"}, "bool": {true, false}, "int32": {int32(5), int32(-7)}, "int64": {int64(5), int64(1) << 60}, "ints": {int32(5), int64(1) << 60},
		"double": {5.0, -0.25, 1e300}, "decimal": {dec("99999999999999.999999"), dec("-0.000001")}, "decimal, 34 digits": {dec("1234567890123456789012345678901234")}, "odd decimals": {dec("NaN"), dec("1E+300"), dec("1.5")},
		"objectId": {oid, bson.NewObjectID()}, "date": {bson.DateTime(1735786245123), bson.DateTime(-1)}, "odd date": {bson.DateTime(1735786245123), bson.DateTime(1) << 48}, "uuid": {bson.Binary{Subtype: 4, Data: []byte("0123456789abcdef")}},
		"binary": {bson.Binary{Data: []byte{0, 0xff}}, bson.Binary{Data: []byte{}}}, "document": {doc, bson.D{}}, "binary with a subtype": {bson.Binary{Data: []byte{1}}, bson.Binary{Subtype: 0x80, Data: []byte{1}}}, "list": {bson.A{int64(1), "x"}, bson.A{}}, "timestamp": {bson.Timestamp{T: 5, I: 1}}, "regex": {bson.Regex{Pattern: "a", Options: "i"}},
		"text and number": {"5", int32(5), int64(5), 5.0, true, oid, doc, dec("5")}, "text and ObjectId": {"65f0c0ffee65f0c0ffee65f0", oid}, "number and big number": {0.5, int64(1)<<60 + 1},
	} {
		for _, format := range []string{"parquet", "json"} {
			empty()
			for i, v := range vals {
				if _, err := c.InsertOne(ctx, bson.D{{Key: "_id", Value: int32(i)}, {Key: "v", Value: v}}); err != nil {
					t.Fatal(err)
				}
			}
			c.InsertOne(ctx, bson.D{{Key: "_id", Value: int32(99)}})
			before := stored(t, c)
			var b bytes.Buffer
			if err := export.Table(ctx, s, ref, db.FilterSet{}, export.Options{Format: export.Format(format), Dialect: s.Caps().Lexer()}, &b, nil); err != nil {
				t.Fatal(err)
			}
			empty()
			if err := Run(ctx, s, bytes.NewReader(b.Bytes()), Options{Source: Source(format), Table: ref}, nil); err != nil {
				t.Errorf("%s, %s: %v", name, format, err)
			} else if after := stored(t, c); !reflect.DeepEqual(after, before) {
				t.Errorf("%s, %s:\n got %#v\nwant %#v", name, format, after, before)
			}
		}
	}
}

// typedRows are what a table of another engine has, with the types that the file gets for them.
var typedRows = &db.Result{
	Columns: []db.ResultColumn{{Name: "id", Type: "text"}, {Name: "t", Type: "text"}, {Name: "dc", Type: "numeric(20,6)"}, {Name: "n", Type: "bigint"}, {Name: "f", Type: "float8"}, {Name: "ok", Type: "bool"}, {Name: "by", Type: "bytea"}, {Name: "j", Type: "jsonb"}},
	Rows: [][]any{
		{"1", `{"a":1}`, "99999999999999.999999", int64(1) << 60, 5.0, true, []byte{0, 0xff}, `{"b":[1,"2"]}`}, {"2", "true", nil, nil, nil, false, []byte{}, `"5"`},
		{"3", "null", nil, nil, nil, nil, nil, `5`}, {"4", "1e5", nil, nil, nil, nil, nil, nil}, {"5", "", nil, nil, nil, nil, nil, nil}},
}

func TestTypedFileOnDocumentEngines(t *testing.T) {
	var b bytes.Buffer
	if err := export.Write(&b, typedRows, export.Options{Format: "parquet", Dialect: "postgres"}); err != nil {
		t.Fatal(err)
	}
	b0 := bytes.Clone(b.Bytes())
	t.Run("mongo", func(t *testing.T) {
		s, c, _ := onMongo(t)
		if err := Run(context.Background(), s, bytes.NewReader(b.Bytes()), Options{Source: "parquet", Table: db.ObjRef{Name: c.Name()}, Mapping: map[string]string{"id": "_id"}}, nil); err != nil {
			t.Fatal(err)
		}
		dec, _ := bson.ParseDecimal128("99999999999999.999999")
		want := []bson.D{
			{{Key: "_id", Value: "1"}, {Key: "t", Value: `{"a":1}`}, {Key: "dc", Value: dec}, {Key: "n", Value: int64(1) << 60}, {Key: "f", Value: 5.0}, {Key: "ok", Value: true}, {Key: "by", Value: bson.Binary{Data: []byte{0, 0xff}}}, {Key: "j", Value: bson.D{{Key: "b", Value: bson.A{int32(1), "2"}}}}},
			{{Key: "_id", Value: "2"}, {Key: "t", Value: "true"}, {Key: "ok", Value: false}, {Key: "by", Value: bson.Binary{Data: []byte{}}}, {Key: "j", Value: "5"}},
			{{Key: "_id", Value: "3"}, {Key: "t", Value: "null"}, {Key: "j", Value: int32(5)}}, {{Key: "_id", Value: "4"}, {Key: "t", Value: "1e5"}}, {{Key: "_id", Value: "5"}, {Key: "t", Value: ""}}}
		if got := stored(t, c); !reflect.DeepEqual(got, want) {
			t.Errorf("\n got %#v\nwant %#v", got, want)
		}
		big := &db.Result{Columns: []db.ResultColumn{{Name: "dc", Type: "numeric"}}, Rows: [][]any{{"12345678901234567890123456789012345678"}}}
		b.Reset()
		export.Write(&b, big, export.Options{Format: "parquet", Dialect: "postgres"})
		if err := Run(context.Background(), s, bytes.NewReader(b.Bytes()), Options{Source: "parquet", Table: db.ObjRef{Name: c.Name()}}, nil); err == nil || !strings.Contains(err.Error(), "row 1: field dc") {
			t.Errorf("38 digits do not fit: %v", err)
		}
	})
	t.Run("dynamodb", func(t *testing.T) {
		if os.Getenv("MANYDB_INTEGRATION") != "1" {
			t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
		}
		url := os.Getenv("MANYDB_TEST_URL_DYNAMODB")
		if url == "" {
			url = "dynamodb://manydb:manydb@127.0.0.1:58000/?region=us-east-1"
		}
		conn, err := config.ParseURL(url)
		if err != nil {
			t.Fatal(err)
		}
		d, _ := db.Lookup(conn.Driver)
		ctx := context.Background()
		s, err := d.Open(ctx, conn, nil)
		if err != nil {
			t.Skip(err)
		}
		defer s.Close()
		one, two := fmt.Sprintf("trip_%d", rand.IntN(1e9)), fmt.Sprintf("trip_%d", rand.IntN(1e9))
		for _, n := range []string{one, two} {
			st, err := s.PlanTable(nil, &db.TableDef{Name: n, PrimaryKey: []string{"id"}, Columns: []db.Column{{Name: "id", Type: "S", PK: true}}})
			if err == nil {
				err = s.Apply(ctx, st)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if st, err := s.PlanAdmin(db.OpDropObject, db.ObjRef{Name: n, Kind: db.KindTable}, nil); err == nil {
					s.Apply(ctx, st)
				}
			}()
		}
		items := func(n string) string { // an item in this form has the type of every value
			res, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: n, Kind: db.KindTable}})
			if err != nil {
				t.Fatal(err)
			}
			slices.Sort(res.Docs)
			return strings.Join(res.Docs, "\n")
		}
		if err := Run(ctx, s, bytes.NewReader(b0), Options{Source: "parquet", Table: db.ObjRef{Name: one}}, nil); err != nil {
			t.Fatal(err)
		}
		want := `{"by":{"$binary":""},"id":"2","j":"5","ok":false,"t":"true"}
{"by":{"$binary":"AP8="},"dc":99999999999999.999999,"f":5,"id":"1","j":{"b":[1,"2"]},"n":1152921504606846976,"ok":true,"t":"{\"a\":1}"}
{"id":"3","j":5,"t":"null"}
{"id":"4","t":"1e5"}
{"id":"5","t":""}`
		if got := items(one); got != want {
			t.Errorf("got\n%s\nwant\n%s", got, want)
		}
		// its own file, with sets, a list and a column of several types
		for _, ch := range [][]db.KeyVal{
			{{Col: "id", Val: "6"}, {Col: "s", Val: db.DocValue(`{"$ss":["a","5"]}`)}, {Col: "m", Val: db.DocValue(`{"x":[1,"1",{"$ns":[1,2]}]}`)}, {Col: "n", Val: db.DocValue(`0.10`)}, {Col: "t", Val: db.DocValue(`5`)}},
			{{Col: "id", Val: "7"}, {Col: "t", Val: db.DocValue(`{"$binary":"AP8="}`)}}} {
			st, err := s.Plan([]db.Change{{Kind: db.Insert, ObjRef: db.ObjRef{Name: one}, Set: ch}})
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Apply(ctx, st); err != nil {
				t.Fatal(err)
			}
		}
		var own bytes.Buffer
		if err := export.Table(ctx, s, db.ObjRef{Name: one, Kind: db.KindTable}, db.FilterSet{}, export.Options{Format: "parquet", Dialect: s.Caps().Lexer()}, &own, nil); err != nil {
			t.Fatal(err)
		}
		if err := Run(ctx, s, bytes.NewReader(own.Bytes()), Options{Source: "parquet", Table: db.ObjRef{Name: two}}, nil); err != nil {
			t.Fatal(err)
		}
		if got, want := items(two), items(one); got != want {
			t.Errorf("its own file:\n%s\nwant\n%s", got, want)
		}
	})
}
