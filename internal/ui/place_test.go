package ui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/db"
)

// typeSQL runs text in a new query tab.
func (h *harness) typeSQL(text string) {
	h.t.Helper()
	h.prefix("e")
	h.typeText(text)
	h.prefix("enter")
}

func tableTabs(w *Workspace) (n int) {
	for _, t := range w.tabs {
		if _, ok := t.(*tableTab); ok {
			n++
		}
	}
	return n
}

// A table tab of the old database would show its rows under the new name and send edits to the table of the same name.
func TestTypedUseClosesTheTabsOfTheOldDatabase(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.typeSQL("-- go\nUSE other")
	w := h.a.ws()
	if n := tableTabs(w); n != 0 || w.shown != "other" {
		t.Fatalf("%d table tabs left, workspace shows %q", n, w.shown)
	}
	if q := queryOf(w.tab()); q == nil || !strings.Contains(q.ed.Text(), "USE other") {
		t.Fatal("the editor that ran USE is not the open tab any more")
	}
	h.want("now using other; closed 1 table tab of shop")
}

func TestTypedUseAsksAboutUnsavedChanges(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.press("right", "enter")
	h.typeText("X")
	h.press("ctrl+s")
	h.typeSQL("USE other")
	h.want("Pending edits in 1 tab belong to shop")
	h.press("esc")
	if got := h.fake.CurrentDatabase(); got != "shop" || tableTabs(h.a.ws()) != 1 {
		t.Fatalf("after Cancel: on %s, %d table tabs", got, tableTabs(h.a.ws()))
	}
	h.prefix("enter")
	h.press("y")
	if got := h.fake.CurrentDatabase(); got != "other" || tableTabs(h.a.ws()) != 0 {
		t.Fatalf("after Switch: on %s, %d table tabs", got, tableTabs(h.a.ws()))
	}
}

func TestTypedUseWaitsForAJob(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.a.ws().jobCancel = func() {}
	h.typeSQL("USE other")
	h.want("something is still running on shop")
	if got := h.fake.CurrentDatabase(); got != "shop" {
		t.Fatalf("switched to %s below a running job", got)
	}
}

// The results of a kept query tab are read-only after the switch: their edits name a table of the old database.
func TestTypedUseFreezesOldResults(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.typeSQL("select * from customers")
	q := queryOf(h.a.ws().tab())
	if rv := q.curResult(); rv == nil || rv.ref == nil {
		t.Fatal("the result is not editable to begin with")
	}
	h.typeSQL("USE other")
	if rv := q.curResult(); rv.ref != nil || rv.grid.Editable {
		t.Fatal("a result of the old database can still be edited")
	}
}

// A dialog can be up while a script reaches its USE: what it confirms was prepared on the database before.
func TestNothingIsSentToAnotherDatabaseThanPlanned(t *testing.T) {
	h := newHarness(t, func(c *config.Connection, _ *config.Config) { c.SafeMode = "alert1" })
	h.connect()
	w := h.a.ws()
	h.pump(w.execute([]db.Statement{{Text: "DELETE FROM customers"}}, func(error) tea.Cmd { return nil }))
	h.want("On shop · shop.public")
	h.fake.UseDatabase(context.Background(), "other")
	h.press("y")
	h.want("nothing was sent: this was prepared on shop, and the connection is on other now")
	if len(h.fake.applied) != 0 {
		t.Fatalf("sent %v", h.fake.applied)
	}
}

func TestFailedUseStopsTheScript(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	h.typeText("use boom boom; delete from customers")
	h.run("run_all")
	h.want("The statement after it was not run")
	if n := len(h.fake.execs); n != 1 {
		t.Fatalf("%d statements were sent: %v", n, h.fake.execs)
	}
}

func TestReconnectGoesBackToTheSchema(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.pump(h.a.ws().useSchema("app"))
	fresh := newFake()
	h.a.d.Connect = func(context.Context, config.Connection) (*Opened, error) { return &Opened{Sess: fresh}, nil }
	h.run("reconnect")
	h.press("enter")
	if w := h.a.ws(); w.sess != db.Session(fresh) || w.sess.CurrentSchema() != "app" {
		t.Fatalf("on schema %q after the reconnect, the sidebar shows %q", w.sess.CurrentSchema(), w.sb.schema)
	}
}

type noSchema struct{ *fakeSession }

func (noSchema) SetSchema(context.Context, string) error { return errors.New("permission denied") }

