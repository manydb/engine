package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/guard"
)

func schedCfg(list ...config.Schedule) func(*config.Config) {
	return func(c *config.Config) { c.Schedules = list }
}

func TestSchedulesAPI(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir()) // schedule.log and the lock go to the data directory
	e := newEnv(t, "")
	out := e.ok("GET", "/api/schedules", nil)
	if out["configured"] != false || len(out["schedules"].([]any)) != 0 {
		t.Errorf("none configured: %v", out)
	}
	if code, _ := e.call("POST", "/api/schedules/run", map[string]any{"name": "x"}, "tok"); code != 400 {
		t.Errorf("run with none configured: %d", code)
	}

	e = newEnvCfg(t, "", schedCfg(config.Schedule{Name: "bad", Connection: "nope", Query: "SELECT 1", Every: "1s"}))
	out = e.ok("GET", "/api/schedules", nil)
	if msg, _ := out["error"].(string); !strings.Contains(msg, "too often") || out["configured"] != false {
		t.Errorf("an invalid entry is reported, not hidden: %v", out)
	}

	e = newEnvCfg(t, "", schedCfg(
		config.Schedule{Name: "ones", Connection: "c1", Query: "select count(*) from jobs", Every: "1m", Alert: "> 0"},
		config.Schedule{Name: "writer", Connection: "c1", Query: "DELETE FROM jobs", Every: "1m"},
		config.Schedule{Name: "broken", Connection: "c1", Query: "select boom", Every: "1m", Alert: "rows > 0"}))
	out = e.ok("GET", "/api/schedules", nil)
	list := out["schedules"].([]any)
	if len(list) != 3 || out["configured"] != true {
		t.Fatalf("%v", out)
	}
	first := list[0].(map[string]any) // sorted by name
	if first["name"] != "broken" || first["last"] != nil || first["running"] != false || first["every"] != "1m0s" || first["alert"] != "rows > 0" {
		t.Errorf("before any run: %v", first)
	}
	run := e.ok("POST", "/api/schedules/run", map[string]any{"name": "ones"})
	if run["alert"] != true || run["value"] != "1" || run["rows"] != float64(1) || run["error"] != "" {
		t.Errorf("run now: %v", run)
	}
	if run := e.ok("POST", "/api/schedules/run", map[string]any{"name": "writer"}); !strings.Contains(run["error"].(string), "only reads") {
		t.Errorf("a schedule that writes: %v", run)
	}
	for _, x := range e.fake.execs {
		if strings.Contains(x, "DELETE") {
			t.Fatal("a scheduled write reached the engine")
		}
	}
	if run := e.ok("POST", "/api/schedules/run", map[string]any{"name": "broken"}); run["error"] != "boom" || run["alert"] != false {
		t.Errorf("a failing query: %v", run)
	}
	if code, _ := e.call("POST", "/api/schedules/run", map[string]any{"name": "ghost"}, "tok"); code != 400 {
		t.Errorf("unknown schedule: %d", code)
	}
	out = e.ok("GET", "/api/schedules?alerts=1", nil)
	alerts := out["alerts"].([]any)
	if len(alerts) != 1 || alerts[0].(map[string]any)["message"] != "Schedule ones: value 1 (alert > 0)" {
		t.Errorf("alerts %v", alerts)
	}
	if again := e.ok("GET", "/api/schedules?alerts=1", nil)["alerts"].([]any); len(again) != 0 {
		t.Errorf("an alert is handed out once: %v", again)
	}
	var ones map[string]any
	for _, s := range out["schedules"].([]any) {
		if m := s.(map[string]any); m["name"] == "ones" {
			ones = m
		}
	}
	if ones["alerting"] != true || ones["since"] == nil || ones["last"].(map[string]any)["value"] != "1" {
		t.Errorf("state after the run: %v", ones)
	}
	if code, _ := e.call("GET", "/api/schedules", nil, ""); code != 401 {
		t.Errorf("schedules without a token: %d", code)
	}
}

