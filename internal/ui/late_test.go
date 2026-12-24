// late_test.go: a result that arrives late finds another screen than the one it was asked on.

package ui

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/db"
)

// Saved and closed twice on a slow folder: the second answer closed the first tab, with its unsent edit.
func TestSaveAndCloseTwiceClosesOneTab(t *testing.T) {
	h, _, tab := slowHarness(t, nil)
	path := filepath.Join(t.TempDir(), "a.sql")
	os.WriteFile(path, []byte("select 1"), 0o600)
	h.pump(h.a.openSQLFile(path))
	h.queryTab().ed.SetText("select 2")
	w := h.a.ws()
	gate := make(chan struct{})
	h.a.behind(path, func() { <-gate })
	save := func() *later {
		h.run("close_tab")
		_, c := h.a.Update(keyMsg("enter")) // Save
		return h.later(c)
	}
	first, second := save(), save()
	close(gate)
	first.land()
	second.land()
	if len(w.tabs) != 1 || w.tabs[0] != tabber(tab) || !tab.grid.HasPending() {
		t.Fatalf("%d tabs left, edit kept %v", len(w.tabs), tab.grid.HasPending())
	}
	if indexOf(w.tabs, h.a.ws().tab()) != 0 || indexOf(nil, tab) != -1 {
		t.Error("indexOf")
	}
}

func threeConns(t *testing.T) *harness {
	h := newHarness(t, nil)
	h.a.d.Conns = nil
	for _, n := range []string{"a", "b", "c"} {
		h.a.d.Conns = append(h.a.d.Conns, config.Connection{Name: n, Driver: config.Postgres, Host: "h" + n})
	}
	if err := h.a.saveConns(); err != nil {
		t.Fatal(err)
	}
	h.a.welcome.move(0)
	return h
}

func (h *harness) selectConn(name string) {
	h.t.Helper()
	w := h.a.welcome
	if w.selectConn(name); w.on != name {
		h.t.Fatal("no " + name)
	}
}

// deleting asks for the deletion of name and leaves it on its way.
func (h *harness) deleting(name string) *later {
	h.selectConn(name)
	h.a.welcome.remove()
	_, c := h.a.Update(keyMsg("y"))
	return h.later(c)
}

// The dialogs of the connection list kept a row number, and the list can get shorter while they are open.
func TestConnectionDialogKeepsItsConnection(t *testing.T) {
	left := func(h *harness, want ...string) {
		t.Helper()
		var got []string
		for _, c := range h.a.d.Conns {
			got = append(got, c.Name+"@"+c.Host)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("left %v, want %v; %q", got, want, h.a.toast)
		}
	}
	h := threeConns(t)
	l := h.deleting("a")
	h.selectConn("b")
	h.a.welcome.remove()
	l.land()
	h.press("y")
	left(h, "c@hc")

	h = threeConns(t)
	l = h.deleting("a")
	h.selectConn("c")
	h.a.welcome.remove() // the last row: its number is past the end afterwards
	l.land()
	h.press("y")
	left(h, "b@hb")

	h = threeConns(t)
	l = h.deleting("a")
	h.selectConn("b")
	h.a.welcome.edit()
	l.land()
	setField(t, h, "name", "b2")
	h.press("enter")
	left(h, "b2@hb", "c@hc")

	h = threeConns(t) // the edited connection itself is gone
	l = h.deleting("a")
	h.selectConn("a")
	h.a.welcome.edit()
	l.land()
	h.press("enter")
	left(h, "b@hb", "c@hc")
	h.want("not in the list any more")
	h.a.overlays = nil
	h.selectConn("b")
	h.a.welcome.remove()
	h.a.d.Conns = h.a.d.Conns[1:]
	h.press("y")
	left(h, "c@hc")
	h.want("not in the list any more")
}

// A form that could not be saved now stays open with what was typed.
func TestConnectionFormWaitsForTheSaveBefore(t *testing.T) {
	h := threeConns(t)
	gate := make(chan struct{})
	l := h.later(h.a.storeConns(h.a.d.Conns, func() error { <-gate; return nil }, func(error) tea.Cmd { return nil }))
	h.a.welcome.form(config.Connection{Name: "new", Driver: config.Postgres, Host: "x"}, -1)
	h.press("enter")
	if len(h.a.overlays) != 1 {
		t.Fatal("the filled-in form is gone")
	}
	h.want("still being saved")
	close(gate)
	l.land()
	h.press("enter")
	if len(h.a.overlays) != 0 || len(h.a.d.Conns) != 4 {
		t.Fatalf("%d dialogs, %d connections", len(h.a.overlays), len(h.a.d.Conns))
	}
}

// The end of a commit throws the edits away, so a file that arrives while one runs is refused, as is one for a closed tab.
func TestCellFileDuringACommit(t *testing.T) {
	for _, name := range []string{"applying", "committing", "closed"} {
		h, _, tab := slowHarness(t, nil)
		path := filepath.Join(t.TempDir(), "cell.txt")
		pipe(t, path)
		h.a.pickSetValue(tab.grid, setValueFile{})
		setField(t, h, "path", path)
		_, cmd := h.a.Update(keyMsg("enter"))
		l := h.later(cmd)
		was := tab.grid.cur().Cur[tab.grid.col]
		switch name {
		case "applying":
			h.a.ws().applying = true
		case "committing":
			tab.committing = true
		case "closed":
			h.a.ws().closeTab(0)
		}
		os.WriteFile(path, []byte("xyz"), 0o600)
		l.land()
		if !strings.Contains(h.a.toast, "was not loaded") || !h.a.toastErr || !sameValue(was, tab.grid.cur().Cur[tab.grid.col]) {
			t.Errorf("%s: toast %q, cell %v", name, h.a.toast, tab.grid.cur().Cur[tab.grid.col])
		}
	}
}

