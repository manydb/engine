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

	// #735: the page of the old workspace goes on, and what it stores is not for the connection that has the name now
	stores := func(t *testing.T, e *env, id string) {
		t.Helper()
		sp, at := "/api/sessions/"+id, "conn=c1&session="+id
		before, err := os.ReadFile(e.s.o.ConnPath)
		if err != nil {
			t.Fatal(err)
		}
		e.ok("POST", sp+"/exec", map[string]any{"text": "select 1"})
		if n := e.ok("POST", sp+"/safe-mode", map[string]any{"level": "alert1"})["name"]; n == "c1" {
			t.Error("the session has the name of the connection still")
		}
		e.ok("POST", sp+"/color", map[string]any{"color": "#ff0000"})
		e.ok("PUT", "/api/state/tabs?"+at, []store.OpenTab{{Kind: "sql", Text: "old"}})
		e.ok("PUT", "/api/state/table?db=app&table=public.t1&"+at, map[string]any{"hidden": []string{"x"}})
		e.ok("PUT", "/api/state/groups?"+at, map[string]any{"groups": []store.ItemGroup{{Name: "g", Items: []string{"x"}}}})
		e.ok("PUT", "/api/state/backup-options?"+at, map[string]any{"options": map[string]string{"backup.file": "x"}})
		e.ok("POST", "/api/state/pin?session="+id, map[string]any{"Conn": "c1", "Item": "x"})
		e.ok("POST", "/api/state/touch?session="+id, map[string]any{"Conn": "c1", "Item": "x"})
		e.ok("PUT", "/api/state/folds?key=c1/tab1&session="+id, []int{1})
		e.ok("POST", "/api/history/import?session="+id, map[string]any{"Conn": "c1", "Content": `[{"sql":"select 2"}]`})
		st := e.s.o.State
		if l, _ := e.hist.List("c1", "", 0); len(l) != 0 {
			t.Errorf("history: %v", l)
		}
		if len(st.OpenTabs("c1"))+len(st.Table(store.TableKey("c1", "app", "public.t1")).Hidden)+len(st.Groups("c1"))+len(st.BackupOptions("c1"))+len(st.Pinned("c1"))+len(st.Recent("c1"))+len(st.Folds("c1/tab1")) != 0 {
			t.Error("the connection has something the old workspace stored")
		}
		if after, _ := os.ReadFile(e.s.o.ConnPath); string(after) != string(before) {
			t.Errorf("connections.toml was changed:\n%s", after)
		}
		if s := e.ok("GET", "/api/state/shortcuts?"+at, nil); len(s["pinned"].([]any)) != 1 {
			t.Errorf("the old workspace does not see its own pins: %v", s)
		}
		e.ok("DELETE", "/api/history?all=1&"+at, nil)
		e.ok("POST", sp+"/safe-mode", map[string]any{"level": "silent"}) // refused runs a statement
	}
	t.Run("an edited connection gets nothing of the old workspace", func(t *testing.T) {
		e, id, list := setup(t)
		cs := list()
		cs[0].Host = "h2"
		e.ok("PUT", "/api/connections", cs)
		stores(t, e, id)
		refused(t, e, id, "edited")
		e.ok("GET", "/api/sessions/"+e.open(), nil)
	})
	t.Run("nor one edited by another program", func(t *testing.T) {
		e, id, _ := setup(t)
		b, _ := os.ReadFile(e.s.o.ConnPath)
		if err := os.WriteFile(e.s.o.ConnPath, []byte(strings.Replace(string(b), `"app"`, `"other"`, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		stores(t, e, id)
		refused(t, e, id, "edited")
	})
}

// The terminal writes connections.toml and the log of renames: an open session follows both before it runs the next statement.
func TestSessionFollowsAnotherProgram(t *testing.T) {
	e := newEnv(t, "")
	c := config.Connection{Name: "c1", Driver: config.Postgres, Host: "h"}
	n := 0
	save := func(before []config.Connection, log bool, after ...config.Connection) []config.Connection {
		t.Helper()
		var b strings.Builder
		n++
		b.WriteString("# " + strings.Repeat("x", n) + "\n")
		for _, c := range after {
			b.WriteString("[[connection]]\nname = \"" + c.Name + "\"\ndriver = \"postgres\"\nhost = \"h\"\nsafe_mode = \"" + c.SafeMode + "\"\n")
			if c.ReadOnly {
				b.WriteString("read_only = true\n")
			}
		}
		if err := os.WriteFile(e.s.o.ConnPath, []byte(b.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		if log {
			st, _ := store.LoadState(e.s.o.State.Path)
			if err := (store.Kept{State: st, Hist: &store.History{Dir: e.hist.Dir}, Data: t.TempDir()}).ListChanged(before, after); err != nil {
				t.Fatal(err)
			}
		}
		return after
	}
	l := save(nil, false, c)
	e.raw("GET", "/api/connections", nil, nil)
	id := e.open()
	sp := "/api/sessions/" + id
	c2 := c
	c2.Name = "c2"
	l = save(l, true, c2)
	l = save(l, true, c2, c) // a new one takes the name
	e.ok("POST", sp+"/exec", map[string]any{"text": "select 'mine'"})
	if a, _ := e.hist.List("c2", "mine", 0); len(a) != 1 {
		t.Fatalf("history of c2: %v", a)
	}
	if a, _ := e.hist.List("c1", "", 0); len(a) != 0 {
		t.Fatalf("history of the new c1: %v", a)
	}
	c2.SafeMode = "alert2"
	l = save(l, true, c2, c)
	if code, out := e.call("POST", sp+"/exec", map[string]any{"text": "delete from t"}, "tok"); code != 409 || out["level"] != "Alert Mode 2" && out["level"] != "alert2" {
		t.Fatalf("the stricter safe mode: %d %v", code, out)
	}
	c2.ReadOnly = true
	save(l, true, c2, c)
	if code, out := e.call("POST", sp+"/exec", map[string]any{"text": "delete from t", "confirmed": true}, "tok"); code != 403 {
		t.Fatalf("read-only: %d %v", code, out)
	}
	for _, x := range e.fake.execs {
		if strings.HasPrefix(x, "delete") {
			t.Fatal("a write was sent")
		}
	}
}
