package web

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/ui"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestConnectionsCarryLastConnected(t *testing.T) {
	e := newEnv(t, "")
	list := func() string {
		req, _ := http.NewRequest("GET", e.srv.URL+"/api/connections", nil)
		req.Header.Set("Authorization", "Bearer tok")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var l []map[string]any
		json.NewDecoder(resp.Body).Decode(&l)
		return l[0]["lastConnected"].(string)
	}
	if list() != "" {
		t.Fatal("never connected: lastConnected must be empty")
	}
	e.open()
	if _, err := time.Parse(time.RFC3339, list()); err != nil {
		t.Fatalf("lastConnected after a connect: %v", err)
	}
}

func TestConnectionsReloadAndSources(t *testing.T) {
	src := t.TempDir()
	os.WriteFile(src+"/team.toml", []byte("[[connection]]\nname = \"shared\"\ndriver = \"postgres\"\nhost = \"h\"\ndatabase = \"d\"\n"), 0o600)
	e := newEnvCfg(t, "", func(c *config.Config) { c.Sources = []config.Source{{Path: src}} })
	names := func() string {
		var out []string
		resp := e.raw("GET", "/api/connections", nil, nil)
		var cs []config.Connection
		json.NewDecoder(resp.Body).Decode(&cs)
		for _, c := range cs {
			out = append(out, c.Name)
		}
		return strings.Join(out, ",")
	}
	if got := names(); got != "c1" { // no connections.toml yet: the injected list stays
		t.Fatalf("before: %s", got)
	}
	main := e.s.o.ConnPath
	os.WriteFile(main, []byte("[[connection]]\nname = \"c1\"\ndriver = \"postgres\"\nhost = \"h\"\ndatabase = \"app\"\n[[connection]]\nname = \"later\"\ndriver = \"postgres\"\nhost = \"h\"\ndatabase = \"d\"\n"), 0o600)
	if got := names(); got != "c1,later,shared" {
		t.Fatalf("after edit: %s", got)
	}
	os.WriteFile(src+"/team.toml", []byte("[[connection]]\nname = \"shared2\"\ndriver = \"postgres\"\nhost = \"h\"\ndatabase = \"d\"\n"), 0o600)
	if got := names(); got != "c1,later,shared2" {
		t.Fatalf("after source edit: %s", got)
	}
	var cs []config.Connection
	json.NewDecoder(e.raw("GET", "/api/connections", nil, nil).Body).Decode(&cs)
	// a source connection cannot be edited or dropped through the API ...
	edited := append([]config.Connection{}, cs...)
	edited[2].Host = "evil"
	if code, out := e.call("PUT", "/api/connections", edited, "tok"); code != 400 || !strings.Contains(out["error"].(string), "read-only") {
		t.Fatalf("edit: %d %v", code, out)
	}
	if code, _ := e.call("PUT", "/api/connections", cs[:2], "tok"); code != 400 {
		t.Fatalf("remove: %d", code)
	}
	// ... but the rest is saved, and only to the main file
	cs[1].Host = "h2"
	e.ok("PUT", "/api/connections", cs)
	main2, _ := config.LoadConnections(main)
	if len(main2) != 2 || main2[1].Host != "h2" {
		t.Fatalf("main file: %v", main2)
	}
	if got := names(); got != "c1,later,shared2" {
		t.Fatalf("after put: %s", got)
	}
}

