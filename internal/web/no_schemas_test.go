package web

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

// engine#1127: what the browser's lists get from an engine without schemas. The list of schemas is empty there, the tables are not.
func TestListsOfSQLite(t *testing.T) {
	e, _ := realEnv(t, config.Connection{Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "t.db")})
	id := e.open()
	p := "/api/sessions/" + id
	for _, q := range []string{"CREATE TABLE alpha (id INTEGER PRIMARY KEY)", "CREATE TABLE beta (id INTEGER PRIMARY KEY)", "INSERT INTO beta VALUES (2)"} {
		e.ok("POST", p+"/exec", map[string]any{"text": q})
	}
	if s := e.ok("GET", p+"/schemas", nil); s["schemas"] != nil || s["system"] != nil {
		t.Errorf("schemas: %v", s)
	}
	resp := e.raw("GET", p+"/objects?schema=", nil, nil) // the sidebar, and the checklist of an export
	defer resp.Body.Close()
	var objs []db.Object
	if err := json.NewDecoder(resp.Body).Decode(&objs); err != nil || len(objs) != 2 {
		t.Errorf("objects: %v %v", objs, err)
	}
	if d := e.ok("GET", p+"/diagram", nil); len(d["tables"].([]any)) != 2 || len(d["schemas"].([]any)) != 0 {
		t.Errorf("diagram: %v", d)
	}
	for _, all := range []bool{false, true} {
		s := e.ok("POST", p+"/search", map[string]any{"Value": "2", "Op": "Contains", "AllSchemas": all})
		if s["total"] != 2.0 {
			t.Errorf("search, all schemas %v: %v", all, s)
		}
		if j := e.poll(id, s["job"].(string)); len(j["hits"].([]any)) != 1 {
			t.Errorf("search, all schemas %v: %v", all, j)
		}
	}
}
