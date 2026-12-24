package ui

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/db"
)

// slowPlan is a server that plans only once the gate is open, as an engine that has to read the rows first.
type slowPlan struct {
	*fakeSession
	gate  chan struct{}
	calls atomic.Int64
	fail  error
}

func (s *slowPlan) wait() { s.calls.Add(1); <-s.gate }

func (s *slowPlan) Plan(ch []db.Change) ([]db.Statement, error) {
	s.wait()
	if s.fail != nil {
		return nil, s.fail
	}
	return s.fakeSession.Plan(ch)
}

func (s *slowPlan) PlanTable(old, new *db.TableDef) ([]db.Statement, error) {
	s.wait()
	return s.fakeSession.PlanTable(old, new)
}

func (s *slowPlan) PlanAdmin(op db.AdminOp, ref db.ObjRef, opts map[string]string) ([]db.Statement, error) {
	s.wait()
	return s.fakeSession.PlanAdmin(op, ref, opts)
}

// onItsWay is what a command still has to say: pump gives up on a command that is slow, this keeps it.
type onItsWay struct {
	h    *harness
	msgs chan tea.Msg
}

func (h *harness) launch(cmd tea.Cmd) *onItsWay {
	o := &onItsWay{h: h, msgs: make(chan tea.Msg, 64)}
	var run func(c tea.Cmd)
	run = func(c tea.Cmd) {
		if c == nil {
			return
		}
		go func() {
			m := c()
			if b, ok := m.(tea.BatchMsg); ok {
				for _, x := range b {
					run(x)
				}
				return
			}
			o.msgs <- m
		}()
	}
	run(cmd)
	return o
}

// land waits for the planned statements and hands them to the app.
func (o *onItsWay) land() {
	o.h.t.Helper()
	for end := time.After(5 * time.Second); ; {
		select {
		case m := <-o.msgs:
			if wm, ok := m.(wsMsg); ok {
				if _, ok := wm.msg.(plannedMsg); ok {
					_, c := o.h.a.Update(m)
					o.h.pump(c)
					return
				}
			}
		case <-end:
			o.h.t.Fatal("no statements came back")
		}
	}
}

// slowHarness has customers open with the unsent edit "AnnXX", on a server whose plans wait for the gate.
func slowHarness(t *testing.T, mutate func(*config.Connection, *config.Config)) (*harness, *slowPlan, *tableTab) {
	t.Helper()
	h := newHarness(t, mutate)
	s := &slowPlan{fakeSession: h.fake, gate: make(chan struct{})}
	h.a.d.Connect = func(context.Context, config.Connection) (*Opened, error) {
		return &Opened{Sess: s, Password: "pw"}, nil
	}
	return h, s, editName(h)
}

func (h *harness) sent() (out []string) {
	h.fake.mu.Lock()
	defer h.fake.mu.Unlock()
	for _, b := range h.fake.applied {
		for _, s := range b {
			out = append(out, s.Shown())
		}
	}
	return out
}

func (h *harness) wantSent(n int, parts ...string) {
	h.t.Helper()
	got := h.sent()
	if len(got) != n {
		h.t.Fatalf("sent %q, want %d statement(s)\n%s", got, n, h.screen())
	}
	for _, p := range parts {
		if !strings.Contains(strings.Join(got, "\n"), p) {
			h.t.Fatalf("sent %q, want %q in it", got, p)
		}
	}
}

func (h *harness) wantPending(tab *tableTab, want bool) {
	h.t.Helper()
	if tab.grid.HasPending() != want {
		h.t.Fatalf("pending edits: %v, want %v\n%s", !want, want, h.screen())
	}
}

// The keys go on while the server is asked: neither commit nor preview waits for it.
func TestPlanDoesNotHoldTheScreen(t *testing.T) {
	for _, what := range []string{"commit", "preview"} {
		h, s, tab := slowHarness(t, nil)
		start := time.Now()
		way := h.launch(h.a.run(what))
		h.press("down", "down")
		if d := time.Since(start); d > time.Second {
			t.Fatalf("%s: the keys took %v", what, d)
		}
		if tab.grid.row != 2 {
			t.Fatalf("%s: the cursor is on row %d", what, tab.grid.row)
		}
		h.wantSent(0)
		close(s.gate)
		way.land()
		if what == "commit" { // moving about is no edit
			h.wantSent(1, "AnnXX")
			h.wantPending(tab, false)
			continue
		}
		h.want("Preview: 1 statement(s)")
		h.wantSent(0)
	}
}

