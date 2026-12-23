package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/ui"
)

// A page that cancels closes its request; it still learns that its write is saved, or may be.
func TestLateAnswerOfACancelledRun(t *testing.T) {
	e, rf := richEnv(t, nil)
	p := "/api/sessions/" + e.open()
	started := make(chan struct{})
	var answer error
	rf.late = func(ctx context.Context, _ string) (*db.Result, error) {
		close(started)
		<-ctx.Done()
		return &db.Result{Affected: 1}, answer
	}
	for _, c := range []struct {
		path, stmt string
		err        error
		want       string
	}{
		{"/exec", "UPDATE late SET a = 1", nil, "what it changed is saved"},
		{"/exec/stream", "UPDATE late SET a = 1", nil, "what it changed is saved"},
		{"/exec", "UPDATE late SET a = 1", db.Unconfirmed(context.Canceled), "may have been saved"},
		{"/exec", "UPDATE late SET a = 1", errors.New("canceled by the server"), ""},
		{"/exec", "SELECT 1 FROM late", nil, ""},
	} {
		started, answer = make(chan struct{}), c.err
		ctx, cancel := context.WithCancel(context.Background())
		body, _ := json.Marshal(map[string]any{"text": c.stmt, "tab": "q1", "confirmed": true})
		req, _ := http.NewRequestWithContext(ctx, "POST", e.srv.URL+p+c.path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer tok")
		over := make(chan struct{})
		go func() {
			defer close(over)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				resp.Body.Close()
			}
		}()
		<-started
		cancel()
		<-over
		if got := e.ok("GET", p+"/exec/late?tab=q1", nil)["note"].(string); (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s %s (%v): %q", c.path, c.stmt, c.err, got)
		}
	}
	if got := e.ok("GET", p+"/exec/late?tab=q1", nil)["note"]; got != "" {
		t.Errorf("asked twice: %q", got)
	}
}

// cancelled runs a script and closes its request when the statement that names "late" has started; let it go with the result.
func (e *env) cancelled(rf *richFake, path string, body map[string]any) (release func()) {
	e.t.Helper()
	started, hold := make(chan struct{}), make(chan struct{})
	rf.late = func(ctx context.Context, _ string) (*db.Result, error) {
		close(started)
		<-ctx.Done() // the server has seen the closed request
		<-hold
		return nil, context.Canceled
	}
	ctx, cancel := context.WithCancel(context.Background())
	body["confirmed"] = true
	b, _ := json.Marshal(body)
	req, _ := http.NewRequestWithContext(ctx, "POST", e.srv.URL+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer tok")
	over := make(chan struct{})
	go func() {
		defer close(over)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			io.Copy(io.Discard, resp.Body) // a stream answers before the script is over
			resp.Body.Close()
		}
	}()
	<-started
	cancel()
	<-over
	return func() { close(hold) }
}

// The note says what the statements before the cancelled one saved, also of a script that is answered as a summary.
func TestLateNoteCountsWhatWasSavedBefore(t *testing.T) {
	const one, two = "A statement had finished before the cancel", "2 statements had finished before the cancel"
	for _, c := range []struct{ script, want string }{
		{"UPDATE a SET b = 1; SELECT 1 FROM late", one},
		{"UPDATE a SET b = 1; UPDATE a SET b = 2; UPDATE late SET b = 3", two},
		{"SELECT 1; SELECT 1 FROM late", ""},
		{strings.Repeat("SELECT 1;", summarizeOver) + "UPDATE a SET b = 1; UPDATE late SET b = 2", one},
	} {
		for _, path := range []string{"/exec", "/exec/stream"} {
			e, rf := richEnv(t, nil)
			p := "/api/sessions/" + e.open()
			e.cancelled(rf, p+path, map[string]any{"text": c.script, "tab": "q1", "run": "r1"})()
			if got := e.ok("GET", p+"/exec/late?run=r1", nil)["note"].(string); (c.want == "") != (got == "") || !strings.HasPrefix(got, c.want) {
				t.Errorf("%s …%s: %q", path, c.script[max(0, len(c.script)-70):], got)
			}
		}
	}
}

// Two runs of one tab, the second started before the first is over: each has its own note.
func TestLateNoteBelongsToItsRun(t *testing.T) {
	e, rf := richEnv(t, nil)
	p := "/api/sessions/" + e.open()
	release := e.cancelled(rf, p+"/exec", map[string]any{"text": "UPDATE a SET b = 1; UPDATE late SET b = 2", "tab": "q1", "run": "A"})
	e.cancelled(rf, p+"/exec", map[string]any{"text": "SELECT 1 FROM late", "tab": "q1", "run": "B"})()
	release()
	if got := e.ok("GET", p+"/exec/late?run=B", nil)["note"]; got != "" {
		t.Errorf("B has a note of A: %q", got)
	}
	if got := e.ok("GET", p+"/exec/late?run=A", nil)["note"].(string); !strings.Contains(got, "finished before the cancel") {
		t.Errorf("A lost its note: %q", got)
	}
}

// A cancel between two statements hits none of them; the first one is saved all the same.
func TestLateNoteOfACancelBetweenStatements(t *testing.T) {
	ss := &session{o: &ui.Opened{Sess: &fakeSess{}}}
	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequestWithContext(ctx, "POST", "/", nil)
	run := execRun{name: "r1"}
	over := ss.startRun(r, &run)
	ss.noteLate(r, ss.o.Sess, run, "UPDATE a SET b = 1", nil)
	cancel()
	over()
	got, err := (&Server{}).execLate(ss, httptest.NewRequest("GET", "/?run=r1", nil))
	if note := got.(map[string]string)["note"]; err != nil || !strings.HasPrefix(note, "A statement had finished before the cancel") {
		t.Errorf("%q %v", note, err)
	}
}
