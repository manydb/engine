package web

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/ui"
)

type routineSess struct{ *fakeSess }

func (routineSess) Caps() db.Capabilities {
	return db.Capabilities{Dialect: "mysql", Editor: "sql", Triggers: true, Functions: true}
}
func (routineSess) DDL(context.Context, db.ObjRef) (string, error) {
	return "CREATE DEFINER=`u`@`%` PROCEDURE `p`() BEGIN SELECT 1; SELECT 2; END;", nil
}
func (routineSess) Triggers(context.Context, db.ObjRef) ([]db.Trigger, error) {
	return []db.Trigger{{Name: "tr", Timing: "BEFORE", Event: "INSERT", Statement: "BEGIN SET NEW.a = 1; SET NEW.b = 2; END"}}, nil
}
func (s routineSess) Exec(_ context.Context, text string, _ int) (*db.Result, error) {
	s.execs = append(s.execs, text)
	return &db.Result{}, nil
}

// #13: the browser edits MySQL routines and triggers with the terminal's scripts, and running one restores the name.
func TestEditRoutineAndTrigger(t *testing.T) {
	e := newEnv(t, "")
	f := e.fake
	e.s.o.Connect = func(context.Context, config.Connection) (*ui.Opened, error) {
		return &ui.Opened{Sess: routineSess{f}}, nil
	}
	id := e.open()
	base := "/api/sessions/" + id
	get := func(what string, q url.Values) string {
		return e.ok("GET", base+"/object/"+what+"?"+q.Encode(), nil)["text"].(string)
	}
	text := get("definition", url.Values{"name": {"p"}, "kind": {"procedure"}})
	if !strings.Contains(text, "DELIMITER $$\nCREATE PROCEDURE `p__manydb_new`()") {
		t.Fatalf("definition: %q", text)
	}
	e.ok("POST", base+"/exec", map[string]any{"text": text, "confirmed": true})
	if len(f.execs) != 4 || !strings.HasPrefix(f.execs[2], "CREATE PROCEDURE `p`() BEGIN SELECT 1; SELECT 2; END") || !strings.HasPrefix(f.execs[3], "DROP PROCEDURE IF EXISTS `p__manydb_new`") {
		t.Fatalf("execs: %q", f.execs)
	}
	tr := db.Split("mysql", get("trigger", url.Values{"name": {"t"}, "kind": {"table"}, "trigger": {"tr"}}))
	if len(tr) != 2 || !strings.HasSuffix(tr[1].Text, "SET NEW.b = 2; END") {
		t.Fatalf("trigger: %+v", tr)
	}
	if s := get("trigger", url.Values{"name": {"t"}, "kind": {"table"}}); !strings.HasPrefix(s, "CREATE TRIGGER my_trigger") {
		t.Fatalf("new trigger: %q", s)
	}
	if code, _ := e.call("GET", base+"/object/trigger?name=t&kind=table&trigger=nope", nil, "tok"); code != 400 {
		t.Fatalf("an unknown trigger: %d", code)
	}
}
