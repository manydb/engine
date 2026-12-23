package web

import (
	"context"
	"testing"

	"manydb/internal/db"
)

// waiting is a session whose Apply waits, as for a lock, until it is let go or cancelled.
type waiting struct {
	*fakeSess
	began, free chan struct{}
}

func (w *waiting) Apply(ctx context.Context, _ []db.Statement) error {
	w.began <- struct{}{}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-w.free:
		return nil
	}
}

// manydb/web#235: the browser can stop a change that is being sent, and /apply says what became of it.
func TestApplyCancel(t *testing.T) {
	e := newEnv(t, "")
	id := e.open()
	ss := e.s.sessions[id]
	w := &waiting{fakeSess: e.fake, began: make(chan struct{}), free: make(chan struct{})}
	ss.o.Sess = w
	type answer struct {
		code int
		out  map[string]any
	}
	send := func(stmt string) (string, chan answer) {
		p, err := ss.storePlan([]db.Statement{{Text: stmt}}, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		pid, done := p.(map[string]any)["planId"].(string), make(chan answer, 1)
		go func() {
			code, out := e.call("POST", "/api/sessions/"+id+"/apply", map[string]any{"planId": pid, "confirmed": true}, "tok")
			done <- answer{code, out}
		}()
		<-w.began
		return pid, done
	}
	cancel := func(pid string, confirmed bool) (int, map[string]any) {
		return e.call("POST", "/api/sessions/"+id+"/apply/cancel", map[string]any{"planId": pid, "confirmed": confirmed}, "tok")
	}

	pid, done := send("UPDATE t SET a = 1")
	if code, _ := cancel("another", false); code != 409 {
		t.Errorf("cancelling a plan that is not the one being sent: %d, want 409", code)
	}
	if code, out := cancel(pid, false); code != 200 {
		t.Fatalf("cancel: %d %v", code, out)
	}
	if a := <-done; a.code != 400 || a.out["cancelled"] != true || a.out["partial"] != false || a.out["unknown"] != false {
		t.Errorf("the cancelled change: %+v, want it cancelled with nothing saved", a)
	}
	if ss.plans[pid] == nil {
		t.Error("a change that was rolled back cannot be sent again")
	}

	// DDL may not be atomic: what is done of it stays, so that is asked first
	pid, done = send("DROP TABLE t")
	if code, out := cancel(pid, false); code != 409 || out["partial"] != true {
		t.Errorf("cancelling a batch that is not atomic, unasked: %d %v, want 409", code, out)
	}
	if code, out := cancel(pid, true); code != 200 {
		t.Errorf("cancel after the question: %d %v", code, out)
	}
	if a := <-done; a.out["cancelled"] != true {
		t.Errorf("the cancelled DDL: %+v", a)
	}

	pid, done = send("UPDATE t SET a = 2")
	close(w.free)
	if a := <-done; a.code != 200 {
		t.Errorf("a change that goes through: %+v", a)
	}
	if code, _ := cancel(pid, false); code != 409 {
		t.Errorf("cancelling what is saved already: %d, want 409", code)
	}
}
