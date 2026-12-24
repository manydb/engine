package tools

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"reflect"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/redis"
)

func TestFakeDocuments(t *testing.T) {
	cols := func(typ string) []db.Column {
		return []db.Column{{Name: "_id", Type: typ, PK: true}, {Name: "tags", Type: "array", Nullable: true}, {Name: "n", Type: "int32", Nullable: true}}
	}
	for typ, has := range map[string]bool{"objectId": false, "mixed": false, "object": false, "date": false, "int32": true, "string": true, "uuid": true, "double": true} {
		ids := map[any]bool{}
		for _, c := range FakeRows("mongo", cols(typ), 5000, 7) {
			id, ok := find(c, "_id")
			if _, tags := find(c, "tags"); ok != has || tags || len(c.Set) == 0 {
				t.Fatalf("%s: %+v", typ, c.Set)
			}
			ids[id] = true
		}
		if has && len(ids) != 5000 {
			t.Errorf("%s: only %d different keys", typ, len(ids))
		}
	}
	if !reflect.DeepEqual(FakeRows("mongo", cols("string"), 5, 7), FakeRows("mongo", cols("string"), 5, 7)) {
		t.Error("the same seed gives other rows")
	}
	if _, err := FakeFor(db.ObjRef{Name: "c"}, "mongo", cols("objectId")[:1], 2, 1); err == nil {
		t.Error("an empty collection got empty documents")
	}
	if got, err := FakeFor(db.ObjRef{Name: "c"}, "postgres", cols("int"), 2, 1); err != nil || got[1].Name != "c" {
		t.Error(got, err)
	}
}

func find(c db.Change, col string) (any, bool) {
	for _, kv := range c.Set {
		if kv.Col == col {
			return kv.Val, true
		}
	}
	return nil, false
}

// #670: neither an ObjectId key, a number key nor the key of an index took what was made up.
func TestFakeDocumentsOnServers(t *testing.T) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
	}
	ctx := context.Background()
	mongo, dynamo := "mongodb://manydb:manydb@127.0.0.1:57017/manydb_it_fake?authSource=admin", "dynamodb://manydb:manydb@127.0.0.1:58000/us-east-1"
	for _, c := range []struct{ name, url, fill, drop string }{
		{"mongo ObjectId", mongo, `db.X.insertOne({s:"a",i:1,l:NumberLong(5),d:1.5,dec:NumberDecimal("1.5"),b:true,at:new Date(),ref:ObjectId(),u:UUID("01234567-89ab-4cde-8f01-23456789abcd"),bin:BinData(0,"AAAA"),tags:["a"],addr:{city:"x"},nil:null})`, `db.X.drop()`},
		{"mongo number", mongo, `db.X.insertOne({_id:1,s:"a"})`, `db.X.drop()`},
		{"dynamo number and index", dynamo, `CREATE TABLE "X" {"keys":[{"name":"id","type":"N"},{"name":"at","type":"S"}],"indexes":[{"name":"by_email","kind":"GSI","keys":[{"name":"email","type":"S"}]}]}; INSERT INTO "X" VALUE {'id':1,'at':'x','email':'e','ok':true,'l':[1],'m':{'a':1},'s':<<'a'>>}`, `DROP TABLE "X"`},
		{"dynamo text", dynamo, `CREATE TABLE "X" {"keys":[{"name":"id","type":"S"}]}`, `DROP TABLE "X"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			conn, err := config.ParseURL(c.url)
			if err != nil {
				t.Fatal(err)
			}
			d, err := db.Lookup(conn.Driver)
			if err != nil {
				t.Fatal(err)
			}
			s, err := d.Open(ctx, conn, nil)
			if err != nil {
				t.Skip(err)
			}
			defer s.Close()
			if !s.Caps().NoBulkUpdate {
				t.Error("a bulk update is offered")
			}
			ref := db.ObjRef{Schema: s.CurrentSchema(), Name: fmt.Sprintf("fake_%d", rand.IntN(1e9)), Kind: db.KindTable}
			defer s.Exec(ctx, strings.ReplaceAll(c.drop, "X", ref.Name), 0)
			for _, st := range db.Split(s.Caps().Dialect, strings.ReplaceAll(c.fill, "X", ref.Name)) {
				if _, err := s.Exec(ctx, st.Text, 0); err != nil {
					t.Fatalf("%s: %v", st.Text, err)
				}
			}
			before, err := s.Columns(ctx, ref)
			if err != nil {
				t.Fatal(err)
			}
			changes, err := FakeFor(ref, s.Caps().Dialect, before, 50, 7)
			if err != nil {
				t.Fatal(err)
			}
			stmts, err := s.Plan(changes)
			if err != nil {
				t.Fatal(err)
			}
			t.Log(stmts[0].Shown())
			if err := s.Apply(ctx, stmts); err != nil {
				t.Fatal(err)
			}
			if n, err := s.Count(ctx, db.RowQuery{ObjRef: ref}, false); err != nil || n.N < 50 {
				t.Errorf("%d rows, %v", n.N, err)
			}
			after, err := s.Columns(ctx, ref) // a value of another type would make a field "mixed"
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Errorf("%v\nbefore %+v\nafter  %+v", err, before, after)
			}
		})
	}
}