func TestConnectionsExportImport(t *testing.T) {
	e := newEnv(t, "")
	if code, _ := e.call("GET", "/api/connections/export?passphrase=x", nil, "tok"); code == 200 {
		t.Fatal("the passphrase is never taken from the URL (P1-039)")
	}
	if code, _ := e.call("POST", "/api/connections/export", map[string]any{"passwords": true}, "tok"); code != 400 {
		t.Fatalf("passwords need a passphrase: %d", code)
	}
	r := e.raw("POST", "/api/connections/export", strings.NewReader(`{"passphrase":"s3cret","passwords":true}`), nil)
	b, _ := io.ReadAll(r.Body)
	if r.StatusCode != 200 || strings.Contains(string(b), `"pw"`) || strings.Contains(string(b), "'pw'") || !strings.HasPrefix(string(b), "WTDB1") {
		t.Fatalf("export: %d %q", r.StatusCode, b)
	}
	if code, _ := e.call("POST", "/api/connections/import", map[string]any{"contentBase64": base64.StdEncoding.EncodeToString(b), "passphrase": "wrong"}, "tok"); code != 400 {
		t.Fatalf("wrong passphrase: %d", code)
	}
	out := e.ok("POST", "/api/connections/import", map[string]any{"contentBase64": base64.StdEncoding.EncodeToString(b), "passphrase": "s3cret"})
	if s := out["renamed"].([]any); len(s) != 1 || s[0] != "c1 → c1 (imported)" || out["added"].([]any)[0] != "c1 (imported)" {
		t.Fatalf("a taken name is renamed: %v", out)
	}
	// a file with a new name is added and saved
	e.s.o.Conns[0].Name = "c9"
	b2 := e.raw("POST", "/api/connections/export", strings.NewReader(`{"passphrase":"s3cret"}`), nil)
	nb, _ := io.ReadAll(b2.Body)
	e.s.o.Conns[0].Name = "c1"
	out = e.ok("POST", "/api/connections/import", map[string]any{"contentBase64": base64.StdEncoding.EncodeToString(nb), "passphrase": "s3cret"})
	if a := out["added"].([]any); len(a) != 2 || a[0] != "c9" || a[1] != "c1 (imported) (imported)" {
		t.Fatalf("add: %v", out)
	}
	if saved, _ := config.LoadConnections(e.s.o.ConnPath); len(saved) != 4 || saved[0].Password != "pw" {
		t.Fatalf("saved: %v", saved)
	}
}

func TestPutConnsRefusesNewCommands(t *testing.T) {
	e := newEnv(t, "")
	c := map[string]any{"Name": "c1", "Driver": "postgres", "Host": "h", "Database": "app", "PasswordCmd": "sh -c id"}
	if code, _ := e.call("PUT", "/api/connections", []any{c}, "tok"); code != 400 {
		t.Fatalf("a new password_cmd must be refused: %d", code)
	}
	delete(c, "PasswordCmd")
	if code, _ := e.call("PUT", "/api/connections", []any{c}, "tok"); code != 200 && code != 204 {
		t.Fatalf("a plain edit must still work: %d", code)
	}
}

func TestSSHURLRoundTrip(t *testing.T) {
	e := newEnv(t, "")
	c := e.ok("POST", "/api/connections/parse", map[string]any{"url": "postgresql+ssh://u:p@db:5432/app?ssh_host=bastion&ssh_user=me&ssh_key=/k&ssh_port=2222&tLSMode=require"})
	ssh, _ := c["SSH"].(map[string]any)
	if ssh["Host"] != "bastion" || ssh["User"] != "me" || ssh["Key"] != "/k" || ssh["Port"] != float64(2222) || c["SSLMode"] != "require" {
		t.Fatalf("parsed = %v", c)
	}
	u := e.ok("POST", "/api/connections/format", c)["url"].(string)
	if !strings.Contains(u, "+ssh") || !strings.Contains(u, "ssh_host=bastion") || !strings.Contains(u, "2222") {
		t.Fatalf("formatted = %q", u)
	}
}

