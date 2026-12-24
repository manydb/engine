package web

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/mariadb"
	_ "manydb/internal/db/mssql"
	_ "manydb/internal/db/mysql"
	_ "manydb/internal/db/postgres"
	_ "manydb/internal/db/sqlite"
	"manydb/internal/guard"
	"manydb/internal/ui"
)

// realEnv is an env whose connection c1 is a real database, wrapped as the app does it.
func realEnv(t *testing.T, conn config.Connection) (e *env, audit string) {
	e = newEnvCfg(t, "", func(c *config.Config) { c.General.LogOriginalValues = true })
	audit = filepath.Join(t.TempDir(), "audit.jsonl")
	conn.Name = "c1"
	e.s.o.Conns = []config.Connection{conn}
	e.s.o.Connect = func(ctx context.Context, c config.Connection) (*ui.Opened, error) {
		d, err := db.Lookup(string(c.Driver))
		if err != nil {
			return nil, err
		}
		s, err := d.Open(ctx, c, nil)
		if err != nil {
			return nil, err
		}
		s, err = guard.Wrap(s, c, guard.Options{Audit: guard.Open(audit), UI: "web"})
		return &ui.Opened{Sess: s, Password: c.Password}, err
	}
	return e, audit
}

// queryTab runs statements like a query tab of the browser: it sends its id, and the pin the last answer told it.
type queryTab struct {
	e       *env
	id, pin string
	inTx    any
}

func (q *queryTab) run(text string) map[string]any {
	q.e.t.Helper()
	r := q.e.ok("POST", "/api/sessions/"+q.id+"/exec", map[string]any{"text": text, "tab": "q1", "pin": q.pin})
	if q.inTx = r["inTx"]; r["pinned"] == true {
		q.pin = "q1"
	} else {
		q.pin = ""
	}
	res := r["results"].([]any)
	last := res[len(res)-1].(map[string]any)
	if last["error"] != nil {
		q.e.t.Fatalf("%s: %v", text, last["error"])
	}
	return last
}

func (q *queryTab) plan(res map[string]any, row int, v string) (int, map[string]any) {
	return q.e.call("POST", "/api/sessions/"+q.id+"/plan", map[string]any{"resultId": res["resultId"], "updates": []any{map[string]any{"row": row, "set": map[string]any{"v": v}}}}, "tok")
}

// save edits column v of a row of res and sends it.
func (q *queryTab) save(res map[string]any, row int, v string) {
	q.e.t.Helper()
	code, p := q.plan(res, row, v)
	if code != 200 {
		q.e.t.Fatalf("plan: %d %v", code, p)
	}
	q.e.ok("POST", "/api/sessions/"+q.id+"/apply", map[string]any{"planId": p["planId"], "confirmed": true})
}

func (q *queryTab) v(id string) any {
	q.e.t.Helper()
	cells, _ := q.run("SELECT v FROM webtx WHERE id = " + id)["cells"].([]any)
	if len(cells) == 0 {
		return nil
	}
	return cells[0].([]any)[0]
}