func TestSlowPlanSaysSo(t *testing.T) {
	h, _, _ := slowHarness(t, nil)
	h.wait, h.stuck = 2*planSlow, 1
	h.run("commit")
	h.want("preparing the statements…")
}

// Edits made while the statements are on their way were in nobody's mind when commit was pressed: nothing is sent, all are kept.
func TestEditWhilePlanning(t *testing.T) {
	for _, what := range []string{"commit", "preview"} {
		for _, open := range []bool{false, true} {
			h, s, tab := slowHarness(t, nil)
			way := h.launch(h.a.run(what))
			h.press("down", "e")
			h.typeText("YY")
			if !open {
				h.press("enter")
			}
			close(s.gate)
			way.land()
			h.wantSent(0)
			h.wantPending(tab, true)
			if len(h.a.overlays) > 0 && !open {
				t.Fatalf("%s: a preview of the old edits:\n%s", what, h.screen())
			}
			if what == "commit" {
				h.want("nothing was sent")
			}
			h.press("esc", "enter")
			h.press("esc")
		}
	}
	h, s, _ := slowHarness(t, nil)
	way := h.launch(h.a.run("commit"))
	h.press("down", "e")
	h.typeText("YY")
	h.press("enter")
	close(s.gate)
	way.land()
	h.run("commit")
	h.wantSent(2, "AnnXX", "BobYY")
}

func TestDiscardWhilePlanning(t *testing.T) {
	h, s, tab := slowHarness(t, nil)
	way := h.launch(h.a.run("commit"))
	h.run("discard")
	h.want("the commit was not sent")
	close(s.gate)
	way.land()
	h.wantSent(0)
	h.wantPending(tab, false)
	h.press("e") // the same edit again: the old answer must not commit it
	h.typeText("XX")
	h.press("enter")
	h.wantSent(0)
	h.wantPending(tab, true)
}

func TestSecondCommitWhilePlanning(t *testing.T) {
	h, s, tab := slowHarness(t, nil)
	way := h.launch(h.a.run("commit"))
	h.run("commit")
	h.want("still being prepared")
	h.run("preview")
	h.want("still being prepared")
	close(s.gate)
	way.land()
	h.wantSent(1, "AnnXX")
	h.wantPending(tab, false)
	if n := s.calls.Load(); n != 1 {
		t.Errorf("planned %d times", n)
	}
}

func TestCloseTabWhilePlanning(t *testing.T) {
	h, s, _ := slowHarness(t, nil)
	way := h.launch(h.a.run("commit"))
	h.run("close_tab")
	h.want("has not been sent yet")
	h.press("y")
	if len(h.a.ws().tabs) != 0 {
		t.Fatalf("still open:\n%s", h.screen())
	}
	close(s.gate)
	way.land()
	h.wantSent(0)

	// staying: the answer that came meanwhile goes on once the question is answered
	h, s, tab := slowHarness(t, nil)
	way = h.launch(h.a.run("commit"))
	h.run("close_tab")
	close(s.gate)
	way.land()
	h.wantSent(0)
	h.press("esc")
	h.wantSent(1, "AnnXX")
	h.wantPending(tab, false)
}

func TestSwitchDatabaseWhilePlanning(t *testing.T) {
	h, s, tab := slowHarness(t, nil)
	way := h.launch(h.a.run("commit"))
	h.pump(h.a.ws().openDatabase("other"))
	h.want("still running")
	if s.CurrentDatabase() != "shop" {
		t.Fatal("switched")
	}
	s.UseDatabase(context.Background(), "other") // and whatever else moves the connection
	close(s.gate)
	way.land()
	h.wantSent(0)
	h.want("prepared on shop, and the connection is on other now")
	h.wantPending(tab, true)
}

