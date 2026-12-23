package web

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/store"
)

func TestResumeOnlyAsSaved(t *testing.T) {
	setup := func(t *testing.T) (e *env, id string, list func() []config.Connection) {
		e = newEnv(t, "")
		if err := config.SaveConnections(e.s.o.ConnPath, []config.Connection{{Name: "c1", Driver: config.Postgres, Host: "h", Database: "app", User: "u"}, {Name: "c2", Driver: config.Postgres, Host: "h"}}); err != nil {
			t.Fatal(err)
		}
		list = func() (cs []config.Connection) {
			json.NewDecoder(e.raw("GET", "/api/connections", nil, nil).Body).Decode(&cs)
			return cs
		}
		list()
		return e, e.open(), list
	}
	refused := func(t *testing.T, e *env, id, how string) {
		t.Helper()
		code, out := e.call("GET", "/api/sessions/"+id, nil, "tok")
		if code != 410 || out["changed"] != how || out["on"] != "h:5432/app" || !strings.Contains(out["error"].(string), "no such session") {
			t.Fatalf("resume: %d %v", code, out)
		}
		if code, out := e.call("POST", "/api/sessions/"+id+"/boards/run", map[string]any{"Name": "x"}, "tok"); code != 410 {
			t.Fatalf("a board of another page: %d %v", code, out)
		}
		e.ok("GET", "/api/sessions/"+id+"?open=1", nil) // the page that shows it goes on
		e.ok("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "select 1"})
	}

	for name, change := range map[string]func(*config.Connection){
		"database": func(c *config.Connection) { c.Database = "other" }, "host": func(c *config.Connection) { c.Host = "h2" },
		"user": func(c *config.Connection) { c.User = "u2" }, "read only": func(c *config.Connection) { c.ReadOnly = true },
		"mask": func(c *config.Connection) { c.Mask = []string{"email"} }, "name and host": func(c *config.Connection) { c.Name, c.Host = "c9", "h2" },
	} {
		t.Run(name, func(t *testing.T) {
			e, id, list := setup(t)
			cs := list()
			change(&cs[0])
			e.ok("PUT", "/api/connections", cs)
			refused(t, e, id, "edited")
		})
	}

	t.Run("what does not change the session", func(t *testing.T) {
		e, id, list := setup(t)
		cs := list()
		c := &cs[0]
		c.Name, c.Group, c.Tag, c.Color, c.Port, c.SafeMode, c.Password = "c9", "g", "prod", "#ff0000", 5432, "alert1", "new"
		e.ok("PUT", "/api/connections", cs)
		if n := e.ok("GET", "/api/sessions/"+id, nil)["name"]; n != "c9" {
			t.Fatal(n)
		}
	})

	t.Run("deleted, and the name given to another", func(t *testing.T) {
		e, id, list := setup(t)
		e.ok("PUT", "/api/connections", list()[1:])
		refused(t, e, id, "deleted")
		e.ok("PUT", "/api/connections", append(list(), config.Connection{Name: "c1", Driver: config.Postgres, Host: "h3"}))
		refused(t, e, id, "deleted")
		if l, _ := e.hist.List("c1", "", 0); len(l) != 0 {
			t.Fatalf("the new connection has the history of the old workspace: %v", l)
		}
		e.ok("PUT", "/api/state/tabs?conn=c1&session="+id, []store.OpenTab{{Kind: "sql", Text: "old"}})
		if l := e.s.o.State.OpenTabs("c1"); len(l) != 0 {
			t.Fatalf("the new connection has the tabs of the old workspace: %v", l)
		}
		e.ok("GET", "/api/sessions/"+e.open(), nil)
	})

	t.Run("changed by another program", func(t *testing.T) {
		e, id, _ := setup(t)
		b, _ := os.ReadFile(e.s.o.ConnPath)
		write := func(from, to string) {
			b = []byte(strings.Replace(string(b), from, to, 1))
			if err := os.WriteFile(e.s.o.ConnPath, b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		write(`"c1"`, `"renamed"`)
		if n := e.ok("GET", "/api/sessions/"+id, nil)["name"]; n != "renamed" {
			t.Fatal(n)
		}
		write(`"app"`, `"other"`)
		refused(t, e, id, "edited")
	})
}
