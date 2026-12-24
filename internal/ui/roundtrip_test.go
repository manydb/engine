package ui

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/export"
	"manydb/internal/importer"
	"manydb/internal/store"
)

// runScript runs text in the open editor, all of it.
func (h *harness) runScript(text string) *queryTab {
	h.t.Helper()
	h.prefix("e")
	h.queryTab().ed.SetText(text)
	h.run("run_all")
	return h.queryTab()
}

// The table tabs belong to the database the connection ends on: they are not closed for a visit elsewhere.
func TestUseAndBackKeepsTheTableTabs(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	w := h.a.ws()
	tt := w.tab().(*tableTab)
	h.press("right", "enter")
	h.typeText("X")
	h.press("ctrl+s")
	before := h.runScript("select * from customers")
	q := h.runScript("select * from customers; USE other; select * from customers; USE shop; select * from customers")
	h.want("if they stop before that")
	h.press("y")
	if tableTabs(w) != 1 || w.shown != "shop" || w.away != nil || !tt.Dirty() {
		t.Fatalf("%d table tabs, on %s, away %v, edit kept %v", tableTabs(w), w.shown, w.away != nil, tt.Dirty())
	}
	if len(q.res) != 5 || before.res[0].ref == nil || q.res[2].ref != nil || q.res[2].grid.Editable || q.res[4].ref == nil {
		t.Fatalf("a result of the other database can be edited, or one of this cannot: %+v", q.res)
	}
}

// Columns known before a switch do not unlock a result after it.
func TestCachedColumnsOfTheOldDatabaseAreDropped(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	q := h.runScript("select * from customers")
	w := h.a.ws()
	w.meta[*q.res[0].ref] = customerCols
	cmd := q.makeEditable(0)
	q.freezeResults(nil)
	w.forget(nil)
	h.pump(cmd)
	if q.res[0].ref != nil || q.res[0].grid.Editable {
		t.Error("the result of the old database can be edited")
	}
}

// A run that stops on the way leaves the connection elsewhere: then the tabs of the old database do close.
func TestUseAndBackThatStopsOnTheWay(t *testing.T) {
	for name, script := range map[string]string{"use fails": "USE other; use boom boom; USE shop", "never meant to": "USE other; USE shop; USE other"} {
		h := newHarness(t, nil)
		h.connect()
		h.openCustomers()
		h.runScript(script)
		w := h.a.ws()
		if tableTabs(w) != 0 || w.shown != "other" || w.away != nil {
			t.Errorf("%s: %d table tabs, on %s, away %v", name, tableTabs(w), w.shown, w.away != nil)
		}
	}
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.a.d.Cfg.Editor.ReturnOnError = true
	h.runScript("USE other; boom; USE shop")
	if w := h.a.ws(); tableTabs(w) != 0 || w.shown != "other" {
		t.Errorf("stopped by an error: %d table tabs, on %s", tableTabs(w), w.shown)
	}
}

// A table that was read while the run was elsewhere holds the rows of the other database.
func TestTablesReadDuringTheTripAreReadAgain(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	w := h.a.ws()
	tt := w.tab().(*tableTab)
	h.prefix("e")
	q := h.queryTab()
	q.ed.SetText("USE other; select 1; USE shop")
	cmd := q.runAll()
	step := func() { // one statement and its answer; what else was asked for (timers) is left alone
		t.Helper()
		got := make(chan wsMsg, 8)
		runLeaves(cmd, func(m tea.Msg) {
			if wm, ok := m.(wsMsg); ok {
				if _, ok := wm.msg.(queryDoneMsg); ok {
					got <- wm
				}
			}
		})
		select {
		case m := <-got:
			_, cmd = h.a.Update(m)
		case <-time.After(5 * time.Second):
			t.Fatal("no statement ran")
		}
	}
	step()
	if w.away == nil || tableTabs(w) != 1 {
		t.Fatalf("away %v, %d table tabs", w.away != nil, tableTabs(w))
	}
	h.fake.rows[0][1] = "Other"
	h.pump(tt.load())
	h.fake.rows[0][1] = "Ann"
	if got := tt.grid.Rows[0].Cur[1]; got != "Other" {
		t.Fatalf("the test read %v", got)
	}
	h.pump(cmd)
	if w.away != nil || tt.loading || tt.grid.Rows[0].Cur[1] != "Ann" {
		t.Fatalf("away %v, loading %v, row %v", w.away != nil, tt.loading, tt.grid.Rows[0].Cur)
	}
}

// awayOn runs script in a new editor up to its nth answer and returns what is left to run: the statement after it is on its way.
func (h *harness) awayOn(script string, n int) (*queryTab, tea.Cmd) {
	h.t.Helper()
	h.prefix("e")
	q := h.queryTab()
	q.ed.SetText(script)
	cmd := q.runAll()
	for range n {
		got := make(chan wsMsg, 8)
		runLeaves(cmd, func(m tea.Msg) {
			if wm, ok := m.(wsMsg); ok {
				if _, ok := wm.msg.(queryDoneMsg); ok {
					got <- wm
				}
			}
		})
		select {
		case m := <-got:
			_, cmd = h.a.Update(m)
		case <-time.After(5 * time.Second):
			h.t.Fatal("no statement ran")
		}
	}
	return q, cmd
}