// #194: an edit of a query tab's result joins the transaction of the tab; one of a table tab does not.
func TestResultEditsJoinTheTransaction(t *testing.T) {
	conns := map[string]config.Connection{"sqlite": {Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "a.db")}}
	for _, name := range []string{"postgres", "mysql", "mariadb", "mssql"} {
		if u := os.Getenv("MANYDB_TEST_URL_" + strings.ToUpper(name)); os.Getenv("MANYDB_INTEGRATION") != "" && u != "" {
			c, err := config.ParseURL(u)
			if err != nil {
				t.Fatal(err)
			}
			conns[name] = c
		}
	}
	for name, conn := range conns {
		t.Run(name, func(t *testing.T) {
			begin := map[bool]string{false: "BEGIN", true: "BEGIN TRANSACTION"}[name == "mssql"]
			e, audit := realEnv(t, conn)
			q := &queryTab{e: e, id: e.open()}
			q.run("DROP TABLE IF EXISTS webtx")
			q.run("CREATE TABLE webtx (id int NOT NULL PRIMARY KEY, v varchar(20))")
			defer func() { q.run("DROP TABLE webtx") }()
			q.run("INSERT INTO webtx VALUES (1, 'a')")

			before := q.run("SELECT * FROM webtx") // read before BEGIN, saved after it
			q.run(begin)
			q.run("INSERT INTO webtx VALUES (2, 'b')")
			q.save(before, 0, "x")
			if es, _ := e.hist.List("c1", "", 1); len(es) == 0 || !strings.Contains(es[0].Original, "open transaction") {
				t.Errorf("undo must not take rows of an open transaction for committed ones: %+v", es)
			}
			inside := q.run("SELECT * FROM webtx ORDER BY id")
			if inside["editable"] != true {
				t.Fatalf("a result read inside the transaction is editable in the terminal: %v", inside)
			}
			q.save(inside, 1, "y") // a row only the transaction sees
			if q.inTx != true || q.v("1") != "x" || q.v("2") != "y" {
				t.Fatalf("in the transaction (%v): %v %v", q.inTx, q.v("1"), q.v("2"))
			}
			q.run("ROLLBACK")
			if q.pin != "" || q.v("1") != "a" || q.v("2") != nil {
				t.Fatalf("ROLLBACK must take the edits back: pin %q, %v %v", q.pin, q.v("1"), q.v("2"))
			}

			q.run(begin)
			res := q.run("SELECT * FROM webtx")
			q.save(res, 0, "kept")
			q.run("COMMIT")
			if q.v("1") != "kept" {
				t.Fatalf("COMMIT must keep the edit: %v", q.v("1"))
			}

			q.run(begin)
			ref := map[string]any{"Schema": map[string]string{"postgres": "public", "mssql": "dbo"}[name], "Name": "webtx", "Kind": "table"}
			page := e.ok("POST", "/api/sessions/"+q.id+"/rows", map[string]any{"ref": ref, "limit": 10})
			q.save(page, 0, "table tab")
			q.run("ROLLBACK")
			if q.v("1") != "table tab" {
				t.Fatalf("a table tab is not part of a query tab's transaction: %v", q.v("1"))
			}

			// a save that fails leaves the transaction and the edits before it alone, and says that it is still open
			q.run(begin)
			res = q.run("SELECT * FROM webtx")
			q.run("DELETE FROM webtx")
			_, p := q.plan(res, 0, "gone")
			code, r := e.call("POST", "/api/sessions/"+q.id+"/apply", map[string]any{"planId": p["planId"], "confirmed": true}, "tok")
			if code != 400 || r["inTx"] != true || r["pinned"] != true || r["partial"] != (name == "mysql" || name == "mariadb") {
				t.Errorf("a row that is gone: %d %v", code, r)
			}
			q.run("ROLLBACK")

			logged, _ := os.ReadFile(audit)
			if n := strings.Count(string(logged), `"apply"`); n < 5 {
				t.Errorf("every save belongs in the audit log, %d are:\n%s", n, logged)
			}
		})
	}
}

// Where a temporary table, USE or the search path made the name mean another table, nothing may be saved.
func TestResultEditsKeepToTheTable(t *testing.T) {
	e, _ := realEnv(t, config.Connection{Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "a.db")})
	q := &queryTab{e: e, id: e.open()}
	q.run("CREATE TABLE webtx (id int NOT NULL PRIMARY KEY, v varchar(20))")
	q.run("INSERT INTO webtx VALUES (1, 'a')")
	res := q.run("SELECT * FROM webtx")
	q.run("BEGIN; CREATE TEMP TABLE webtx (id int NOT NULL PRIMARY KEY, v varchar(20)); INSERT INTO webtx VALUES (1, 'temp')")
	if r := q.run("SELECT * FROM webtx"); r["editable"] == true {
		t.Error("the rows of a temporary table are not those of the table it hides")
	}
	if code, r := q.plan(res, 0, "x"); code != 400 || !strings.Contains(r["error"].(string), "another table") {
		t.Errorf("an edit from before: %d %v", code, r)
	}
	q.run("ROLLBACK")
	q.save(res, 0, "x")
	if q.v("1") != "x" {
		t.Error("without the pin it is saved as before")
	}
}

