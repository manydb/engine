package web

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/ui"
)

func TestExecPage(t *testing.T) {
	e, rf := richEnv(t, nil)
	id := e.open()
	r := e.ok("POST", "/api/sessions/"+id+"/exec/page", map[string]any{"text": "select 1", "limit": 1, "offset": 5})
	if r["supported"] != true || r["more"] != true || !strings.Contains(rf.execs[len(rf.execs)-1], "OFFSET 5") {
		t.Fatalf("page = %v execs=%v", r, rf.execs)
	}
	if r := e.ok("POST", "/api/sessions/"+id+"/exec/page", map[string]any{"text": "delete from t", "limit": 1}); r["supported"] != false {
		t.Fatalf("a write must fall back: %v", r)
	}
}

// orderedSess answers like a table of n rows, cut at the limit it is given.
type orderedSess struct {
	*fakeSess
	n      int
	limits *[]int
}

func (s orderedSess) Exec(_ context.Context, stmt string, limit int) (*db.Result, error) {
	s.execs, *s.limits = append(s.execs, stmt), append(*s.limits, limit)
	res := &db.Result{Columns: []db.ResultColumn{{Name: "id"}}, HasRows: true}
	for i := range s.n {
		if limit > 0 && i == limit {
			res.Truncated = true
			break
		}
		res.Rows = append(res.Rows, []any{int64(i + 1)})
	}
	return res, nil
}

// #38: a statement with a top-level ORDER BY cannot be wrapped. The page still gets past row_limit.
func TestExecPageOrderBy(t *testing.T) {
	e := newEnvCfg(t, "", func(c *config.Config) { c.General.RowLimit = 2 })
	var limits []int
	e.s.o.Connect = func(context.Context, config.Connection) (*ui.Opened, error) {
		return &ui.Opened{Sess: orderedSess{e.fake, 5, &limits}}, nil
	}
	id := e.open()
	page := func(text string, offset int) map[string]any {
		return e.ok("POST", "/api/sessions/"+id+"/exec/page", map[string]any{"text": text, "limit": 2, "offset": offset})
	}
	for _, c := range []struct {
		offset int
		cells  string
		more   bool
	}{{2, "[[3] [4]]", true}, {4, "[[5]]", false}, {9, "[]", false}} {
		r := page("select id from t order by id", c.offset)
		if r["supported"] != true || r["more"] != c.more || fmt.Sprint(r["result"].(map[string]any)["cells"]) != c.cells {
			t.Errorf("offset %d: %v", c.offset, r)
		}
	}
	if fmt.Sprint(limits) != "[4 6 11]" {
		t.Errorf("limits = %v", limits)
	}
	for _, text := range []string{"select 1; select 2", "delete from t"} {
		if r := page(text, 2); r["supported"] != false {
			t.Errorf("%s must fall back: %v", text, r)
		}
	}
}

// A safe mode that asks before every statement keeps asking: the page is left to /exec.
func TestExecPageOrderByAsksInSafeMode(t *testing.T) {
	e := newEnv(t, "alert1")
	id := e.open()
	n := len(e.fake.execs)
	if r := e.ok("POST", "/api/sessions/"+id+"/exec/page", map[string]any{"text": "select 1 order by 1", "limit": 1, "offset": 1}); r["supported"] != false || len(e.fake.execs) != n {
		t.Fatalf("page = %v execs=%v", r, e.fake.execs[n:])
	}
}

// CQL and PartiQL have no derived tables: the page is not sent as a subquery (Cassandra answered
// "no viable alternative at input '('"); the engine's capability turns it off with a reason.
func TestExecPageNotAvailableWithoutSubqueries(t *testing.T) {
	e, rf := richEnv(t, nil)
	e.fake.capsFn = func() db.Capabilities {
		return db.Capabilities{Dialect: "cql", Editor: "sql", NoSubquery: true}
	}
	id := e.open()
	n := len(rf.execs)
	r := e.ok("POST", "/api/sessions/"+id+"/exec/page", map[string]any{"text": "select * from t", "limit": 1, "offset": 5})
	if r["supported"] != false || r["reason"] != "load more is not available for this engine" {
		t.Fatalf("page = %v", r)
	}
	if len(rf.execs) != n {
		t.Fatalf("a subquery was sent: %v", rf.execs[n:])
	}
}
