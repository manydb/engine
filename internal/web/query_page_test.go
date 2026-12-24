package web

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/ui"
)

func TestExecPage(t *testing.T) {
	e, rf := richEnv(t, nil)
	id := e.open()
	r := e.ok("POST", "/api/sessions/"+id+"/exec/page", map[string]any{"text": "select 1", "limit": 1, "offset": 5})
	if r["supported"] != true || r["replace"] != true || rf.execs[len(rf.execs)-1] != "select 1" {
		t.Fatalf("page = %v execs=%v", r, rf.execs)
	}
	if r := e.ok("POST", "/api/sessions/"+id+"/exec/page", map[string]any{"text": "delete from t", "limit": 1}); r["supported"] != false {
		t.Fatalf("a write must fall back: %v", r)
	}
}

// orderedSess answers like a table of n rows, cut at the limit it is given.
type orderedSess struct {
	*fakeSess
	n      int
	limits *[]int
}

func (s orderedSess) Exec(_ context.Context, stmt string, limit int) (*db.Result, error) {
	s.execs, *s.limits = append(s.execs, stmt), append(*s.limits, limit)
	res := &db.Result{Columns: []db.ResultColumn{{Name: "id"}}, HasRows: true}
	for i := range s.n {
		if limit > 0 && i == limit {
			res.Truncated = true
			break
		}
		res.Rows = append(res.Rows, []any{int64(i + 1)})
	}
	return res, nil
}

// Without an open result the statement runs again and its answer replaces the one before: the rows behind the offset of a
// second run would repeat some and leave others out where the server answers in another order each time.
func TestExecPageRunsAgainAndReplaces(t *testing.T) {
	e := newEnvCfg(t, "", func(c *config.Config) { c.General.RowLimit = 2 })
	var limits []int
	e.s.o.Connect = func(context.Context, config.Connection) (*ui.Opened, error) {
		return &ui.Opened{Sess: orderedSess{e.fake, 5, &limits}}, nil
	}
	id := e.open()
	page := func(text string, offset int) map[string]any {
		return e.ok("POST", "/api/sessions/"+id+"/exec/page", map[string]any{"text": text, "limit": 2, "offset": offset})
	}
	for _, c := range []struct {
		text   string
		offset int
		cells  string
		more   bool
	}{{"select id from t order by id", 2, "[[1] [2] [3] [4]]", true}, {"select id from t", 2, "[[1] [2] [3] [4]]", true}, {"select id from t", 4, "[[1] [2] [3] [4] [5]]", false}} {
		r := page(c.text, c.offset)
		if r["supported"] != true || r["replace"] != true || r["more"] != c.more || fmt.Sprint(r["result"].(map[string]any)["cells"]) != c.cells {
			t.Errorf("%s, offset %d: %v", c.text, c.offset, r)
		}
	}
	if fmt.Sprint(limits) != "[4 4 6]" {
		t.Errorf("limits = %v", limits)
	}
	for _, text := range []string{"select 1; select 2", "delete from t"} {
		if r := page(text, 2); r["supported"] != false {
			t.Errorf("%s must fall back: %v", text, r)
		}
	}
}

// A safe mode that asks before every statement keeps asking: the page is left to /exec.
func TestExecPageOrderByAsksInSafeMode(t *testing.T) {
	e := newEnv(t, "alert1")
	id := e.open()
	n := len(e.fake.execs)
	if r := e.ok("POST", "/api/sessions/"+id+"/exec/page", map[string]any{"text": "select 1 order by 1", "limit": 1, "offset": 1}); r["supported"] != false || len(e.fake.execs) != n {
		t.Fatalf("page = %v execs=%v", r, e.fake.execs[n:])
	}
	if r := e.ok("POST", "/api/sessions/"+id+"/exec/page", map[string]any{"text": "select 1", "limit": 1, "offset": 1}); r["supported"] != true { // one plain SELECT may be read on
		t.Fatalf("page = %v", r)
	}
}

