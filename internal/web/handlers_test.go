package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/store"
	"strings"
	"testing"
)

func TestVarsEmptyObjectStillPrompts(t *testing.T) {
	e := newEnv(t, "")
	id := e.open()
	code, out := e.call("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "select :id", "vars": map[string]string{}, "paramFormat": "colon"}, "tok")
	if code != 422 || out["params"] == nil {
		t.Fatalf("got %d %v", code, out)
	}
}

func TestReadOnlyConnectionRefusesWrites(t *testing.T) {
	e := newEnv(t, "")
	e.s.o.Conns[0].ReadOnly = true
	id := e.open()
	rows := e.ok("POST", "/api/sessions/"+id+"/rows", map[string]any{"ref": map[string]any{"name": "t", "kind": "table"}})
	if rows["editable"] == true {
		t.Fatal("rows of a read-only connection must not be editable")
	}
	if code, _ := e.call("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "delete from t"}, "tok"); code != 403 {
		t.Fatalf("exec write: %d", code)
	}
	if code, _ := e.call("POST", "/api/sessions/"+id+"/tools/bulk-update", map[string]any{"ref": map[string]any{"name": "t"}, "set": []any{map[string]any{"Col": "a", "Val": "1"}}}, "tok"); code == 200 {
		t.Fatalf("bulk update accepted")
	}
	if code, _ := e.call("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "select 1"}, "tok"); code != 200 {
		t.Fatalf("read refused: %d", code)
	}
}

func TestLogOriginalValues(t *testing.T) {
	e := newEnvCfg(t, "", func(c *config.Config) { c.General.LogOriginalValues = true })
	id := e.open()
	rows := e.ok("POST", "/api/sessions/"+id+"/rows", map[string]any{"ref": map[string]string{"Name": "t", "Kind": "table"}})
	p := e.ok("POST", "/api/sessions/"+id+"/plan", map[string]any{"resultId": rows["resultId"], "deletes": []int{0}})
	e.ok("POST", "/api/sessions/"+id+"/apply", map[string]any{"planId": p["planId"], "confirmed": true})
	h, _ := e.hist.List("c1", "", 0)
	if len(h) != 1 || !strings.Contains(h[0].Original, `"op":"delete"`) || !strings.Contains(h[0].Original, `"name":"ann"`) {
		t.Fatalf("history must carry the pre-image: %+v", h)
	}
}

// W-P2-01/02: the row limit is in /api/meta, and /rows says when the clamp cut the client's request short.
func TestRowLimitExposed(t *testing.T) {
	e := newEnvCfg(t, "", func(c *config.Config) { c.General.RowLimit = 3 })
	if m := e.ok("GET", "/api/meta", nil); m["rowLimit"] != float64(3) {
		t.Errorf("meta rowLimit %v", m["rowLimit"])
	}
	id := e.open()
	ref := map[string]any{"name": "t", "kind": "table"}
	for _, c := range []struct {
		limit int
		want  bool
	}{{0, true}, {1000, true}, {3, false}} {
		if out := e.ok("POST", "/api/sessions/"+id+"/rows", map[string]any{"ref": ref, "limit": c.limit}); out["truncated"] != c.want {
			t.Errorf("limit %d: truncated %v", c.limit, out["truncated"])
		}
	}
}

func TestPlanUndo(t *testing.T) {
	e := newEnvCfg(t, "", func(c *config.Config) { c.General.LogOriginalValues = true })
	id := e.open()
	rows := e.ok("POST", "/api/sessions/"+id+"/rows", map[string]any{"ref": map[string]string{"Name": "t", "Kind": "table"}})
	p := e.ok("POST", "/api/sessions/"+id+"/plan", map[string]any{"resultId": rows["resultId"], "deletes": []int{0, 1}})
	e.ok("POST", "/api/sessions/"+id+"/apply", map[string]any{"planId": p["planId"], "confirmed": true})
	h, _ := e.hist.List("c1", "", 0) // newest first: the second statement, which finds the rows through its commit id
	if len(h) != 2 || h[0].Original != "" || h[0].Commit == "" || h[0].Commit != h[1].Commit {
		t.Fatalf("%+v", h)
	}
	// the fake server never deletes, so both rows are still there: the undo has nothing to do and says so
	code, out := e.call("POST", "/api/sessions/"+id+"/plan/undo", map[string]any{"historyId": h[0].ID}, "tok")
	if msg := fmt.Sprint(out); code != 400 || !strings.Contains(msg, "nothing to undo") || !strings.Contains(msg, "t row id=1 exists again") {
		t.Errorf("%d %s", code, msg)
	}
	for _, c := range []string{"", "nope"} {
		if code, _ := e.call("POST", "/api/sessions/"+id+"/plan/undo", map[string]any{"historyId": c}, "tok"); code != 400 {
			t.Errorf("history id %q: %d", c, code)
		}
	}
	rec := strings.Replace(h[1].Original, `"op":"delete"`, `"op":"update","set":["name"],"after":{"id":{"i":"1"},"name":"zed"}`, 1)
	rec = strings.Replace(strings.Split(rec, `},{"op":"delete"`)[0]+"}]}", `"before":{"id":{"i":"1"},"name":"ann"}`, `"before":{"id":{"i":"1"},"name":"old"}`, 1)
	e.hist.Append("c1", store.HistoryEntry{SQL: "UPDATE t", Source: "gui", Original: rec, Database: h[0].Database})
	h, _ = e.hist.List("c1", "UPDATE t", 1)
	out = e.ok("POST", "/api/sessions/"+id+"/plan/undo", map[string]any{"historyId": h[0].ID})
	if msg := fmt.Sprint(out); out["planId"] == "" || !strings.Contains(msg, "has changed since the commit (name)") {
		t.Errorf("%s", msg)
	}
}

// The list is what the page shows; the logged rows can be large and stay out of it.
func TestHistoryListLeavesRowsOut(t *testing.T) {
	e := newEnv(t, "")
	e.hist.Append("c1", store.HistoryEntry{SQL: "DELETE", Source: "gui", Original: "{secret}"})
	res := e.raw("GET", "/api/history?conn=c1", nil, map[string]string{"Authorization": "Bearer tok"})
	defer res.Body.Close()
	if body, _ := io.ReadAll(res.Body); strings.Contains(string(body), "secret") || !strings.Contains(string(body), "DELETE") {
		t.Errorf("%s", body)
	}
}

// T-SQL needs no ; between statements: a DELETE behind a SELECT is refused on a read-only connection and asked about
// in safe mode, a column named like a write is not (#60).
func TestTSQLWriteBehindSelectIsGated(t *testing.T) {
	const write, read = "select 1\ndelete from t", "with c as (select [delete] from t) select * from c"
	for _, c := range []struct {
		readOnly bool
		safe     string
		code     int
	}{{true, "", 403}, {false, "alert2", 409}} {
		e := newEnv(t, c.safe)
		e.s.o.Conns[0].ReadOnly = c.readOnly
		e.fake.capsFn = func() db.Capabilities { return db.Capabilities{Dialect: "mssql", Editor: "sql", Transactions: true} }
		id := e.open()
		if code, _ := e.call("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": write}, "tok"); code != c.code {
			t.Errorf("write with %+v: %d", c, code)
		}
		if code, _ := e.call("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": read}, "tok"); code != 200 {
			t.Errorf("read with %+v: %d", c, code)
		}
	}
}

