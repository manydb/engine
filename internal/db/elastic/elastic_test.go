package elastic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

var ctx = context.Background()

const apiKey = "VnVhQ2ZHY0JDZGJrUW0tZTVhT3g6dWkybHAyYXhUTm1zeWFrdzl0dk5udw=="

const mapping = `{"people":{"mappings":{"properties":{"name":{"type":"text","fields":{"keyword":{"type":"keyword","ignore_above":256}}},
"age":{"type":"long"},"bio":{"type":"text"},"email":{"type":"keyword"},"address":{"properties":{"city":{"type":"keyword"}}},"tags":{"type":"keyword"},"joined":{"type":"date"}}}}}`

// fake is one index of n documents behind the paging protocol, with canned answers for the rest.
type fake struct {
	*httptest.Server
	mu        sync.Mutex
	reqs      []string // "METHOD /path?query body"
	auth      string   // the header that is accepted; "" = any
	n         int
	open      bool
	noPIT     bool
	noRuntime bool
	pits      map[string]bool
	made      int
	canned    map[string]string // "METHOD /path" -> body, a leading "NNN " is the status
	block     chan struct{}
	lastBulk  string
	newer     int // added to every version: someone else changed the documents
}

func newFake(t *testing.T) *fake {
	f := &fake{n: 5, pits: map[string]bool{}, canned: map[string]string{}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func source(i int) string {
	return fmt.Sprintf(`{"name":"P%d","age":%d,"address":{"city":"Oslo","zip":1.10},"tags":["a","b"]}`, i, math.MaxInt64-i)
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.reqs = append(f.reqs, r.Method+" "+r.URL.RequestURI()+" "+string(raw))
	f.mu.Unlock()
	fail := func(status int, typ, reason string) {
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"error":{"root_cause":[{"type":%q,"reason":%q}],"type":%q,"reason":%q},"status":%d}`, typ, reason, typ, reason, status)
	}
	if f.auth != "" && r.Header.Get("Authorization") != f.auth {
		fail(401, "security_exception", "unable to authenticate with provided credentials "+r.Header.Get("Authorization"))
		return
	}
	if c, ok := f.canned[r.Method+" "+r.URL.Path]; ok {
		status := 200
		if len(c) > 4 && c[3] == ' ' {
			fmt.Sscanf(c, "%d", &status)
			c = c[4:]
		}
		w.WriteHeader(status)
		io.WriteString(w, c)
		return
	}
	var in map[string]json.RawMessage
	json.Unmarshal(raw, &in)
	f.mu.Lock()
	defer f.mu.Unlock()
	switch path := r.URL.Path; {
	case path == "/":
		dist := ""
		if f.open {
			dist = `"distribution":"opensearch",`
		}
		fmt.Fprintf(w, `{"cluster_name":"c1","version":{%s"number":"8.15.0"}}`, dist)
	case path == "/people/_mapping":
		io.WriteString(w, mapping)
	case path == "/people/_count":
		fmt.Fprintf(w, `{"count":%d,"_shards":{"failed":0}}`, f.n)
	case r.Method == "POST" && (path == "/people/_pit" || path == "/people/_search/point_in_time"):
		if f.noPIT {
			fail(405, "", "")
			return
		}
		f.made++
		id := fmt.Sprintf("pit%d", f.made)
		f.pits[id] = true
		if f.open {
			fmt.Fprintf(w, `{"pit_id":%q}`, id)
		} else {
			fmt.Fprintf(w, `{"id":%q}`, id)
		}
	case r.Method == "DELETE" && path == "/_pit":
		var id string
		json.Unmarshal(in["id"], &id)
		delete(f.pits, id)
		io.WriteString(w, `{"succeeded":true}`)
	case path == "/_search", path == "/people/_search":
		if f.noRuntime && in["runtime_mappings"] != nil {
			fail(400, "parsing_exception", "unknown key for a START_OBJECT in [runtime_mappings].")
			return
		}
		var pit struct{ ID string }
		json.Unmarshal(in["pit"], &pit)
		if path == "/_search" && !f.pits[pit.ID] {
			fail(404, "search_context_missing_exception", "No search context found for id [1]")
			return
		}
		from, size := 0, 10
		var after []int
		json.Unmarshal(in["from"], &from)
		json.Unmarshal(in["size"], &size)
		if json.Unmarshal(in["search_after"], &after); len(after) > 0 {
			from = after[len(after)-1]
		}
		var q struct{ IDs *struct{ Values []string } }
		json.Unmarshal(in["query"], &q)
		hits := []string{}
		for i := from + 1; i <= f.n && len(hits) < size; i++ {
			if q.IDs != nil && !slices.Contains(q.IDs.Values, fmt.Sprint(i)) {
				continue
			}
			hits = append(hits, fmt.Sprintf(`{"_index":"people","_id":"%d","_seq_no":%d,"_primary_term":1,"_source":%s,"sort":[%d]}`, i, i*10+f.newer, source(i), i))
		}
		fmt.Fprintf(w, `{"timed_out":false,"pit_id":%q,"hits":{"hits":[%s]}}`, pit.ID, strings.Join(hits, ","))
	case path == "/_bulk":
		f.lastBulk = string(raw)
		items, errs := []string{}, false
		for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			var act map[string]struct {
				ID  string `json:"_id"`
				Seq *int   `json:"if_seq_no"`
			}
			json.Unmarshal([]byte(l), &act)
			for k, a := range act {
				if k != "update" && k != "delete" && k != "create" {
					continue
				}
				if a.ID == "3" && k == "delete" && f.newer > 0 {
					items = append(items, `{"delete":{"_id":"3","status":404,"result":"not_found"}}`)
					continue
				}
				if a.ID == "4" {
					errs = true
					items = append(items, fmt.Sprintf(`{%q:{"_id":"4","status":409,"error":{"type":"version_conflict_engine_exception","reason":"[4]: version conflict"}}}`, k))
					continue
				}
				items = append(items, fmt.Sprintf(`{%q:{"_id":%q,"status":200,"_seq_no":900,"_primary_term":2}}`, k, a.ID))
			}
		}
		fmt.Fprintf(w, `{"errors":%t,"items":[%s]}`, errs, strings.Join(items, ","))
	case path == "/_slow/x":
		f.mu.Unlock()
		select {
		case <-r.Context().Done():
		case <-f.block:
		}
		f.mu.Lock()
	default:
		fail(404, "index_not_found_exception", "no such index ["+strings.Trim(path, "/")+"]")
	}
}

// sent copies the requests so far: a point in time is closed in the background, so one can arrive at any moment.
func (f *fake) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reqs)
}

func (f *fake) grep(sub string) (out []string) {
	for _, r := range f.sent() {
		if strings.Contains(r, sub) {
			out = append(out, r)
		}
	}
	return out
}

func openAt(t *testing.T, f *fake, mutate func(*config.Connection)) db.Session {
	t.Helper()
	c := config.Connection{Name: "e", Driver: config.Elastic, Host: f.URL}
	if mutate != nil {
		mutate(&c)
	}
	s, err := (drv{}).Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

var people = db.ObjRef{Name: "people", Kind: db.KindTable}

func ids(r *db.Result) (out []string) {
	for _, row := range r.Rows {
		out = append(out, row[0].(string))
	}
	return out
}

func TestLogin(t *testing.T) {
	f := newFake(t)
	f.auth = "ApiKey " + apiKey
	openAt(t, f, func(c *config.Connection) { c.Password = apiKey })
	openAt(t, f, func(c *config.Connection) { c.Password = "VuaCfGcBCdbkQm-e5aOx:ui2lp2axTNmsyakw9tvNnw" }) // id:api_key
	for _, c := range []config.Connection{{Password: "wrong-api-key-0001"}, {User: "elastic", Password: "wrong-password-1"}} {
		c.Name, c.Driver, c.Host = "e", config.Elastic, f.URL
		_, err := (drv{}).Open(ctx, c, nil)
		if err == nil || !strings.Contains(err.Error(), "refused the login") || strings.Contains(err.Error(), "wrong-") {
			t.Errorf("%v", err)
		}
	}
	f.auth = "Basic ZWxhc3RpYzpwdw=="
	if s := openAt(t, f, func(c *config.Connection) { c.User, c.Password = "elastic", "pw" }); s.ServerInfo() != "Elasticsearch 8.15.0" || s.CurrentDatabase() != "c1" {
		t.Errorf("%s %s", s.ServerInfo(), s.CurrentDatabase())
	}
}

// _bulk goes on after a refused document, so the deletes that follow it are sent when it is answered (#778).
func TestDeletesWaitForWhatStandsBeforeThem(t *testing.T) {
	f := newFake(t)
	s := openAt(t, f, nil)
	apply := func(id string) error {
		return s.Apply(ctx, []db.Statement{{Text: "PUT /people/_create/" + id + "\n{\"a\":1}", Change: 1}, {Text: "DELETE /people/_doc/1?if_seq_no=1&if_primary_term=1", Change: 2}})
	}
	if err := apply("4"); err == nil || len(f.grep("/_bulk")) != 1 || strings.Contains(f.lastBulk, "delete") { // 4 is refused
		t.Errorf("%v: %v", err, f.grep("/_bulk"))
	}
	if err := apply("9"); err != nil || !strings.Contains(f.lastBulk, "delete") {
		t.Errorf("%v: %s", err, f.lastBulk)
	}
}

// What a failed commit says of what is saved (#835). The answers are written by hand; the reason in the first is what Elasticsearch 8.15 said in the issue.
func TestFailedCommitSaysWhatIsSaved(t *testing.T) {
	const refused = `{"errors":true,"took":4,"items":[{"create":{"_index":"people","_id":"5","status":400,"error":{"type":"document_parsing_exception","reason":"[1:12] object mapping for [address] tried to parse field [address] as object, but found a concrete value"}}}]}`
	create, del := db.Statement{Text: "PUT /people/_create/5\n{\"address\":\"a text\"}", Change: 1}, db.Statement{Text: "DELETE /people/_doc/1?if_seq_no=1&if_primary_term=1", Change: 2}
	alias, byQuery := db.Statement{Text: "PUT /people/_alias/x", Change: 1}, db.Statement{Text: "POST /people/_delete_by_query\n{}", Change: 1}
	for _, c := range []struct {
		what, path, answer string
		stmts              []db.Statement
		partial, unknown   bool
	}{
		{"one", "POST /_bulk", refused, []db.Statement{create}, false, false},
		{"first of several", "POST /_bulk", refused, []db.Statement{create, del}, false, false},
		{"whole request refused", "POST /_bulk", `429 {"error":{"type":"es_rejected_execution_exception","reason":"busy"}}`, []db.Statement{create, del}, false, false},
		{"error of the server", "POST /_bulk", `503 {}`, []db.Statement{create, del}, true, true},
		{"document not confirmed", "POST /_bulk", strings.Replace(refused, "400", "503", 1), []db.Statement{create, del}, true, true},
		{"no bulk answer", "POST /_bulk", `{}`, []db.Statement{create}, true, true},
		{"request", "PUT /people/_alias/x", `403 {"error":{"type":"security_exception","reason":"no"}}`, []db.Statement{alias, del}, false, false},
		{"by query", "POST /people/_delete_by_query", `409 {"deleted":3,"failures":[{}]}`, []db.Statement{byQuery}, true, false},
		{"second", "PUT /people/_alias/x", `400 {"error":{"type":"x","reason":"no"}}`, []db.Statement{del, alias}, true, false},
	} {
		f := newFake(t)
		s := openAt(t, f, nil)
		f.canned[c.path] = c.answer
		err := s.Apply(ctx, c.stmts)
		if err == nil || db.MayBePartial(s, c.stmts, err) != c.partial || db.OutcomeUnknown(err) != c.unknown || (len(c.stmts) > 1 && !c.partial) != strings.Contains(fmt.Sprint(err), "nothing was saved") {
			t.Errorf("%s: %v", c.what, err)
		}
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	s := openAt(t, newFake(t), nil)
	if err := s.Apply(stopped, []db.Statement{create, del}); !errors.Is(err, context.Canceled) || db.MayBePartial(s, nil, err) || db.OutcomeUnknown(err) {
		t.Errorf("cancelled before it was sent: %v", err)
	}
	if refused, unknown := answer(context.Canceled); refused || !unknown {
		t.Error("cancelled after it was sent")
	}
}

func TestPagesThroughAPointInTime(t *testing.T) {
	f := newFake(t)
	s := openAt(t, f, nil)
	get := func(off, lim int) *db.Result {
		t.Helper()
		r, err := s.Rows(ctx, db.RowQuery{ObjRef: people, Offset: off, Limit: lim, Sort: []db.Sort{{Column: "_id"}}})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := get(0, 2)
	if want := []any{"1", "P1", int64(math.MaxInt64 - 1), nil, nil, `{"city":"Oslo","zip":1.10}`, `["a","b"]`, nil}; !reflect.DeepEqual(r.Rows[0], want) {
		t.Errorf("%#v", r.Rows[0])
	}
	if want := `{"_id":"1",` + source(1)[1:]; r.Docs[0] != want {
		t.Errorf("the document keeps its order and digits:\n%s\n%s", r.Docs[0], want)
	}
	if got := ids(get(2, 2)); !reflect.DeepEqual(got, []string{"3", "4"}) {
		t.Errorf("%v", got)
	}
	if n := len(f.grep("POST /_search")); n != 2 {
		t.Errorf("the second page took %d searches", n)
	}
	if got := ids(get(4, 2)); !reflect.DeepEqual(got, []string{"5"}) {
		t.Errorf("%v", got)
	}
	f.mu.Lock()
	f.pits = map[string]bool{} // the server closed it: too long ago
	f.mu.Unlock()
	if got := ids(get(2, 2)); !reflect.DeepEqual(got, []string{"3", "4"}) {
		t.Errorf("after the point in time expired: %v", got)
	}
	if strings.Contains(strings.Join(f.grep("/_search"), ""), `"_id":"asc"`) {
		t.Error("servers may refuse to sort by _id")
	}
	if r := get(0, 0); len(r.Rows) != 5 {
		t.Errorf("all rows: %d", len(r.Rows))
	}
	f.noPIT = true
	if got := ids(get(0, 3)); len(got) != 3 {
		t.Errorf("without a point in time: %v", got)
	}
	if _, err := s.Rows(ctx, db.RowQuery{ObjRef: people, Offset: 10000, Limit: 10}); err == nil || !strings.Contains(err.Error(), "10000") {
		t.Errorf("%v", err)
	}
	if n, err := s.Count(ctx, db.RowQuery{ObjRef: people}, true); err != nil || n.N != 5 || !n.Exact {
		t.Errorf("%v %v", n, err)
	}
	if _, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "gone"}, Limit: 1}); err == nil || !strings.Contains(err.Error(), "no such index [gone") {
		t.Errorf("%v", err)
	}
}

func TestObjectsAndDefinition(t *testing.T) {
	f := newFake(t)
	f.canned["GET /_resolve/index/*"] = `{"indices":[{"name":"people"},{"name":".kibana_1"},{"name":".ds-logs-1","data_stream":"logs"},{"name":"books"}],"aliases":[{"name":"all"}],"data_streams":[{"name":"logs"}]}`
	f.canned["GET /people"] = `{"people":{"aliases":{},"mappings":{"properties":{"b":{"type":"long"},"a":{"type":"text"}}},"settings":{"index":{"number_of_shards":"1","uuid":"x","creation_date":"1","provided_name":"people","version":{"created":"8"}}}}}`
	f.canned["GET /all"] = `{"people":{"aliases":{"all":{}},"mappings":{},"settings":{"index":{}}}}`
	s := openAt(t, f, nil)
	objs, err := s.Objects(ctx, "")
	got := ""
	for _, o := range objs {
		got += o.Name + ":" + string(o.Kind) + " "
	}
	if err != nil || got != "books:table people:table all:view logs:view " {
		t.Errorf("%s %v", got, err)
	}
	ddl, err := s.DDL(ctx, people)
	if r, ok := db.ParseESRequest(ddl); err != nil || !ok || r.Method != "PUT" || strings.Contains(ddl, "uuid") || strings.Index(ddl, `"b"`) > strings.Index(ddl, `"a"`) {
		t.Errorf("%s %v", ddl, err)
	}
	if ddl, err := s.DDL(ctx, db.ObjRef{Name: "all", Kind: db.KindView}); err != nil || !strings.HasPrefix(ddl, "POST /_aliases\n") {
		t.Errorf("%s %v", ddl, err)
	}
	// #409: run as it stands, the definition must not take the filter, the routing or a flag from the alias
	f.canned["GET /some"] = `{"b":{"aliases":{"other":{},"some":{"is_write_index":true,"is_hidden":true}},"mappings":{},"settings":{"index":{}}},
"a":{"aliases":{"some":{"filter":{"term":{"n":9007199254740993}},"index_routing":"r1","search_routing":"r1,r2"}},"mappings":{},"settings":{"index":{}}}}`
	ddl, err = s.DDL(ctx, db.ObjRef{Name: "some", Kind: db.KindView})
	r, _ := db.ParseESRequest(ddl)
	var body bytes.Buffer
	json.Compact(&body, []byte(r.Body))
	if want := `{"actions":[{"add":{"alias":"some","filter":{"term":{"n":9007199254740993}},"index":"a","index_routing":"r1","search_routing":"r1,r2"}},{"add":{"alias":"some","index":"b","is_hidden":true,"is_write_index":true}}]}`; err != nil || body.String() != want {
		t.Errorf("%s %v\nwant %s", body.String(), err, want)
	}
	for ref, want := range map[db.ObjRef]string{people: "DELETE /people", {Name: "all", Kind: db.KindView}: "DELETE /_all/_alias/all", {Name: "logs", Kind: db.KindView}: "DELETE /_data_stream/logs"} {
		if st, err := s.PlanAdmin(db.OpDropObject, ref, nil); err != nil || st[0].Text != want {
			t.Errorf("%v %v", st, err)
		}
	}
}

func TestFilters(t *testing.T) {
	m := &meta{by: map[string]field{"name": {name: "name", typ: "text", keyword: "name.keyword", above: 5}, "bio": {name: "bio", typ: "text"}, "age": {name: "age", typ: "long"},
		"email": {name: "email", typ: "keyword"}, "address": {name: "address", typ: "object"}, "code": {name: "code", typ: "keyword", above: 3}}}
	off := &longText{off: true, missed: map[string]field{}}
	for _, c := range []struct{ col, op, v, want string }{
		{"age", "=", "9007199254740993", `{"term":{"age":{"value":"9007199254740993"}}}`},
		{"name", "=", "Ann", `{"term":{"name.keyword":{"value":"Ann"}}}`},
		{"name", "=", "Longer than", `{"match_phrase":{"name":"Longer than"}}`},
		{"email", "<>", "x", `{"bool":{"must":[{"exists":{"field":"email"}}],"must_not":[{"term":{"email":{"value":"x"}}}]}}`},
		{"email", "Contains", "a*b", `{"wildcard":{"email":{"case_insensitive":true,"value":"*a\\*b*"}}}`},
		{"email", "LIKE", `a%_\%`, `{"wildcard":{"email":{"value":"a*?%"}}}`},
		{"age", "BETWEEN", "1 AND 5", `{"range":{"age":{"gte":"1","lte":"5"}}}`},
		{"age", "IN", "1,2", `{"bool":{"minimum_should_match":1,"should":[{"term":{"age":{"value":"1"}}},{"term":{"age":{"value":"2"}}}]}}`},
		{"code", "IS NULL", "", `{"bool":{"must_not":[{"bool":{"minimum_should_match":1,"should":[{"exists":{"field":"code"}},{"term":{"_ignored":{"value":"code"}}}]}}]}}`},
		{"address", "IS NULL", "", `{"bool":{"must_not":[{"exists":{"field":"address"}}]}}`},
		{"_id", "IN", "a,b", `{"ids":{"values":["a","b"]}}`},
		{db.RawColumn, "", "age:>3", `{"query_string":{"query":"age:>3"}}`},
	} {
		got, err := m.clause(db.Filter{Column: c.col, Op: c.op, Value: c.v}, off)
		b, _ := json.Marshal(got)
		if s := strings.NewReplacer(`\u003e`, ">").Replace(string(b)); err != nil || s != c.want {
			t.Errorf("%s %s %s\n got %s %v\nwant %s", c.col, c.op, c.v, s, err, c.want)
		}
	}
	for _, f := range []db.Filter{{Column: "age", Op: "Contains", Value: "1"}, {Column: "address", Op: "=", Value: "x"}, {Column: "bio", Op: "Has prefix", Value: "x"}, {Column: "bio", Op: "LIKE", Value: "x%"}, {Column: "_id", Op: ">", Value: "x"}} {
		if _, err := m.clause(f, off); err == nil {
			t.Errorf("%+v accepted", f)
		}
	}
	if _, err := m.order([]db.Sort{{Column: "bio"}}); err == nil {
		t.Error("analyzed text cannot be sorted")
	}
}

// The objects of a nested field are documents of their own: only a nested query finds what the grid shows of them.
func TestNestedFields(t *testing.T) {
	f := newFake(t)
	f.canned["GET /people/_mapping"] = `{"people":{"mappings":{"properties":{"name":{"type":"keyword"},"pic":{"type":"binary"},"kept":{"type":"binary","doc_values":true},
		"ls":{"type":"nested","properties":{"v":{"type":"integer"},"deep":{"type":"nested","properties":{"w":{"type":"keyword"}}}}},"o":{"properties":{"in":{"type":"nested"}}}}}}}`
	s := openAt(t, f, nil)
	rows := func(col, op, v string) (string, string, error) {
		from := len(f.grep("/_search?"))
		r, err := s.Rows(ctx, db.RowQuery{ObjRef: people, Limit: 5, Filters: db.FilterSet{Filters: []db.Filter{{Column: col, Op: op, Value: v, Enabled: true}}}})
		if err != nil {
			return "", "", err
		}
		return strings.Join(f.grep("/_search?")[from:], "\n"), r.Message, nil
	}
	in := func(path, q string) string {
		return `{"nested":{"ignore_unmapped":true,"path":"` + path + `","query":` + q + `}}`
	}
	like := func(fields string) string {
		return `{"query_string":{"analyze_wildcard":true,"fields":["` + fields + `"],"lenient":true,"query":"*x*"}}`
	}
	both := `{"bool":{"minimum_should_match":1,"should":[` + in("ls", like("ls.*")) + "," + in("ls.deep", like("ls.deep.*"))
	any := `{"bool":{"minimum_should_match":1,"should":[` + like("*") + "," + both + "," + in("o.in", like("o.in.*")) + `]}}]}}`
	raw := func(path, q string) string { return in(path, `{"query_string":{"query":"`+q+`"}}`) }
	for _, c := range []struct{ col, op, v, want string }{
		{db.AnyColumn, "Contains", "x", any},
		{db.AnyColumn, "Not contains", "x", `{"bool":{"must_not":[` + any + `]}}`},
		{"ls", "Contains", "x", both + "]}}"},
		{"ls", "Not contains", "x", `{"bool":{"must":[{"nested":{"path":"ls","query":{"match_all":{}}}}],"must_not":[` + both + "]}}]}}"},
		{db.RawColumn, "", "ls.v:7", raw("ls", "ls.v:7")},
		{db.RawColumn, "", "ls.v:[1 TO 7] AND ls.v:(3 OR 4)", raw("ls", "ls.v:[1 TO 7] AND ls.v:(3 OR 4)")},
		{db.RawColumn, "", "_exists_:ls.v", raw("ls", "_exists_:ls.v")},
		{db.RawColumn, "", "ls.deep.w:a-b^2", raw("ls.deep", "ls.deep.w:a-b^2")},
		{db.RawColumn, "", "NOT name:ls", `"query":{"bool":{"filter":[{"query_string":{"query":"NOT name:ls"}}]}}`},
		{"kept", "IS NULL", "", `{"exists":{"field":"kept"}}`},
	} {
		if got, note, err := rows(c.col, c.op, c.v); err != nil || note != "" || !strings.Contains(got, c.want) {
			t.Errorf("%s %s %s: %v %q\n got %s\nwant %s", c.col, c.op, c.v, err, note, got, c.want)
		}
	}
	if _, note, err := rows(db.RawColumn, "", "x"); err != nil || !strings.Contains(note, "did not look into the nested field ls, ls.deep, o.in") {
		t.Errorf("%q %v", note, err)
	}
	for _, c := range [][3]string{{db.RawColumn, "", "ls.v:7 AND name:a"}, {db.RawColumn, "", "ls.v:7 word"}, {db.RawColumn, "", "NOT ls.v:7"}, {db.RawColumn, "", "-ls.v:7"},
		{db.RawColumn, "", "ls.v:7 ls.deep.w:a"}, {"ls", "<", "x"}, {"pic", "IS NULL", ""}, {"pic", "IS NOT NULL", ""}} {
		if got, _, err := rows(c[0], c[1], c[2]); err == nil {
			t.Errorf("%q answered with %s", c, got)
		}
	}
}

func TestRawFields(t *testing.T) {
	for _, c := range []struct {
		q         string
		fields    string
		bare, not bool
	}{
		{`a.b:x`, "a.b", false, false}, {`word`, "", true, false}, {`"two words"~3`, "", true, false}, {`a:"x y" AND b:/r:e/`, "a b", false, false},
		{`a:(x OR y) z`, "a", true, false}, {`(a:x OR a:y)^2`, "a a", false, false}, {`a:>3 && !b:{1 TO *]`, "a b", false, true}, {`a\:b`, "", true, false},
		{`a:x-y`, "a", false, false}, {`a:-3`, "a", false, true}, {`_exists_:a.b)`, "a.b", false, false}, {`]:( `, "", false, false}, {`a:"open`, "a", false, false}, {``, "", false, false},
	} {
		if f, bare, not := rawFields(c.q); strings.Join(f, " ") != c.fields || bare != c.bare || not != c.not {
			t.Errorf("%s: %q %v %v", c.q, f, bare, not)
		}
	}
}

// #408: a text longer than ignore_above is not in the keyword index, so the filter reads it from the document.
func TestLongTexts(t *testing.T) {
	f := newFake(t)
	s := openAt(t, f, nil)
	q := func(col, op, v string) db.RowQuery {
		return db.RowQuery{ObjRef: people, Limit: 5, Filters: db.FilterSet{Filters: []db.Filter{{Column: col, Op: op, Value: v, Enabled: true}}}}
	}
	if r, err := s.Rows(ctx, q("name", "Has suffix", "end")); err != nil || r.Message != "" {
		t.Fatalf("%+v %v", r, err)
	}
	last := func() string {
		reqs := f.sent()
		return reqs[len(reqs)-1]
	}
	first := last()
	for _, want := range []string{`{"wildcard":{"name.keyword":{"case_insensitive":true,"value":"*end"}}}`, `{"term":{"_ignored":{"value":"name.keyword"}}}`,
		`{"wildcard":{"manydb_long_name":{"case_insensitive":true,"value":"*end"}}}`, `"runtime_mappings":{"manydb_long_name":`, `"params":{"above":256,"f":"name"}`} {
		if !strings.Contains(first, want) {
			t.Errorf("no %s in %s", want, first)
		}
	}
	for _, x := range []db.RowQuery{q("name", "=", "short"), q("email", "Contains", "x"), q("age", ">", "1")} { // nothing longer can match, or there is no limit
		if _, err := s.Rows(ctx, x); err != nil || strings.Contains(last(), "runtime") {
			t.Errorf("%s %v", last(), err)
		}
	}
	f.canned["POST /people/_search"] = `{"_shards":{"failed":0},"hits":{"total":{"value":7},"hits":[]}}`
	if n, err := s.Count(ctx, q("name", "Contains", "x"), false); err != nil || n.N != 7 || !n.Exact {
		t.Errorf("%+v %v", n, err)
	}

	// a server without runtime fields: the index alone, and a word about what it cannot answer
	old := newFake(t)
	old.noRuntime = true
	s = openAt(t, old, nil)
	for range 2 {
		r, err := s.Rows(ctx, q("name", "LIKE", "a%"))
		if err != nil || !strings.HasPrefix(r.Message, "5 documents have a longer text in name than its index keeps (256 characters)") {
			t.Errorf("%+v %v", r, err)
		}
	}
	refused := 0
	for _, x := range old.sent() {
		if strings.Contains(x, "runtime_mappings") {
			refused++
		}
	}
	if refused != 1 {
		t.Errorf("asked %d times", refused)
	}
	if _, err := s.Rows(ctx, q("name", "Contains", "a b")); err != nil || !strings.Contains(strings.Join(old.sent(), "\n"), `{"match_phrase":{"name":"a b"}}`) {
		t.Errorf("Contains without runtime fields still looks for the words: %v", err)
	}
}

func TestShortestLimitOfAnAlias(t *testing.T) {
	f := newFake(t)
	ix := func(above string) string {
		return `{"mappings":{"properties":{"c":{"type":"keyword"` + above + `},"n":{"type":"text","fields":{"keyword":{"type":"keyword"` + above + `}}}}}}`
	}
	f.canned["GET /all/_mapping"] = `{"a":` + ix("") + `,"b":` + ix(`,"ignore_above":9`) + `,"d":` + ix(`,"ignore_above":5`) + `}`
	m, err := openAt(t, f, nil).(*session).loadMeta(ctx, "all")
	if err != nil || m.by["c"].above != 5 || m.by["n"].above != 5 || len(m.fields) != 2 {
		t.Errorf("%+v %v", m, err)
	}
}

func TestEditsAreConditional(t *testing.T) {
	f := newFake(t)
	s := openAt(t, f, nil)
	if _, err := s.Rows(ctx, db.RowQuery{ObjRef: people, Limit: 5}); err != nil {
		t.Fatal(err)
	}
	key := func(id string) []db.KeyVal { return []db.KeyVal{{Col: "_id", Val: id}} }
	plan := func(c ...db.Change) []db.Statement {
		t.Helper()
		for i := range c {
			c[i].ObjRef = people
		}
		st, err := s.Plan(c)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range st {
			if db.IsReadOnly("elasticsearch", x.Text) || len(db.Split("elasticsearch", x.Text)) != 1 {
				t.Errorf("not one write: %s", x.Text)
			}
		}
		return st
	}
	st := plan(db.Change{Kind: db.Update, Key: key("1"), Set: []db.KeyVal{{Col: "age", Val: "9223372036854775806"}, {Col: "name", Val: `say "hi"; <b>`}, {Col: "email", Val: db.Null}}},
		db.Change{Kind: db.Update, Key: key("2"), Set: []db.KeyVal{{Col: "address", Val: `{"city":"Rome"}`}, {Col: "bio", Val: db.Default}}},
		db.Change{Kind: db.Delete, Key: key("3")},
		db.Change{Kind: db.Insert, Set: []db.KeyVal{{Col: "_id", Val: "a/b?c;d"}, {Col: "tags", Val: `["x"]`}}},
		db.Change{Kind: db.Insert, Set: []db.KeyVal{{Col: "name", Val: db.Empty}}})
	if !strings.HasPrefix(st[0].Text, "POST /people/_update/1?if_seq_no=10&if_primary_term=1\n") || !strings.HasPrefix(st[3].Text, "PUT /people/_create/a%2Fb%3Fc%3Bd\n") {
		t.Errorf("%s\n%s", st[0].Text, st[3].Text)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	want := `{"update":{"_id":"1","_index":"people","if_primary_term":1,"if_seq_no":10}}
{"doc":{"age":9223372036854775806,"name":"say \"hi\"; <b>","email":null}}
{"update":{"_id":"2","_index":"people","if_primary_term":1,"if_seq_no":20}}
{"script":{"params":{"set":{"address":{"city":"Rome"}},"unset":["bio"]},"source":"ctx._source.putAll(params.set); for (k in params.unset) { ctx._source.remove(k) }"}}
{"delete":{"_id":"3","_index":"people","if_primary_term":1,"if_seq_no":30}}
{"create":{"_id":"a/b?c;d","_index":"people"}}
{"tags":["x"]}
{"create":{"_index":"people"}}
{"name":""}
`
	got := ""
	for _, r := range f.grep("POST /_bulk") { // two: the delete waits for the answer to the updates
		got += strings.TrimPrefix(r, "POST /_bulk?refresh=true ")
	}
	if got != want || len(f.grep("POST /_bulk")) != 2 {
		t.Errorf("\n got %s\nwant %s", got, want)
	}
	st = plan(db.Change{Kind: db.Delete, Key: key("4")}, db.Change{Kind: db.Delete, Key: key("5")})
	err := s.Apply(ctx, st)
	if saved := db.SavedChanges(st, err); !slices.Equal(saved, []bool{false, true}) { // a bulk request goes on after a failure
		t.Errorf("saved %v", saved)
	}
	if err == nil || !strings.Contains(err.Error(), "document 4 was changed or deleted since it was read") || !strings.Contains(err.Error(), "1 of 2 statements were already applied") {
		t.Errorf("%v", err)
	}
	for _, kv := range []db.KeyVal{{Col: "age", Val: "1.5"}, {Col: "age", Val: "007"}, {Col: "address", Val: "x"}, {Col: "nope", Val: "1"}, {Col: "name", Val: db.Expr("NOW()")}, {Col: "_id", Val: "z"}} {
		if _, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: people, Key: key("1"), Set: []db.KeyVal{kv}}}); err == nil {
			t.Errorf("%v accepted", kv)
		}
	}
}

// The documents of a JSON file say themselves what their values are, and may have fields the mapping does not know yet.
func TestPlanImportedDocuments(t *testing.T) {
	s := openAt(t, newFake(t), nil)
	set := func(kv ...db.KeyVal) (string, error) {
		st, err := s.Plan([]db.Change{{Kind: db.Insert, ObjRef: people, Set: kv}})
		if err != nil {
			return "", err
		}
		return st[0].Text, nil
	}
	got, err := set(db.KeyVal{Col: "_id", Val: db.JSONValue(`"0150"`)}, db.KeyVal{Col: "name", Val: db.JSONValue(`"[1,2]"`)}, db.KeyVal{Col: "address", Val: db.JSONValue(`[{"city":"Oslo"}]`)},
		db.KeyVal{Col: "new", Val: db.JSONValue("9007199254740993")}, db.KeyVal{Col: "none", Val: db.Null})
	path, body, _ := strings.Cut(got, "\n")
	var flat bytes.Buffer
	if json.Compact(&flat, []byte(body)); err != nil || path != "PUT /people/_create/0150" || flat.String() != `{"name":"[1,2]","address":[{"city":"Oslo"}],"new":9007199254740993,"none":null}` {
		t.Errorf("%s\n%s %v", path, flat.String(), err)
	}
	if got, err := set(db.KeyVal{Col: "_id", Val: db.JSONValue("5")}); err != nil || !strings.HasPrefix(got, "PUT /people/_create/5\n") {
		t.Errorf("%s %v", got, err)
	}
	got, err = set(db.KeyVal{Col: "_id", Val: db.DocValue(`"a b"`)}, db.KeyVal{Col: "age", Val: db.DocValue(`"5"`)}, db.KeyVal{Col: "new", Val: db.DocValue(`{"x":null}`)}) // a data diff
	path, body, _ = strings.Cut(got, "\n")
	flat.Reset()
	if json.Compact(&flat, []byte(body)); err != nil || path != "PUT /people/_create/a%20b" || flat.String() != `{"age":"5","new":{"x":null}}` {
		t.Errorf("%s\n%s %v", path, flat.String(), err)
	}
	for _, kv := range []db.KeyVal{{Col: "_id", Val: db.JSONValue(`{"$oid":"x"}`)}, {Col: "new", Val: "typed"}} {
		if _, err := set(kv); err == nil {
			t.Errorf("%v accepted", kv)
		}
	}
}

func TestEditorSQLAndRequests(t *testing.T) {
	f := newFake(t)
	f.canned["GET /_cat/indices"] = `[{"index":"people","docs.count":"5"},{"index":"books","health":"green"}]`
	f.canned["POST /people/_refresh"] = `{"_shards":{"total":1}}`
	f.canned["POST /people/_search"] = `{"hits":{"hits":[{"_id":"1","_source":{"email":"a@x"}}]},"aggregations":{"e":{"buckets":[{"key":"a@x"}]}}}`
	f.canned["GET /people/_termvectors/1"] = `{"term_vectors":{}}`
	f.canned["POST /people/_delete_by_query"] = `{"deleted":1,"failures":[{"cause":{"reason":"shard is read only"}}]}`
	f.canned["POST /_query"] = `{"columns":[{"name":"n","type":"long"}],"values":[[9007199254740993]]}`
	page := 0
	sql := []string{`{"columns":[{"name":"n","type":"long"}],"rows":[[9223372036854775807],[null]],"cursor":"c1"}`, `{"rows":[[3]],"cursor":"c2"}`, `{"rows":[]}`}
	f.canned["POST /_sql/close"] = `{"succeeded":true}`
	inner := f.Config.Handler
	f.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_sql" {
			io.WriteString(w, sql[page])
			page++
			return
		}
		inner.ServeHTTP(w, r)
	})
	s := openAt(t, f, nil)
	r, err := s.Exec(ctx, "# all of them\nSELECT n FROM people;", 0)
	if err != nil || len(r.Rows) != 3 || r.Rows[0][0] != int64(math.MaxInt64) || r.Rows[1][0] != nil {
		t.Errorf("%+v %v", r, err)
	}
	page = 0
	if r, err = s.Exec(ctx, "SELECT n FROM people", 2); err != nil || len(r.Rows) != 2 || !r.Truncated || len(f.grep("POST /_sql/close")) != 1 {
		t.Errorf("an open cursor is closed: %+v %v", r, err)
	}
	if r, err = s.Exec(ctx, "GET /_cat/indices?v", 0); err != nil || len(r.Rows) != 2 || len(r.Columns) != 3 || r.Rows[0][2] != nil || len(f.grep("format=json")) != 1 {
		t.Errorf("%+v %v", r, err)
	}
	if r, err = s.Exec(ctx, "POST /people/_search\n{\"size\":1}", 0); err != nil || !strings.Contains(r.Docs[0], "aggregations") {
		t.Errorf("%+v %v", r, err)
	}
	if r, err = s.Exec(ctx, "POST /_query\n{\"query\":\"FROM people\"}", 0); err != nil || r.Rows[0][0] != int64(9007199254740993) {
		t.Errorf("%+v %v", r, err)
	}
	if _, err = s.Exec(ctx, "POST /people/_delete_by_query\n{\"query\":{\"match_all\":{}}}", 0); err == nil || !strings.Contains(err.Error(), "shard is read only") {
		t.Errorf("%v", err)
	}
	if _, err = s.Exec(ctx, "POST /_bulk\n{\"delete\":{\"_index\":\"people\",\"_id\":\"4\"}}\n{\"delete\":{\"_index\":\"people\",\"_id\":\"5\"}}", 0); err == nil || !strings.Contains(err.Error(), "1 of 2 operations failed") || !strings.HasSuffix(f.lastBulk, "\n") {
		t.Errorf("a bulk answer is 200 with failures inside: %v", err)
	}
	if _, err = s.Exec(ctx, "GET _search", 0); err == nil || !strings.Contains(err.Error(), "slash") {
		t.Errorf("%v", err)
	}

	ro := openAt(t, f, func(c *config.Connection) { c.ReadOnly = true })
	for _, q := range []string{"DELETE /people", "PUT /x", "POST /people/_doc/_search\n{}", "POST /people/_delete_by_query\n{}"} {
		if _, err := ro.Exec(ctx, q, 0); err == nil {
			t.Errorf("read_only let %s through", q)
		}
	}
	masked := openAt(t, f, func(c *config.Connection) { c.Mask = []string{"email"} })
	if r, err = masked.Exec(ctx, "POST /people/_search\n{}", 0); err != nil || strings.Contains(strings.Join(r.Docs, ""), "aggregations") || r.Message == "" {
		t.Errorf("a bucket key is a masked value under another name: %+v %v", r, err)
	}
	if _, err = masked.Exec(ctx, "GET /people/_termvectors/1", 0); err == nil {
		t.Error("term vectors hold the words of a masked field")
	}
}

