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
	_ "manydb/internal/db/elastic"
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
		{Kind: db.Update, Key: []db.KeyVal{{Col: "_id", Val: "cell0"}}, Set: []db.KeyVal{{Col: "a", Val: db.DocValue(`"1"`)}, {Col: "role", Val: db.DocValue("null")}, {Col: "gone", Val: db.Default}}},
		{Kind: db.Insert, Set: []db.KeyVal{{Col: "_id", Val: db.DocValue(`"3"`)}, {Col: "late", Val: db.DocValue(`{"$numberLong":"5"}`)}}},
		{Kind: db.Update, Key: []db.KeyVal{{Col: "_id", Val: "cell3"}}, Set: []db.KeyVal{{Col: "n", Val: db.DocValue("[1]")}}},
		{Kind: db.Delete, Key: []db.KeyVal{{Col: "_id", Val: "cell2"}}},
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

// #778: matched by another field, a document was to get the _id of the other one, which no server does, after the deletes.
func TestDocDiffKeepsTheID(t *testing.T) {
	cols := []db.Column{{Name: "_id", PK: true}, {Name: "email"}}
	id := func(cell string) []db.KeyVal { return []db.KeyVal{{Col: "_id", Val: cell}} }
	set := func(col, val string) db.KeyVal { return db.KeyVal{Col: col, Val: db.DocValue(val)} }
	from := docs(`{"_id":1,"email":"ann","plan":"free"}`, `{"_id":2,"email":"bob"}`, `{"_id":3,"email":"old","x":1}`)
	for _, c := range []struct {
		name string
		to   *db.Result
		want []db.Change
		err  string
	}{
		{"nothing but the _id differs", docs(`{"_id":11,"email":"ann","plan":"free"}`, `{"_id":12,"email":"bob"}`, `{"_id":13,"email":"old","x":1}`), nil, ""},
		{"the deletes go last", docs(`{"_id":11,"email":"ann","plan":"pro"}`, `{"_id":12,"email":"bob"}`, `{"_id":13,"email":"new"}`), []db.Change{
			{Kind: db.Update, Key: id("cell0"), Set: []db.KeyVal{set("plan", `"pro"`)}},
			{Kind: db.Insert, Set: []db.KeyVal{set("_id", "13"), set("email", `"new"`)}},
			{Kind: db.Delete, Key: id("cell2")}}, ""},
		{"a new document with the _id of one that goes", docs(`{"_id":11,"email":"ann","plan":"free"}`, `{"_id":3,"email":"new"}`), []db.Change{
			{Kind: db.Update, Key: id("cell2"), Set: []db.KeyVal{set("email", `"new"`), {Col: "x", Val: db.Default}}},
			{Kind: db.Delete, Key: id("cell1")}}, ""},
		{"a new document with the _id of one that stays", docs(`{"_id":11,"email":"ann","plan":"free"}`, `{"_id":1,"email":"new"}`), nil, `its _id 1 belongs to the document with email "ann"`},
	} {
		got, _, err := DataDiffChecked(from, c.to, []string{"email"}, "mongo", cols)
		if !reflect.DeepEqual(got, c.want) || (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: %v\ngot  %+v\nwant %+v", c.name, err, got, c.want)
		}
	}
	m := `"` + db.Masked + `"`
	got, left, err := DataDiffChecked(from, docs(`{"_id":11,"email":"ann","plan":"free"}`, `{"_id":12,"email":"bob"}`, `{"_id":3,"email":"new","x":`+m+`}`), []string{"email"}, "mongo", cols)
	if err != nil || len(got) != 0 || left.Rows != 1 || left.Kept != 1 {
		t.Errorf("a masked value left in another document: %+v %+v %v", got, left, err)
	}
	if _, _, err = DataDiffChecked(docs(`{"_id":`+m+`,"email":"a"}`), docs(`{"_id":`+m+`,"email":"b"}`), []string{"email"}, "mongo", cols); err == nil {
		t.Error("a masked _id names no document")
	}
}

