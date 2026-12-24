package web

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/ui"
)

// moving is a fake session whose current database can change.
type moving struct {
	*fakeSess
	mu   sync.Mutex
	name string
}

func (m *moving) CurrentDatabase() string { m.mu.Lock(); defer m.mu.Unlock(); return m.name }
func (m *moving) UseDatabase(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.name = name
	return nil
}
func (m *moving) Exec(ctx context.Context, stmt string, limit int) (*db.Result, error) {
	if n, ok := strings.CutPrefix(stmt, "USE "); ok && !strings.Contains(n, "boom") {
		return &db.Result{Message: "Database changed"}, m.UseDatabase(ctx, n)
	}
	return m.fakeSess.Exec(ctx, stmt, limit)
}

func newMoving(t *testing.T) (*env, string) {
	e := newEnv(t, "silent")
	e.s.o.Connect = func(context.Context, config.Connection) (*ui.Opened, error) {
		return &ui.Opened{Sess: &moving{fakeSess: e.fake, name: "app"}}, nil
	}
	return e, e.ok("POST", "/api/sessions", map[string]any{"Name": "c1"})["id"].(string)
}

func (e *env) on(path, body, database, schema string) int {
	h := map[string]string{}
	if database != "" {
		h[onDatabaseHeader] = database
	}
	if schema != "" {
		h[onSchemaHeader] = schema
	}
	return e.raw("POST", path, strings.NewReader(body), h).StatusCode
}

func TestOldPageCannotWriteAfterSwitch(t *testing.T) {
	e, id := newMoving(t)
	sp := "/api/sessions/" + id
	if got := e.on(sp+"/exec", `{"Text":"delete from t"}`, "app", "public"); got != 200 {
		t.Fatalf("same database: %d", got)
	}
	e.ok("POST", sp+"/database", map[string]any{"Name": "my db"})
	n := len(e.fake.execs)
	for _, p := range []string{"/exec", "/exec/stream", "/rows", "/plan/admin", "/apply", "/import"} {
		if got := e.on(sp+p, `{"Text":"delete from t"}`, "app", ""); got != http.StatusConflict {
			t.Errorf("%s from the old page: %d, want 409", p, got)
		}
	}
	if len(e.fake.execs) != n || len(e.fake.applied) != 0 {
		t.Fatalf("the refused requests ran: %v %v", e.fake.execs, e.fake.applied)
	}
	if got := e.on(sp+"/exec", `{"Text":"delete from t"}`, "my%20db", ""); got != 200 {
		t.Errorf("the right name, percent-encoded: %d", got)
	}
	if got := e.on(sp+"/exec", `{"Text":"delete from t"}`, "my%20db", "other"); got != http.StatusConflict {
		t.Errorf("another schema: %d, want 409", got)
	}
	if got := e.on(sp+"/exec", `{"Text":"delete from t"}`, "", ""); got != 200 {
		t.Errorf("a client without the header: %d", got)
	}
}

func TestUseInTheEditorTellsThePage(t *testing.T) {
	e, id := newMoving(t)
	sp := "/api/sessions/" + id
	r := e.ok("POST", sp+"/exec", map[string]any{"Text": "select * from t1"})
	rid := r["results"].([]any)[0].(map[string]any)["resultId"]
	if r["database"] != "app" || rid == nil {
		t.Fatalf("%v", r)
	}
	if r = e.ok("POST", sp+"/exec", map[string]any{"Text": "USE other"}); r["database"] != "other" {
		t.Fatalf("the page is not told: %v", r)
	}
	if code, _ := e.call("POST", sp+"/plan", map[string]any{"ResultID": rid, "Deletes": []int{0}}, "tok"); code == 200 {
		t.Error("rows of the database before can still be planned on the new one")
	}
}

func TestSwitchWaitsForAnImport(t *testing.T) {
	defer func(d time.Duration) { switchWait = d }(switchWait)
	switchWait = 50 * time.Millisecond
	e, id := newMoving(t)
	ss := e.s.sessions[id]
	stop := make(chan struct{})
	jid := ss.startJob(&job{kind: "import"}, func(context.Context) error { <-stop; return nil })
	code, body := e.call("POST", "/api/sessions/"+id+"/database", map[string]any{"Name": "other"}, "tok")
	if code != http.StatusConflict || ss.o.Sess.CurrentDatabase() != "app" {
		t.Fatalf("switched under an import: %d %v", code, body)
	}
	close(stop)
	waitJob(t, e, id, jid)
	e.ok("POST", "/api/sessions/"+id+"/database", map[string]any{"Name": "other"})
}

