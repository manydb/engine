package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/guard"
	"manydb/internal/schedule"
)

func TestExtrasSchedulesDialog(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	h := newHarness(t, nil)
	h.connect()
	h.run("schedules")
	h.want("No schedules yet")
	h.want(`connection = "shop"`)
	h.press("esc")

	bad := newHarness(t, func(_ *config.Connection, c *config.Config) {
		c.Schedules = []config.Schedule{{Name: "x", Connection: "missing", Query: "SELECT 1", Every: "1m"}}
	})
	bad.connect()
	bad.run("schedules")
	bad.want("✗ error") // listed with the reason; the others run
	bad.want(`unknown connection "missing"`)

	h = newHarness(t, func(_ *config.Connection, c *config.Config) {
		c.Schedules = []config.Schedule{
			{Name: "count", Connection: "shop", Query: "select count(*) from customers", Every: "1m", Alert: "rows > 0"},
			{Name: "writer", Connection: "shop", Query: "delete from customers", Every: "1m"}}
	})
	h.a.d.NoTimers = true
	if h.a.sched == nil {
		t.Fatal("the runner was not built")
	}
	h.a.sched.Stop() // the harness started the timers before NoTimers was set: the test drives every run itself
	h.connect()
	h.run("schedules")
	h.want("Scheduled queries")
	h.want("1  count   · not run yet")
	h.want("on shop every 1m0s, alert when rows > 0")
	h.want("2  writer")
	h.want("run count now")
	before := len(h.fake.execs)
	h.press("1")
	if len(h.fake.execs) != before+1 || !strings.Contains(h.fake.execs[len(h.fake.execs)-1], "count(*)") {
		t.Fatalf("the schedule's query did not run: %v", h.fake.execs[before:])
	}
	st := h.a.sched.Status()
	if st[0].Last == nil || st[0].Last.Error != "" {
		t.Fatalf("status %+v", st[0].Last)
	}
	h.press("esc")
	h.run("schedules") // running a schedule closes the dialog: its state is stale by then
	h.want("▲ ALERT since")
	h.press("2")
	if l := h.a.sched.Status()[1].Last; l == nil || !strings.Contains(l.Error, "only reads") {
		t.Fatalf("a schedule that writes: %+v", l)
	}
	for _, x := range h.fake.execs {
		if strings.Contains(x, "delete from customers") {
			t.Fatal("a scheduled write reached the engine")
		}
	}
	h.press("esc")
	h.run("schedules")
	h.want("last run")
	h.want("failed: the query changes data")
}

func TestExtrasScheduleLines(t *testing.T) {
	now := time.Now()
	list := []schedule.Status{
		{Spec: schedule.Spec{Name: "a\x1b[31m", Connection: "c", Query: "SELECT\n1", Every: time.Minute}, Last: &schedule.Run{Time: now, Rows: 2, Value: "v\x1b]0;x\x07"}},
		{Spec: schedule.Spec{Name: "b", Connection: "c", Query: "q", Every: time.Hour, Rule: schedule.Rule{Subject: "value", Text: "> 0"}}, Last: &schedule.Run{Time: now, Alert: true}, Since: now},
		{Spec: schedule.Spec{Name: "c", Connection: "c", Query: "q", Every: time.Hour}, Running: true},
		{Spec: schedule.Spec{Name: "d", Connection: "c", Query: "q", Every: time.Hour}, Last: &schedule.Run{Time: now, Error: "boom\nline2"}},
	}
	text := strings.Join(scheduleLines(list, false), "\n")
	for _, want := range []string{"Another manydb is running the schedules", "✓ ok", "▲ ALERT since", "… running", "✗ error", "failed: boom⏎line2", "alert when > 0", "2 rows, value v"} {
		if !strings.Contains(text, want) {
			t.Errorf("lacks %q:\n%s", want, text)
		}
	}
	if strings.ContainsRune(text, '\x1b') || strings.ContainsRune(text, '\x07') {
		t.Error("an escape sequence from a schedule name or a database value reached the terminal")
	}
	if got := scheduleLines(nil, true); len(got) != 0 {
		t.Errorf("no schedules, leader: %q", got)
	}
}

