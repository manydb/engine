package web

import (
	"strings"
	"testing"
	"time"

	"manydb/internal/db"
)

func TestExecPage(t *testing.T) {
	e, rf := richEnv(t, nil)
	id := e.open()
	r := e.ok("POST", "/api/sessions/"+id+"/exec/page", map[string]any{"text": "select 1", "limit": 1, "offset": 5})
	if r["supported"] != true || r["more"] != true || !strings.Contains(rf.execs[len(rf.execs)-1], "OFFSET 5") {
		t.Fatalf("page = %v execs=%v", r, rf.execs)
	}
	if r := e.ok("POST", "/api/sessions/"+id+"/exec/page", map[string]any{"text": "delete from t", "limit": 1}); r["supported"] != false {
		t.Fatalf("a write must fall back: %v", r)
	}
}

// CQL and PartiQL have no derived tables: the page is not sent as a subquery (Cassandra answered
// "no viable alternative at input '('"); the engine's capability turns it off with a reason.
func TestExecPageNotAvailableWithoutSubqueries(t *testing.T) {
	e, rf := richEnv(t, nil)
	e.fake.capsFn = func() db.Capabilities {
		return db.Capabilities{Dialect: "cql", Editor: "sql", NoSubquery: true}
	}
	id := e.open()
	n := len(rf.execs)
	r := e.ok("POST", "/api/sessions/"+id+"/exec/page", map[string]any{"text": "select * from t", "limit": 1, "offset": 5})
	if r["supported"] != false || r["reason"] != "load more is not available for this engine" {
		t.Fatalf("page = %v", r)
	}
	if len(rf.execs) != n {
		t.Fatalf("a subquery was sent: %v", rf.execs[n:])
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
	code, r := e.call("POST", "/api/sessions/"+id+"/exec/page", map[string]any{"text": q, "limit": 2, "offset": 2, "tab": "q1"}, "tok")
	if code != 409 || len(cf.execs) != 0 {
		t.Fatalf("%d %v %v", code, r, cf.execs)
	}
	r = e.ok("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": q, "limit": 2, "tab": "q1", "confirmed": true})
	cur := r["results"].([]any)[0].(map[string]any)["cursor"]
	cf.curs[0].gone = "it was idle for a minute"
	if r = e.ok("POST", "/api/sessions/"+id+"/exec/page", map[string]any{"text": q, "limit": 2, "offset": 2, "tab": "q1", "cursor": cur}); ids(r) != "1 2 3 4" {
		t.Fatalf("%v", r)
	}
}