func TestScheduleTestAlertAPI(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }))
	defer srv.Close()
	e := newEnvCfg(t, "", func(c *config.Config) {
		c.AlertTargets = []config.AlertTarget{{Name: "ops", Type: "webhook", URL: srv.URL + "/SECRET"}, {Name: "mail", Type: "email", SMTP: "127.0.0.1:1", User: "u", Password: "SECRET", From: "a@b.c", To: []string{"d@e.f"}}}
		c.Schedules = []config.Schedule{{Name: "ones", Connection: "c1", Query: "select 1", Every: "1m", Alert: "rows > 0", Targets: []string{"ops"}, Notify: "true SECRET"}, {Name: "quiet", Connection: "c1", Query: "select 1", Every: "1m"}}
	})
	out := e.ok("POST", "/api/schedules/test", map[string]any{"name": "ones"})
	ds := out["deliveries"].([]any)
	if len(ds) != 2 || ds[0].(map[string]any)["error"] != "" || ds[1].(map[string]any)["error"] != "the server answered 404 Not Found" || ds[1].(map[string]any)["test"] != true {
		t.Errorf("%v", ds)
	}
	for _, name := range []string{"quiet", "ghost"} {
		if code, _ := e.call("POST", "/api/schedules/test", map[string]any{"name": name}, "tok"); code != 400 {
			t.Errorf("%s: %d", name, code)
		}
	}
	e.ok("POST", "/api/schedules/run", map[string]any{"name": "ones"}) // a real alert: the failure reaches the page as a message too
	var text string
	for i := 0; i < 200 && !strings.Contains(text, "was not delivered to ops: the server answered 404"); i++ {
		time.Sleep(10 * time.Millisecond)
		raw, _ := json.Marshal(e.ok("GET", "/api/schedules?alerts=1", nil)["alerts"])
		text += string(raw)
	}
	if !strings.Contains(text, "was not delivered to ops") {
		t.Errorf("alerts %s", text)
	}
	first := e.ok("GET", "/api/schedules", nil)["schedules"].([]any)[0].(map[string]any)
	if len(first["targets"].([]any)) != 2 || len(first["deliveries"].([]any)) != 2 {
		t.Errorf("%v", first)
	}
	raw, _ := json.Marshal([]any{e.ok("GET", "/api/schedules", nil), e.ok("GET", "/api/settings", nil)})
	if strings.Contains(string(raw), "SECRET") || !strings.Contains(string(raw), "alert_target") {
		t.Errorf("a secret in an API answer: %s", raw)
	}
}

func TestAuditAPIAndGuardedSessions(t *testing.T) {
	e := newEnv(t, "")
	if out := e.ok("GET", "/api/audit", nil); out["enabled"] != false {
		t.Errorf("off by default: %v", out)
	}
	path := filepath.Join(t.TempDir(), "audit.log")
	e = newEnvCfg(t, "", func(c *config.Config) { c.Security.Audit, c.Security.AuditFile = true, path })
	e.s.o.Conns[0].Mask = []string{"name"}
	id := e.open()
	rows := e.ok("POST", "/api/sessions/"+id+"/rows", map[string]any{"ref": map[string]any{"name": "t", "kind": "table"}})
	got := rows["cells"].([]any)
	if got[0].([]any)[1] != guard.Masked || got[1].([]any)[1] != nil || got[0].([]any)[0] == guard.Masked {
		t.Errorf("the web session masks the connection's columns (NULL stays NULL): %v", got)
	}
	diff := func(to string) map[string]any {
		return e.ok("POST", "/api/sessions/"+id+"/tools/data-diff", map[string]any{"from": map[string]any{"name": "t1"}, "to": map[string]any{"name": to}, "pk": []string{"id"}})
	}
	if d := diff("t2"); d["changes"] != float64(0) || !strings.Contains(fmt.Sprint(d["warnings"]), "Not compared, because masked on this connection: name.") {
		t.Errorf("a data diff must say that the masked column was not compared: %v", d)
	}
	if d := diff("d2"); d["changes"] != float64(1) || !strings.Contains(fmt.Sprint(d["warnings"]), "masked on this connection: name.") || strings.Contains(fmt.Sprint(d["statements"]), guard.Masked) {
		t.Errorf("a data diff with a change: %v", d)
	}
	res := e.ok("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "select * from t1; select boom"})
	raw, _ := json.Marshal(res)
	if b := string(raw); strings.Contains(b, `"ann"`) || !strings.Contains(b, guard.Masked) {
		t.Errorf("query results are masked too: %s", b)
	}
	out := e.ok("GET", "/api/audit", nil)
	entries := out["entries"].([]any)
	if out["enabled"] != true || len(entries) < 2 {
		t.Fatalf("audit %v", out)
	}
	var sawOK, sawErr bool
	for _, x := range entries {
		m := x.(map[string]any)
		if m["ui"] != "web" || m["connection"] != "c1" || m["user"] == "" {
			t.Errorf("entry %v", m)
		}
		sawOK = sawOK || m["statement"] == "select * from t1" && m["ok"] == true
		sawErr = sawErr || m["statement"] == "select boom" && m["ok"] == false && m["error"] == "boom"
	}
	if !sawOK || !sawErr {
		t.Errorf("both the statement that worked and the one that failed are logged: %v", entries)
	}
	if n := len(e.ok("GET", "/api/audit?connection=other", nil)["entries"].([]any)); n != 0 {
		t.Errorf("another connection's view shows %d entries", n)
	}
	if n := len(e.ok("GET", "/api/audit?filter=BOOM", nil)["entries"].([]any)); n != 1 {
		t.Errorf("filter: %d entries", n)
	}
	if n := len(e.ok("GET", "/api/audit?limit=1", nil)["entries"].([]any)); n != 1 {
		t.Errorf("limit: %d entries", n)
	}
	for _, bad := range []string{"0", "-3", "many"} {
		if code, _ := e.call("GET", "/api/audit?limit="+bad, nil, "tok"); code != 400 {
			t.Errorf("limit=%s: %d", bad, code)
		}
	}
}

func TestAuditAPIPages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	e := newEnvCfg(t, "", func(c *config.Config) { c.Security.Audit, c.Security.AuditFile = true, path })
	log := guard.Open(path)
	for i := 1; i <= 7; i++ {
		log.Write(guard.Entry{Time: time.Unix(int64(i), 0), Connection: []string{"c1", "other"}[i%2], Statement: fmt.Sprint(i)})
	}
	page := func(query string) (string, string) {
		t.Helper()
		out := e.ok("GET", "/api/audit?"+query, nil)
		got := ""
		for _, x := range out["entries"].([]any) {
			got += x.(map[string]any)["statement"].(string)
		}
		return got, out["older"].(string)
	}
	got, older := page("limit=3")
	if got != "567" || older == "" {
		t.Fatalf("the newest page is %q, older %q", got, older)
	}
	log.Write(guard.Entry{Statement: "8"}) // logged between the two pages
	if got, older = page("limit=3&before=" + older); got != "234" || older == "" {
		t.Errorf("the page before is %q, older %q", got, older)
	}
	if got, end := page("limit=3&before=" + older); got != "1" || end != "" {
		t.Errorf("the first page is %q, older %q", got, end)
	}
	if got, _ := page("limit=2&connection=c1"); got != "46" {
		t.Errorf("one connection's page is %q", got)
	}
	for _, before := range []string{"x", older} { // no such place, and a place in a log that was rotated
		if before == older {
			if err := os.Rename(path, path+".1"); err != nil {
				t.Fatal(err)
			}
		}
		if code, _ := e.call("GET", "/api/audit?before="+before, nil, "tok"); code != 400 {
			t.Errorf("before=%s: %d", before, code)
		}
	}
}