func TestCancelAndErrors(t *testing.T) {
	f := newFake(t)
	f.block = make(chan struct{})
	defer close(f.block)
	f.canned["POST /_sql"] = `400 {"error":{"root_cause":[{"type":"verification_exception","reason":"Found 1 problem\nline 1:8: Unknown column [x]"}],"type":"verification_exception","reason":"Found 1 problem\nline 1:8: Unknown column [x]"},"status":400}`
	f.canned["GET /plain"] = `502 <html>bad gateway</html>`
	s := openAt(t, f, nil)
	cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := s.Exec(cctx, "GET /_slow/x", 0); err != context.DeadlineExceeded {
		t.Errorf("%v", err)
	}
	if _, err := s.Exec(ctx, "SELECT x FROM people", 0); err == nil || err.Error() != "Found 1 problem\nline 1:8: Unknown column [x]" {
		t.Errorf("%v", err)
	}
	if _, err := s.Exec(ctx, "GET /plain", 0); err == nil || err.Error() != "Elasticsearch: 502 Bad Gateway" {
		t.Errorf("%v", err)
	}
}

func TestOpenSearch(t *testing.T) {
	f := newFake(t)
	f.open = true
	f.canned["POST /_plugins/_sql"] = `{"schema":[{"name":"count(*)","alias":"n","type":"long"}],"datarows":[[5]],"total":1,"size":1,"status":200}`
	s := openAt(t, f, nil)
	if s.ServerInfo() != "OpenSearch 8.15.0" {
		t.Error(s.ServerInfo())
	}
	r, err := s.Exec(ctx, "SELECT count(*) n FROM people", 10)
	if err != nil || r.Columns[0].Name != "n" || r.Rows[0][0] != int64(5) {
		t.Errorf("%+v %v", r, err)
	}
	if r, err := s.Rows(ctx, db.RowQuery{ObjRef: people, Limit: 2}); err != nil || len(r.Rows) != 2 || len(f.grep(`"_id":"asc"`)) != 1 {
		t.Errorf("%v", err)
	}
}

