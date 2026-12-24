package web

import (
	"io"
	"manydb/internal/config"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// R-004: the lock passcode hash is never sent by GET /api/settings.
func TestSettingsHidesPasscodeHash(t *testing.T) {
	e := newEnvCfg(t, "", func(c *config.Config) {
		c.Security.Passcode = "$2a$10$abcdefghijklmnopqrstuuuuuuuuuuuuuuuuuuuuuuuuuuuuuuuuu"
	})
	e.s.unlocked.Store(true) // as after the passcode was entered
	out := e.ok("GET", "/api/settings", nil)
	if strings.Contains(out["text"].(string), "$2a$") {
		t.Fatalf("hash leaked: %v", out["text"])
	}
}

// R-005: the settings editor writes the file given with -config, not the default one.
func TestSettingsUseConfigPath(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	e := newEnv(t, "")
	other := filepath.Join(t.TempDir(), "other.toml")
	e.s.o.CfgPath = other
	e.ok("PUT", "/api/settings", map[string]any{"values": map[string]string{"table.alternating_rows": "true"}})
	if b, err := os.ReadFile(other); err != nil || !strings.Contains(string(b), "alternating_rows") {
		t.Fatalf("-config file = %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(config.ConfigDir(), "config.toml")); err == nil {
		t.Fatal("the default config.toml was written")
	}
	if got := e.ok("GET", "/api/settings/schema", nil)["path"]; got != other {
		t.Fatalf("schema path = %v", got)
	}
}

// R-006: path-valued settings cannot be set from the browser.
func TestSettingsRefusePathKeys(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	e := newEnv(t, "")
	for _, k := range []string{"queries.shared_dirs", "theme.file", "web.tls_cert", "web.tls_key", "mcp.tls_cert", "mcp.tls_key"} {
		code, out := e.call("PUT", "/api/settings", map[string]any{"values": map[string]string{k: "/etc"}}, "tok")
		if code != http.StatusBadRequest || !strings.Contains(out["error"].(string), "config.toml") {
			t.Errorf("%s: %d %v", k, code, out)
		}
	}
}

func TestSettingsSchemaPutAndKeys(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	e := newEnv(t, "")
	fields := e.ok("GET", "/api/settings/schema", nil)["fields"].([]any)
	if len(fields) == 0 || fields[0].(map[string]any)["key"] == "" {
		t.Fatalf("fields = %v", fields)
	}
	if code, out := e.call("PUT", "/api/settings", map[string]any{"values": map[string]string{"table.alternating_rows": "maybe"}}, "tok"); code != 400 {
		t.Fatalf("a value that does not fit its type: %d %v", code, out)
	}
	e.ok("PUT", "/api/settings", map[string]any{"values": map[string]string{"table.alternating_rows": "true"}})
	if b, err := os.ReadFile(filepath.Join(config.ConfigDir(), "config.toml")); err != nil || !strings.Contains(string(b), "alternating_rows") {
		t.Fatalf("config.toml = %q %v", b, err)
	}
	if m := e.ok("GET", "/api/meta", nil); m["config"].(map[string]any)["table"].(map[string]any)["alternatingRows"] != true {
		t.Fatalf("meta did not pick the saved setting up: %v", m["config"])
	}
	e.ok("PUT", "/api/settings/keys", map[string]any{"keys": map[string]any{"next_tab": []string{"ctrl+alt+j"}}})
	code, out := e.call("PUT", "/api/settings/keys", map[string]any{"keys": map[string]any{"next_tab": []string{"ctrl+alt+j"}, "prev_tab": []string{"ctrl+alt+j"}}}, "tok")
	if code != 409 || out["error"] == "" {
		t.Fatalf("a keymap conflict is a 409: %d %v", code, out)
	}
}

func TestSettingsHidesSecrets(t *testing.T) {
	e := newEnvCfg(t, "", func(c *config.Config) {
		c.AI.APIKey = "sk-secret"
		c.Web.Password = "hunter2"
		c.AI.APIKeyCmd = "echo sk-cmd"
		c.AI.BaseURL = "http://user:pw@localhost:11434/v1"
		c.MCP.Tokens = []config.MCPToken{{Name: "t", Value: "tokvalue"}}
	})
	r := e.ok("GET", "/api/settings", nil)
	txt := r["text"].(string)
	for _, secret := range []string{"sk-secret", "hunter2", "tokvalue", "echo sk-", "user:pw@"} {
		if strings.Contains(txt, secret) {
			t.Errorf("settings leak %q", secret)
		}
	}
	if !strings.Contains(txt, "[general]") || !strings.HasSuffix(r["path"].(string), "config.toml") || r["readOnly"] != true {
		t.Fatalf("settings = %v", r)
	}
}

// P2-39: path settings are flagged read-only in the schema.
func TestSettingsSchemaReadOnly(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	e := newEnv(t, "")
	seen := map[string]bool{}
	for _, f := range e.ok("GET", "/api/settings/schema", nil)["fields"].([]any) {
		m := f.(map[string]any)
		k := m["key"].(string)
		ro := m["readOnly"] == true
		want := false
		for _, p := range pathSettings {
			want = want || p == k
		}
		if ro != want {
			t.Errorf("%s readOnly = %v, want %v", k, ro, want)
		}
		seen[k] = ro
	}
	if !seen["theme.file"] || !seen["web.tls_cert"] || !seen["security.audit"] || !seen["security.audit_file"] {
		t.Errorf("path or audit settings missing or editable: %v", seen)
	}
	for k, v := range map[string]string{"security.audit": "false", "security.audit_file": filepath.Join(t.TempDir(), "x")} {
		if code, r := e.call("PUT", "/api/settings", map[string]any{"values": map[string]string{k: v}}, "tok"); code != 400 {
			t.Errorf("%s was changed from the browser: %d %v", k, code, r)
		}
	}
}

func TestSettingsWarnCommentsAndKeyTaken(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	e := newEnv(t, "")
	path := filepath.Join(config.ConfigDir(), "config.toml")
	os.MkdirAll(filepath.Dir(path), 0o755)
	vals := map[string]any{"values": map[string]string{"table.alternating_rows": "true"}}
	if out := e.ok("PUT", "/api/settings", vals); out["warning"] != nil {
		t.Fatalf("no comments, no warning: %v", out["warning"])
	}
	os.WriteFile(path, []byte("[table]\nalternating_rows = true # keep me\n"), 0o600)
	if out := e.ok("PUT", "/api/settings", vals); out["warning"] != "comments in config.toml were not kept" {
		t.Fatalf("settings warning = %v", out["warning"])
	}
	os.WriteFile(path, []byte("# mine\n"), 0o600)
	if out := e.ok("PUT", "/api/settings/keys", map[string]any{"keys": map[string]any{"next_tab": []string{"ctrl+alt+j"}}}); out["warning"] != "comments in config.toml were not kept" {
		t.Fatalf("keys warning = %v", out)
	}
	// "p" is the default key of preview: giving it to commit would silently remove preview
	code, out := e.call("PUT", "/api/settings/keys", map[string]any{"keys": map[string]any{"commit": []string{"p"}}}, "tok")
	if msg, _ := out["error"].(string); code != 409 || !strings.Contains(msg, "takes the key from") {
		t.Fatalf("taking a default's key must be a 409: %d %v", code, out)
	}
}

// Saving one action from the browser keeps the other bindings already in [keys]; an empty list resets only that action.
func TestPutKeysMergesIntoExistingKeys(t *testing.T) {
	e := newEnv(t, "")
	path := filepath.Join(config.ConfigDir(), "config.toml")
	e.ok("PUT", "/api/settings/keys", map[string]any{"keys": map[string]any{"next_tab": []string{"ctrl+alt+j"}}})
	e.ok("PUT", "/api/settings/keys", map[string]any{"keys": map[string]any{"prev_tab": []string{"ctrl+alt+k"}}})
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), "ctrl+alt+j") || !strings.Contains(string(b), "ctrl+alt+k") {
		t.Fatalf("an unrelated binding was lost: %s", b)
	}
	e.ok("PUT", "/api/settings/keys", map[string]any{"keys": map[string]any{"prev_tab": []string{}}})
	b, _ = os.ReadFile(path)
	if !strings.Contains(string(b), "ctrl+alt+j") || strings.Contains(string(b), "ctrl+alt+k") {
		t.Fatalf("an empty list must reset only that action: %s", b)
	}
}