func TestReconnectFailsRatherThanChangeTheSchema(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.pump(h.a.ws().useSchema("app"))
	old := h.a.ws().sess
	h.a.d.Connect = func(context.Context, config.Connection) (*Opened, error) {
		return &Opened{Sess: noSchema{newFake()}}, nil
	}
	h.run("reconnect")
	h.press("enter")
	h.want("go back to the schema app: permission denied")
	if h.a.ws().sess != old {
		t.Fatal("the old session is gone")
	}
}

func TestTypedDDLRefreshesTheSidebar(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.typeSQL("select 1")
	seq := h.a.ws().sb.loadSeq
	h.typeSQL("select 2")
	if h.a.ws().sb.loadSeq != seq {
		t.Fatal("a SELECT reloaded the sidebar")
	}
	h.typeSQL("create table a(id int); create table b(id int)")
	h.prefix("alt+enter")
	if got := h.a.ws().sb.loadSeq; got == seq {
		t.Fatal("the sidebar was not read again after CREATE TABLE")
	}
}

func TestLoneSetSaysThatItIsOver(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.typeSQL("SET search_path TO app")
	h.want("This held for this run only")
}

// What a workspace asked for must not open over another one.
func TestLateDialogWaitsForItsWorkspace(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	first := h.a.ws()
	ask := first.liveCmd(func() func() tea.Cmd {
		time.Sleep(5 * time.Millisecond)
		return func() tea.Cmd {
			first.a.push(&confirmDlg{title: "Late question", yes: "Yes", onYes: func() tea.Cmd { return nil }})
			return nil
		}
	})
	c := first.conn
	c.Name = "second"
	h.a.d.Conns = append(h.a.d.Conns, c)
	h.pump(h.a.openConnection(c))
	if h.a.ws() == first {
		t.Fatal("the second workspace is not on screen")
	}
	h.pump(ask)
	h.wantNot("Late question")
	h.want("shop · shop has an answer waiting")
	h.a.Update(runActionMsg{action: "next_workspace"})
	if h.a.ws() != first {
		t.Fatal("did not go back")
	}
	h.want("Late question")
}

func TestDropNamesThePlace(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.pump(h.a.ws().sb.adminOp(db.OpDropObject))
	h.want("On shop · shop.public.")
}

// A tab's own connection may be on another database: only that tab moves, and the history says where its statements ran.
func TestPinnedUseMovesOnlyItsTab(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	w := h.a.ws()
	h.prefix("e")
	h.run("pin_connection")
	h.typeText("USE beta; delete from customers")
	h.run("run_all")
	if db := w.sess.CurrentDatabase(); db != "shop" {
		t.Fatalf("the workspace moved to %s", db)
	}
	l, err := h.a.d.Hist.List(w.conn.Name, "delete", 10)
	if err != nil || len(l) != 1 || l[0].Database != "beta" {
		t.Fatalf("history: %+v %v", l, err)
	}
	w.sb.hist, w.sb.tab = l, 2
	if row := stripANSI(w.sb.view(h.a.th, 60, 20, false)); !strings.Contains(row, "beta: delete from customers") {
		t.Fatalf("the list does not say where it ran:\n%s", row)
	}
}

// Cascade is offered where the server has it, and a clone says what it leaves out.
func TestDropAndCloneSayWhatTheServerDoes(t *testing.T) {
	for _, can := range []bool{true, false} {
		h := newHarness(t, nil)
		h.connect()
		h.openCustomers()
		h.press("ctrl+h")
		w := h.a.ws()
		w.caps.Dialect, w.caps.Cascade, w.caps.CloneNote = "mysql", can, "Foreign keys and triggers are not copied."
		h.pump(w.sb.adminOp(db.OpDropObject))
		if h.want("Type its name"); can {
			h.want("Cascade")
		} else {
			h.wantNot("Cascade")
		}
		h.press("esc")
		h.pump(w.sb.cloneDialog(db.ObjRef{Schema: "public", Name: "customers", Kind: db.KindTable}))
		h.want("Foreign keys and triggers are not copied.")
	}
}

// Rows prepared for a table are not offered once the workspace is on another database: the name is another table's there.
func TestFakeRowsStayWithTheirDatabase(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	w := h.a.ws()
	h.pump(w.fakeRows())
	f := h.a.overlays[len(h.a.overlays)-1].(*formDlg)
	h.press("esc")
	prepared := f.onSubmit(map[string]string{"table": f.fields[0].Value, "n": "2", "seed": "1"}) // the columns are being read
	h.typeSQL("USE other")
	h.pump(prepared)
	if len(h.a.overlays) != 0 {
		t.Errorf("offered on %s:\n%s", w.shown, h.screen())
	}
}
