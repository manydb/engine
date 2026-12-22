package web

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/ui"
)

func TestPinnedTabRunsOnItsOwnConnection(t *testing.T) {
	e, rf := richEnv(t, nil)
	id := e.open()
	run := func(pin string) {
		e.ok("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "select 1", "pin": pin})
	}
	run("tab1")
	run("tab1")
	if rf.pins != 1 || len(rf.pinned.execs) != 2 || len(rf.fakeSess.execs) != 0 {
		t.Fatalf("pins=%d pinned execs=%v pool execs=%v", rf.pins, rf.pinned.execs, rf.fakeSess.execs)
	}
	run("")
	if len(rf.fakeSess.execs) != 1 {
		t.Fatal("an unpinned run goes to the pool")
	}
	e.ok("DELETE", "/api/sessions/"+id+"/pin/tab1", nil)
	run("tab1")
	if rf.pins != 2 {
		t.Fatalf("after unpin the next pinned run pins again: %d", rf.pins)
	}
	plain := newEnv(t, "") // fakeSess is not a Pinner
	if code, _ := plain.call("POST", "/api/sessions/"+plain.open()+"/exec", map[string]any{"text": "select 1", "pin": "t"}, "tok"); code != 400 {
		t.Fatalf("pin on an engine without Pinner: %d", code)
	}
}

func TestIdlePinIsSwept(t *testing.T) {
	e, _ := richEnv(t, nil)
	id := e.open()
	e.ok("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "select 1", "pin": "tab1"})
	ss := e.s.sessions[id]
	ss.sweepPins(time.Hour)
	if len(ss.pins) != 1 {
		t.Fatal("a fresh pin must stay")
	}
	time.Sleep(2 * time.Millisecond)
	ss.sweepPins(time.Millisecond)
	if len(ss.pins) != 0 {
		t.Fatal("an idle pin must be released")
	}
}

// slowPin is a pinned connection whose "slow" statements run until go is closed; it counts its Close calls.
type slowPin struct {
	*fakeSess
	started, goOn chan struct{}
	closed        atomic.Int32
}

func (s *slowPin) Exec(ctx context.Context, q string, limit int) (*db.Result, error) {
	if strings.Contains(q, "slow") {
		close(s.started)
		<-s.goOn
	}
	return s.fakeSess.Exec(ctx, q, limit)
}

func (s *slowPin) Close() error { s.closed.Add(1); return nil }

type slowPinHost struct {
	*fakeSess
	p *slowPin
}

func (h *slowPinHost) Pin(context.Context) (db.Session, error) { return h.p, nil }

func TestSweepLeavesARunningPinAlone(t *testing.T) {
	e := newEnv(t, "")
	h := &slowPinHost{e.fake, &slowPin{fakeSess: &fakeSess{}, started: make(chan struct{}), goOn: make(chan struct{})}}
	e.s.o.Connect = func(context.Context, config.Connection) (*ui.Opened, error) { return &ui.Opened{Sess: h}, nil }
	id := e.open()
	path := "/api/sessions/" + id + "/exec"
	e.ok("POST", path, map[string]any{"text": "begin", "tab": "q1"})
	ss := e.s.sessions[id]
	done := make(chan map[string]any, 1)
	go func() {
		_, r := e.call("POST", path, map[string]any{"text": "update slow set a = 1", "tab": "q1", "pin": "q1"}, "tok")
		done <- r
	}()
	<-h.p.started
	time.Sleep(2 * time.Millisecond)
	ss.sweepPins(time.Millisecond)
	if h.p.closed.Load() != 0 {
		t.Error("the connection was closed under a running statement")
	}
	close(h.p.goOn)
	if r := <-done; r["pinned"] != true || r["inTx"] != true {
		t.Fatalf("the transaction must still be open: %v", r)
	}
	ss.sweepPins(time.Hour) // the idle time starts when the statement ends
	if h.p.closed.Load() != 0 || len(ss.pinBusy) != 0 {
		t.Fatalf("closed %d, busy %v", h.p.closed.Load(), ss.pinBusy)
	}
	time.Sleep(2 * time.Millisecond)
	ss.sweepPins(time.Millisecond)
	if h.p.closed.Load() != 1 {
		t.Fatal("once idle, the pin is released")
	}
}

// After the sweep rolled a transaction back, the tab's next request says so and runs nothing; the one after runs.
func TestRunAfterASweptTransactionIsRefusedOnce(t *testing.T) {
	for _, path := range []string{"/exec", "/exec/stream", "/exec/page"} {
		for _, manual := range []bool{false, true} {
			e, rf := richEnv(t, nil)
			id := e.open()
			base := "/api/sessions/" + id
			if manual {
				e.ok("POST", base+"/pin/q1", nil)
				e.ok("POST", base+"/exec", map[string]any{"text": "begin", "tab": "q1", "pin": "q1"})
			} else {
				e.ok("POST", base+"/exec", map[string]any{"text": "begin", "tab": "q1"})
			}
			time.Sleep(2 * time.Millisecond)
			e.s.sessions[id].sweepPins(time.Millisecond)
			before := len(rf.pinned.execs)
			body := map[string]any{"text": "select 2", "tab": "q1", "pin": "q1"}
			code, r := e.call("POST", base+path, body, "tok")
			if msg, _ := r["error"].(string); code != 400 || !strings.Contains(msg, "rolled back") || r["transactionLost"] != true || r["inTx"] != false || r["pinned"] != manual {
				t.Fatalf("%s manual=%v: %d %v", path, manual, code, r)
			}
			if len(rf.pinned.execs) != before || len(rf.fakeSess.execs) != 0 {
				t.Fatalf("%s: the refused statement ran: %v %v", path, rf.pinned.execs, rf.fakeSess.execs)
			}
			if r := e.ok("POST", base+"/exec", body); r["inTx"] != false {
				t.Fatalf("%s: the second try runs: %v", path, r)
			}
		}
	}
	// a pin without a transaction is just made again
	e, _ := richEnv(t, nil)
	id := e.open()
	e.ok("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "select 1", "pin": "q1"})
	time.Sleep(2 * time.Millisecond)
	e.s.sessions[id].sweepPins(time.Millisecond)
	e.ok("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "select 1", "pin": "q1"})
}