func TestBootstrap(t *testing.T) {
	f := newFake(t)
	f.canned["GET /_boot"] = `{"ok":true}`
	openAt(t, f, func(c *config.Connection) { c.Bootstrap = []string{"GET /_boot"} })
	if n := len(f.grep("GET /_boot")); n != 1 {
		t.Errorf("the bootstrap request ran %d times", n)
	}
	f.canned["GET /_boot"] = `400 {"error":"no","status":400}`
	if _, err := (drv{}).Open(ctx, config.Connection{Name: "e", Driver: config.Elastic, Host: f.URL, Bootstrap: []string{"GET /_boot"}}, nil); err == nil || !strings.Contains(err.Error(), "bootstrap (GET /_boot)") {
		t.Errorf("%v", err)
	}
}

// A query inside a raw request can rename a masked column, and nothing follows it there.
func TestMaskedRawSQL(t *testing.T) {
	f := newFake(t)
	s := openAt(t, f, func(c *config.Connection) { c.Mask = []string{"email"} })
	for _, q := range []string{"POST /_sql\n{\"query\":\"SELECT email AS e FROM people\"}", "POST /_query\n{\"query\":\"FROM people | RENAME email AS e\"}"} {
		if _, err := s.Exec(ctx, q, 5); err != errMasked {
			t.Errorf("%s: %v", q, err)
		}
	}
}