// The rest of a script or of an import would go to the tables of the new schema.
func TestSchemaWaitsForOtherWork(t *testing.T) {
	defer func(d time.Duration) { switchWait = d }(switchWait)
	switchWait = 50 * time.Millisecond
	e, rf := richEnv(t, nil)
	e.s.o.Connect = func(context.Context, config.Connection) (*ui.Opened, error) {
		return &ui.Opened{Sess: &schemaFake{richFake: rf, cur: "public"}}, nil
	}
	id := e.open()
	ss := e.s.sessions[id]
	was := ss.o.Sess.CurrentSchema()
	stop := make(chan struct{})
	jid := ss.startJob(&job{kind: "import"}, func(context.Context) error { <-stop; return nil })
	code, body := e.call("POST", "/api/sessions/"+id+"/schema", map[string]any{"Name": "other"}, "tok")
	if code != http.StatusConflict || ss.o.Sess.CurrentSchema() != was {
		t.Fatalf("switched under an import: %d %v, on %s", code, body, ss.o.Sess.CurrentSchema())
	}
	close(stop)
	waitJob(t, e, id, jid)
	e.ok("POST", "/api/sessions/"+id+"/schema", map[string]any{"Name": "other"})
}

// A typed USE waits like a switch made in the app: a job or a script of another tab would go on in the new database.
func TestTypedUseWaitsForOtherWork(t *testing.T) {
	defer func(d time.Duration) { switchWait = d }(switchWait)
	switchWait = 50 * time.Millisecond
	e, id := newMoving(t)
	ss, sp := e.s.sessions[id], "/api/sessions/"+id
	for _, kind := range []string{"import", "export"} {
		stop := make(chan struct{})
		jid := ss.startJob(&job{kind: kind}, func(context.Context) error { <-stop; return nil })
		n := len(e.fake.execs)
		if got := e.on(sp+"/exec", `{"Text":"USE other; delete from t1"}`, "app", "public"); got != 200 {
			t.Fatalf("exec: %d", got)
		}
		if db := ss.o.Sess.CurrentDatabase(); db != "app" || len(e.fake.execs) != n {
			t.Fatalf("under an %s: on %s, sent %v", kind, db, e.fake.execs[n:])
		}
		close(stop)
		waitJob(t, e, id, jid)
	}
	if got := e.on(sp+"/exec", `{"Text":"USE other"}`, "app", "public"); got != 200 || ss.o.Sess.CurrentDatabase() != "other" {
		t.Fatalf("after the jobs: %d, on %s", got, ss.o.Sess.CurrentDatabase())
	}
	e.ok("POST", sp+"/database", map[string]any{"Name": "app"}) // the request gave its lock back
}

// After a USE that failed the rest of the script would run on the database before, whatever return_on_error says.
func TestFailedUseStopsTheScript(t *testing.T) {
	e, id := newMoving(t)
	sp := "/api/sessions/" + id
	n := len(e.fake.execs)
	r := e.ok("POST", sp+"/exec", map[string]any{"Text": "USE boom boom; delete from t1; delete from t1"})
	res := r["results"].([]any)
	if len(res) != 1 || !strings.Contains(res[0].(map[string]any)["error"].(string), "The 2 statements after it were not run") {
		t.Fatalf("%v", res)
	}
	for _, x := range e.fake.execs[n:] {
		if strings.HasPrefix(x, "delete") {
			t.Fatal("the rest of the script ran on the old database")
		}
	}
}

// Between the USE and the statement after it another tab can get the lock: the rest must not run where that tab went.
func TestSwitchRightAfterTypedUseStopsTheScript(t *testing.T) {
	defer func() { useGap = nil }()
	e, id := newMoving(t)
	sp := "/api/sessions/" + id
	for _, path := range []string{"/exec", "/exec/stream"} {
		n := len(e.fake.execs)
		useGap = func() { useGap = nil; e.ok("POST", sp+"/database", map[string]any{"Name": "third"}) }
		res := e.raw("POST", sp+path, strings.NewReader(`{"Text":"USE other; delete from t1; delete from t1"}`), map[string]string{onDatabaseHeader: e.s.sessions[id].o.Sess.CurrentDatabase()})
		b, _ := io.ReadAll(res.Body)
		if !strings.Contains(string(b), "another tab switched the connection to third") || !strings.Contains(string(b), "The 2 statements after it were not run") {
			t.Errorf("%s: %s", path, b)
		}
		if len(e.fake.execs) != n {
			t.Errorf("%s: ran on the other tab's database: %v", path, e.fake.execs[n:])
		}
	}
	e.ok("POST", sp+"/database", map[string]any{"Name": "app"}) // the lock was given back
}

func TestRunTellsThePageWhatToReadAgain(t *testing.T) {
	e, id := newMoving(t)
	sp := "/api/sessions/" + id
	for text, want := range map[string]bool{"select 1": false, "create table x(id int)": true, "select 1; drop table x": true, "update t1 set a = 1": false} {
		if r := e.ok("POST", sp+"/exec", map[string]any{"Text": text}); r["objects"] != want {
			t.Errorf("%q: objects = %v", text, r["objects"])
		}
	}
}