// The gate and read only hold on the tab's connection, and an edit meant for a transaction that is gone is not sent.
func TestResultEditsInTransactionAreGated(t *testing.T) {
	e, rf := richEnv(t, nil)
	id := e.open()
	ss := e.s.sessions[id]
	path := "/api/sessions/" + id
	e.ok("POST", path+"/exec", map[string]any{"text": "begin", "tab": "q1"})
	rid := ss.put(&cached{ref: db.ObjRef{Schema: "public", Name: "t1"}, cols: []db.Column{{Name: "id", PK: true}, {Name: "name"}}, tab: "q1",
		res: &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "id"}, {Name: "name"}}, Rows: [][]any{{int64(1), "ann"}}}})
	edit := map[string]any{"resultId": rid, "updates": []any{map[string]any{"row": 0, "set": map[string]any{"name": "bob"}}}}
	ss.level = "safe1"
	p := e.ok("POST", path+"/plan", edit)
	if code, r := e.call("POST", path+"/apply", map[string]any{"planId": p["planId"]}, "tok"); code != 409 || len(rf.pinned.applied) != 0 {
		t.Fatalf("safe mode: %d %v, sent %v", code, r, rf.pinned.applied)
	}
	e.ok("POST", path+"/apply", map[string]any{"planId": p["planId"], "confirmed": true, "password": "pw"})
	if len(rf.pinned.applied) != 1 || len(rf.fakeSess.applied) != 0 {
		t.Fatalf("on the tab's connection %v, on the pool %v", rf.pinned.applied, rf.fakeSess.applied)
	}

	ss.level = "silent"
	rid = ss.put(&cached{ref: db.ObjRef{Schema: "public", Name: "t1"}, cols: []db.Column{{Name: "id", PK: true}, {Name: "name"}}, tab: "q1",
		res: &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "id"}, {Name: "name"}}, Rows: [][]any{{int64(1), "ann"}}}})
	edit["resultId"] = rid
	p = e.ok("POST", path+"/plan", edit)
	ss.conn.ReadOnly = true
	if code, _ := e.call("POST", path+"/apply", map[string]any{"planId": p["planId"], "confirmed": true}, "tok"); code != 403 || len(rf.pinned.applied) != 1 {
		t.Fatalf("read only: %d, sent %v", code, rf.pinned.applied)
	}
	ss.conn.ReadOnly = false

	time.Sleep(2 * time.Millisecond)
	ss.sweepPins(time.Millisecond)
	if code, r := e.call("POST", path+"/apply", map[string]any{"planId": p["planId"], "confirmed": true}, "tok"); code != 400 || r["transactionLost"] != true || len(rf.fakeSess.applied) != 0 {
		t.Fatalf("a lost transaction: %d %v, sent %v", code, r, rf.fakeSess.applied)
	}
}

