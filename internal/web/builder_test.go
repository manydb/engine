package web

import (
	"context"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/ui"
)

// fkFake has a foreign key from orders.name to t.id.
type fkFake struct{ *richFake }

func (f fkFake) ForeignKeys(_ context.Context, ref db.ObjRef) ([]db.ForeignKey, error) {
	if ref.Name != "orders" {
		return nil, nil
	}
	return []db.ForeignKey{{Columns: []string{"name"}, RefTable: "t", RefColumns: []string{"id"}}}, nil
}

func TestBuilder(t *testing.T) {
	e, rf := richEnv(t, nil)
	e.s.o.Connect = func(context.Context, config.Connection) (*ui.Opened, error) { return &ui.Opened{Sess: fkFake{rf}}, nil }
	id := e.open()
	base := "/api/sessions/" + id
	if caps := e.ok("GET", base, nil)["caps"].(map[string]any); caps["QueryBuilder"] != true || caps["ForeignKeys"] != true {
		t.Errorf("caps %v", caps)
	}
	r := e.ok("POST", base+"/builder/tables", map[string]any{"query": map[string]any{}, "add": map[string]any{"Name": "t", "Kind": "table"}})
	r = e.ok("POST", base+"/builder/tables", map[string]any{"query": r["query"], "add": map[string]any{"Name": "orders", "Kind": "table"}})
	if cols := r["columns"].(map[string]any); len(cols["t"].([]any)) != 2 || len(cols["orders"].([]any)) != 2 {
		t.Errorf("columns %v", cols)
	}
	if j := r["joins"].(map[string]any)["orders"].([]any); len(j) != 1 {
		t.Errorf("joins %v", j)
	}
	if len(r["kinds"].([]any)) != 4 || len(r["aggregates"].([]any)) != 6 || len(r["operators"].([]any)) < 10 {
		t.Errorf("%v %v %v", r["kinds"], r["aggregates"], r["operators"])
	}
	q := r["query"].(map[string]any)
	q["columns"] = []any{map[string]any{"table": "t", "name": "name"}, map[string]any{"table": "orders", "name": "id", "agg": "max"}}
	q["groups"] = []any{map[string]any{"filters": []any{map[string]any{"table": "t", "name": "id", "op": ">", "value": "3"}}}}
	s := e.ok("POST", base+"/builder/sql", map[string]any{"query": q})
	if text := s["sql"].(string); !strings.Contains(text, `INNER JOIN "orders" ON "orders"."name" = "t"."id"`) || !strings.Contains(text, `WHERE "t"."id" > 3`) || !strings.Contains(text, `GROUP BY "t"."name"`) || s["error"] != "" {
		t.Errorf("%v", s)
	}
	q["tables"].([]any)[1].(map[string]any)["on"] = []any{}
	if s = e.ok("POST", base+"/builder/sql", map[string]any{"query": q}); len(s["warnings"].([]any)) != 1 {
		t.Errorf("a cross join without a warning: %v", s)
	}
	if s = e.ok("POST", base+"/builder/sql", map[string]any{"query": map[string]any{}}); s["error"] == "" || s["sql"] != "" {
		t.Errorf("an empty query: %v", s)
	}
}

func TestBuilderNeedsJoins(t *testing.T) {
	e := newEnv(t, "")
	e.fake.capsFn = func() db.Capabilities { return db.Capabilities{Dialect: "cql", Editor: "sql"} }
	base := "/api/sessions/" + e.open()
	if caps := e.ok("GET", base, nil)["caps"].(map[string]any); caps["QueryBuilder"] != false {
		t.Errorf("CQL has no joins: %v", caps)
	}
	if code, _ := e.call("POST", base+"/builder/tables", map[string]any{"add": map[string]any{"Name": "t"}}, "tok"); code != 400 {
		t.Errorf("answered %d", code)
	}
}
