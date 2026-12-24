package tools

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/dynamodb"
	_ "manydb/internal/db/mongo"
)

func docs(texts ...string) *db.Result {
	r := &db.Result{Columns: []db.ResultColumn{{Name: "_id"}}, Docs: texts}
	for i := range texts {
		r.Rows = append(r.Rows, []any{fmt.Sprint("cell", i)})
	}
	return r
}

// #594: only the sampled fields that both sides have were compared and copied.
func TestDocDiff(t *testing.T) {
	cols := []db.Column{{Name: "_id", PK: true}, {Name: "a"}}
	from := docs(`{"_id":1,"a":1,"gone":2}`, `{"_id":2,"b":{"x":1},"a":1}`, `{"_id":3}`, `{"_id":4,"a":1}`)
	to := docs(`{"_id":1,"a":"1","role":null}`, `{"_id":2,"a":1,"b":{"x":1}}`, `{"_id":"3","late":{"$numberLong":"5"}}`, `{"_id":4,"a":1,"n":[1]}`)
	got, _, err := DataDiffChecked(from, to, []string{"_id"}, "mongo", cols)
	want := []db.Change{
		{Kind: db.Delete, Key: []db.KeyVal{{Col: "_id", Val: "cell2"}}},
		{Kind: db.Update, Key: []db.KeyVal{{Col: "_id", Val: "cell0"}}, Set: []db.KeyVal{{Col: "a", Val: db.DocValue(`"1"`)}, {Col: "role", Val: db.DocValue("null")}, {Col: "gone", Val: db.Default}}},
		{Kind: db.Insert, Set: []db.KeyVal{{Col: "_id", Val: db.DocValue(`"3"`)}, {Col: "late", Val: db.DocValue(`{"$numberLong":"5"}`)}}},
		{Kind: db.Update, Key: []db.KeyVal{{Col: "_id", Val: "cell3"}}, Set: []db.KeyVal{{Col: "n", Val: db.DocValue("[1]")}}},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%v\ngot  %+v\nwant %+v", err, got, want)
	}
	if got, _, err = DataDiffChecked(from, to, []string{"a"}, "mongo", cols); err == nil {
		t.Errorf("a document without the key: %+v", got)
	}
	if _, _, err = DataDiffChecked(docs(`{"_id":1,"a":1}`, `{"_id":2,"a":1}`), docs(), []string{"a"}, "mongo", cols); err != errDuplicate {
		t.Error(err)
	}
	if got, _, err = DataDiffChecked(docs(), docs(`{"_id":1,"a":{"b":2}}`), []string{"_id"}, "mongo", nil); err != nil || len(got) != 1 || len(got[0].Set) != 2 {
		t.Errorf("into an empty collection: %+v %v", got, err)
	}
}

func TestDiffColumns(t *testing.T) {
	a, b := []db.Column{{Name: "id", PK: true}, {Name: "x"}, {Name: "y"}}, []db.Column{{Name: "y"}, {Name: "id"}}
	if key, cols, err := DiffColumns("postgres", a, b, nil); err != nil || !slices.Equal(key, []string{"id"}) || !slices.Equal(cols, []string{"id", "y"}) {
		t.Error(key, cols, err)
	}
	if key, cols, err := DiffColumns("mongo", a, b, []string{"x"}); err != nil || !slices.Equal(key, []string{"x"}) || cols != nil {
		t.Error(key, cols, err)
	}
	if _, _, err := DiffColumns("postgres", a, []db.Column{{Name: "z"}}, nil); err == nil {
		t.Error("no common column")
	}
}

