package ui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/db"
)

// lockWait is a server whose Apply waits for a lock: until a COMMIT or ROLLBACK runs, or until it is cancelled.
type lockWait struct {
	*fakeSession
	lock chan struct{}
}

func (l *lockWait) Apply(ctx context.Context, st []db.Statement) error {
	select {
	case <-l.lock:
		return l.fakeSession.Apply(ctx, st)
	case <-ctx.Done():
		return fmt.Errorf("update: %w", ctx.Err())
	}
}

func (l *lockWait) Pin(ctx context.Context) (db.Session, error) {
	p, err := l.fakeSession.Pin(ctx)
	return &lockHolder{p, l}, err
}

type lockHolder struct {
	db.Session
	l *lockWait
}

func (p *lockHolder) Exec(ctx context.Context, sql string, limit int) (*db.Result, error) {
	if db.TxVerb("postgres", sql) < 0 {
		close(p.l.lock)
	}
	return p.Session.Exec(ctx, sql, limit)
}

// blockedCommit has a transaction open in a SQL tab and an edit of customers on its way that waits for it.
func blockedCommit(t *testing.T) (h *harness, sql *queryTab, table *tableTab) {
	t.Helper()
	h = newHarness(t, nil)
	s := &lockWait{fakeSession: h.fake, lock: make(chan struct{})}
	h.a.d.Connect = func(context.Context, config.Connection) (*Opened, error) {
		return &Opened{Sess: s, Password: "pw"}, nil
	}
	table = editName(h)
	h.prefix("e")
	sql = h.queryTab()
	h.typeText("begin")
	h.prefix("alt+enter")
	if !sql.inTx {
		t.Fatalf("no transaction is open\n%s", h.screen())
	}
	w := h.a.ws()
	w.selectTab(indexOf(w.tabs, table))
	h.stuck = 1 // the Apply waits for the lock
	h.prefix("s")
	h.stuck = 0
	if !w.applying {
		t.Fatalf("nothing is being sent\n%s", h.screen())
	}
	return h, sql, table
}

func TestCommitThatWaitsLeavesTheOtherTabsUsable(t *testing.T) {
	h, sql, table := blockedCommit(t)
	w := h.a.ws()
	if got := w.waitsFor(); !strings.Contains(got, sql.name+" has an open transaction") {
		t.Errorf("the reason: %q", got)
	}
	before := table.grid.PendingRows()
	h.press("l", "e")
	h.want("still being sent")
	if table.grid.Editing() || table.grid.PendingRows() != before {
		t.Error("the table that is saved takes no edits")
	}
	h.prefix("R")
	h.want("still being sent")

	w.selectTab(indexOf(w.tabs, sql))
	h.press("ctrl+a")
	h.typeText("; rollback")
	if !strings.Contains(sql.ed.Text(), "rollback") {
		t.Fatalf("the SQL tab takes no text: %q", sql.ed.Text())
	}
	h.prefix("alt+enter")
	if sql.inTx || len(h.fake.pins) == 0 {
		t.Fatalf("the transaction is still open\n%s", h.screen())
	}
}

func TestCancelledCommitKeepsTheEdits(t *testing.T) {
	h, _, table := blockedCommit(t)
	w := h.a.ws()
	run := w.apply
	h.prefix("alt+x")
	if !run.stopped || !strings.Contains(h.a.toast, "cancelling") {
		t.Fatalf("not cancelled: %q", h.a.toast)
	}
	h.pump(w.handle(wsMsg{ws: w.id, tab: -2, gen: w.gen, msg: applyDoneMsg{err: fmt.Errorf("update: %w", context.Canceled), atomic: true}}))
	if w.applying || len(h.a.overlays) != 0 || !strings.Contains(h.a.toast, "nothing was saved") {
		t.Errorf("applying %v, %d dialogs, toast %q", w.applying, len(h.a.overlays), h.a.toast)
	}
	if !table.grid.HasPending() {
		t.Error("the edits are gone")
	}
}

// Off a transaction a cancel leaves a part behind, so it is asked, and what is left is told.
func TestCancelOfABatchThatIsNotAtomic(t *testing.T) {
	h, _, _ := blockedCommit(t)
	w := h.a.ws()
	run := w.apply
	run.atomic = false
	h.prefix("alt+x")
	h.want("What the server has already done of it stays")
	if run.stopped {
		t.Fatal("stopped before the answer")
	}
	h.press("y")
	if !run.stopped {
		t.Fatal("not stopped")
	}
	h.pump(w.handle(wsMsg{ws: w.id, tab: -2, gen: w.gen, msg: applyDoneMsg{err: errors.New("context canceled")}}))
	h.want("may have been applied")
}

// #842: a tab whose edits are on their way to the server is not closed, and nothing says that they are lost.
func TestNothingClosesTheTabThatIsSent(t *testing.T) {
	h, sql, table := blockedCommit(t)
	w := h.a.ws()
	n, pending := len(w.tabs), table.grid.PendingRows()
	for name, act := range map[string]func(){
		"close":      func() { h.run("close_tab") },
		"close all":  func() { h.run("close_all_tabs") },
		"reload":     func() { h.run("reload") },
		"reload tab": func() { h.run("reload_tab") },
		"sort":       func() { h.press("s") },
		"filter":     func() { h.pump(table.applyFilters()) },
		"import": func() {
			h.pump(w.askLosing(w.tablesOf(table.ref), func(func()) tea.Cmd { t.Error("the import ran"); return nil }))
		},
		"database":   func() { h.pump(w.openDatabase("other")) },
		"disconnect": func() { h.run("disconnect") },
		"rename": func() {
			h.pump(w.sb.renameDialog(table.ref))
			h.typeText("2")
			h.press("enter")
		},
		"truncate": func() { h.run("truncate") },
		"discard":  func() { h.run("discard") },
		"bulk update": func() {
			h.pump(w.previewStatements("x", nil, []db.Statement{{Text: "UPDATE t SET a = 1"}}, nil))
			h.press("enter")
		},
	} {
		h.a.toast = ""
		act()
		if !strings.Contains(h.a.toast, "a change is still being sent") || len(h.a.overlays) > 0 || len(w.tabs) != n || table.grid.PendingRows() != pending {
			t.Errorf("%s: says %q, %d dialogs, %d tabs, %d pending", name, h.a.toast, len(h.a.overlays), len(w.tabs), table.grid.PendingRows())
		}
	}
	if w.unsaved() != 0 {
		t.Error("the edits count as lost")
	}
	w.selectTab(indexOf(w.tabs, sql)) // another tab can be closed
	h.run("close_tab")
	h.want("Close it and roll back?")
}
