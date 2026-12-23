package web

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/store"
)

func TestRenameConnection(t *testing.T) {
	e := newEnv(t, "")
	os.WriteFile(e.s.o.ConnPath, []byte("[[connection]]\nname = \"c1\"\ndriver = \"postgres\"\nhost = \"h\"\npassword_cmd = \"echo pw\"\nbootstrap = [\"SET x = 1\"]\n"), 0o600)
	list := func() (cs []config.Connection) {
		json.NewDecoder(e.raw("GET", "/api/connections", nil, nil).Body).Decode(&cs)
		return cs
	}
	st := e.s.o.State
	st.SetOpenTabs("c1", []store.OpenTab{{Kind: "sql", Text: "select 'my work'"}})
	id := e.open()

	cs := list()
	cs[0].Name = "c2"
	e.ok("PUT", "/api/connections", cs) // was refused: password_cmd and bootstrap can only be edited in connections.toml
	if saved, _ := config.LoadConnections(e.s.o.ConnPath); len(saved) != 1 || saved[0].Name != "c2" || saved[0].PasswordCmd != "echo pw" || len(saved[0].Bootstrap) != 1 {
		t.Fatalf("saved: %+v", saved)
	}
	if len(st.OpenTabs("c2")) != 1 || len(st.OpenTabs("c1")) != 0 {
		t.Fatalf("tabs: %v %v", st.OpenTabs("c2"), st.OpenTabs("c1"))
	}
	// the session that is open goes on under the new name
	if n := e.ok("GET", "/api/sessions/"+id, nil)["name"]; n != "c2" {
		t.Fatalf("session name %v", n)
	}
	e.ok("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "select 1"})
	if l, _ := e.hist.List("c2", "select 1", 0); len(l) != 1 {
		t.Fatalf("history of the renamed connection: %v", l)
	}

	// a duplicate introduces no command either; a changed one does
	dup := list()[0]
	dup.Name = "c2 copy"
	e.ok("PUT", "/api/connections", append(list(), dup))
	if len(st.OpenTabs("c2 copy")) != 0 {
		t.Fatal("the copy has tabs")
	}
	for _, change := range []func(*config.Connection){
		func(c *config.Connection) { c.PasswordCmd = "touch /tmp/x" },
		func(c *config.Connection) { c.Bootstrap = append(c.Bootstrap, "DROP TABLE t") },
	} {
		for _, name := range []string{"c2", "renamed"} { // with and without a new name
			cs := list()
			cs[0].Name = name
			change(&cs[0])
			if code, out := e.call("PUT", "/api/connections", cs, "tok"); code != 400 || !strings.Contains(out["error"].(string), "can only be edited") {
				t.Errorf("%s: %d %v", name, code, out)
			}
		}
	}

	// a new connection of the old name starts empty
	st.SetOpenTabs("c9", []store.OpenTab{{Kind: "sql", Text: "of a deleted one"}})
	e.ok("PUT", "/api/connections", append(list(), config.Connection{Name: "c9", Driver: config.Postgres, Host: "h"}))
	if l := st.OpenTabs("c9"); len(l) != 0 {
		t.Fatalf("a new connection got the tabs of a deleted one: %v", l)
	}
}