// CQL and PartiQL have no derived tables, but the statement itself can run again.
func TestExecPageWithoutSubqueries(t *testing.T) {
	e, rf := richEnv(t, nil)
	e.fake.capsFn = func() db.Capabilities { return db.Capabilities{Dialect: "cql", Editor: "sql"} }
	id := e.open()
	r := e.ok("POST", "/api/sessions/"+id+"/exec/page", map[string]any{"text": "select * from t", "limit": 1, "offset": 5})
	if r["supported"] != true || r["replace"] != true || rf.execs[len(rf.execs)-1] != "select * from t" {
		t.Fatalf("page = %v %v", r, rf.execs)
	}
}

// pager drives POST .../exec and .../exec/page like the query tab does.
type pager struct {
	*env
	id, cursor string
}

func (p *pager) run(text, tab string) map[string]any {
	p.t.Helper()
	r := p.ok("POST", "/api/sessions/"+p.id+"/exec", map[string]any{"text": text, "limit": 2, "tab": tab})
	it := r["results"].([]any)[0].(map[string]any)
	p.cursor, _ = it["cursor"].(string)
	return it
}

func (p *pager) page(text string, offset int) map[string]any {
	p.t.Helper()
	r := p.ok("POST", "/api/sessions/"+p.id+"/exec/page", map[string]any{"text": text, "limit": 2, "offset": offset, "tab": "q1", "cursor": p.cursor})
	if it, ok := r["result"].(map[string]any); ok {
		p.cursor, _ = it["cursor"].(string)
	}
	return r
}

func ids(r map[string]any) string {
	var out []string
	for _, row := range r["result"].(map[string]any)["cells"].([]any) {
		out = append(out, row.([]any)[0].(string))
	}
	return strings.Join(out, " ")
}