// The database changes while the preview is read: Enter sends nothing.
func TestSwitchDatabaseUnderPreview(t *testing.T) {
	h, s, tab := slowHarness(t, nil)
	close(s.gate)
	h.run("preview")
	h.want("Preview: 1 statement(s)")
	s.UseDatabase(context.Background(), "other")
	h.press("enter")
	h.want("nothing was sent")
	h.wantSent(0)
	h.wantPending(tab, true)
}

func TestReconnectWhilePlanning(t *testing.T) {
	h, s, tab := slowHarness(t, nil)
	fresh := &slowPlan{fakeSession: h.fake, gate: make(chan struct{})}
	close(fresh.gate)
	w := h.a.ws()
	way := h.launch(h.a.run("commit"))
	h.pump(func() tea.Msg {
		return reconnectedMsg{ws: w.id, o: &Opened{Sess: fresh}, on: [2]string{"shop", "public"}}
	})
	h.want("was not sent")
	close(s.gate)
	way.land()
	h.wantSent(0)
	h.wantPending(tab, true)
	h.run("commit")
	h.wantSent(1, "AnnXX")

	h, s, tab = slowHarness(t, nil) // the attempt is still on its way when the statements come back
	way = h.launch(h.a.run("commit"))
	h.a.ws().reconnCancel = func() {}
	close(s.gate)
	way.land()
	h.want("nothing was sent")
	h.wantSent(0)
	h.wantPending(tab, true)
}

func TestQuitWhilePlanning(t *testing.T) {
	h, s, _ := slowHarness(t, nil)
	way := h.launch(h.a.run("commit"))
	h.run("quit")
	h.want("A commit has not been sent yet. Quit anyway?")
	close(s.gate)
	way.land()
	h.wantSent(0) // the question is open
	h.press("y")
	if !h.a.quit {
		t.Fatalf("still here:\n%s", h.screen())
	}
	h.wantSent(0)
}

func TestCancelWhilePlanning(t *testing.T) {
	h, s, tab := slowHarness(t, nil)
	way := h.launch(h.a.run("commit"))
	h.run("cancel_query")
	h.want("cancelled: nothing was sent")
	close(s.gate)
	way.land()
	h.wantSent(0)
	h.wantPending(tab, true)
	h.run("commit")
	h.wantSent(1, "AnnXX")
}

func TestReloadWhilePlanning(t *testing.T) {
	h, s, tab := slowHarness(t, nil)
	way := h.launch(h.a.run("commit"))
	tab.load() // on its way: the rows on screen are about to be replaced
	close(s.gate)
	way.land()
	h.want("nothing was sent: the table is still loading")
	h.wantSent(0)
}

func TestPlanFails(t *testing.T) {
	h, s, tab := slowHarness(t, nil)
	s.fail = errors.New("the row is gone")
	close(s.gate)
	h.run("commit")
	h.want("the row is gone")
	h.wantSent(0)
	h.wantPending(tab, true)
	if h.a.ws().busy() {
		t.Error("still busy")
	}
}

// What the preview showed is what Enter sends, also when another tab is in front by then.
func TestPreviewSendsWhatItShowed(t *testing.T) {
	h, s, tab := slowHarness(t, nil)
	way := h.launch(h.a.run("preview"))
	h.prefix("e") // a new editor tab
	close(s.gate)
	way.land()
	h.want("AnnXX")
	h.press("enter") // meant for the editor that was in front: ignored
	h.wantSent(0)
	h.a.overlays[0].(*textViewDlg).armed = time.Time{}
	h.press("enter")
	h.wantSent(1, "AnnXX")
	h.wantPending(tab, false)
}

// The safe-mode question asked late does not take a key that was typed for the grid.
func TestLateQuestionIgnoresStrayKeys(t *testing.T) {
	h, s, _ := slowHarness(t, func(c *config.Connection, _ *config.Config) { c.SafeMode = "alert1" })
	way := h.launch(h.a.run("commit"))
	h.press("down")
	close(s.gate)
	way.land()
	h.want("send to the server?")
	h.press("enter", "y")
	h.wantSent(0)
	h.a.overlays[0].(*confirmDlg).armed = time.Time{}
	h.press("y")
	h.wantSent(1, "AnnXX")
}

