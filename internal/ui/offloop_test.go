package ui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/db"
)

// later runs cmd beside the test and hands its messages in when land is called: the disk or network folder is slow.
type later struct {
	h    *harness
	msgs chan tea.Msg
}

func (h *harness) later(cmd tea.Cmd) *later {
	o := h.launch(cmd)
	return &later{h, o.msgs}
}

// land hands in the next message.
func (l *later) land() {
	l.h.t.Helper()
	select {
	case m := <-l.msgs:
		_, c := l.h.a.Update(m)
		l.h.pump(c)
	case <-time.After(5 * time.Second):
		l.h.t.Fatal("nothing came back")
	}
}

func TestOffLoopKeepsTheOrderOfOneFile(t *testing.T) {
	h := newHarness(t, nil)
	gate := make(chan struct{})
	var did []string // written by one goroutine after the other
	first := h.later(h.a.offLoop("f", func() error { <-gate; did = append(did, "first"); return nil }, func(error) tea.Cmd { return nil }))
	second := h.later(h.a.offLoop("f", func() error { did = append(did, "second"); return errors.New("full") }, func(err error) tea.Cmd {
		if err == nil || err.Error() != "full" {
			t.Errorf("error %v", err)
		}
		return nil
	}))
	if h.a.atWork.Load() != 2 {
		t.Fatalf("quitting would wait for %d", h.a.atWork.Load())
	}
	close(gate)
	first.land()
	second.land()
	if !slices.Equal(did, []string{"first", "second"}) {
		t.Fatalf("order %v", did)
	}
	h.a.settle(time.Second)
	if h.a.atWork.Load() != 0 {
		t.Fatal("still counted as running")
	}
}

// What is typed while an auto-save is on its way is saved after it, also when the tab is closed meanwhile.
func TestAutoSaveWhileASaveIsOnItsWay(t *testing.T) {
	for _, closed := range []bool{false, true} {
		h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.Editor.AutoSaveQueries = true })
		h.connect()
		nq, err := h.a.d.Queries.Save("", "daily", nil, "select 1")
		if err != nil {
			t.Fatal(err)
		}
		h.pump(h.a.ws().openSaved(nq))
		q := h.queryTab()
		gate := make(chan struct{})
		h.a.behind("queries", func() { <-gate }) // the folder is slow
		q.ed.SetText("select 12")
		one := h.later(q.autoSave())
		q.ed.SetText("select 123")
		if q.autoSave() != nil {
			t.Fatal("a second write started while the first is on its way")
		}
		if closed {
			q.Close()
		}
		close(gate)
		one.land()
		h.a.settle(3 * time.Second)
		if got, _ := h.a.d.Queries.Read(nq.Path); got.SQL != "select 123" {
			t.Fatalf("closed %v: the file has %q", closed, got.SQL)
		}
	}
}

func TestRenameKeepsWhatIsTypedMeanwhile(t *testing.T) {
	h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.Editor.AutoSaveQueries = true })
	h.connect()
	nq, _ := h.a.d.Queries.Save("", "daily", nil, "select 1")
	h.pump(h.a.ws().openSaved(nq))
	q := h.queryTab()
	gate := make(chan struct{})
	h.a.behind("queries", func() { <-gate })
	h.a.ws().sb.renameQuery(nq)
	setField(t, h, "name", "weekly")
	_, cmd := h.a.Update(keyMsg("enter"))
	l := h.later(cmd)
	q.ed.SetText("select 2")
	h.pump(q.autoSave())
	close(gate)
	l.land()
	h.a.settle(3 * time.Second)
	qs, _ := h.a.d.Queries.List()
	if len(qs) != 1 || qs[0].Name != "weekly" || qs[0].SQL != "select 2" {
		t.Fatalf("saved queries %+v", qs)
	}
}

// Saving the file of a tab that is being closed: typed on meanwhile, the tab asks again; a failed save keeps it open.
func TestSaveAndCloseWhileTyping(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	path := filepath.Join(t.TempDir(), "a.sql")
	os.WriteFile(path, []byte("select 1"), 0o600)
	h.pump(h.a.openSQLFile(path))
	q := h.queryTab()
	q.ed.SetText("select 2")
	gate := make(chan struct{})
	h.a.behind(path, func() { <-gate })
	h.run("close_tab")
	p := h.a.overlays[0].(*pickerDlg)
	l := h.later(p.onPick(p.items[0], false))
	h.a.overlays = nil
	q.ed.SetText("select 3")
	close(gate)
	l.land()
	if len(h.a.ws().tabs) != 1 || len(h.a.overlays) != 1 {
		t.Fatalf("%d tabs, %d dialogs:\n%s", len(h.a.ws().tabs), len(h.a.overlays), h.screen())
	}
	h.pickLabel("Save")
	if b, _ := os.ReadFile(path); string(b) != "select 3" || len(h.a.ws().tabs) != 0 {
		t.Fatalf("file %q, %d tabs", b, len(h.a.ws().tabs))
	}
}

