package web

import (
	"context"
	"testing"

	"manydb/internal/config"
	"manydb/internal/ui"
)

// BEGIN on an unpinned tab pins it, the transaction shows as open, and COMMIT releases the pin again.
func TestBeginPinsTheTabUntilCommit(t *testing.T) {
	e, rf := richEnv(t, nil)
	id := e.open()
	run := func(text string) map[string]any {
		return e.ok("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": text, "tab": "q1"})
	}
	if r := run("select 1"); r["pinned"] != false || rf.pins != 0 {
		t.Fatalf("a plain select must not pin: %v", r)
	}
	if r := run("begin"); r["pinned"] != true || r["autoPinned"] != true || r["inTx"] != true || rf.pins != 1 {
		t.Fatalf("begin: %v pins=%d", r, rf.pins)
	}
	r := e.ok("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "update t set a = 1", "tab": "q1", "pin": "q1"})
	if r["inTx"] != true || len(rf.pinned.execs) != 2 {
		t.Fatalf("the update must run on the pinned connection inside the transaction: %v %v", r, rf.pinned.execs)
	}
	r = e.ok("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "commit", "tab": "q1", "pin": "q1"})
	if r["pinned"] != false || r["inTx"] != false {
		t.Fatalf("commit must end the transaction and release the automatic pin: %v", r)
	}
	if r := run("begin; select 1; rollback"); r["pinned"] != false || r["inTx"] != false {
		t.Fatalf("a batch that ends its own transaction keeps nothing pinned: %v", r)
	}
	// a pin the user made stays after COMMIT
	e.ok("POST", "/api/sessions/"+id+"/pin/q2", nil)
	e.ok("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "begin", "tab": "q2", "pin": "q2"})
	if r := e.ok("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "commit", "tab": "q2", "pin": "q2"}); r["pinned"] != true || r["inTx"] != false {
		t.Fatalf("a manual pin survives COMMIT: %v", r)
	}
}

type schemaFake struct {
	*richFake
	cur string
}

func (f *schemaFake) CurrentSchema() string { return f.cur }
func (f *schemaFake) SetSchema(_ context.Context, name string) error {
	f.cur = name
	return nil
}

func TestUseSchemaSetsTheSessionSchema(t *testing.T) {
	e, rf := richEnv(t, nil)
	sf := &schemaFake{richFake: rf, cur: "public"}
	e.s.o.Connect = func(context.Context, config.Connection) (*ui.Opened, error) { return &ui.Opened{Sess: sf}, nil }
	id := e.open()
	if info := e.ok("POST", "/api/sessions/"+id+"/schema", map[string]any{"name": "other"}); info["schema"] != "other" || sf.cur != "other" {
		t.Fatalf("schema switch: %v", info)
	}
	if info := e.ok("GET", "/api/sessions/"+id, nil); info["schema"] != "other" || info["schemaFixed"] != false {
		t.Fatalf("a reload must see the switched schema: %v", info)
	}
	if code, _ := e.call("POST", "/api/sessions/"+id+"/schema", map[string]any{"name": ""}, "tok"); code != 400 {
		t.Fatalf("an empty name: %d", code)
	}
}

// #70: SET and what relies on it run on one connection, which is given back after the batch.
func TestBatchWithSetRunsOnOneConnection(t *testing.T) {
	e, rf := richEnv(t, nil)
	id := e.open()
	run := func(text string) map[string]any {
		return e.ok("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": text, "tab": "q1"})
	}
	if r := run("set search_path = x; select 1"); r["pinned"] != false || rf.pins != 1 || len(rf.pinned.execs) != 2 {
		t.Fatalf("%v, pins %d", r, rf.pins)
	}
	if run("set search_path = x"); rf.pins != 1 {
		t.Fatal("a SET alone has nothing to carry over to")
	}
	for i := range maxPins {
		e.ok("POST", "/api/sessions/"+id+"/pin/"+string(rune('a'+i)), nil)
	}
	run("set search_path = x; select 1") // every pin is taken: it runs as before instead of failing
	if code, _ := e.call("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "begin", "tab": "q1"}, "tok"); code == 200 {
		t.Error("BEGIN without a connection of its own would be lost")
	}
}

// A request that names no tab has nowhere to keep a transaction: it gets one connection for the batch, given back at the end.
func TestTransactionWithoutATab(t *testing.T) {
	e, rf := richEnv(t, nil)
	id := e.open()
	run := func(text string) map[string]any {
		return e.ok("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": text})
	}
	if r := run("begin; select 1; rollback"); rf.pins != 1 || len(rf.pinned.execs) != 3 || r["rolledBack"] != nil {
		t.Fatalf("%v, pins %d", r, rf.pins)
	}
	if r := run("begin; select 1"); rf.pins != 2 || r["rolledBack"] != true || r["pinned"] != false {
		t.Fatalf("left open: %v, pins %d", r, rf.pins)
	}
	if run("select 1; select 2"); rf.pins != 2 {
		t.Fatal("statements that do not build on each other need no connection of their own")
	}
}
