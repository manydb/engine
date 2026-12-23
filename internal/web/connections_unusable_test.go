package web

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"

	"manydb/internal/config"
)

// broken is an entry this version cannot use, with everything a check could trip over.
const broken = `[[connection]]
name = "future"
driver = "newdb"
host = "h"
password = "ask"
keychain = "future 0011"
password_cmd = "pass show future"
bootstrap = ["set x = 1"]
color = "tomato"
mask = []
[connection.tools]
pg_dump = "/opt/own/dump.sh"
[connection.options]
region = "eu"
`

func brokenEnv(t *testing.T) (*env, func() []map[string]any) {
	keyring.MockInit()
	e := newEnv(t, "")
	if err := os.WriteFile(e.s.o.ConnPath, []byte("[[connection]]\nname = \"c1\"\ndriver = \"postgres\"\nhost = \"h\"\n"+broken), 0o600); err != nil {
		t.Fatal(err)
	}
	return e, func() []map[string]any { // the list as the browser holds it
		var cs []map[string]any
		if err := json.NewDecoder(e.raw("GET", "/api/connections", nil, nil).Body).Decode(&cs); err != nil {
			t.Fatal(err)
		}
		for _, c := range cs {
			delete(c, "lastConnected")
		}
		return cs
	}
}

func TestPutConnsKeepsAnUnusableEntry(t *testing.T) {
	e, list := brokenEnv(t)
	before, err := config.LoadConnections(e.s.o.ConnPath)
	if err != nil {
		t.Fatal(err)
	}
	kept := func(what string, n int) {
		t.Helper()
		cs, err := config.LoadConnections(e.s.o.ConnPath)
		if err != nil || len(cs) != n || !config.SameSaved(cs[1], before[1]) {
			t.Fatalf("%s: %v %+v", what, err, cs)
		}
		if e.s.o.Conns[1].Unusable == "" {
			t.Fatalf("%s: the entry counts as usable", what)
		}
	}
	cs := list()
	cs[0]["Host"] = "h2"
	delete(cs[1], "Unusable") // a client may leave out what is null, empty or not saved
	delete(cs[1], "Mask")
	delete(cs[1], "Open")
	e.ok("PUT", "/api/connections", cs)
	kept("edit another", 2)
	e.ok("PUT", "/api/connections", append(list(), map[string]any{"Name": "c3", "Driver": "postgres", "Host": "h"}))
	kept("add another", 3)
	e.ok("PUT", "/api/connections", list()[:2])
	kept("delete another", 2)
	e.ok("PUT", "/api/connections", list()[:1])
	if left, err := config.LoadConnections(e.s.o.ConnPath); err != nil || len(left) != 1 || left[0].Name != "c1" {
		t.Fatalf("delete the unusable one: %v %+v", err, left)
	}
}

func TestPutConnsStillChecksAChangedEntry(t *testing.T) {
	e, list := brokenEnv(t)
	for what, change := range map[string]func([]map[string]any) []map[string]any{
		"unknown driver":            func(cs []map[string]any) []map[string]any { cs[1]["Host"] = "other"; return cs },
		"unknown  driver, renamed":  func(cs []map[string]any) []map[string]any { cs[1]["Name"] = "renamed"; return cs },
		"duplicate connection name": func(cs []map[string]any) []map[string]any { return append(cs, cs[1]) },
		"password_cmd and bootstrap can only be edited": func(cs []map[string]any) []map[string]any {
			cs[1]["Driver"], cs[1]["PasswordCmd"] = "postgres", "touch /tmp/x"
			return cs
		},
		"password_cmd and  bootstrap can only be edited, renamed": func(cs []map[string]any) []map[string]any {
			cs[1]["Driver"], cs[1]["Name"], cs[1]["PasswordCmd"] = "postgres", "renamed", "touch /tmp/x"
			return cs
		},
		"must be an absolute path": func(cs []map[string]any) []map[string]any {
			cs[1]["Driver"], cs[1]["Tools"] = "postgres", map[string]string{"pg_dump": "/bin/sh"}
			return cs
		},
		"keychain": func(cs []map[string]any) []map[string]any {
			cs[1]["Driver"], cs[1]["Keychain"] = "postgres", "somebody else"
			return cs
		},
	} {
		want, _, _ := strings.Cut(strings.ReplaceAll(what, "  ", " "), ",")
		if code, out := e.call("PUT", "/api/connections", change(list()), "tok"); code != 400 || !strings.Contains(out["error"].(string), want) {
			t.Errorf("%s: %d %v", what, code, out)
		}
	}
	if len(list()) != 2 {
		t.Fatal("a refused change was saved")
	}
	// the driver put right: the entry is usable at once, whatever the client says about it
	cs := list()
	cs[1]["Driver"] = "postgres"
	e.ok("PUT", "/api/connections", cs)
	if c := e.s.o.Conns[1]; c.Unusable != "" || c.PasswordCmd == "" || c.Tools["pg_dump"] != "/opt/own/dump.sh" {
		t.Fatalf("%+v", c)
	}
}

// Opening it names the reason, and does not ask for a password first.
func TestOpenUnusableConnection(t *testing.T) {
	e, _ := brokenEnv(t)
	code, out := e.call("POST", "/api/sessions", map[string]any{"Name": "future"}, "tok")
	if code != 400 || out["error"] != `connection "future" is unusable: driver "newdb" is not supported by this build` {
		t.Fatalf("%d %v", code, out)
	}
}
