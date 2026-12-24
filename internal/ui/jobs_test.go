package ui

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/backup"
	"manydb/internal/db"
)

func TestM15JobsCentre(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	w := h.a.ws()
	w.jobFile = filepath.Join(t.TempDir(), "out.csv")
	cmd := w.job("export out.csv", func(ctx context.Context, _ db.Session, report func(func() tea.Cmd)) error {
		<-ctx.Done() // runs until stopped
		return ctx.Err()
	}, func() (string, tea.Cmd) { return "done", nil })
	h.a.run("jobs")
	h.want("Background jobs")
	h.want("export out.csv")
	h.want("running")
	h.want("out.csv") // the selected row shows the file
	if len(w.jobs) != 1 || w.jobs[0].kind != "export" || w.jobs[0].file == "" {
		t.Fatalf("jobs: %+v", w.jobs)
	}
	h.press("s") // stop
	h.pump(cmd)  // the job's goroutine reports back
	if !w.jobs[0].done || !w.jobs[0].stopped {
		t.Fatalf("job not stopped: %+v", w.jobs[0])
	}
	h.want("stopped")
	h.press("d") // dismiss
	if len(w.jobs) != 0 {
		t.Errorf("dismiss left %d jobs", len(w.jobs))
	}
	h.want("no jobs yet")
}

func TestM15JobKinds(t *testing.T) {
	for label, kind := range map[string]string{"export a.csv": "export", "import b": "import", "backup x": "backup", "restore x": "restore", "search foo": "search", "schema diff": "diff", "data diff": "diff"} {
		if got := jobKind(label); got != kind {
			t.Errorf("jobKind(%q) = %q, want %q", label, got, kind)
		}
	}
}

func TestM15FinishSignalsOnlyWhenBlurred(t *testing.T) {
	h := newHarness(t, nil)
	if h.a.finishSignal("x") != nil {
		t.Fatal("a focused terminal needs no signal")
	}
	h.a.Update(tea.BlurMsg{})
	cmd := h.a.finishSignal("shop export a.csv: finished")
	if cmd == nil {
		t.Fatal("blurred: expected a signal")
	}
	raw, ok := cmd().(tea.RawMsg)
	if !ok {
		t.Fatalf("not a raw write: %T", cmd())
	}
	s, _ := raw.Msg.(string)
	for _, want := range []string{"\a", "\x1b]9;shop export a.csv: finished\x07", "\x1b]777;notify;manydb;shop export a.csv: finished\x07"} {
		if !strings.Contains(s, want) {
			t.Errorf("signal lacks %q: %q", want, s)
		}
	}
	h.a.Update(tea.FocusMsg{})
	if h.a.finishSignal("x") != nil {
		t.Error("focused again: no signal")
	}
}

func TestAStoppedJobSaysWhatStays(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	w := h.a.ws()
	h.pump(w.job("import a.csv", func(context.Context, db.Session, func(func() tea.Cmd)) error {
		w.jobCancel()
		return errors.New("stopped (rolled back, no rows were imported)")
	}, nil))
	h.want("import a.csv: stopped (rolled back")
	if s := w.jobs[0].status(""); s != "■ stopped (rolled back, no rows were imported)" {
		t.Error(s)
	}
}

// #994: the list cuts the reason of a failed job; Enter opens all of it with what the tool printed, and c copies it.
func TestAFailedJobShowsItsWholeMessage(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.size(80, 24)
	w := h.a.ws()
	why := "row 7: the value of \"price\" is not a number, " + strings.Repeat("and more of the reason ", 8) + "END-OF-REASON\nDETAIL: a second\tline"
	h.pump(w.job("import a.csv", func(context.Context, db.Session, func(func() tea.Cmd)) error { return errors.New(why) }, nil))
	h.a.run("jobs")
	_, y := h.at("✗ row 7")
	if row := strings.Split(h.screen(), "\n")[y]; !strings.Contains(row, "…") || strings.Contains(row, "END-OF-REASON") {
		t.Errorf("the cut row does not show that it is cut: %q", row)
	}
	h.want("↵  message")
	h.fits("jobs")
	h.press("enter")
	h.want("END-OF-REASON")
	h.want("DETAIL: a second  line")
	h.fits("message")
	h.press("esc")
	h.want("Background jobs") // back in the list

	out := &backup.Output{}
	for i := 1; i <= 6000; i++ {
		out.Add(fmt.Sprintf("line %d", i))
	}
	out.Add("✗ exit status 1")
	w.jobs = []*jobEntry{{kind: "restore", title: "restore a.sql", done: true, err: errors.New("exit status 1"), out: out}}
	h.press("enter")
	h.want("exit status 1")
	h.want("Output:")
	h.want("line 1")
	h.press("G")
	h.want("line 6000")
	h.wantNot("✗ exit status 1") // it stands on top
	got := w.jobs[0].message()
	if len(got) != 3+backup.KeepFirst+1+backup.KeepLast-1 {
		t.Errorf("%d lines", len(got))
	}
	h.press("c")
	h.want("copied the message")

	w.jobs = []*jobEntry{{kind: "export", title: "export a.csv", done: true}} // nothing to read: Enter is the menu, which says so
	if _, y := h.at("✓ done in"); strings.Contains(strings.Split(h.screen(), "\n")[y], "…") {
		t.Errorf("a row that fits is marked as cut:\n%s", h.screen())
	}
	h.press("enter")
	h.want("Show message")
	h.press("down", "enter")
	h.want("export a.csv has no message")
}