// A commit that broke off half way names the changes it saved, so that the browser does not send them again.
func TestApplySaysWhatWasSaved(t *testing.T) {
	e := newEnv(t, "")
	id := e.open()
	ss := e.s.sessions[id]
	rows := e.ok("POST", "/api/sessions/"+id+"/rows", map[string]any{"ref": map[string]string{"Name": "t", "Kind": "table"}})
	p := e.ok("POST", "/api/sessions/"+id+"/plan", map[string]any{"resultId": rows["resultId"], "deletes": []int{1}, "inserts": []any{map[string]any{"name": "new"}, map[string]any{"name": "bad"}}})
	ss.o.Sess = &unconfirmed{ss.o.Sess, db.StoppedAt(2, errors.New("duplicate key"))}
	code, out := e.call("POST", "/api/sessions/"+id+"/apply", map[string]any{"planId": p["planId"], "confirmed": true}, "tok")
	if code != 400 || fmt.Sprint(out["saved"]) != "[0 1]" || out["changes"] != 3.0 || out["partial"] != true { // partial also where the engine says it has transactions (Redis)
		t.Errorf("%d %v", code, out)
	}
	h, _ := e.hist.List("c1", "", 0)
	if len(h) != 2 || !h[0].Partial || h[0].Unknown || h[1].SQL != "kind2 t" || h[0].SQL != "kind0 t" { // the delete and the first insert, as the fake shows them
		t.Errorf("the history of what was saved: %+v", h)
	}
}

