package web

import (
	"context"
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
	if n, ok := strings.CutPrefix(stmt, "USE "); ok {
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
