package elastic

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/tools"
)

// TestRealServer runs the driver against the elasticsearch service of docker-compose.yml.
func TestRealServer(t *testing.T) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the docker databases")
	}
	url := os.Getenv("MANYDB_TEST_URL_ELASTICSEARCH")
	if url == "" {
		url = "elasticsearch://elastic:manydb@127.0.0.1:59200"
	}
	c, err := config.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	open := func(c config.Connection) db.Session {
		t.Helper()
		s, err := (drv{}).Open(ctx, c, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	s := open(c)
	exec := func(q string) *db.Result {
		t.Helper()
		r, err := s.Exec(ctx, q, 0)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}
	for _, x := range []string{"it_people", "it_bulk", "it_long"} {
		s.Exec(ctx, "DELETE /"+x, 0) // left over from a run that was stopped
	}
	exec(`PUT /it_people
{"mappings":{"properties":{"name":{"type":"text","fields":{"keyword":{"type":"keyword","ignore_above":256}}},"age":{"type":"long"},"email":{"type":"keyword"},"born":{"type":"date"},"address":{"properties":{"city":{"type":"keyword"}}},"score":{"type":"double"}}}}`)
	defer exec("DELETE /it_people")
	exec(`POST /_aliases
{"actions":[{"add":{"index":"it_people","alias":"it_all"}}]}`)
	exec(`POST /_bulk?refresh=true
{"create":{"_index":"it_people","_id":"1"}}
{"name":"Ann Lee","age":9223372036854775807,"email":"ann@example.com","born":"1990-02-03","address":{"city":"Oslo"},"score":0.1}
{"create":{"_index":"it_people","_id":"2"}}
{"name":"Bob","age":9007199254740993,"email":"bob@example.com","address":{"city":"Rome"}}
{"create":{"_index":"it_people","_id":"3"}}
{"name":"Cy","age":null}`)

	// #409: the definition of an alias, run as it stands, leaves the alias as it was
	exec(`POST /_aliases
{"actions":[{"add":{"index":"it_people","alias":"it_some","filter":{"term":{"email":"ann@example.com"}},"index_routing":"r1","search_routing":"r1,r2","is_write_index":true,"is_hidden":true}}]}`)
	aliasOf := func() string {
		raw, err := s.(*session).do(ctx, "GET", "/_alias/it_some", nil)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	was := aliasOf()
	def, err := s.DDL(ctx, db.ObjRef{Name: "it_some", Kind: db.KindView})
	if err != nil || !strings.Contains(was, "ann@example.com") {
		t.Fatalf("%s %v", was, err)
	}
	if exec(def); aliasOf() != was {
		t.Errorf("after the definition ran: %s\nbefore: %s", aliasOf(), was)
	}
	exec("DELETE /it_people/_alias/it_some")
	if exec(def); aliasOf() != was {
		t.Errorf("made again from the definition: %s\nbefore: %s", aliasOf(), was)
	}

	ref := db.ObjRef{Name: "it_people", Kind: db.KindTable}
	kinds := map[string]db.Kind{}
	objs, err := s.Objects(ctx, "")
	for _, o := range objs {
		kinds[o.Name] = o.Kind
	}
	if err != nil || kinds["it_people"] != db.KindTable || kinds["it_all"] != db.KindView {
		t.Errorf("%v %v", kinds, err)
	}
	cols, err := s.Columns(ctx, ref)
	at := map[string]int{}
	for i, x := range cols {
		at[x.Name] = i
	}
	if err != nil || cols[0].Name != "_id" || !cols[0].PK || cols[at["age"]].Type != "long" {
		t.Fatalf("%+v %v", cols, err)
	}
	flt := func(col, op, v string) db.FilterSet {
		return db.FilterSet{Filters: []db.Filter{{Column: col, Op: op, Value: v, Enabled: true}}}
	}
	read := func(q db.RowQuery) *db.Result {
		t.Helper()
		q.ObjRef = ref
		if q.Limit == 0 {
			q.Limit = 100
		}
		r, err := s.Rows(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := read(db.RowQuery{Sort: []db.Sort{{Column: "age", Desc: true}}})
	if len(r.Rows) != 3 || r.Rows[0][at["age"]] != int64(math.MaxInt64) || r.Rows[1][at["age"]] != int64(9007199254740993) || r.Rows[2][at["age"]] != nil || len(r.Docs) != 3 {
		t.Errorf("%+v", r)
	}
	for _, x := range []struct {
		col, op, v, want string
	}{{"age", "=", "9007199254740993", "2"}, {"name", "=", "Ann Lee", "1"}, {"email", "Contains", "BOB@", "2"}, {"email", "IS NULL", "", "3"}, {"born", "<", "2000-01-01", "1"}, {"_id", "IN", "2,9", "2"}, {db.RawColumn, "", "address.city:Oslo", "1"}} {
		if got := ids(read(db.RowQuery{Filters: flt(x.col, x.op, x.v)})); strings.Join(got, ",") != x.want {
			t.Errorf("%s %s %s: %v", x.col, x.op, x.v, got)
		}
	}
	if n, err := s.Count(ctx, db.RowQuery{ObjRef: ref, Filters: flt("email", "IS NOT NULL", "")}, false); err != nil || n.N != 2 || !n.Exact {
		t.Errorf("%v %v", n, err)
	}

	// #408: texts longer than ignore_above are found too
	long := strings.Repeat("x", 300)
	exec(`PUT /it_long
{"mappings":{"properties":{"note":{"type":"text","fields":{"keyword":{"type":"keyword","ignore_above":256}}},"code":{"type":"keyword","ignore_above":5}}}}`)
	defer exec("DELETE /it_long")
	exec(`POST /_bulk?refresh=true
{"create":{"_index":"it_long","_id":"1"}}
{"note":"` + long + ` Tail part","code":"abcdefgh"}
{"create":{"_index":"it_long","_id":"2"}}
{"note":["short","y` + long + `"],"code":["abc",["zzzzzzzzz",null]]}
{"create":{"_index":"it_long","_id":"3"}}
{"note":"xxx tail part","code":"abc"}
{"create":{"_index":"it_long","_id":"4"}}
{}`)
	for _, x := range []struct{ col, op, v, want string }{
		{"note", "Has prefix", "xxx", "1,3"}, {"note", "Has suffix", "PART", "1,3"}, {"note", "LIKE", "xxx%", "1,3"}, {"note", "LIKE", "%Tail_part", "1"}, {"note", "Contains", "tail pa", "1,3"},
		{"note", "Not contains", "tail pa", "2"}, {"note", "=", long + " Tail part", "1"}, {"note", "=", long + " tail part", ""}, {"note", "<>", long + " Tail part", "2,3"},
		{"note", "Contains", "short", "2"}, {"note", ">", "y", "2"}, {"note", "IS NULL", "", "4"},
		{"code", "IS NULL", "", "4"}, {"code", "IS NOT NULL", "", "1,2,3"}, {"code", "=", "abcdefgh", "1"}, {"code", "<>", "abc", "1"}, {"code", "NOT IN", "abcdefgh,x", "2,3"},
		{"code", "Not contains", "ZZZ", "1,3"}, {"code", "BETWEEN", "abcd AND abd", "1"},
	} {
		q := db.RowQuery{ObjRef: db.ObjRef{Name: "it_long", Kind: db.KindTable}, Limit: 10, Filters: flt(x.col, x.op, x.v)}
		r, err := s.Rows(ctx, q)
		if err != nil {
			t.Fatalf("%s %s: %v", x.col, x.op, err)
		}
		got := ids(r)
		slices.Sort(got)
		n, err := s.Count(ctx, q, false)
		if strings.Join(got, ",") != x.want || r.Message != "" || err != nil || n.N != int64(len(got)) {
			t.Errorf("%s %s %.20s: %v, want %s; count %v %v %s", x.col, x.op, x.v, got, x.want, n.N, err, r.Message)
		}
	}

	key := func(id string) []db.KeyVal { return []db.KeyVal{{Col: "_id", Val: id}} }
	plan := func(ch ...db.Change) []db.Statement {
		t.Helper()
		for i := range ch {
			ch[i].ObjRef = ref
		}
		st, err := s.Plan(ch)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	read(db.RowQuery{})
	stale := plan(db.Change{Kind: db.Update, Key: key("1"), Set: []db.KeyVal{{Col: "email", Val: "stale@example.com"}}})
	if err := s.Apply(ctx, plan(db.Change{Kind: db.Update, Key: key("1"), Set: []db.KeyVal{{Col: "email", Val: "new@example.com"}, {Col: "age", Val: "9223372036854775806"}}},
		db.Change{Kind: db.Insert, Set: []db.KeyVal{{Col: "_id", Val: "a/b c"}, {Col: "address", Val: `{"city":"Bern"}`}}}, db.Change{Kind: db.Delete, Key: key("3")})); err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, stale); err == nil || !strings.Contains(err.Error(), "changed or deleted since it was read") {
		t.Errorf("a stale edit went through: %v", err)
	}
	r = read(db.RowQuery{Sort: []db.Sort{{Column: "email"}}})
	if len(r.Rows) != 3 || r.Rows[1][at["email"]] != "new@example.com" || r.Rows[1][at["age"]] != int64(math.MaxInt64-1) {
		t.Errorf("%+v", r.Rows)
	}

	fake, err := tools.FakeFor(ctx, s, ref, cols, 20, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, plan(fake...)); err != nil {
		t.Errorf("fake rows: %v", err)
	} else if n, err := s.Count(ctx, db.RowQuery{ObjRef: ref, Filters: flt("born", "IS NOT NULL", "")}, false); err != nil || n.N < 20 {
		t.Errorf("fake rows: %v %v", n, err)
	}
	exec("POST /it_people/_delete_by_query?refresh=true\n{\"query\":{\"bool\":{\"must_not\":[{\"ids\":{\"values\":[\"1\",\"2\",\"a/b c\"]}}]}}}")

	// a document of a JSON file: a field the mapping does not have, and a text that looks like a list
	doc := map[string]string{"name": `"[1,2]"`, "address": `[{"city":"Oslo"},{"city":"Rome"}]`, "extra": `{"n":[1,2],"m":2.50}`, "email": "null"}
	set := []db.KeyVal{{Col: "_id", Val: db.JSONValue(`"0150"`)}}
	for f, v := range doc {
		set = append(set, db.KeyVal{Col: f, Val: db.JSONValue(v)})
	}
	if err := s.Apply(ctx, plan(db.Change{Kind: db.Insert, Set: set})); err != nil {
		t.Errorf("imported document: %v", err)
	}
	var back map[string]json.RawMessage
	if r := read(db.RowQuery{Filters: flt("_id", "=", "0150")}); len(r.Docs) != 1 || json.Unmarshal([]byte(r.Docs[0]), &back) != nil || string(back["_id"]) != `"0150"` {
		t.Errorf("imported document: %+v", r)
	}
	for f, v := range doc {
		if string(back[f]) != v {
			t.Errorf("imported %s: %s, want %s", f, back[f], v)
		}
	}
	exec("DELETE /it_people/_doc/0150?refresh=true")

	// more documents than one page of the server's (10 000), walked with a point in time
	var b strings.Builder
	b.WriteString("POST /_bulk?refresh=true\n")
	const n = 10050
	for i := range n {
		fmt.Fprintf(&b, "{\"create\":{\"_index\":\"it_bulk\",\"_id\":\"%d\"}}\n{\"n\":%d}\n", i, i)
	}
	exec(strings.TrimSpace(b.String()))
	defer exec("DELETE /it_bulk")
	seen := map[any]bool{}
	for off := 0; off < n; off += 2010 {
		r, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "it_bulk", Kind: db.KindTable}, Limit: 2010, Offset: off, Key: []string{"_id"}})
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range r.Rows {
			seen[x[0]] = true
		}
	}
	if len(seen) != n {
		t.Errorf("%d of %d documents seen", len(seen), n)
	}

	if r = exec("SELECT age FROM it_people WHERE age IS NOT NULL ORDER BY age DESC"); len(r.Rows) != 2 || r.Rows[0][0] != int64(math.MaxInt64-1) {
		t.Errorf("%+v", r.Rows)
	}
	if r, err = s.Exec(ctx, "SELECT n FROM it_bulk", 7); err != nil || len(r.Rows) != 7 || !r.Truncated {
		t.Errorf("%+v %v", r, err)
	}
	if r = exec("POST /_query\n{\"query\":\"FROM it_people | WHERE age == 9007199254740993 | KEEP age\"}"); len(r.Rows) != 1 || r.Rows[0][0] != int64(9007199254740993) {
		t.Errorf("%+v", r)
	}
	if _, err := s.Exec(ctx, "SELECT nope FROM it_people", 0); err == nil || !strings.Contains(err.Error(), "nope") || strings.Contains(err.Error(), "{") {
		t.Errorf("%v", err)
	}

	var k struct{ Encoded string }
	raw, err := s.(*session).do(ctx, "POST", "/_security/api_key", map[string]string{"name": "it", "expiration": "1h"})
	if err != nil || json.Unmarshal(raw, &k) != nil || k.Encoded == "" {
		t.Fatalf("no API key: %v", err)
	}
	withKey := c
	withKey.User, withKey.Password, withKey.ReadOnly, withKey.Mask = "", k.Encoded, true, nil
	ro := open(withKey)
	if r, err := ro.Rows(ctx, db.RowQuery{ObjRef: ref, Limit: 1}); err != nil || len(r.Rows) != 1 {
		t.Errorf("%v", err)
	}
	if _, err := ro.Exec(ctx, "DELETE /it_people", 0); err == nil {
		t.Error("read_only let a DELETE through")
	}
	withKey.Password = "bm90OmFrZXk="
	if _, err := (drv{}).Open(ctx, withKey, nil); err == nil || !strings.Contains(err.Error(), "refused the login") || strings.Contains(err.Error(), withKey.Password) {
		t.Errorf("%v", err)
	}
}

// #799: values inside nested fields are found, at any depth and through an alias with an index that lacks the field.
func TestRealServerNested(t *testing.T) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the docker databases")
	}
	url := os.Getenv("MANYDB_TEST_URL_ELASTICSEARCH")
	if url == "" {
		url = "elasticsearch://elastic:manydb@127.0.0.1:59200"
	}
	c, err := config.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	s, err := (drv{}).Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	drop := func() { s.Exec(ctx, "DELETE /it_nested", 0); s.Exec(ctx, "DELETE /it_flat", 0) }
	drop()
	defer drop()
	for _, q := range []string{`PUT /it_nested
{"mappings":{"properties":{"ls":{"type":"nested","properties":{"name":{"type":"keyword"},"v":{"type":"integer"},"deep":{"type":"nested","properties":{"w":{"type":"text"}}}}},"ob":{"properties":{"name":{"type":"keyword"}}},"pic":{"type":"binary"}}}}`,
		`PUT /it_flat
{"mappings":{"properties":{"name":{"type":"keyword"}}}}`, `POST /_aliases
{"actions":[{"add":{"index":"it_nested","alias":"it_both"}},{"add":{"index":"it_flat","alias":"it_both"}}]}`, `POST /_bulk?refresh=true
{"create":{"_index":"it_nested","_id":"1"}}
{"ob":[{"name":"inobject"}],"pic":"AAAA"}
{"create":{"_index":"it_nested","_id":"2"}}
{"ls":[{"name":"innested","v":7},{"name":"other","v":8,"deep":[{"w":"far down"}]}]}
{"create":{"_index":"it_nested","_id":"3"}}
{"ls":[{"name":"third","v":9}]}
{"create":{"_index":"it_flat","_id":"4"}}
{"name":"innested"}`} {
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, c := range []struct{ table, col, op, v, want string }{
		{"it_nested", db.AnyColumn, "Contains", "nnest", "2"}, {"it_nested", db.AnyColumn, "=", "innested", "2"}, {"it_nested", db.AnyColumn, "Contains", "inobj", "1"},
		{"it_nested", db.AnyColumn, "Not contains", "innested", "1 3"}, {"it_nested", db.AnyColumn, "Contains", "far", "2"}, {"it_nested", db.AnyColumn, "=", "7", "2"},
		{"it_nested", "ls", "Contains", "innested", "2"}, {"it_nested", "ls", "Not contains", "innested", "3"}, {"it_nested", "ls", "Has prefix", "th", "3"}, {"it_nested", "ls", "IS NULL", "", "1"},
		{"it_nested", db.RawColumn, "", "ls.name:innested", "2"}, {"it_nested", db.RawColumn, "", "ls.v:>7", "2 3"}, {"it_nested", db.RawColumn, "", "ls.name:innested AND ls.v:8", ""},
		{"it_nested", db.RawColumn, "", "ls.deep.w:down", "2"}, {"it_nested", db.RawColumn, "", "ob.name:inobject", "1"},
		{"it_both", db.AnyColumn, "Contains", "innested", "2 4"}, {"it_both", db.RawColumn, "", "ls.v:7", "2"},
	} {
		q := db.RowQuery{ObjRef: db.ObjRef{Name: c.table, Kind: db.KindTable}, Limit: 10, Filters: db.FilterSet{Filters: []db.Filter{{Column: c.col, Op: c.op, Value: c.v, Enabled: true}}}}
		r, err := s.Rows(ctx, q)
		if err != nil {
			t.Errorf("%+v: %v", c, err)
			continue
		}
		got := ids(r)
		slices.Sort(got)
		n, err := s.Count(ctx, q, false)
		if strings.Join(got, " ") != c.want || err != nil || int(n.N) != len(got) {
			t.Errorf("%+v: %v, count %d %v", c, got, n.N, err)
		}
	}
	var hits []string
	err = db.Search(ctx, s, db.SearchOptions{Value: "innested", Op: "Contains"}, func(h db.SearchHit) {
		if h.Count > 0 && strings.HasPrefix(h.Ref.Name, "it_") {
			hits = append(hits, h.Ref.Name)
		}
	})
	if slices.Sort(hits); err != nil || strings.Join(hits, " ") != "it_flat it_nested" {
		t.Errorf("Search in database: %v %v", hits, err)
	}
}