// submitForm answers the form on screen.
func submitForm(h *harness, v map[string]string) tea.Cmd {
	f := h.a.overlays[0].(*formDlg)
	h.a.overlays = nil
	return f.onSubmit(v)
}

// While a run is elsewhere the shared session is in the other database: nothing but the run may use it.
func TestNothingElseRunsDuringTheTrip(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	w := h.a.ws()
	ref := w.tab().(*tableTab).ref
	dir := t.TempDir()
	in, out := filepath.Join(dir, "in.csv"), filepath.Join(dir, "out.csv")
	if err := os.WriteFile(in, []byte("id,name\n9,Zoe\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.prefix("e")
	other := h.queryTab()
	other.ed.SetText("delete from customers")
	o := importer.Options{Source: "csv", Table: ref, Header: true}
	acts := map[string]func() tea.Cmd{
		"import": func() tea.Cmd { return w.startImport(in, o) },
		"export": func() tea.Cmd {
			return w.runExport(out, export.Options{Format: "csv"}, &ref, db.FilterSet{}, nil, false)
		},
		"job": func() tea.Cmd {
			return w.job("x", func(context.Context, db.Session, func(func() tea.Cmd)) error { t.Error("the job ran"); return nil }, func() (string, tea.Cmd) { return "", nil })
		},
		"statement":  func() tea.Cmd { return w.execute([]db.Statement{{Text: "drop table customers"}}, nil) },
		"other tab":  other.runAll,
		"backup":     func() tea.Cmd { return w.backupAction(false) },
		"diagram":    func() tea.Cmd { return w.diagramFor("", "") },
		"undo":       func() tea.Cmd { return w.undoCommit(store.HistoryEntry{}) },
		"definition": func() tea.Cmd { return w.editDefinition(ref) },
		"ddl":        func() tea.Cmd { return w.showDDL(ref) },
		"tables":     func() tea.Cmd { return w.pickExportTables(nil) },
		"tool":       func() tea.Cmd { return w.runBackup(exec.Command("false"), "Backup", "x", out, false, nil) },
		"schema":     func() tea.Cmd { return w.useSchema("x") },
		"search": func() tea.Cmd {
			w.searchInDatabase()
			return submitForm(h, map[string]string{"value": "x", "op": "="})
		},
		"fake rows": func() tea.Cmd {
			w.fakeRows()
			return submitForm(h, map[string]string{"table": h.a.overlays[0].(*formDlg).fields[0].Value, "n": "2", "seed": "1"})
		},
		"reload": func() tea.Cmd { return w.action("reload") },
	}
	check := func(when, want string) {
		t.Helper()
		execs, applied := len(h.fake.execs), len(h.fake.applied)
		for name, act := range acts {
			h.a.toast, h.a.overlays = "", nil
			h.pump(act())
			if !strings.Contains(h.a.toast, want) || !h.a.toastErr || len(h.a.overlays) > 0 {
				t.Errorf("%s, %s: says %q, %d dialogs", when, name, h.a.toast, len(h.a.overlays))
			}
		}
		if len(h.fake.execs) != execs || len(h.fake.applied) != applied || w.jobCancel != nil || other.running {
			t.Errorf("%s: something ran: %q, %v", when, h.fake.execs[execs:], h.fake.applied[applied:])
		}
		if _, err := os.Stat(out); err == nil {
			t.Errorf("%s: a file was written", when)
		}
	}
	_, cmd := h.awayOn("select 1; USE other; select 2; USE shop", 0)
	check("before the switch", "a script switches the database")
	h.pump(cmd)
	_, cmd = h.awayOn("select 1; USE other; select 2; USE shop", 2)
	if w.away == nil {
		t.Fatal("not away")
	}
	check("away", "a script is using the database other: wait until it is back on shop, or cancel it")
	h.pump(w.openDatabase("other"))
	if w.switching || w.away == nil || tableTabs(w) != 1 {
		t.Error("the database was switched under the run")
	}
	h.pump(cmd)
	if err := w.elsewhere(); err != nil || w.away != nil || tableTabs(w) != 1 {
		t.Fatalf("after the run: %v, away %v, %d table tabs", err, w.away != nil, tableTabs(w))
	}
	h.pump(w.runExport(out, export.Options{Format: "csv"}, &ref, db.FilterSet{}, nil, false))
	if _, err := os.Stat(out); err != nil {
		t.Errorf("the export after the run: %v, %s", err, h.a.toast)
	}
}

func TestCommitWaitsForTheTrip(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	w := h.a.ws()
	tt := w.tab().(*tableTab)
	h.press("right", "enter")
	h.typeText("X")
	h.press("ctrl+s")
	h.prefix("e")
	cmd := h.queryTab().start(db.Split("postgres", "USE other; select 1; USE shop"))
	got := make(chan wsMsg, 8)
	runLeaves(cmd, func(m tea.Msg) {
		if wm, ok := m.(wsMsg); ok {
			got <- wm
		}
	})
	_, cmd = h.a.Update(<-got)
	if w.away == nil {
		t.Fatal("not away")
	}
	w.selectTab(indexOf(w.tabs, tabber(tt)))
	n := len(h.fake.applied)
	h.pump(w.commit())
	if len(h.fake.applied) != n || !tt.Dirty() || !h.a.toastErr {
		t.Fatalf("sent %v, edit kept %v, %q", h.fake.applied[n:], tt.Dirty(), h.a.toast)
	}
	h.a.overlays = nil
	h.pump(cmd)
	if !tt.Dirty() || w.away != nil {
		t.Fatalf("after the run: edit kept %v, away %v", tt.Dirty(), w.away != nil)
	}
	h.pump(w.commit())
	if len(h.fake.applied) == n || tt.Dirty() {
		t.Fatalf("the commit after the run: %v, dirty %v, %q", h.fake.applied[n:], tt.Dirty(), h.a.toast)
	}
}

// However the run ends elsewhere, the trip is over: the tabs of the old database close and nothing stays refused.
func TestTripEndsWithItsRun(t *testing.T) {
	for name, end := range map[string]func(h *harness, w *Workspace, q *queryTab){
		"cancel":        func(h *harness, w *Workspace, q *queryTab) { w.action("cancel_query") },
		"tab closed":    func(h *harness, w *Workspace, q *queryTab) { w.closeTab(indexOf(w.tabs, tabber(q))) },
		"new gen":       func(h *harness, w *Workspace, q *queryTab) { w.forget(nil) },
		"gen and close": func(h *harness, w *Workspace, q *queryTab) { w.forget(nil); w.closeTab(indexOf(w.tabs, tabber(q))) },
	} {
		h := newHarness(t, nil)
		h.connect()
		h.openCustomers()
		w := h.a.ws()
		q, cmd := h.awayOn("USE other; sleep; USE shop", 1)
		if w.away == nil {
			t.Fatal("not away")
		}
		done := make(chan struct{})
		go func() { time.Sleep(50 * time.Millisecond); close(done) }()
		answers := make(chan tea.Msg, 16)
		runLeaves(cmd, func(m tea.Msg) { answers <- m })
		<-done // the statement is on the server
		end(h, w, q)
		if name == "new gen" {
			q.cancel()
		}
		for quiet := false; !quiet; {
			select {
			case m := <-answers:
				_, c := h.a.Update(m)
				h.pump(c)
			case <-time.After(300 * time.Millisecond):
				quiet = true
			}
		}
		if w.away != nil || w.shown != "other" || tableTabs(w) != 0 || w.elsewhere() != nil || len(w.sb.objs) == 0 {
			t.Errorf("%s: away %v, on %s, %d table tabs, refused: %v, %d objects", name, w.away != nil, w.shown, tableTabs(w), w.elsewhere(), len(w.sb.objs))
		}
	}
}

// A reconnect during the trip goes to the database on screen, not to the one the script was in.
func TestReconnectDuringTheTripComesHome(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	w := h.a.ws()
	q, _ := h.awayOn("USE other; select 1; USE shop", 1)
	var asked string
	connect := h.a.d.Connect
	h.a.d.Connect = func(ctx context.Context, c config.Connection) (*Opened, error) {
		asked = c.Database
		o, err := connect(ctx, c)
		if err == nil {
			err = o.Sess.UseDatabase(ctx, c.Database)
		}
		return o, err
	}
	w.reconnect()
	h.press("y")
	if asked != "shop" || w.away != nil || q.running || w.shown != "shop" || w.elsewhere() != nil || tableTabs(w) != 1 {
		t.Errorf("asked for %q, away %v, running %v, on %s, refused: %v, %d table tabs", asked, w.away != nil, q.running, w.shown, w.elsewhere(), tableTabs(w))
	}
}

// runLeaves runs cmd and the commands in it, each on its own goroutine as Bubble Tea does.
func runLeaves(cmd tea.Cmd, got func(tea.Msg)) {
	if cmd == nil {
		return
	}
	go func() {
		m := cmd()
		if b, ok := m.(tea.BatchMsg); ok {
			for _, c := range b {
				runLeaves(c, got)
			}
			return
		}
		got(m)
	}()
}

func TestReturnsNamesTheLastSwitch(t *testing.T) {
	for script, want := range map[string]bool{"USE b; USE a": true, "USE b; USE `a`; select 1": true, "USE b; USE a; USE b": false, "select 1": false, "USE b": false} {
		q := db.Split("mysql", script)
		if got := returns("mysql", "a", q); got != want {
			t.Errorf("%s: %v", strings.TrimSpace(script), got)
		}
	}
}