// #779: the text of a value was compared, so a diff did not end after its plan was sent.
func TestDocDiffComparesValues(t *testing.T) {
	cols := []db.Column{{Name: "_id", PK: true}}
	for _, c := range []struct {
		dialect, a, b string
		same          bool
	}{
		{"elasticsearch", `{"city":"Oslo","zip":1}`, `{"zip": 1, "city": "Oslo"}`, true},
		{"elasticsearch", `[1,{"a":[2]}]`, `[ 1, {"a" : [2]} ]`, true},
		{"elasticsearch", `"é"`, `"\u00e9"`, true},
		{"elasticsearch", `1e3`, `1000.0`, true},
		{"elasticsearch", `1`, `1.0`, false},
		{"elasticsearch", `9007199254740993`, `9007199254740992`, false},
		{"elasticsearch", `[1,2]`, `[2,1]`, false},
		{"elasticsearch", `1`, `"1"`, false},
		{"elasticsearch", `{"a":null}`, `{}`, false},
		{"elasticsearch", `{"$ns":[1,2]}`, `{"$ns":[2,1]}`, false},
		{"partiql", `{"$ss":["p","q"]}`, `{"$ss":["q","p"]}`, true},
		{"partiql", `{"l":[{"$ns":[1,2.50]}]}`, `{"l":[{"$ns":[2.5,1]}]}`, true},
		{"partiql", `["p","q"]`, `["q","p"]`, false},
		{"partiql", `{"$ss":["1"]}`, `{"$ns":[1]}`, false},
		{"partiql", `{"$ss":["a,b"]}`, `{"$ss":["a","b"]}`, false},
		{"partiql", `12345678901234567890123456789012345678`, `12345678901234567890123456789012345679`, false},
		{"mongo", `{"a":1,"b":2}`, `{"b":2,"a":1}`, false},
		{"mongo", `1`, `1.0`, false},
		{"mongo", `"\u005c\u0078ff"`, `"\\xff"`, false}, // a text that is not UTF-8, and one that reads \xff
		{"mongo", `1`, `{"$numberLong":"1"}`, false},
	} {
		got, _, err := DataDiffChecked(docs(`{"_id":"x","v":`+c.a+`}`), docs(`{"_id":"x","v":`+c.b+`}`), []string{"_id"}, c.dialect, cols)
		if err != nil || (len(got) == 0) != c.same {
			t.Errorf("%s: %s and %s: %+v %v", c.dialect, c.a, c.b, got, err)
		}
	}
	// one _id for the server, whatever the type: neither a new document nor a change of it
	got, _, err := DataDiffChecked(docs(`{"_id":1,"a":1}`, `{"_id":{"n":2.0}}`), docs(`{"_id":{"$numberLong":"1"},"a":2}`, `{"_id":{"n":2}}`), []string{"_id"}, "mongo", cols)
	if err != nil || len(got) != 1 || got[0].Kind != db.Update || len(got[0].Set) != 1 {
		t.Errorf("%+v %v", got, err)
	}
	for in, want := range map[string]string{"0": "0", "-0.00": "0", "100": "1e2", "1E2": "1e2", "-1.50": "-15e-1", "+0.05": "5e-2", "10e-1": "1e0", "NaN": "NaN"} {
		if got := decimal(in); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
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
		key      []string
		fill     func(from, to string) string
		drop     string
	}{
		{"MANYDB_TEST_URL_MONGODB", "mongodb://manydb:manydb@127.0.0.1:57017/manydb_it_docdiff?authSource=admin", nil, func(from, to string) string {
			return `db.` + from + `.insertMany([{_id:1,a:1,gone:1},{_id:2,a:"5",d:1.5},{_id:3,x:1}]);
				db.` + to + `.insertMany([{_id:1,a:"1",role:"admin"},{_id:2,a:5,d:NumberLong(7)},{_id:"3",when:ISODate("2024-01-01"),t:"2024-01-01T00:00:00Z",n:null,o:{"b":[1,2.0,{"c":ObjectId()}]},"p.q":1,raw:BinData(4,"AAAAAAAAAAAAAAAAAAAAAA==")}]);
				for (let i = 10; i < 160; i++) { db.` + from + `.insertOne({_id:i,a:1}); db.` + to + `.insertOne(i < 150 ? {_id:i,a:1} : {_id:i,a:1,late:i}) }`
		}, "db.%s.drop()"},
		{"MANYDB_TEST_URL_DYNAMODB", "dynamodb://manydb:manydb@127.0.0.1:58000/us-east-1", nil, func(from, to string) string {
			create := `CREATE TABLE "%s" {"keys":[{"name":"id","type":"S"}]}; `
			return fmt.Sprintf(create, from) + fmt.Sprintf(create, to) + `INSERT INTO "` + from + `" VALUE {'id':'1','a':1,'gone':1}; INSERT INTO "` + from + `" VALUE {'id':'2','big':5}; INSERT INTO "` + from + `" VALUE {'id':'3'};
				INSERT INTO "` + to + `" VALUE {'id':'1','a':'1','role':'x'}; INSERT INTO "` + to + `" VALUE {'id':'2','big':'q'}; INSERT INTO "` + to + `" VALUE {'id':'4','a':3,'m':{'city':'Oslo','l':[1,'1',NULL]},'s':<<'a','b'>>,'n':<<1,2>>}; INSERT INTO "` + from + `" VALUE {'id':'5','s':<<'p','q'>>,'l':[<<1,2>>]}; INSERT INTO "` + to + `" VALUE {'id':'5','s':<<'q','p'>>,'l':[<<2,1>>]}`
		}, `DROP TABLE "%s"`},
		{"MANYDB_TEST_URL_MONGODB", "mongodb://manydb:manydb@127.0.0.1:57017/manydb_it_docdiff?authSource=admin", []string{"email"}, func(from, to string) string {
			return `db.` + from + `.insertMany([{_id:1,email:"ann",plan:"free"},{_id:2,email:"bob"},{_id:3,email:"old",x:1},{_id:4,email:"older"}]);
				db.` + to + `.insertMany([{_id:11,email:"ann",plan:"pro"},{_id:12,email:"bob"},{_id:13,email:"new"},{_id:3,email:"third"}])`
		}, "db.%s.drop()"},
		{"MANYDB_TEST_URL_DYNAMODB", "dynamodb://manydb:manydb@127.0.0.1:58000/us-east-1", []string{"email"}, func(from, to string) string {
			create := `CREATE TABLE "%s" {"keys":[{"name":"id","type":"S"}]}; `
			return fmt.Sprintf(create, from) + fmt.Sprintf(create, to) + `INSERT INTO "` + from + `" VALUE {'id':'1','email':'ann','plan':'free'}; INSERT INTO "` + from + `" VALUE {'id':'2','email':'bob'}; INSERT INTO "` + from + `" VALUE {'id':'3','email':'old','x':1}; INSERT INTO "` + from + `" VALUE {'id':'4','email':'older'};
				INSERT INTO "` + to + `" VALUE {'id':'11','email':'ann','plan':'pro'}; INSERT INTO "` + to + `" VALUE {'id':'12','email':'bob'}; INSERT INTO "` + to + `" VALUE {'id':'13','email':'new'}; INSERT INTO "` + to + `" VALUE {'id':'3','email':'third'}`
		}, `DROP TABLE "%s"`},
		{"MANYDB_TEST_URL_ELASTICSEARCH", "elasticsearch://elastic:manydb@127.0.0.1:59200", nil, func(from, to string) string {
			return `POST /` + from + `/_bulk?refresh=true
{"index":{"_id":"same"}}
{"name":"x é","address":{"city":"Oslo","zip":1},"n":[1,2],"f":{"d":1000.0}}
{"index":{"_id":"1"}}
{"name":"a","gone":1,"address":{"city":"Rome"}}
{"index":{"_id":"2"}}
{"name":"b"}

POST /` + to + `/_bulk?refresh=true
{"index":{"_id":"same"}}
{"f": {"d": 1e3}, "n": [ 1, 2 ], "address": {"zip": 1, "city": "Oslo"}, "name": "x \u00e9"}
{"index":{"_id":"1"}}
{"name": "a", "late": 1e2, "address": {"zip": 2.50, "in": {"d": 1.0}}, "nil": null}
{"index":{"_id":"3"}}
{"name": "c",  "address": {"zip": 7}}`
		}, "DELETE /%s"},
		{"MANYDB_TEST_URL_ELASTICSEARCH", "elasticsearch://elastic:manydb@127.0.0.1:59200", []string{"email"}, func(from, to string) string {
			return `POST /` + from + `/_bulk?refresh=true
{"index":{"_id":"1"}}
{"email":"ann","plan":"free"}
{"index":{"_id":"2"}}
{"email":"bob"}
{"index":{"_id":"3"}}
{"email":"old","x":1}
{"index":{"_id":"4"}}
{"email":"older"}

POST /` + to + `/_bulk?refresh=true
{"index":{"_id":"11"}}
{"email": "ann", "plan": "pro"}
{"index":{"_id":"12"}}
{"email": "bob"}
{"index":{"_id":"13"}}
{"email": "new"}
{"index":{"_id":"3"}}
{"email": "third"}`
		}, "DELETE /%s"},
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
				key, _, err := DiffColumns(dialect, fc, tc, e.key)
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
			if slices.ContainsFunc(stmts, func(st db.Statement) bool {
				return strings.Contains(st.Shown(), "WHERE \"id\" = '5'") || strings.Contains(st.Shown(), "/same")
			}) {
				t.Error("equal documents are changed")
			}
			if again := diff(); len(changes) < 3 || len(again) != 0 {
				t.Errorf("%d changes, then still %+v", len(changes), again)
			}
			a, _ := read(from)
			b, _ := read(to)
			for _, r := range []*db.Result{a, b} {
				for i := range r.Docs {
					r.Docs[i] = normal(dialect, r.Docs[i])
				}
				slices.Sort(r.Docs)
			}
			if x, y := strings.Join(a.Docs, "\n"), strings.Join(b.Docs, "\n"); dialect != "mongo" && e.key == nil && x != y {
				t.Errorf("got\n%s\nwant\n%s", x, y)
			}
		})
	}
}