// The condition of a write is the version of the row that was edited, whatever was read since.
func TestVersionBelongsToTheRow(t *testing.T) {
	f := newFake(t)
	s := openAt(t, f, nil)
	read := func(edit bool) *db.Result {
		r, err := s.Rows(ctx, db.RowQuery{ObjRef: people, Limit: 5, AsStored: edit})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	del := func(id any) string {
		st, err := s.Plan([]db.Change{{Kind: db.Delete, ObjRef: people, Key: []db.KeyVal{{Col: "_id", Val: id}}}})
		if err != nil {
			t.Fatal(err)
		}
		return st[0].Text
	}
	old := read(true).Rows[0][0]
	f.newer = 5
	read(true) // another tab
	if id := read(false).Rows[0][0]; id != "1" {
		t.Errorf("an export wants plain values: %#v", id)
	}
	if got := del(old); got != "DELETE /people/_doc/1?if_seq_no=10&if_primary_term=1" {
		t.Error(got)
	}
	if got := del("2"); got != "DELETE /people/_doc/2?if_seq_no=25&if_primary_term=1" {
		t.Errorf("a key without a version is looked up: %s", got)
	}
	if _, err := s.Plan([]db.Change{{Kind: db.Delete, ObjRef: people, Key: []db.KeyVal{{Col: "_id", Val: "99"}}}}); !errors.Is(err, db.ErrRowGone) {
		t.Errorf("%v", err)
	}
	if err := s.Apply(ctx, []db.Statement{{Text: del("3")}}); !errors.Is(err, db.ErrRowGone) {
		t.Errorf("a delete that found nothing: %v", err)
	}
}

func TestMaskedAnswerShapes(t *testing.T) {
	f := newFake(t)
	s := openAt(t, f, func(c *config.Connection) { c.Mask = []string{"email"} })
	for body, ok := range map[string]bool{
		`{"aggregations":{"e":{"buckets":[{"key":"a@x"}]}}}`: false, `{"suggest":{"s":[{"text":"a@x"}]}}`: false, `{"profile":{"shards":[]}}`: false, `{"anything":"a@x"}`: false,
		`{"hits":"a@x"}`: false, `{"took":1,"_shards":{"total":1}}`: true, `{"hits":{"hits":[{"_id":"1","_source":{"n":1},"fields":{"f":["a@x"]},"highlight":{"f":["a@x"]}}]},"suggest":{"s":"a@x"}}`: true,
	} {
		f.canned["POST /people/_search"] = body
		r, err := s.Exec(ctx, "POST /people/_search\n{}", 5)
		if ok && (err != nil || strings.Contains(fmt.Sprint(r.Rows, r.Docs), "a@x")) || !ok && err != errMasked {
			t.Errorf("%s: %+v %v", body, r, err)
		}
	}
	f.canned["GET /people/_mapping/field/x"] = `{"people":{"mappings":{}}}`
	f.canned["DELETE /_all/_alias/all"] = `{"acknowledged":true}`
	if _, err := s.Exec(ctx, "GET /people/_mapping/field/x", 5); err != nil {
		t.Error(err)
	}
	st, err := s.PlanAdmin(db.OpDropObject, db.ObjRef{Name: "all", Kind: db.KindView}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Errorf("drop an alias: %v", err)
	}
}

func TestOneTableAndTiebreaker(t *testing.T) {
	f := newFake(t)
	f.open = true
	f.canned["GET /all/_mapping"] = mapping
	f.canned["GET /peop%2A/_mapping"] = mapping
	s := openAt(t, f, nil)
	r := s.(db.TableResolver)
	if !r.OneTable(ctx, "people") || r.OneTable(ctx, "all") || r.OneTable(ctx, "peop*") || r.OneTable(ctx, "people,all") {
		t.Error("only an index's own name is one table")
	}
	if _, err := s.Rows(ctx, db.RowQuery{ObjRef: people, Limit: 2}); err != nil || len(f.grep(`"sort":[{"_index":"asc"},{"_id":"asc"}]`)) == 0 {
		t.Errorf("%v %v", err, f.sent())
	}
}

func TestBasicLoginIsASecret(t *testing.T) {
	s := openAt(t, newFake(t), func(c *config.Connection) { c.User, c.Password = "elastic", "pw123456" })
	if got := s.(*session).api.Text("bad header Basic ZWxhc3RpYzpwdzEyMzQ1Ng=="); got != "bad header Basic ***" {
		t.Error(got)
	}
}

// With masks a request is judged by its path, so a path that can be read in two ways is not sent.
func TestMaskedPaths(t *testing.T) {
	f := newFake(t)
	s := openAt(t, f, func(c *config.Connection) { c.Mask = []string{"email"} })
	for _, p := range []string{"/people/_mapping/../_search", "/people/./_search", "/people//_search", "/people/_mapping/%2e%2e/_search", "/people/%5fsearch", "/people%2F_search/_mapping"} {
		before := len(f.grep("GET /"))
		if _, err := s.Exec(ctx, "GET "+p, 5); err != errMasked {
			t.Errorf("%s: %v", p, err)
		}
		if len(f.grep("GET /")) != before {
			t.Errorf("%s was sent", p)
		}
	}
	f.canned["GET /people/_doc/a/b c"] = `{"_id":"a/b c","_source":{"n":1}}`
	f.canned["GET /café/_search"] = `{"hits":{"hits":[{"_id":"1","_source":{"n":1}}]}}`
	f.canned["DELETE /_all/_alias/été"] = `{"acknowledged":true}`
	for _, q := range []string{"GET /people/_doc/a%2Fb%20c", "GET /caf%C3%A9/_search"} {
		if r, err := s.Exec(ctx, q, 5); err != nil || len(r.Rows) != 1 {
			t.Errorf("%s: %+v %v", q, r, err)
		}
	}
	st, err := s.PlanAdmin(db.OpDropObject, db.ObjRef{Name: "été", Kind: db.KindView}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Errorf("drop an alias with an escaped name: %v", err)
	}
}