// A question that comes late is not answered by the keys typed for the screen below it.
func TestLateOverwriteQuestionIgnoresTypedKeys(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	path := filepath.Join(t.TempDir(), "out.txt")
	os.WriteFile(path, []byte("old"), 0o600)
	l := h.later(h.a.ifFree(func() tea.Cmd { return h.a.saveFile(path, textOf("new"), "saved") }, path))
	h.typeText("wh")
	l.land()
	h.typeText("y")
	h.a.settle(2 * time.Second)
	if b, _ := os.ReadFile(path); string(b) != "old" || len(h.a.overlays) != 1 {
		t.Fatalf("file %q, %d dialogs", b, len(h.a.overlays))
	}
	h.a.overlays[0].(*confirmDlg).armed = time.Time{}
	h.press("y")
	if b, _ := os.ReadFile(path); string(b) != "new" {
		t.Fatalf("after the answer: %q", b)
	}
}

func TestTextThrownAwayIsNotWritten(t *testing.T) {
	h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.Editor.AutoSaveQueries = false })
	h.connect()
	q0, _ := h.a.d.Queries.Save("", "daily", nil, "select 1")
	h.pump(h.a.ws().openSaved(q0))
	q := h.queryTab()
	q.ed.SetText("select 2")
	gate := make(chan struct{})
	h.a.behind("queries", func() { <-gate })
	h.later(q.vimEx("w", ""))
	q.ed.SetText("select 2 garbage")
	q.vimEx("q!", "")
	close(gate)
	h.a.settle(2 * time.Second)
	if got, _ := h.a.d.Queries.Read(q0.Path); got.SQL != "select 2" {
		t.Fatalf("file %q", got.SQL)
	}
}

// What was typed while a new saved query was being written follows it.
func TestNewSavedQueryIsLinkedWhileTyping(t *testing.T) {
	h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.Editor.AutoSaveQueries = true })
	h.connect()
	h.prefix("e")
	q := h.queryTab()
	q.ed.SetText("select 1")
	q.addToQueries()
	setField(t, h, "name", "daily")
	_, c := h.a.Update(keyMsg("enter")) // looks for the name first
	l := h.later(c)
	var save tea.Cmd
	select {
	case m := <-l.msgs:
		_, save = h.a.Update(m)
	case <-time.After(5 * time.Second):
		t.Fatal("no answer")
	}
	q.ed.SetText("select 12")
	h.pump(save)
	h.a.settle(2 * time.Second)
	qs, _ := h.a.d.Queries.List()
	if len(qs) != 1 || q.savedAs != qs[0].Path || qs[0].SQL != "select 12" {
		t.Fatalf("linked to %q, %+v", q.savedAs, qs)
	}
}

// Quitting, disconnecting and closing the others say what is lost: a confirmed change that is still being prepared.
func TestLeavingWhileAChangeIsPrepared(t *testing.T) {
	h, s, tab := slowHarness(t, nil)
	defer close(s.gate)
	tab.grid.DiscardPending()
	w := h.a.ws()
	h.later(w.sb.databaseAdmin(db.OpCreateDatabase, "x", nil, "done"))
	if w.unsent() == "" {
		t.Fatal("nothing is being prepared")
	}
	h.run("quit")
	if h.a.quit || len(h.a.overlays) != 1 {
		t.Fatal("quit without a word")
	}
	h.want("has not been sent yet")
	h.a.overlays = nil
	h.run("disconnect")
	h.want("has not been sent yet")
}

// Quitting asks while something is being saved, and what was not saved is told at the end.
func TestQuitWhileSaving(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // the end waits seconds for a.sql
		defer time.Sleep(time.Minute) // a bubble ends when the timers the pump left have
		h := newHarness(t, nil)
		h.connect()
		gate := make(chan struct{})
		defer close(gate)
		h.later(h.a.offWrite("", "a.sql", func() error { <-gate; return nil }, func(error) tea.Cmd { return nil }))
		h.run("quit")
		if h.a.quit {
			t.Fatal("quit without a word")
		}
		h.want("a.sql")
		h.a.overlays = nil
		h.later(h.a.offWrite("", "b.sql", func() error { return errors.New("disk full") }, nil)) // its answer comes after the end
		h.pump(h.a.offWrite("", "c.sql", func() error { return errors.New("shown") }, func(error) tea.Cmd { return nil }))
		lost := h.a.End()
		if !slices.Equal(lost, []string{"not saved: a.sql: it took too long", "not saved: b.sql: disk full"}) {
			t.Fatalf("told at the end: %q", lost)
		}
	})
}

// A panic beside the loop is an error on it, not the end of the program.
func TestPanicOffTheLoop(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	h := newHarness(t, nil)
	h.connect()
	var got error
	h.pump(h.a.offLoop("k", func() error { panic("boom") }, func(err error) tea.Cmd { got = err; return nil }))
	if got == nil || !strings.Contains(got.Error(), "internal error: boom") {
		t.Fatalf("error %v", got)
	}
	h.a.behind("k", func() { panic("boom") })
	h.pump(h.a.offLoop("k", func() error { return nil }, func(err error) tea.Cmd { got = err; return nil }))
	if got != nil {
		t.Fatal("the queue stands still after a panic")
	}
	h.pump(h.a.ws().planExec(func(db.Session) ([]db.Statement, error) { panic("plan") }, nil))
	h.want("internal error: plan")
	if h.a.ws().plan != nil {
		t.Fatal("still preparing")
	}
	h.a.settle(time.Second)
	if n := h.a.atWork.Load(); n != 0 {
		t.Fatalf("%d still counted", n)
	}
}