// A form that checks a file: a second Enter does not submit twice, typing on or Esc ends the check, a refusal stays.
func TestFormChecksOffTheLoop(t *testing.T) {
	h := newHarness(t, nil)
	sent := 0
	open := func(err error) (gate chan struct{}, l *later) {
		gate, h.a.overlays = make(chan struct{}), nil
		f := newForm("Read", []formField{{Key: "path", Label: "File", Kind: fText, Value: "a"}}, func(map[string]string) tea.Cmd { sent++; return nil })
		f.verify = func(map[string]string) (func() error, func()) {
			return func() error { <-gate; return err }, func() {}
		}
		h.a.push(f)
		_, cmd := h.a.Update(keyMsg("enter"))
		_, cmd = h.a.Update(cmd())
		l = h.later(cmd)
		h.want("checking the file")
		return gate, l
	}
	gate, l := open(nil)
	if _, c := h.a.Update(keyMsg("enter")); c != nil {
		t.Fatal("a second Enter does something")
	}
	close(gate)
	l.land()
	if sent != 1 || len(h.a.overlays) != 0 {
		t.Fatalf("sent %d, %d dialogs", sent, len(h.a.overlays))
	}
	gate, l = open(nil)
	h.press("b")
	close(gate)
	l.land()
	if sent != 1 || len(h.a.overlays) != 1 {
		t.Fatalf("typed on: sent %d, %d dialogs", sent, len(h.a.overlays))
	}
	gate, l = open(nil)
	h.press("esc")
	close(gate)
	l.land()
	if sent != 1 || len(h.a.overlays) != 0 {
		t.Fatalf("esc: sent %d, %d dialogs", sent, len(h.a.overlays))
	}
	gate, l = open(errors.New("no such file"))
	close(gate)
	l.land()
	h.want("no such file")
	if sent != 1 || len(h.a.overlays) != 1 {
		t.Fatalf("refused: sent %d, %d dialogs", sent, len(h.a.overlays))
	}
}

// While the keychain is asked, no other change of the connections is saved over it, and a refusal leaves the list alone.
func TestConnectionsSaveOffTheLoop(t *testing.T) {
	h := newHarness(t, nil)
	next := append(slices.Clone(h.a.d.Conns), config.Connection{Name: "two", Driver: config.Postgres, Host: "h"})
	gate := make(chan struct{})
	var got error
	done := func(err error) tea.Cmd { got = err; return nil }
	l := h.later(h.a.storeConns(next, func() error { <-gate; return nil }, done))
	if err := h.a.saveConns(); !errors.Is(err, errConnsBusy) {
		t.Fatalf("a second save: %v", err)
	}
	close(gate)
	l.land()
	if got != nil || len(h.a.d.Conns) != 2 {
		t.Fatalf("%v, %d connections", got, len(h.a.d.Conns))
	}
	h.pump(h.a.storeConns(next[:1], func() error { return errors.New("keychain locked") }, done))
	if got == nil || len(h.a.d.Conns) != 2 || h.a.saveConns() != nil {
		t.Fatalf("refused: %v, %d connections", got, len(h.a.d.Conns))
	}
}

// closeStuck is a server that never answers the goodbye.
type closeStuck struct {
	*fakeSession
	gate chan struct{}
}

func (c *closeStuck) Close() error { <-c.gate; return nil }

func TestClosingAConnectionDoesNotWait(t *testing.T) {
	h := newHarness(t, nil)
	s := &closeStuck{h.fake, make(chan struct{})}
	defer close(s.gate)
	h.a.d.Connect = func(context.Context, config.Connection) (*Opened, error) { return &Opened{Sess: s}, nil }
	h.connect()
	h.prefix("e")
	q := h.queryTab()
	h.pump(q.togglePin())
	if len(h.fake.pins) != 1 {
		t.Fatal("not pinned")
	}
	h.fake.pins[0].stuck = s.gate // a statement of it waits for a lock
	start := time.Now()
	h.run("close_tab")
	h.a.ws().close()
	if d := time.Since(start); d > time.Second {
		t.Fatalf("closing took %s", d)
	}
}

// A file that takes its time (here a pipe nobody writes to yet) does not hold the keys, and lands where it was asked for.
func TestOpenFileOnASlowDisk(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	path := filepath.Join(t.TempDir(), "slow.sql")
	pipe(t, path)
	l := h.later(h.a.openSQLFile(path))
	h.prefix("e")
	h.typeText("typed")
	if h.queryTab().ed.Text() != "typed" {
		t.Fatal("the keys waited")
	}
	if err := os.WriteFile(path, []byte("select 42"), 0o600); err != nil {
		t.Fatal(err)
	}
	l.land()
	if q := h.queryTab(); q.ed.Text() != "select 42" || q.file != path {
		t.Fatalf("editor %q, file %q", q.ed.Text(), q.file)
	}
}

// A file read for a cell is not put into another one the cursor went to meanwhile.
func TestCellFileKeepsItsCell(t *testing.T) {
	h, _, tab := slowHarness(t, nil)
	tab.grid.DiscardPending()
	path := filepath.Join(t.TempDir(), "cell.txt")
	pipe(t, path)
	h.a.pickSetValue(tab.grid, setValueFile{})
	setField(t, h, "path", path)
	_, cmd := h.a.Update(keyMsg("enter"))
	l := h.later(cmd)
	tab.grid.row++
	os.WriteFile(path, []byte("xyz"), 0o600)
	l.land()
	h.want("cursor left its cell")
	if tab.grid.HasPending() {
		t.Fatal("a cell was changed")
	}
}

var _ db.Session = (*closeStuck)(nil)