func TestLoneSetSaysThatItIsOver(t *testing.T) {
	e, id := newMoving(t)
	sp := "/api/sessions/" + id
	msg := func(text string) string {
		res := e.ok("POST", sp+"/exec", map[string]any{"Text": text})["results"].([]any)
		s, _ := res[0].(map[string]any)["message"].(string)
		return s
	}
	if m := msg("SET search_path TO other"); !strings.Contains(m, "This held for this run only") {
		t.Errorf("a lone SET: %q", m)
	}
	if m := msg("SET search_path TO other; select 1"); strings.Contains(m, "held for this run") {
		t.Errorf("a SET with a statement after it: %q", m)
	}
}

func (m *moving) Pin(context.Context) (db.Session, error) {
	return &moving{fakeSess: m.fakeSess, name: m.CurrentDatabase()}, nil
}

// A tab's own connection may be on another database: the question and the history name that one.
func TestPinnedTabNamesItsOwnDatabase(t *testing.T) {
	e, id := newMoving(t)
	sp := "/api/sessions/" + id
	e.ok("POST", sp+"/exec", map[string]any{"Text": "USE other", "Pin": "q1"})
	e.ok("POST", sp+"/exec", map[string]any{"Text": "delete from t1", "Pin": "q1"})
	if l, err := e.s.o.Hist.List("c1", "delete", 10); err != nil || len(l) != 1 || l[0].Database != "other" {
		t.Fatalf("history: %+v %v", l, err)
	}
	e.ok("POST", sp+"/safe-mode", map[string]any{"Level": "alert2"})
	code, r := e.call("POST", sp+"/exec", map[string]any{"Text": "delete from t1", "Pin": "q1"}, "tok")
	if on, _ := r["on"].(map[string]any); code != 409 || on["database"] != "other" {
		t.Fatalf("%d %v", code, r)
	}
	if code, r = e.call("POST", sp+"/exec", map[string]any{"Text": "delete from t1"}, "tok"); code != 409 || r["on"] != nil {
		t.Fatalf("an unpinned tab: %d %v", code, r)
	}
}

type movingMongo struct{ *moving }

func (m movingMongo) Caps() db.Capabilities {
	return db.Capabilities{Dialect: "mongo", Editor: "mongo"}
}

// POST .../exec/page does not hold the database lock, and to MongoDB a "use" is a read: letting go of a lock that is not held
// would end the whole server.
func TestTypedUseFromARouteWithoutTheLock(t *testing.T) {
	e := newEnv(t, "silent")
	e.s.o.Connect = func(context.Context, config.Connection) (*ui.Opened, error) {
		return &ui.Opened{Sess: movingMongo{&moving{fakeSess: e.fake, name: "app"}}}, nil
	}
	id := e.ok("POST", "/api/sessions", map[string]any{"Name": "c1"})["id"].(string)
	if got := e.on("/api/sessions/"+id+"/exec/page", `{"Text":"USE other","Limit":10}`, "app", ""); got != 200 {
		t.Fatalf("exec/page: %d", got)
	}
	if on := e.s.sessions[id].o.Sess.CurrentDatabase(); on != "other" {
		t.Fatalf("on %s", on)
	}
	if unlock, err := e.s.sessions[id].lockDatabase(); err != nil { // left as it was found
		t.Fatal(err)
	} else {
		unlock()
	}
}

// A switch drops the cached rows. Changes made on them may be sent after the page read the rows again, but only on the database they are of.
func TestChangesOutliveASwitchThereAndBack(t *testing.T) {
	e, id := newMoving(t)
	sp := "/api/sessions/" + id
	rows := e.ok("POST", sp+"/rows", map[string]any{"ref": map[string]any{"name": "t", "kind": "table"}})
	evicted := func() any {
		code, body := e.call("POST", sp+"/plan", map[string]any{"resultId": rows["resultId"], "updates": []any{map[string]any{"row": 0, "set": map[string]any{"name": "x"}}}}, "tok")
		if code != http.StatusBadRequest || !strings.Contains(body["error"].(string), "evicted result") {
			t.Fatalf("a plan on dropped rows: %d %v", code, body)
		}
		return body["evicted"]
	}
	e.ok("POST", sp+"/database", map[string]any{"Name": "other"})
	if evicted() != nil {
		t.Error("rows of another database are offered to be read again on this one")
	}
	e.ok("POST", sp+"/database", map[string]any{"Name": "app"})
	if evicted() != true {
		t.Error("back on the database of the rows they can be read again")
	}
}