// Without transactions a failed plan may be applied in part and is used up, unless the driver says that nothing was changed: that one can be sent again.
func TestApplyRefusedWithoutTransactions(t *testing.T) {
	e := newEnv(t, "")
	e.fake.capsFn = func() db.Capabilities { return db.Capabilities{Dialect: "clickhouse", Editor: "sql"} }
	id := e.open()
	ss := e.s.sessions[id]
	rows := e.ok("POST", "/api/sessions/"+id+"/rows", map[string]any{"ref": map[string]string{"Name": "t", "Kind": "table"}})
	p := e.ok("POST", "/api/sessions/"+id+"/plan", map[string]any{"resultId": rows["resultId"], "deletes": []int{1}})["planId"]
	real, refused := ss.o.Sess, errors.New("nothing was changed, the values do not fit")
	for _, c := range []struct {
		err     error
		partial bool
	}{{db.NothingSaved(refused), false}, {refused, true}} {
		ss.o.Sess = &unconfirmed{real, c.err}
		if code, out := e.call("POST", "/api/sessions/"+id+"/apply", map[string]any{"planId": p, "confirmed": true}, "tok"); code != 400 || out["partial"] != c.partial {
			t.Errorf("%v: %d %v", c.err, code, out)
		}
	}
}

// unconfirmed is a session whose commit breaks before the server answers.
type unconfirmed struct {
	db.Session
	err error
}

func (u *unconfirmed) Apply(context.Context, []db.Statement) error { return u.err }

// A commit the server did not confirm is neither done nor failed: the answer says so, the plan is used up, the history
// marks it and Undo refuses it. A refused commit stays "nothing was saved", with the plan still there.
func TestApplyUnknownOutcome(t *testing.T) {
	e := newEnvCfg(t, "", func(c *config.Config) { c.General.LogOriginalValues = true })
	id := e.open()
	ss := e.s.sessions[id]
	real := ss.o.Sess
	plan := func() any {
		ss.o.Sess = real
		rows := e.ok("POST", "/api/sessions/"+id+"/rows", map[string]any{"ref": map[string]string{"Name": "t", "Kind": "table"}})
		return e.ok("POST", "/api/sessions/"+id+"/plan", map[string]any{"resultId": rows["resultId"], "deletes": []int{0, 1}})["planId"]
	}
	send := func(p any, err error) (int, map[string]any) {
		ss.o.Sess = &unconfirmed{real, err}
		return e.call("POST", "/api/sessions/"+id+"/apply", map[string]any{"planId": p, "confirmed": true}, "tok")
	}
	p, refused := plan(), errors.New("commit: violates foreign key constraint")
	for range 2 { // the plan is still there the second time
		if code, out := send(p, refused); code != 400 || out["unknown"] != false || out["partial"] != false {
			t.Fatalf("refused: %d %v", code, out)
		}
	}
	if h, _ := e.hist.List("c1", "", 0); len(h) != 0 {
		t.Fatalf("a refused commit is not history: %+v", h)
	}
	p = plan()
	if code, out := send(p, db.Unconfirmed(io.ErrUnexpectedEOF)); code != 400 || out["unknown"] != true {
		t.Fatalf("unknown: %d %v", code, out)
	}
	if code, out := send(p, nil); code == 200 {
		t.Errorf("the same plan was sent twice: %v", out)
	}
	h, _ := e.hist.List("c1", "", 0)
	if len(h) != 2 || !h[0].Unknown || !h[1].Unknown || !strings.Contains(h[1].Original, `"op":"delete"`) {
		t.Fatalf("%+v", h)
	}
	code, out := e.call("POST", "/api/sessions/"+id+"/plan/undo", map[string]any{"historyId": h[0].ID}, "tok")
	if code != 400 || !strings.Contains(fmt.Sprint(out), "did not confirm this commit") {
		t.Errorf("undo: %d %v", code, out)
	}
}

// #970: both grids know from the answer which columns take no value.
func TestGeneratedColumnIsMarked(t *testing.T) {
	r := toJSON(&db.Result{Columns: []db.ResultColumn{{Name: "id"}, {Name: "sum"}}}, "duckdb", []db.Column{{Name: "id", PK: true}, {Name: "sum", Extra: "GENERATED ALWAYS AS (id + 1) VIRTUAL"}})
	if r.Columns[0].Computed || !r.Columns[1].Computed || !r.Columns[1].Auto {
		t.Errorf("%+v", r.Columns)
	}
}
