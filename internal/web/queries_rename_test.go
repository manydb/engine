package web

import "testing"

func TestRenameAndMoveQuery(t *testing.T) {
	e := newEnv(t, "")
	name := func(path string) any {
		t.Helper()
		return e.ok("GET", "/api/queries/"+path, nil)["name"]
	}
	e.ok("POST", "/api/queries", map[string]any{"name": "top: customers", "sql": "select 1"})
	// moving sends the file name in the other folder: the query keeps its own name
	e.ok("POST", "/api/queries/rename", map[string]any{"from": "top_customers.sql", "to": "reports/top_customers.sql"})
	if n := name("reports/top_customers.sql"); n != "top: customers" {
		t.Fatalf("moved: %v", n)
	}
	e.ok("POST", "/api/queries", map[string]any{"name": "top customers", "sql": "select 2"})
	if code, out := e.call("POST", "/api/queries/rename", map[string]any{"from": "reports/top_customers.sql", "to": "top_customers.sql"}, "tok"); code != 409 || out["exists"] != true {
		t.Fatalf("moved onto another: %d %v", code, out)
	}
	// renaming sends the name (a page of an earlier version: the name as a file)
	for _, req := range []map[string]any{{"name": "top customers"}, {"name": "top_customers"}, {"to": "reports/Top customers.sql"}, {"name": "Größe: a/b\\c"}} {
		req["from"] = "reports/top_customers.sql"
		if req["name"] == nil {
			e.ok("POST", "/api/queries/rename", req)
			if n := name("reports/Top_customers.sql"); n != "Top customers" {
				t.Fatalf("renamed: %v", n)
			}
			e.ok("POST", "/api/queries/rename", map[string]any{"from": "reports/Top_customers.sql", "name": "top_customers"})
			continue
		}
		out := e.ok("POST", "/api/queries/rename", req)
		if req["name"] == "Größe: a/b\\c" { // a slash is a folder, as in the terminal
			if out["Path"] != "reports/Größe: a/b_c.sql" || out["Name"] != "b\\c" {
				t.Fatalf("%v", out)
			}
		} else if n := name("reports/top_customers.sql"); n != req["name"] {
			t.Fatalf("renamed to %v: %v", req["name"], n)
		}
	}
	if q, err := e.s.o.Queries.Read("top_customers.sql"); err != nil || q.SQL != "select 2" {
		t.Fatalf("the other query: %+v %v", q, err)
	}
}

func TestUpdateQueryKeepsAChangeMadeElsewhere(t *testing.T) {
	e := newEnv(t, "")
	e.ok("POST", "/api/queries", map[string]any{"name": "daily", "sql": "select 1"})
	e.ok("PUT", "/api/queries/daily.sql", map[string]any{"was": "select 1", "sql": "select 2"})
	if code, out := e.call("PUT", "/api/queries/daily.sql", map[string]any{"was": "select 1", "sql": "select 3"}, "tok"); code != 409 || out["changed"] != true {
		t.Fatalf("%d %v", code, out)
	}
	if q, _ := e.s.o.Queries.Read("daily.sql"); q.SQL != "select 2" {
		t.Fatalf("%q", q.SQL)
	}
	e.ok("PUT", "/api/queries/daily.sql", map[string]any{"sql": "select 3"}) // overwrite, and a page of an earlier version
}