// #651: the export dialog shows the CSV settings as saved; the export, a board's export and the import follow the same ones, without a restart.
func TestSavedCSVSettingsApplyAtOnce(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	e, _ := realEnv(t, config.Connection{Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "a.db")})
	id := e.open()
	sess := "/api/sessions/" + id
	body := func(r *http.Response) string { b, _ := io.ReadAll(r.Body); r.Body.Close(); return string(b) }
	export := func() (string, string) {
		r := e.post(sess+"/export", map[string]any{"mode": "query", "format": "csv", "text": "select 1 as a, null as b"})
		return body(r), r.Header.Get("Content-Disposition")
	}
	if got, _ := export(); got != "a,b\n1,\n" {
		t.Fatalf("before: %q", got)
	}
	out := e.ok("PUT", "/api/settings", map[string]any{"values": map[string]string{"csv.delimiter": ";", "csv.null_as": "NIL", "export.header": "false", "export.filename": "mine"}})
	if out["restart"] != false || len(out["restartKeys"].([]any)) != 0 {
		t.Errorf("no restart is needed: %v %v", out["restart"], out["restartKeys"])
	}
	if got, name := export(); got != "1;NIL\n" || !strings.Contains(name, "mine.csv") {
		t.Errorf("export = %q as %q", got, name)
	}
	e.ok("PUT", "/api/boards/new", map[string]any{"Name": "b1", "Panels": []map[string]any{{"Title": "dl", "Kind": "exporter", "Query": "select 1 as a, null as b", "Format": "csv"}}})
	jid := e.ok("POST", sess+"/boards/b1/export", map[string]any{"panel": "dl", "format": "csv"})["job"].(string)
	waitJob(t, e, id, jid)
	if got := body(e.raw("GET", sess+"/jobs/"+jid+"/file", nil, nil)); got != "1;NIL\n" {
		t.Errorf("board export = %q", got)
	}
	if o, err := e.s.importOpts("sqlite", importReq{Source: "csv"}); err != nil || o.CSV.Delimiter != ";" || o.CSV.NullAs != "NIL" {
		t.Errorf("import options = %+v %v", o.CSV, err)
	}
	// what the server goes on reading from the start is named
	out = e.ok("PUT", "/api/settings", map[string]any{"values": map[string]string{"general.keep_alive": "false", "csv.delimiter": ","}})
	if keys := out["restartKeys"].([]any); out["restart"] != true || len(keys) != 1 || keys[0] != "general.keep_alive" {
		t.Errorf("restart for %v", out["restartKeys"])
	}
}

// The page is told which numbers of config.toml were out of range, until the settings are saved.
func TestMetaCarriesConfigWarnings(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(p, []byte("[web]\nfont_size = 5\n"), 0o600)
	loaded, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	e := newEnvCfg(t, "", func(c *config.Config) { *c = loaded })
	e.s.o.CfgPath = p
	m := e.ok("GET", "/api/meta", nil)
	if w := m["configWarnings"].([]any); len(w) != 1 || !strings.Contains(w[0].(string), "web.font_size = 5") || m["web"].(map[string]any)["fontSize"] != float64(6) {
		t.Fatalf("warnings %v, web %v", w, m["web"])
	}
	e.ok("PUT", "/api/settings", map[string]any{"values": map[string]string{"table.alternating_rows": "true"}})
	if w := e.ok("GET", "/api/meta", nil)["configWarnings"].([]any); len(w) != 0 {
		t.Fatalf("after a save: %v", w)
	}
}