func TestExtrasAlertTargets(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	var posts atomic.Int32
	code := http.StatusNotFound
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { posts.Add(1); w.WriteHeader(code) }))
	defer srv.Close()
	h := newHarness(t, func(_ *config.Connection, c *config.Config) {
		c.AlertTargets = []config.AlertTarget{{Name: "ops", Type: "webhook", URL: srv.URL + "/SECRET"}}
		c.Schedules = []config.Schedule{{Name: "count", Connection: "shop", Query: "select count(*) from customers", Every: "1m", Alert: "rows > 0", Targets: []string{"ops"}},
			{Name: "quiet", Connection: "shop", Query: "select 1", Every: "1m"}}
	})
	h.a.d.NoTimers = true
	h.a.sched.Stop()
	h.connect()
	h.run("schedules")
	h.want("alerts go to ops")
	h.want("send a test alert")
	if posts.Load() != 0 {
		t.Fatal("opening the dialog sent something")
	}
	h.press("t") // only one schedule sends alerts anywhere: no question
	h.want("Test alert: count")
	h.want("✗ test alert not delivered to ops")
	h.want("404 Not Found")
	h.wantNot("SECRET")
	h.press("esc")
	code = http.StatusOK
	h.run("schedules")
	h.want("test alert not delivered to ops")
	h.press("1") // the run alerts, and the alert is delivered
	for i := 0; i < 200 && posts.Load() < 2; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	h.press("esc")
	h.run("schedules")
	h.want("✓ alert sent to ops")
}

func TestExtrasAuditLogAndMaskingThroughTheUI(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.run("audit_log")
	h.want("the audit log is off")

	path := filepath.Join(t.TempDir(), "audit.log")
	h = newHarness(t, func(c *config.Connection, cfg *config.Config) {
		cfg.Security.Audit, cfg.Security.AuditFile = true, path
		c.Mask = []string{"email"}
	})
	// the harness swaps in its own Connect after NewApp; guard it the way NewApp guards the real one
	h.a.d.Connect = GuardConnect(h.a.d.Connect, true, path, "tui")
	quick := h.wait
	h.wait = 2 * time.Second // the guarded connect opens the audit log first: with the race detector on a busy machine that outlasts the harness's idle window
	h.press("enter")
	h.wait = quick
	if h.a.ws() == nil {
		t.Fatalf("no workspace:\n%s", h.screen())
	}
	h.press("enter") // open the customers table
	h.want(guard.Masked)
	h.wantNot("ann@x.io")
	h.run("audit_log")
	h.want("Audit log: shop")
	h.want("no statements logged yet")
	h.press("esc")
	guard.Open(path).Write(guard.Entry{UI: "web", Connection: "other", Statement: "DROP\x1b[2J TABLE x", OK: false, Error: "denied"})
	guard.Open(path).Write(guard.Entry{UI: "tui", Connection: "shop", Statement: "UPDATE customers\nSET a = 1", OK: true})
	h.run("audit_log")
	h.want("UPDATE customers⏎SET a = 1")
	h.wantNot("DROP")
	h.want("all connections")
	h.press("a")
	h.want("Audit log: all connections")
	h.want("✗ denied")
	if red := h.a.th.Err.Render("  ✗ denied"); !strings.Contains(h.a.render(), red) {
		t.Error("an error must be red")
	}
	h.press("/")
	h.typeText("DENIED")
	h.press("enter")
	h.want(`Audit log: all connections · "DENIED"`)
	h.want("DROP")
	h.wantNot("UPDATE customers")
	h.press("/", "ctrl+u")
	h.typeText("nowhere")
	h.press("enter")
	h.want(`nothing matches "nowhere"`)
	h.press("/", "esc") // the log comes back as it was
	h.want(`nothing matches "nowhere"`)
	h.press("/", "ctrl+u", "enter")
	h.want("DROP")
	if strings.Contains(h.screen(), "\x1b[2J") {
		t.Error("an escape sequence from a logged statement reached the terminal")
	}
}