func TestPutConnectionsStaleStamp(t *testing.T) {
	e := newEnv(t, "")
	resp := e.raw("GET", "/api/connections", nil, nil)
	tag := resp.Header.Get("ETag")
	if tag == "" {
		t.Fatal("no ETag")
	}
	body := []byte(`[{"Name":"c1","Driver":"postgres","Host":"h","Database":"app"}]`)
	put := func(tag string) int {
		hdr := map[string]string{}
		if tag != "" {
			hdr["If-Match"] = tag
		}
		return e.raw("PUT", "/api/connections", bytes.NewReader(body), hdr).StatusCode
	}
	if put("") != 200 { // current client: no header, no check
		t.Fatal("PUT without a stamp must still work")
	}
	if c := put(tag); c != 409 { // the first PUT changed the files
		t.Errorf("stale stamp: %d", c)
	}
	tag = e.raw("GET", "/api/connections", nil, nil).Header.Get("ETag")
	if c := put(tag); c != 200 {
		t.Errorf("fresh stamp: %d", c)
	}
}

func TestTestConnRefusesCommands(t *testing.T) {
	e := newEnv(t, "")
	for _, c := range []map[string]any{
		{"Name": "x", "Driver": "postgres", "Host": "h", "PasswordCmd": "sh -c id"},
		{"Name": "x", "Driver": "postgres", "Host": "h", "Bootstrap": []string{"select 1"}},
	} {
		if code, _ := e.call("POST", "/api/connections/test", c, "tok"); code != 400 {
			t.Errorf("%v: %d", c, code)
		}
	}
}

// Both answers for a connection that does not open carry the sentence the terminal shows; without one the field is missing.
func TestFailedConnectionCarriesAdvice(t *testing.T) {
	e := newEnv(t, "")
	var fails error
	e.s.o.Connect = func(context.Context, config.Connection) (*ui.Opened, error) { return nil, fails }
	for _, c := range []struct {
		err    error
		advice any
	}{{db.Advise(errors.New("dial: refused"), "Check the port."), "Check the port."}, {errors.New("odd"), nil}} {
		fails = c.err
		for path, body := range map[string]any{"/api/sessions": map[string]any{"name": "c1"}, "/api/connections/test": map[string]any{"Name": "x", "Driver": "postgres", "Host": "h"}} {
			if code, out := e.call("POST", path, body, "tok"); code != 400 || out["error"] != c.err.Error() || out["advice"] != c.advice {
				t.Errorf("%s: %d %v", path, code, out)
			}
		}
	}
}

func TestAskPasswordOverTheWire(t *testing.T) {
	e := newEnv(t, "")
	e.s.o.Conns = append(e.s.o.Conns, config.Connection{Name: "ask", Driver: config.Postgres, Host: "h", Password: config.PasswordAsk})
	e.s.stamp = "" // the next reload sees no change anyway: ConnPath has no file
	code, out := e.call("POST", "/api/sessions", map[string]any{"name": "ask"}, "tok")
	if code != 422 || out["passwordRequired"] != true {
		t.Fatalf("%d %v", code, out)
	}
	if code, _ = e.call("POST", "/api/sessions", map[string]any{"name": "ask", "password": "pw"}, "tok"); code != 200 {
		t.Errorf("with a password: %d", code)
	}
}

// An import must not write the list from memory over a file that was edited by hand and has a mistake in it.
func TestConnectionsImportLeavesABrokenFileAlone(t *testing.T) {
	e := newEnv(t, "")
	const edited = "[[connection]]\nname = \"c1\"\ndriver = \"postgres\"\nhost = \"by-hand\"\nsafe_mode = \"bogus\"\n"
	if err := os.WriteFile(e.s.o.ConnPath, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	src := base64.StdEncoding.EncodeToString([]byte("[[connection]]\nname = \"new\"\ndriver = \"postgres\"\nhost = \"h\"\n"))
	if code, r := e.call("POST", "/api/connections/import", map[string]any{"contentBase64": src}, "tok"); code != 409 {
		t.Fatalf("%d %v", code, r)
	}
	if b, _ := os.ReadFile(e.s.o.ConnPath); string(b) != edited {
		t.Fatalf("the file was rewritten: %s", b)
	}
}