// Another connection is on screen when the statements come: the question waits, and is asked about the right one.
func TestPlanOfAnotherWorkspace(t *testing.T) {
	h, s, _ := slowHarness(t, func(c *config.Connection, _ *config.Config) { c.SafeMode = "alert1" })
	w := h.a.ws()
	way := h.launch(h.a.run("commit"))
	h.a.inWS = false
	close(s.gate)
	way.land()
	if len(h.a.overlays) > 0 {
		t.Fatalf("asked over another screen:\n%s", h.screen())
	}
	s.UseDatabase(context.Background(), "other") // moved while the question waited
	w.shown = "other"
	h.a.inWS = true
	h.press("down")
	h.want("send to the server?")
	h.a.overlays[0].(*confirmDlg).armed = time.Time{}
	h.press("y")
	h.want("nothing was sent")
	h.wantSent(0)
}

func TestStructureAndAdminPlanOffTheLoop(t *testing.T) {
	h, s, _ := slowHarness(t, nil)
	h.run("discard")
	start := time.Now()
	way := h.launch(h.a.ws().sb.databaseAdmin(db.OpCreateDatabase, "b2", nil, "created"))
	h.press("down")
	if d := time.Since(start); d > time.Second {
		t.Fatalf("the keys took %v", d)
	}
	close(s.gate)
	way.land()
	h.wantSent(1, "b2")
}

// A script that switches the shared database, or holds it elsewhere until it comes back, and a commit do not mix: asked
// before the planning, when the plan comes back, and before what a preview showed is sent.
func TestPlanWhileAScriptSwitchesTheDatabase(t *testing.T) {
	use := db.Stmt{Text: "USE other"}
	for name, switching := range map[string]func(*harness, *slowPlan, *queryTab){
		"under way": func(_ *harness, _ *slowPlan, q *queryTab) { q.at = use },
		"to come":   func(_ *harness, _ *slowPlan, q *queryTab) { q.queue = []db.Stmt{use} },
		"elsewhere": func(h *harness, s *slowPlan, q *queryTab) {
			s.UseDatabase(context.Background(), "other")
			h.a.ws().leave(q)
		},
		"back, not over": func(h *harness, _ *slowPlan, q *queryTab) { h.a.ws().leave(q) },
	} {
		t.Run(name, func(t *testing.T) {
			setup := func() (*harness, *slowPlan, *tableTab, func()) {
				h, s, tab := slowHarness(t, nil)
				return h, s, tab, func() {
					q := newQueryTab(h.a.ws(), h.a.ws().newID())
					q.running, q.shares = true, true
					h.a.ws().tabs = append(h.a.ws().tabs, q)
					switching(h, s, q)
				}
			}
			refused := func(h *harness, tab *tableTab) {
				t.Helper()
				if !strings.Contains(h.a.toast, "script") || h.a.ws().plan != nil {
					t.Errorf("toast %q, still preparing %v", h.a.toast, h.a.ws().plan != nil)
				}
				h.wantSent(0)
				h.wantPending(tab, true)
			}

			h, s, tab, script := setup()
			close(s.gate)
			script()
			for _, action := range []string{"commit", "preview"} {
				h.a.toast = ""
				h.run(action)
				refused(h, tab)
			}
			h.a.toast = ""
			h.pump(h.a.ws().sb.databaseAdmin(db.OpCreateDatabase, "b2", nil, "created"))
			refused(h, tab)

			for _, action := range []string{"commit", "preview"} {
				h, s, tab, script = setup()
				way := h.launch(h.a.run(action))
				script()
				close(s.gate)
				way.land()
				refused(h, tab)
			}

			h, s, tab, script = setup()
			close(s.gate)
			h.run("preview")
			h.want("Preview: 1 statement(s)")
			script()
			h.press("enter")
			refused(h, tab)
		})
	}
}

func TestSameEdits(t *testing.T) {
	a := func(v any) []db.Change { return []db.Change{{Set: []db.KeyVal{{Col: "a", Val: v}}}} }
	if !sameEdits(a(math.NaN()), a(math.NaN())) || !sameEdits(a([]byte{1}), a([]byte{1})) {
		t.Error("equal edits differ")
	}
	if sameEdits(a("1"), a(1)) || sameEdits(a([]byte{1}), a([]byte{2})) || sameEdits(a(nil), a("")) {
		t.Error("other edits pass as the same")
	}
}