// After the planned statements ran, FROM holds the documents of TO and a second diff is empty.
func TestDocDiffOnServers(t *testing.T) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
	}
	ctx := context.Background()
	for _, e := range []struct {
		env, url string
		fill     func(from, to string) string
		drop     string
	}{
		{"MANYDB_TEST_URL_MONGODB", "mongodb://manydb:manydb@127.0.0.1:57017/manydb_it_docdiff?authSource=admin", func(from, to string) string {
			return `db.` + from + `.insertMany([{_id:1,a:1,gone:1},{_id:2,a:"5",d:1.5},{_id:3,x:1}]);
				db.` + to + `.insertMany([{_id:1,a:"1",role:"admin"},{_id:2,a:5,d:NumberLong(7)},{_id:"3",when:ISODate("2024-01-01"),t:"2024-01-01T00:00:00Z",n:null,o:{"b":[1,2.0,{"c":ObjectId()}]},"p.q":1,raw:BinData(4,"AAAAAAAAAAAAAAAAAAAAAA==")}]);
				for (let i = 10; i < 160; i++) { db.` + from + `.insertOne({_id:i,a:1}); db.` + to + `.insertOne(i < 150 ? {_id:i,a:1} : {_id:i,a:1,late:i}) }`
		}, "db.%s.drop()"},
		{"MANYDB_TEST_URL_DYNAMODB", "dynamodb://manydb:manydb@127.0.0.1:58000/us-east-1", func(from, to string) string {
			create := `CREATE TABLE "%s" {"keys":[{"name":"id","type":"S"}]}; `
			return fmt.Sprintf(create, from) + fmt.Sprintf(create, to) + `INSERT INTO "` + from + `" VALUE {'id':'1','a':1,'gone':1}; INSERT INTO "` + from + `" VALUE {'id':'2','big':5}; INSERT INTO "` + from + `" VALUE {'id':'3'};
				INSERT INTO "` + to + `" VALUE {'id':'1','a':'1','role':'x'}; INSERT INTO "` + to + `" VALUE {'id':'2','big':'q'}; INSERT INTO "` + to + `" VALUE {'id':'4','a':3,'m':{'city':'Oslo','l':[1,'1',NULL]},'s':<<'a','b'>>,'n':<<1,2>>}`
		}, `DROP TABLE "%s"`},
	} {
		t.Run(e.env, func(t *testing.T) {
			url := os.Getenv(e.env)
			if url == "" {
				url = e.url
			}
			conn, err := config.ParseURL(url)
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
			from := fmt.Sprintf("docdiff_%d", rand.IntN(1e9))
			to := from + "_to"
			defer func() {
				s.Exec(ctx, fmt.Sprintf(e.drop, from), 0)
				s.Exec(ctx, fmt.Sprintf(e.drop, to), 0)
			}()
			dialect := s.Caps().Dialect
			for _, st := range db.Split(dialect, e.fill(from, to)) {
				if _, err := s.Exec(ctx, st.Text, 0); err != nil {
					t.Fatalf("%s: %v", st.Text, err)
				}
			}
			read := func(table string) (*db.Result, []db.Column) {
				ref := db.ObjRef{Schema: s.CurrentSchema(), Name: table, Kind: db.KindTable}
				cols, err := s.Columns(ctx, ref)
				if err != nil {
					t.Fatal(err)
				}
				r, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Limit: 1000})
				if err != nil {
					t.Fatal(err)
				}
				return r, cols
			}
			diff := func() []db.Change {
				a, fc := read(from)
				b, tc := read(to)
				key, _, err := DiffColumns(dialect, fc, tc, nil)
				if err != nil {
					t.Fatal(err)
				}
				changes, _, err := DataDiffChecked(a, b, key, dialect, fc)
				if err != nil {
					t.Fatal(err)
				}
				for i := range changes {
					changes[i].ObjRef = db.ObjRef{Schema: s.CurrentSchema(), Name: from, Kind: db.KindTable}
				}
				return changes
			}
			changes := diff()
			stmts, err := s.Plan(changes)
			if err != nil {
				t.Fatal(err)
			}
			for _, st := range stmts {
				t.Log(st.Shown())
			}
			if err := s.Apply(ctx, stmts); err != nil {
				t.Fatal(err)
			}
			if again := diff(); len(changes) < 4 || len(again) != 0 {
				t.Errorf("%d changes, then still %+v", len(changes), again)
			}
			a, _ := read(from)
			b, _ := read(to)
			slices.Sort(a.Docs)
			slices.Sort(b.Docs)
			if x, y := strings.Join(a.Docs, "\n"), strings.Join(b.Docs, "\n"); dialect == "partiql" && x != y {
				t.Errorf("got\n%s\nwant\n%s", x, y)
			}
		})
	}
}