// Entries of an import are long: a page of them is bounded by its size, whatever limit is asked for.
func TestAuditAPIPagesOfLongStatements(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	e := newEnvCfg(t, "", func(c *config.Config) { c.Security.Audit, c.Security.AuditFile = true, path })
	log := guard.Open(path)
	const n = 70
	for i := 1; i <= n; i++ {
		log.Write(guard.Entry{Time: time.Unix(int64(i), 0), Connection: "c1", Statement: fmt.Sprintf("%d %s", i, strings.Repeat("x", 40_000))})
	}
	next, pages := n, 0
	for before := ""; ; pages++ {
		out := e.ok("GET", "/api/audit?limit=5000&before="+before, nil)
		entries, text := out["entries"].([]any), 0
		for i := len(entries) - 1; i >= 0; i-- {
			stmt := entries[i].(map[string]any)["statement"].(string)
			if text += len(stmt); !strings.HasPrefix(stmt, fmt.Sprintf("%d x", next)) {
				t.Fatalf("page %d: want entry %d, got %.10q", pages, next, stmt)
			}
			next--
		}
		if len(entries) == 0 || text > guard.PageText {
			t.Fatalf("page %d has %d entries with %d bytes", pages, len(entries), text)
		}
		if before = out["older"].(string); before == "" {
			break
		}
	}
	if next != 0 || pages != 2 {
		t.Errorf("%d entries were not in any page; the last page is number %d", next, pages)
	}
}

func TestNotebookAPI(t *testing.T) {
	e := newEnv(t, "")
	id := e.open()
	text := "-- name: People\n-- who is <here>?\n-- barchart x: name, y: id\nselect * from t1;\n\nDELETE FROM t1;\nselect boom;"
	out := e.ok("POST", "/api/sessions/"+id+"/notebook", map[string]any{"text": text, "title": "My <report>", "format": "html"})
	html, _ := out["content"].(string)
	for _, want := range []string{"<title>My &lt;report&gt;</title>", "<h4>People</h4>", "who is &lt;here&gt;?", "<td>ann</td>", "<svg ", "this statement changes data", "class=\"err\">boom"} {
		if !strings.Contains(html, want) {
			t.Errorf("report lacks %q:\n%s", want, html)
		}
	}
	if out["name"] != "notebook.html" || out["cells"] != float64(3) {
		t.Errorf("%v %v", out["name"], out["cells"])
	}
	for _, x := range e.fake.execs {
		if strings.Contains(x, "DELETE") {
			t.Fatal("a notebook ran a statement that changes data")
		}
	}
	md := e.ok("POST", "/api/sessions/"+id+"/notebook", map[string]any{"text": "select * from t1", "format": "markdown"})
	if md["name"] != "notebook.md" || !strings.Contains(md["content"].(string), "| id | name |") {
		t.Errorf("markdown %v", md)
	}
	for name, body := range map[string]map[string]any{"empty": {"text": "  \n"}, "format": {"text": "select 1", "format": "pdf"}} {
		if code, _ := e.call("POST", "/api/sessions/"+id+"/notebook", body, "tok"); code != 400 {
			t.Errorf("%s: %d", name, code)
		}
	}
	if code, _ := e.call("POST", "/api/sessions/nope/notebook", map[string]any{"text": "select 1"}, "tok"); code == 200 {
		t.Error("a notebook on an unknown session")
	}
}