func (c *fakeCursor) wait(t *testing.T) {
	t.Helper()
	for i := 0; !c.closed.Load(); i++ {
		if i > 200 {
			t.Fatal("the cursor is still open")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestExecPageReadsOnInTheCursor(t *testing.T) {
	e, cf := cursorEnv(t, nil)
	p := &pager{env: e, id: e.open()}
	const q = "select * from big order by id"
	if it := p.run(q, "q1"); p.cursor == "" || it["truncated"] != true {
		t.Fatalf("no cursor: %v", it)
	}
	for i, want := range []string{"3 4", "5 6", "7"} {
		r := p.page(q, 2+2*i)
		if ids(r) != want || r["more"] != (i < 2) || r["replace"] != nil || (p.cursor != "") != (i < 2) {
			t.Fatalf("page %d: %v", i, r)
		}
	}
	if len(cf.execs) != 1 {
		t.Fatalf("the statement must run once: %v", cf.execs)
	}
	if es, _ := e.hist.List("c1", "", 10); len(es) != 1 {
		t.Fatalf("pages are not runs: %v", es)
	}
}

func TestExecPageRunsAgainWhenTheCursorIsGone(t *testing.T) {
	e, cf := cursorEnv(t, nil)
	p := &pager{env: e, id: e.open()}
	const q = "select * from big order by id"
	p.run(q, "q1")
	cf.curs[0].gone = "it was idle for a minute"
	r := p.page(q, 2)
	if r["replace"] != true || ids(r) != "1 2 3 4" || r["more"] != true || !strings.Contains(r["notice"].(string), "ran again (it was idle") {
		t.Fatalf("%v", r)
	}
	if r = p.page(q, 4); r["replace"] != nil || ids(r) != "5 6" || len(cf.execs) != 2 {
		t.Fatalf("the re-run opened no cursor: %v %v", r, cf.execs)
	}
	// the answer with rows 5 and 6 got lost: asking again must not hand out row 7 as row 5
	if r = p.page(q, 4); r["replace"] != true || ids(r) != "1 2 3 4 5 6" {
		t.Fatalf("%v", r)
	}
}

func TestExecCursorsCloseWithTheTab(t *testing.T) {
	e, cf := cursorEnv(t, nil)
	p := &pager{env: e, id: e.open()}
	sp := "/api/sessions/" + p.id
	p.run("select * from big", "")
	if p.cursor != "" || len(cf.curs) != 0 {
		t.Fatal("a caller without a tab cannot close a cursor, so it gets none")
	}
	p.run("select * from big", "q1")
	p.run("select 1", "q1") // a new run
	cf.curs[0].wait(t)
	p.run("select * from big", "q1")
	p.run("select * from big", "q2")
	e.ok("DELETE", sp+"/cursors/q1", nil) // the tab closes
	cf.curs[1].wait(t)
	if cf.curs[2].closed.Load() {
		t.Fatal("another tab's cursor closed")
	}
	e.ok("DELETE", sp, nil)
	cf.curs[2].wait(t)
}

// A statement the safe mode asked about does not ask again to read on; one that never ran does.
func TestExecPageKeepsTheGate(t *testing.T) {
	e, cf := cursorEnv(t, nil)
	e.s.o.Conns[0].SafeMode = "alert1" // asks for reads too
	id := e.open()
	const q = "select * from big order by id"
	r := e.ok("POST", "/api/sessions/"+id+"/exec/page", map[string]any{"text": q, "limit": 2, "offset": 2, "tab": "q1"})
	if r["supported"] != false || !strings.Contains(r["reason"].(string), "needs confirmation") || len(cf.execs) != 0 {
		t.Fatalf("%v %v", r, cf.execs)
	}
	r = e.ok("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": q, "limit": 2, "tab": "q1", "confirmed": true})
	cur := r["results"].([]any)[0].(map[string]any)["cursor"]
	cf.curs[0].gone = "it was idle for a minute"
	if r = e.ok("POST", "/api/sessions/"+id+"/exec/page", map[string]any{"text": q, "limit": 2, "offset": 2, "tab": "q1", "cursor": cur}); ids(r) != "1 2 3 4" {
		t.Fatalf("%v", r)
	}
}

const editable = "select * from t1 where big"

func (p *pager) more(rid string, offset int) map[string]any {
	p.t.Helper()
	r := p.ok("POST", "/api/sessions/"+p.id+"/exec/page", map[string]any{"text": editable, "limit": 2, "offset": offset, "tab": "q1", "cursor": p.cursor, "resultId": rid})
	p.cursor, _ = r["result"].(map[string]any)["cursor"].(string)
	return r
}

// plan edits the given rows, with the keys the browser shows for them.
func (p *pager) plan(rid string, keys map[int]string) (int, map[string]any) {
	var ups []any
	for row, id := range keys {
		ups = append(ups, map[string]any{"row": row, "key": map[string]string{"id": id}, "set": map[string]any{"name": "X"}})
	}
	return p.call("POST", "/api/sessions/"+p.id+"/plan", map[string]any{"resultId": rid, "updates": ups}, "tok")
}

// web#71: a query export holds the rows that are loaded, not only the first page.
func TestExportAfterLoadMore(t *testing.T) {
	e, cf := cursorEnv(t, nil)
	p := &pager{env: e, id: e.open()}
	export := func(body map[string]any) string {
		t.Helper()
		body["mode"], body["format"] = "query", "csv"
		b, _ := io.ReadAll(e.post("/api/sessions/"+p.id+"/export", body).Body)
		return strings.ReplaceAll(strings.TrimSpace(string(b)), "\r", "")
	}
	rid, _ := p.run(editable, "q1")["resultId"].(string)
	p.more(rid, 2)
	n := len(cf.execs)
	got := export(map[string]any{"text": editable, "resultId": rid, "loaded": 4})
	if lines := strings.Split(got, "\n"); len(lines) != 5 || !strings.HasPrefix(lines[4], "4,") {
		t.Errorf("the copy of an editable result: %q", got)
	}
	if len(cf.execs) != n {
		t.Errorf("it ran the statement again: %v", cf.execs[n:])
	}
	for _, body := range []map[string]any{
		{"text": "delete from t1", "resultId": rid, "loaded": 4}, // not that result's statement
		{"text": "delete from t1", "loaded": 4},
	} {
		if got := export(body); !strings.Contains(got, "read-only statement") {
			t.Errorf("%v: %s", body, got)
		}
	}

	e2 := newEnvCfg(t, "", func(c *config.Config) { c.General.RowLimit = 2 })
	var limits []int
	e2.s.o.Connect = func(context.Context, config.Connection) (*ui.Opened, error) {
		return &ui.Opened{Sess: orderedSess{e2.fake, 9, &limits}}, nil
	}
	e, p = e2, &pager{env: e2, id: e2.open()}
	export(map[string]any{"text": "select id from t", "limit": 2, "loaded": 6})
	export(map[string]any{"text": "select id from t", "limit": 50})
	if fmt.Sprint(limits) != "[6 2]" {
		t.Errorf("limits = %v, want the loaded rows, then the row limit", limits)
	}
}

func TestGrownResultStaysEditable(t *testing.T) {
	e, cf := cursorEnv(t, nil)
	p := &pager{env: e, id: e.open()}
	it := p.run(editable, "q1")
	rid, _ := it["resultId"].(string)
	if rid == "" || it["editable"] != true {
		t.Fatalf("not editable: %v", it)
	}
	if code, _ := p.plan(rid, map[int]string{2: "3"}); code == 200 {
		t.Fatal("row 3 is not loaded yet")
	}
	if r := p.more(rid, 2); ids(r) != "3 4" {
		t.Fatalf("%v", r)
	}
	first := p.cursor
	// the answer with rows 3 and 4 got lost: the server has them already
	if r := p.more(rid, 2); ids(r) != "3 4" || r["more"] != true || p.cursor != first || first == "" {
		t.Fatalf("%v", r)
	}
	// without a cursor the statement runs again; the rows on screen keep their numbers
	cf.curs[0].gone = "it was not used for a minute"
	if r := p.more(rid, 4); ids(r) != "5 6" || r["replace"] != nil || !strings.Contains(r["notice"].(string), "ran again") {
		t.Fatalf("%v", r)
	}
	if r := p.more(rid, 6); ids(r) != "7" || r["more"] != false || len(cf.execs) != 2 {
		t.Fatalf("%v %v", r, cf.execs)
	}
	if code, r := p.plan(rid, map[int]string{0: "1", 3: "4", 6: "7"}); code != 200 {
		t.Fatalf("%d %v", code, r)
	}
	if code, _ := p.plan(rid, map[int]string{3: "3"}); code == 200 {
		t.Fatal("a key of another row was accepted")
	}
}

// Between the first page and the re-run row 1 was deleted and row 0 came in.
func TestGrownResultMergesByKey(t *testing.T) {
	e, cf := cursorEnv(t, nil)
	p := &pager{env: e, id: e.open()}
	rid := p.run(editable, "q1")["resultId"].(string)
	cf.curs[0].gone = "it was not used for a minute"
	cf.rows = append([][]any{{int64(0), "new"}}, bigRows(7)[1:]...)
	if r := p.more(rid, 2); ids(r) != "0 3 4" {
		t.Fatalf("%v", r)
	}
	if r := p.more(rid, 5); ids(r) != "5 6" || len(cf.execs) != 2 { // reads on in the new cursor
		t.Fatalf("%v %v", r, cf.execs)
	}
	if code, r := p.plan(rid, map[int]string{0: "1", 2: "0", 5: "5"}); code != 200 {
		t.Fatalf("%d %v", code, r)
	}
}

// An engine without cursors runs the statement again; what is new in it grows the copy as well.
func TestGrownResultWithoutCursors(t *testing.T) {
	e, cf := cursorEnv(t, nil)
	p := &pager{env: e, id: e.open()}
	rid := p.run(editable, "q1")["resultId"].(string)
	p.cursor = ""
	all := bigRows(7)
	cf.rows = [][]any{all[4], all[1], all[3], all[0], all[2], all[5], all[6]} // another order
	if r := p.more(rid, 2); ids(r) != "5 4" || cf.execs[1] != editable {
		t.Fatalf("%v %v", r, cf.execs)
	}
	if code, r := p.plan(rid, map[int]string{2: "5"}); code != 200 {
		t.Fatalf("%d %v", code, r)
	}
}

func TestExecPageRefusesAnotherResult(t *testing.T) {
	e, _ := cursorEnv(t, nil)
	p := &pager{env: e, id: e.open()}
	rid := p.run(editable, "q1")["resultId"].(string)
	for _, b := range []map[string]any{{"text": "select 1", "offset": 2}, {"text": editable, "offset": 5}, {"text": editable, "offset": -1}} {
		b["resultId"], b["limit"] = rid, 2
		if code, r := e.call("POST", "/api/sessions/"+p.id+"/exec/page", b, "tok"); code != 400 {
			t.Errorf("%v: %d %v", b, code, r)
		}
	}
}

// A result that is streamed (a high row limit) can be read on in like any other.
func TestStreamedResultCarriesItsCursor(t *testing.T) {
	e, cf := cursorEnv(t, nil)
	p := &pager{env: e, id: e.open()}
	body := strings.NewReader(`{"text":"` + editable + `","limit":2,"tab":"q1"}`)
	req, _ := http.NewRequest("POST", e.srv.URL+"/api/sessions/"+p.id+"/exec/stream", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	field := func(name string) string {
		m := regexp.MustCompile(`"` + name + `":"(\w+)"`).FindSubmatch(b)
		if m == nil {
			t.Fatalf("no %s in %s", name, b)
		}
		return string(m[1])
	}
	p.cursor = field("cursor")
	if r := p.more(field("resultId"), 2); ids(r) != "3 4" || len(cf.execs) != 1 {
		t.Fatalf("%v %v", r, cf.execs)
	}
}

// DynamoDB and Elasticsearch send a document with each row: the rows Load more adds bring theirs.
func TestAddPageKeepsDocuments(t *testing.T) {
	cols := []db.ResultColumn{{Name: "id"}}
	c := &cached{cols: []db.Column{{Name: "id", PK: true}}, res: &db.Result{HasRows: true, Columns: cols, Rows: [][]any{{"2"}}, Docs: []string{"b"}}}
	ss := &session{o: &ui.Opened{Sess: &fakeSess{}}, results: map[string]*cached{"r": c}}
	out, err := ss.addPage(pageReq{ResultID: "r"}, c, &db.Result{HasRows: true, Columns: cols, Rows: [][]any{{"1"}, {"2"}, {"3"}}, Docs: []string{"a", "b", "c"}}, true)
	if err != nil || strings.Join(out.Docs, "") != "ac" || len(out.Cells) != 2 {
		t.Fatalf("%v %q %v", err, out.Docs, out.Cells)
	}
}

// Read again on another schema, a bare name would be another table: its rows would land below those of the first one.
func TestExecPageAfterASchemaSwitch(t *testing.T) {
	e, rf := richEnv(t, nil)
	e.s.o.Connect = func(context.Context, config.Connection) (*ui.Opened, error) {
		return &ui.Opened{Sess: &schemaFake{richFake: rf, cur: "public"}}, nil
	}
	id := e.open()
	sp := "/api/sessions/" + id
	it := e.ok("POST", sp+"/exec", map[string]any{"text": "select * from t1", "tab": "q1"})["results"].([]any)[0].(map[string]any)
	if it["editable"] != true || it["table"].(map[string]any)["named"] != `select * from "public"."t1"` {
		t.Fatalf("the result: %v", it)
	}
	page := func(resultID any) (map[string]any, string) {
		n := len(rf.execs)
		r := e.ok("POST", sp+"/exec/page", map[string]any{"text": "select * from t1", "limit": 5, "offset": len(it["cells"].([]any)), "tab": "q1", "resultId": resultID, "schema": "public"})
		return r, strings.Join(rf.execs[n:], ";")
	}
	e.ok("POST", sp+"/schema", map[string]any{"name": "other"})
	if r, sent := page(it["resultId"]); r["supported"] != true || sent != `select * from "public"."t1"` {
		t.Fatalf("an editable result: %v, sent %q", r, sent)
	}
	if r, sent := page(nil); r["supported"] != false || sent != "" || !strings.Contains(r["reason"].(string), "read on the schema public") {
		t.Fatalf("another result: %v, sent %q", r, sent)
	}
	e.ok("POST", sp+"/schema", map[string]any{"name": "public"})
	if r, sent := page(nil); r["supported"] != true || sent != "select * from t1" {
		t.Fatalf("back on the schema: %v, sent %q", r, sent)
	}
}
