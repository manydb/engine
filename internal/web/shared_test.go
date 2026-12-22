package web

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/board"
	"manydb/internal/config"
)

func TestSharedFolders(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	cfg := filepath.Join(dir, "gitconfig")
	os.WriteFile(cfg, []byte("[user]\nname = T\nemail = t@example.com\n[init]\ndefaultBranch = main\n"), 0o644)
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	bare, team := filepath.Join(dir, "team.git"), filepath.Join(dir, "team")
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "--bare", bare)
	git("clone", "-q", bare, team)
	e := newEnvCfg(t, "", func(c *config.Config) { c.Queries.SharedDirs = []string{team} })
	t.Cleanup(func() { board.SetSharedDirs(nil) })

	e.ok("POST", "/api/queries", map[string]any{"name": "daily", "sql": "select 1"})
	pub := map[string]any{"path": team, "folder": "reports", "name": "daily", "query": "daily.sql"}
	e.ok("POST", "/api/shared/publish", pub)
	if code, r := e.call("POST", "/api/shared/publish", pub, "tok"); code != 409 || r["exists"] != true {
		t.Errorf("%d %v", code, r)
	}
	pub["overwrite"] = true
	e.ok("POST", "/api/shared/publish", pub)
	e.ok("POST", "/api/shared/publish", map[string]any{"path": team, "folder": "notebooks", "name": "weekly", "text": "-- note\nselect 2"})
	e.ok("POST", "/api/boards", map[string]any{"Name": "Sales", "Query": "select 1 as x", "Kind": "bar", "X": "x", "Y": "x"})
	e.ok("POST", "/api/shared/publish", map[string]any{"path": team, "name": "Sales", "board": "Sales"})

	for _, bad := range []map[string]any{
		{"path": dir, "name": "x", "text": "select 1"},                      // not a shared folder
		{"path": team, "folder": "../..", "name": "x", "text": "select 1"},  // out of it
		{"path": team, "folder": ".git/hooks", "name": "x", "text": "boom"}, // into git
		{"path": team, "name": "x", "query": "../state.json"},
		{"path": team, "name": "x"},
	} {
		if code, r := e.call("POST", "/api/shared/publish", bad, "tok"); code != 400 {
			t.Errorf("%v: %d %v", bad, code, r)
		}
	}
	for _, p := range []string{"pull", "preview", "push"} {
		if code, _ := e.call("POST", "/api/shared/"+p, map[string]any{"path": dir}, "tok"); code != 400 {
			t.Errorf("%s ran in a folder that is not shared: %d", p, code)
		}
		if code, _ := e.call("POST", "/api/shared/"+p, map[string]any{"path": team}, ""); code != 401 {
			t.Errorf("%s without a token: %d", p, code)
		}
	}

	// a shared board can be read and copied, not changed
	boards, _ := io.ReadAll(e.raw("GET", "/api/boards", nil, nil).Body)
	if !strings.Contains(string(boards), `"name":"team/Sales"`) || !strings.Contains(string(boards), `"shared":true`) {
		t.Fatalf("%s", boards)
	}
	if code, _ := e.call("DELETE", "/api/boards/team%2FSales", nil, "tok"); code != 400 {
		t.Errorf("deleted: %d", code)
	}
	if code, _ := e.call("PUT", "/api/boards/team%2FSales", map[string]any{"Name": "mine", "Panels": []map[string]any{{"Title": "n", "Kind": "table", "Query": "select 1"}}}, "tok"); code != 400 {
		t.Errorf("changed: %d", code)
	}
	if code, _ := e.call("POST", "/api/boards", map[string]any{"Name": "team/Sales", "Query": "select 3"}, "tok"); code != 400 {
		t.Errorf("a panel was added: %d", code)
	}
	e.ok("POST", "/api/boards/duplicate", map[string]any{"Name": "team/Sales", "NewName": "Sales copy"})

	p := e.ok("POST", "/api/shared/preview", map[string]any{"path": team})
	if len(p["files"].([]any)) != 3 || !strings.Contains(p["diff"].(string), "+select 2") {
		t.Fatalf("%v", p)
	}
	if code, _ := e.call("POST", "/api/shared/push", map[string]any{"path": team, "message": "m"}, "tok"); code != 400 {
		t.Errorf("pushed without a preview: %d", code)
	}
	e.ok("POST", "/api/shared/push", map[string]any{"path": team, "message": "first", "token": p["token"]})
	if got := git("-C", bare, "show", "--format=%s", "--name-only", "main"); got != "first\n\nboards/Sales.toml\nnotebooks/weekly.sql\nreports/daily.sql" {
		t.Errorf("the server got %q", got)
	}
	if r := e.ok("POST", "/api/shared/pull", map[string]any{"path": team}); len(r["changed"].([]any)) != 0 {
		t.Errorf("%v", r)
	}
	list, _ := io.ReadAll(e.raw("GET", "/api/shared", nil, nil).Body)
	if !strings.Contains(string(list), `"git":true`) || !strings.Contains(string(list), `"files":[]`) {
		t.Errorf("%s", list)
	}
}