// The viewer reads the newest page of the log, and "o" adds the page before it under what is shown.
func TestExtrasAuditLogLoadsOlderEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	h := newHarness(t, func(_ *config.Connection, cfg *config.Config) {
		cfg.Security.Audit, cfg.Security.AuditFile = true, path
	})
	h.connect()
	var sb strings.Builder
	for i := 1; i <= 2*guard.PageSize+5; i++ {
		b, _ := json.Marshal(guard.Entry{Time: time.Unix(int64(i), 0), UI: "tui", Connection: "shop", Statement: fmt.Sprintf("select %d;", i), OK: true})
		sb.Write(append(b, '\n'))
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	shown := func(first, last int) {
		t.Helper()
		dlg, ok := h.a.overlays[len(h.a.overlays)-1].(*textViewDlg)
		if !ok || len(dlg.lines) != 2*(last-first+1) || dlg.lines[1] != fmt.Sprintf("  select %d;", last) || dlg.lines[len(dlg.lines)-1] != fmt.Sprintf("  select %d;", first) {
			t.Fatalf("the entries %d to %d are not what is shown:\n%s", first, last, h.screen())
		}
	}
	h.run("audit_log")
	shown(guard.PageSize+6, 2*guard.PageSize+5)
	h.want("load older")
	h.press("end")
	h.want(fmt.Sprintf("select %d;", guard.PageSize+6))
	h.press("o")
	shown(6, 2*guard.PageSize+5)
	h.want(fmt.Sprintf("select %d;", guard.PageSize+6)) // the view stays where it was
	h.press("o")
	shown(1, 2*guard.PageSize+5)
	h.wantNot("load older") // the start of the log
	h.press("esc")
	h.run("audit_log")
	if err := os.Rename(path, path+".1"); err != nil { // rotated while it is open
		t.Fatal(err)
	}
	h.press("o")
	h.want("rotated")
	shown(guard.PageSize+6, 2*guard.PageSize+5) // what was read is still there
	// a page that is full with the only matches there are: the log before it is unread, and has none
	sb.Reset()
	for i := 1; i <= guard.PageSize+1; i++ {
		stmt := "twin"
		if i == 1 {
			stmt = "single"
		}
		b, _ := json.Marshal(guard.Entry{Time: time.Unix(int64(i), 0), UI: "tui", Connection: "shop", Statement: stmt, OK: true})
		sb.Write(append(b, '\n'))
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	h.press("/")
	h.typeText("twin")
	h.press("enter")
	h.want("load older")
	h.press("o")
	h.want("no older entries")
	h.wantNot("load older")
	h.press("esc")
	// long statements: the page is bounded by its size, and "o" goes on from there
	sb.Reset()
	for i := 1; i <= 30; i++ {
		b, _ := json.Marshal(guard.Entry{Time: time.Unix(int64(i), 0), UI: "tui", Connection: "shop", Statement: fmt.Sprintf("long%d; %s", i, strings.Repeat("x", 60_000)), OK: true})
		sb.Write(append(b, '\n'))
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	h.run("audit_log")
	dlg := h.a.overlays[len(h.a.overlays)-1].(*textViewDlg)
	if len(dlg.lines) != 2*17 || !strings.HasPrefix(dlg.lines[33], "  long14;") {
		t.Errorf("a page of long statements has %d lines, want 17 entries", len(dlg.lines))
	}
	h.press("o")
	if len(dlg.lines) != 2*30 || !strings.HasPrefix(dlg.lines[35], "  long13;") || !strings.HasPrefix(dlg.lines[59], "  long1;") {
		t.Errorf("both pages have %d lines, want all 30 entries", len(dlg.lines))
	}
	h.press("esc")
	if len(h.a.overlays) != 0 {
		t.Errorf("a dialog is left:\n%s", h.screen())
	}
}

func BenchmarkAuditLogView(b *testing.B) {
	for _, n := range []int{500, guard.PageSize, 4 * guard.PageSize} {
		es := make([]guard.Entry, n)
		for i := range es {
			es[i] = guard.Entry{Time: time.Unix(int64(i), 0), UI: "tui", User: "ann", Connection: "shop", Statement: strings.Repeat("select a from t; ", 12), OK: true}
		}
		dlg := &textViewDlg{title: "Audit log", lines: auditLines(es), style: auditStyle}
		th := NewTheme(configTheme())
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				dlg.View(th, 120, 40)
			}
		})
	}
}

func TestExtrasNotebook(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.press("enter") // a table tab is active
	h.run("notebook")
	h.want("open a SQL editor tab first")
	h.run("new_query_tab")
	h.run("notebook")
	h.want("the editor is empty")
	q := h.queryTab()
	q.ed.SetText("-- name: Customers\n-- everyone we know\nselect * from customers;\n\ndelete from customers;")
	h.run("notebook")
	h.want("Save a notebook report")
	out := filepath.Join(t.TempDir(), "report.html")
	setField(t, h, "path", out)
	setField(t, h, "title", "Q1 <b>")
	h.press("enter")
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("no report: %v\n%s", err, h.screen())
	}
	html := string(raw)
	for _, want := range []string{"<title>Q1 &lt;b&gt;</title>", "<h4>Customers</h4>", "everyone we know", "this statement changes data", "shop"} {
		if !strings.Contains(html, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	for _, x := range h.fake.execs {
		if strings.Contains(x, "delete from customers") {
			t.Fatal("the notebook ran a statement that changes data")
		}
	}
	h.want("notebook report with 2 cells saved")
	// Markdown: the default file name follows the format, and an existing file asks before it is overwritten
	h.run("notebook")
	md := filepath.Join(filepath.Dir(out), "n.html")
	setField(t, h, "path", md)
	setChoice(t, h, "format", "markdown")
	h.press("enter")
	if raw, err := os.ReadFile(strings.TrimSuffix(md, ".html") + ".md"); err != nil || !strings.Contains(string(raw), "```sql\nselect * from customers\n```") {
		t.Errorf("markdown report: %v %s", err, raw)
	}
	h.run("notebook")
	setField(t, h, "path", out)
	h.press("enter")
	h.want("Overwrite")
	// both front ends and the command line render through the same function
	rep, n := NotebookReport(context.Background(), h.fake, config.Connection{Name: "c"}, "select 1", "T", "md")
	if n != 1 || !strings.HasPrefix(rep, "# T\n") {
		t.Errorf("NotebookReport: %d %q", n, rep)
	}
}