// What a failed structure change left behind depends on the engine: with one transaction around it nothing, and the same plan can
// be sent again; on MySQL what ran before it stays.
func TestFailedStructureChangeSaysWhatIsSaved(t *testing.T) {
	conns := map[string]config.Connection{"sqlite": {Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "a.db")}}
	for _, name := range []string{"postgres", "mysql", "mariadb", "mssql"} {
		if u := os.Getenv("MANYDB_TEST_URL_" + strings.ToUpper(name)); os.Getenv("MANYDB_INTEGRATION") != "" && u != "" {
			c, err := config.ParseURL(u)
			if err != nil {
				t.Fatal(err)
			}
			conns[name] = c
		}
	}
	for name, conn := range conns {
		t.Run(name, func(t *testing.T) {
			e, _ := realEnv(t, conn)
			q := &queryTab{e: e, id: e.open()}
			drop := func() { q.run("DROP TABLE IF EXISTS webddl"); q.run("DROP TABLE IF EXISTS webddl_two") }
			drop()
			defer drop()
			q.run("CREATE TABLE webddl (id int NOT NULL PRIMARY KEY)")
			create, bad := db.Statement{Text: "CREATE TABLE webddl_two (id int)"}, db.Statement{Text: "CREATE TABLE webddl (id int)"}
			send := func(id any) map[string]any {
				t.Helper()
				code, r := e.call("POST", "/api/sessions/"+q.id+"/apply", map[string]any{"planId": id, "confirmed": true}, "tok")
				if code != 400 {
					t.Fatalf("%d %v", code, r)
				}
				return r
			}
			plan := func(stmts ...db.Statement) any {
				t.Helper()
				p, err := e.s.sessions[q.id].storePlan(stmts, "", nil)
				if err != nil {
					t.Fatal(err)
				}
				return p.(map[string]any)["planId"]
			}
			keeps := name == "mysql" || name == "mariadb"
			id := plan(create, bad)
			if r := send(id); r["partial"] != keeps || r["unknown"] != false {
				t.Errorf("the second statement failed: %v", r)
			}
			if again, _ := send(id)["error"].(string); strings.Contains(again, "this preview is no longer kept") != keeps {
				t.Errorf("sent again: %s", again)
			}
			if r := send(plan(bad, create)); r["partial"] != false {
				t.Errorf("the first statement failed: %v", r)
			}
			if keeps {
				q.run("DROP TABLE webddl_two")
			}
			q.run("CREATE TABLE webddl_two (id int)") // fails if one was left behind
		})
	}
}

// engine#766: a copy of a row in a query result has the columns that were not selected too, also of a row that only the tab's
// open transaction holds.
func TestACopyInAResultIsWhole(t *testing.T) {
	e, _ := realEnv(t, config.Connection{Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "a.db")})
	q := &queryTab{e: e, id: e.open()}
	q.run("create table c(id integer primary key, name text, age int, raw)")
	q.run("insert into c values (1, 'ann', 30, x'01ff')")
	if tab := q.run("select * from c")["table"].(map[string]any); tab["rest"] != nil {
		t.Errorf("every column is there: %v", tab)
	}
	q.run("begin")
	q.run("insert into c values (2, 'bob', 31, 42)")
	r := q.run("select name, id from c order by id")
	if tab := r["table"].(map[string]any); tab["rest"] != true {
		t.Fatalf("%v", tab)
	}
	path := "/api/sessions/" + q.id
	whole := e.ok("POST", path+"/results/"+r["resultId"].(string)+"/whole", map[string]any{"rows": []int{1, 0}})
	if got := fmt.Sprint(whole["cells"]); got != `[[2 bob 31 42] [1 ann 30 \x01ff]]` {
		t.Fatal(got)
	}
	p := e.ok("POST", path+"/plan", map[string]any{"resultId": r["resultId"], "from": []int{1, 0, -1}, "inserts": []any{
		map[string]any{"name": "bob", "age": "31", "raw": "42"}, map[string]any{"name": "ann", "age": "30", "raw": `\x01ff`}, map[string]any{"name": "text", "age": "1"}}})
	e.ok("POST", path+"/apply", map[string]any{"planId": p["planId"], "confirmed": true})
	made := q.run("select group_concat(name || ':' || age || ':' || coalesce(quote(raw), '-'), ' ') from (select * from c where id > 2 order by id)")
	if got := fmt.Sprint(made["cells"]); got != "[[bob:31:42 ann:30:X'01FF' text:1:NULL]]" {
		t.Error(got)
	}
	r = q.run("select name, id from c order by id")
	q.run("update c set age = 99, name = 'other' where id = 1")
	if code, out := e.call("POST", path+"/results/"+r["resultId"].(string)+"/whole", map[string]any{"rows": []int{0}}, "tok"); code != 400 || !strings.Contains(fmt.Sprint(out["error"]), "row 1 is not the same") {
		t.Errorf("%d %v", code, out)
	}
	q.run("rollback")
}
